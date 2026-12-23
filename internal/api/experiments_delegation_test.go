package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// WP-2260: POST /api/v1/issues/{key}/arms adapts delegation arm text to the
// caller's harness (via X-Waypoint-Session-CLI / X-Waypoint-Agent-Env /
// X-Waypoint-Agent) while preserving Claude Code's text and arm keys.
func TestIssueArmsDelegationByHarnessHTTP(t *testing.T) {
	ts, svc, d := setupServerDB(t, nil)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "robin", Email: "r@example.com", Password: "correct horse battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	robin := &core.Actor{User: u}
	name := "Acme"
	p, err := svc.CreateProject(ctx, robin, core.ProjectInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := svc.CreateAPIToken(ctx, robin, "cli", false, 0)
	if err != nil {
		t.Fatal(err)
	}

	makeIssue := func(title, claimedBy, arm string) *core.IssueDetail {
		t.Helper()
		iss, err := svc.CreateIssue(ctx, robin, core.IssueInput{Project: p.Key, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.W.Exec(`UPDATE issues SET claimed_by = ?, claimed_at = ? WHERE id = ?`, claimedBy, 1_700_000_000_000, iss.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := d.W.Exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (?, ?, 'thompson', 1)`, iss.ID, arm); err != nil {
			t.Fatal(err)
		}
		return iss
	}

	// Antigravity request with X-Waypoint-Session-CLI + X-Waypoint-Agent headers.
	agIssue := makeIssue("AG scouts", "google/antigravity", "scouts")
	agClient := &reqClient{
		t:     t,
		base:  ts.URL,
		token: tok,
		headers: map[string]string{
			"X-Waypoint-Agent":       "google/antigravity",
			"X-Waypoint-Agent-Env":   "google/antigravity",
			"X-Waypoint-Session":     "ag-http-1",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Machine":     "box",
		},
	}
	var agGot core.IssueArms
	if code := agClient.json(http.MethodPost, "/api/v1/issues/"+agIssue.Key+"/arms", core.IssueArmsInput{Via: "next", Delegation: true}, &agGot); code != http.StatusOK {
		t.Fatalf("antigravity POST /arms = %d", code)
	}
	if agGot.Delegation == nil || agGot.Delegation.Arm != "scouts" {
		t.Fatalf("antigravity delegation = %+v", agGot.Delegation)
	}
	if !strings.Contains(agGot.Delegation.Text, "delegate_task") || !strings.Contains(agGot.Delegation.Text, "fanout-coordinator") {
		t.Errorf("antigravity text missing T3 delegation primitives:\n%s", agGot.Delegation.Text)
	}
	if strings.Contains(agGot.Delegation.Text, "haiku-worker") || strings.Contains(agGot.Delegation.Text, "SendMessage") {
		t.Errorf("antigravity text leaked Claude primitives:\n%s", agGot.Delegation.Text)
	}

	// Antigravity manager arm directs code changes to same-harness implementer
	// (not Claude Sonnet) while offering quota-aware multi-family fanout scouts.
	agMgrIssue := makeIssue("AG manager", "google/antigravity", "manager")
	var agMgrGot core.IssueArms
	if code := agClient.json(http.MethodPost, "/api/v1/issues/"+agMgrIssue.Key+"/arms", core.IssueArmsInput{Via: "next", Delegation: true}, &agMgrGot); code != http.StatusOK {
		t.Fatalf("antigravity manager POST /arms = %d", code)
	}
	if agMgrGot.Delegation == nil || agMgrGot.Delegation.Arm != "manager" {
		t.Fatalf("antigravity manager delegation = %+v", agMgrGot.Delegation)
	}
	for _, want := range []string{"fanout-coordinator", "Claude Sonnet", "OpenLLMs DeepSeek", "invoke_subagent"} {
		if !strings.Contains(agMgrGot.Delegation.Text, want) {
			t.Errorf("antigravity manager text missing %q:\n%s", want, agMgrGot.Delegation.Text)
		}
	}
	for _, bad := range []string{"5-5", "5-6", "4-neon"} {
		if strings.Contains(agMgrGot.Delegation.Text, bad) {
			t.Errorf("antigravity manager text must not hardcode version %q:\n%s", bad, agMgrGot.Delegation.Text)
		}
	}
	_, implSection, hasImpl := strings.Cut(agMgrGot.Delegation.Text, "Delegate code changes")
	if !hasImpl || !strings.Contains(implSection, `model: "inherit"`) || !strings.Contains(implSection, "fresh delegate_task") || strings.Contains(strings.ToLower(implSection), "sonnet") {
		t.Errorf("antigravity manager code-changes section wrong:\n%s", agMgrGot.Delegation.Text)
	}

	// Claude Code request still gets Claude's exact scouts text.
	clIssue := makeIssue("Claude scouts", "anthropic/claude-code", "scouts")
	clClient := &reqClient{
		t:     t,
		base:  ts.URL,
		token: tok,
		headers: map[string]string{
			"X-Waypoint-Agent":     "anthropic/claude-code",
			"X-Waypoint-Agent-Env": "anthropic/claude-code",
		},
	}
	var clGot core.IssueArms
	if code := clClient.json(http.MethodPost, "/api/v1/issues/"+clIssue.Key+"/arms", core.IssueArmsInput{Via: "next", Delegation: true}, &clGot); code != http.StatusOK {
		t.Fatalf("claude POST /arms = %d", code)
	}
	if clGot.Delegation == nil || clGot.Delegation.Arm != "scouts" || !strings.Contains(clGot.Delegation.Text, "haiku-worker") {
		t.Fatalf("claude delegation = %+v, want scouts with haiku-worker", clGot.Delegation)
	}

	// Isolated session-CLI path: X-Waypoint-Session-CLI=antigravity wins even
	// when X-Waypoint-Agent is anthropic/claude-code and no X-Waypoint-Agent-Env
	// is sent.
	isoIssue := makeIssue("CLI wins", "anthropic/claude-code", "scouts")
	isoClient := &reqClient{
		t:     t,
		base:  ts.URL,
		token: tok,
		headers: map[string]string{
			"X-Waypoint-Agent":       "anthropic/claude-code",
			"X-Waypoint-Session":     "ag-cli-only-1",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Machine":     "box",
		},
	}
	var isoGot core.IssueArms
	if code := isoClient.json(http.MethodPost, "/api/v1/issues/"+isoIssue.Key+"/arms", core.IssueArmsInput{Via: "next", Delegation: true}, &isoGot); code != http.StatusOK {
		t.Fatalf("isolated session-cli POST /arms = %d", code)
	}
	if isoGot.Delegation == nil || !strings.Contains(isoGot.Delegation.Text, "delegate_task") || strings.Contains(isoGot.Delegation.Text, "haiku-worker") {
		t.Fatalf("isolated session-cli delegation = %+v, want Antigravity text", isoGot.Delegation)
	}

	// WP-2722: when Claude Code 5-hour quota is tight, POST /arms stops
	// recommending Claude Code delegation and steers to Gemini / DeepSeek.
	now := time.Now().UTC()
	if _, err := d.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		u.ID, now.Add(-2*time.Minute).UnixMilli(), core.QuotaPoolClaude, core.QuotaSpanFiveHour, 94.0, now.Add(2*time.Hour).UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}
	var tightGot core.IssueArms
	if code := agClient.json(http.MethodPost, "/api/v1/issues/"+agIssue.Key+"/arms", core.IssueArmsInput{Via: "next", Delegation: true}, &tightGot); code != http.StatusOK {
		t.Fatalf("tight antigravity POST /arms = %d", code)
	}
	if tightGot.Delegation == nil || !strings.Contains(tightGot.Delegation.Text, "tight/exhausted") || !strings.Contains(tightGot.Delegation.Text, "Gemini's native `fanout-coordinator`") || !strings.Contains(tightGot.Delegation.Text, "OpenLLMs DeepSeek") || strings.Contains(tightGot.Delegation.Text, "Haiku subagents") {
		t.Errorf("tight antigravity POST /arms wrong:\n%+v", tightGot.Delegation)
	}
}
