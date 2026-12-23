package api

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// The ledger's routes answer through the real handler chain, even empty.
func TestEscapeRoutes(t *testing.T) {
	ts, svc := setup(t)
	link, err := svc.BootstrapInvite(context.Background())
	if err != nil || link == nil {
		t.Fatal("expected bootstrap invite", err)
	}
	tok := link.URL[strings.LastIndex(link.URL, "/")+1:]
	jar, _ := cookiejar.New(nil)
	web := &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}, web: true}
	if code := web.json("POST", "/api/v1/auth/invite/"+tok, map[string]any{"username": "robin", "email": "robin@example.com", "password": "correct horse battery"}, nil); code != 200 {
		t.Fatalf("accept: %d", code)
	}

	for _, path := range []string{"/api/v1/escapes/due", "/api/v1/escapes/proofs/due", "/api/v1/escapes", "/api/v1/escapes/files?repo=o/r"} {
		if code, b := web.do("GET", path, nil); code != 200 {
			t.Errorf("%s: %d %s", path, code, b)
		}
	}
	var stats core.EscapeStats
	if code := web.json("GET", "/api/v1/escapes/stats", nil, &stats); code != 200 || stats.Days != 90 || stats.Total != 0 {
		t.Errorf("stats json: %d %+v", code, stats)
	}
	code, b := web.do("GET", "/api/v1/escapes/stats?format=text", nil)
	if code != 200 || !strings.Contains(string(b), "Bug fixes") || !strings.Contains(string(b), "90 days: 0") {
		t.Errorf("stats text: %d %s", code, b)
	}
	if code, b := web.do("POST", "/api/v1/escapes/traces", "not json"); code != 400 {
		t.Errorf("bad body: %d %s", code, b)
	}
	if code, b := web.do("POST", "/api/v1/escapes/traces", map[string]any{"pr_id": 999, "method": "szz"}); code < 400 || code >= 500 {
		t.Errorf("unknown pull request: %d %s", code, b)
	}
	if code, b := web.do("POST", "/api/v1/escapes/proofs", map[string]any{"pr_id": 999, "outcome": "passes"}); code < 400 || code >= 500 {
		t.Errorf("proof of an unknown pull request: %d %s", code, b)
	}
	anon := &client{t: t, base: ts.URL, http: http.DefaultClient}
	if code, _ := anon.do("GET", "/api/v1/escapes/stats", nil); code != 401 {
		t.Errorf("anonymous read: %d", code)
	}
}

func TestProofsText(t *testing.T) {
	var o strings.Builder
	proofsText(&o, &core.EscapeStats{ProofsPending: 1, Proofs: []core.EscapeProof{
		{Outcome: "proven", Fixes: 3, Refixed: 0}, {Outcome: "no_test", Fixes: 1, Refixed: 1}, {Outcome: "", Fixes: 1}}})
	lines := strings.Split(strings.TrimSpace(o.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines: %q", len(lines), o.String())
	}
	if !strings.Contains(lines[0], "3 of 4") || !strings.Contains(lines[0], "75%") || !slices.Contains(strings.Fields(lines[0]), "1") {
		t.Errorf("summary line = %q", lines[0])
	}
	for _, want := range []string{"proven 0 of 3", "no_test 1 of 1", "not checked 0 of 1"} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("outcomes line %q missing %q", lines[1], want)
		}
	}
}
