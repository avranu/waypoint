package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestSessionStateAPIAndResumeInjection(t *testing.T) {
	ts, svc := setup(t)
	svc.AllowUnconfiguredSafetyClear = true // tests session handoff API without an AI screen model
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	me := &core.Actor{User: u}
	agentTok, _, err := svc.CreateToken(ctx, me, core.TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	roTok, _, err := svc.CreateToken(ctx, me, core.TokenSpec{Name: "ro", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	agent := &client{t: t, base: ts.URL, http: http.DefaultClient, token: agentTok}
	ro := &client{t: t, base: ts.URL, http: http.DefaultClient, token: roTok}

	if code, b := agent.do("POST", "/api/v1/projects", map[string]any{"name": "State", "key": "STA"}); code != 200 {
		t.Fatalf("project: %d %s", code, b)
	}
	if code, b := agent.do("POST", "/api/v1/issues", map[string]any{"project": "STA", "title": "Session handoff API", "agent": "claude"}); code != 200 {
		t.Fatalf("issue: %d %s", code, b)
	}
	if code, b := agent.do("POST", "/api/v1/agent/next", map[string]any{"project": "STA"}); code != 200 {
		t.Fatalf("next: %d %s", code, b)
	}

	// Read-only token cannot POST /api/v1/sessions/state, but can GET it.
	if code, _ := ro.do("POST", "/api/v1/sessions/state", map[string]any{"issue_key": "STA-1"}); code != 403 {
		t.Errorf("read-only POST /sessions/state: got %d, want 403", code)
	}
	if code, b := ro.do("GET", "/api/v1/sessions/state?key=STA-1", nil); code != 200 || !strings.Contains(string(b), `"issue_key":"STA-1"`) {
		t.Errorf("read-only GET /sessions/state: %d %s", code, b)
	}

	// Agent saves deterministic checkout state on-demand.
	var st core.SessionHandoffState
	code := agent.json("POST", "/api/v1/sessions/state", map[string]any{
		"issue_key": "STA-1",
		"checkout": map[string]any{
			"branch":     "feat/sta-1",
			"worktree":   "/tmp/wt-sta-1",
			"head_sha":   "deadbeef1234",
			"files":      []string{"M internal/core/session_handoff.go"},
			"file_count": 1,
		},
	}, &st)
	if code != 200 || st.ID == 0 || st.Branch != "feat/sta-1" || st.UncommittedCount != 1 {
		t.Fatalf("POST /sessions/state: code=%d st=%+v", code, st)
	}

	// Format=text returns the compact text directly, preserving GET checkout status params.
	code, txt := agent.do("GET", "/api/v1/sessions/state?key=STA-1&format=text&branch=feat/sta-1&worktree=/tmp/wt-sta-1&file_count=1&unpushed=2&file=M+dirty.go", nil)
	if code != 200 || !strings.Contains(string(txt), "Session handoff (STA-1") || !strings.Contains(string(txt), "branch=feat/sta-1") || !strings.Contains(string(txt), "unpushed=2") || !strings.Contains(string(txt), "M dirty.go") {
		t.Errorf("GET /sessions/state?format=text: %d %s", code, txt)
	}

	// Scoped token with ONLY PermSessionsReport (no PermIssuesRead) must be refused (403).
	reportOnlyTok, _, err := svc.CreateToken(ctx, me, core.TokenSpec{
		Name:        "hooks-only",
		Permissions: []core.Permission{core.PermSessionsReport},
	})
	if err != nil {
		t.Fatal(err)
	}
	reportOnly := &client{t: t, base: ts.URL, http: http.DefaultClient, token: reportOnlyTok}
	if code, b := reportOnly.do("POST", "/api/v1/sessions/state", map[string]any{"issue_key": "STA-1"}); code != 403 {
		t.Errorf("sessions.report-only token POST /sessions/state: got %d (%s), want 403", code, b)
	}

	// Scoped token with ONLY PermSessionsRead (no PermIssuesRead) must be refused (403).
	readOnlySessTok, _, err := svc.CreateToken(ctx, me, core.TokenSpec{
		Name:        "sess-read-only",
		Permissions: []core.Permission{core.PermSessionsRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	readOnlySess := &client{t: t, base: ts.URL, http: http.DefaultClient, token: readOnlySessTok}
	if code, b := readOnlySess.do("GET", "/api/v1/sessions/state?key=STA-1", nil); code != 403 {
		t.Errorf("sessions.read-only token GET /sessions/state: got %d (%s), want 403", code, b)
	}

	// Pause and resume over HTTP: resume response injects the persisted handoff state.
	if code, b := agent.do("POST", "/api/v1/agent/pause/STA-1", map[string]any{}); code != 200 {
		t.Fatalf("pause: %d %s", code, b)
	}
	code, resumed := agent.do("POST", "/api/v1/agent/resume/STA-1", map[string]any{})
	if code != 200 {
		t.Fatalf("resume: %d %s", code, resumed)
	}
	if !strings.HasPrefix(string(resumed), "STA-1 resumed.") || !strings.Contains(string(resumed), "branch=feat/sta-1") || !strings.Contains(string(resumed), "M internal/core/session_handoff.go") {
		t.Errorf("resume missing injected handoff state:\n%s", resumed)
	}
}
