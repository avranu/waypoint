package api

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/toolaccess"
)

// A person changes their tool access, their hooks get it, and their agents,
// holding their token, can read it and not change it (WP-2808).
func TestToolAccess(t *testing.T) {
	ts, svc := setup(t)
	link, err := svc.BootstrapInvite(context.Background())
	if err != nil || link == nil {
		t.Fatalf("BootstrapInvite: %v", err)
	}
	jar, _ := cookiejar.New(nil)
	web := &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}, web: true}
	if code, b := web.do("POST", "/api/v1/auth/invite/"+link.URL[strings.LastIndex(link.URL, "/")+1:], map[string]any{
		"username": "alice", "email": "alice@example.com", "password": "correct horse battery",
	}); code != 200 {
		t.Fatalf("accept invite: %d %s", code, b)
	}
	var tok struct{ Token string }
	web.json("POST", "/api/v1/me/tokens", map[string]any{"name": "cli"}, &tok)
	agent := func(method, path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok.Token)
		req.Header.Set("X-Waypoint-Agent", "claude")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := agent("PATCH", "/api/v1/me/tool-access", `{"tool":"ssh","model":"haiku","level":"any"}`); code != 403 {
		t.Errorf("an agent changed it: %d", code)
	}
	if code := agent("GET", "/api/v1/me/tool-access", ""); code != 200 {
		t.Errorf("an agent can't read it: %d", code)
	}

	sonnet := func() bool {
		t.Helper()
		var checks []toolaccess.Check
		if code := web.json("GET", "/api/v1/me/tool-access/check?model=claude-sonnet-5-6&effort=high", nil, &checks); code != 200 || len(checks) == 0 || checks[0].Tool != "ssh" {
			t.Fatalf("check: %d %+v", code, checks)
		}
		return checks[0].Allowed
	}
	if sonnet() {
		t.Error("sonnet has ssh by default")
	}
	var v toolaccess.View
	if code := web.json("PATCH", "/api/v1/me/tool-access", map[string]any{"tool": "ssh", "model": "sonnet", "level": "high"}, &v); code != 200 || !v.Tools[0].Changed {
		t.Fatalf("change: %d %+v", code, v)
	}
	if !sonnet() {
		t.Error("the change didn't take")
	}
	if code, _ := web.do("PATCH", "/api/v1/me/tool-access", map[string]any{"tool": "ssh", "model": "sonnet", "level": "lots"}); code != 400 {
		t.Errorf("a bad level: %d", code)
	}

	// What the hooks get.
	var pause struct{ Tools *toolaccess.Policy }
	if code := web.json("GET", "/api/v1/sessions/pause", nil, &pause); code != 200 || pause.Tools == nil || pause.Tools.Tool("ssh").Levels["sonnet"] != "high" {
		t.Errorf("the hooks' copy: %d %+v", code, pause.Tools)
	}
	if code := web.json("PATCH", "/api/v1/me/tool-access", map[string]any{"tool": "ssh", "reset": true}, &v); code != 200 || v.Tools[0].Changed || sonnet() {
		t.Errorf("reset: %d", code)
	}
}
