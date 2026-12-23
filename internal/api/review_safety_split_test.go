package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// WP-1361: HTTP surface for separating safety-screen release from human review
// and keeping reviewed agent-filed tasks distinct from "Filed by a person".
func TestSafetyReleaseAndReviewedProvenanceAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	me := &core.Actor{User: u}
	tok, _, _ := svc.CreateAPIToken(ctx, me, "robin", false, 0)
	human := &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	agentTok, _, _ := svc.CreateToken(ctx, me, core.TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	agent := &client{t: t, base: ts.URL, http: http.DefaultClient, token: agentTok}

	if code, b := human.do("POST", "/api/v1/projects", map[string]any{"name": "Safety", "key": "SAF"}); code != 200 {
		t.Fatalf("project: %d %s", code, b)
	}
	var goal map[string]any
	human.json("POST", "/api/v1/design", map[string]any{"title": "Accurate provenance everywhere", "kind": "goal", "project": "SAF"}, &goal)

	var iss map[string]any
	agent.json("POST", "/api/v1/issues", map[string]any{
		"project":     "SAF",
		"title":       "Install jq on host",
		"description": "Run `sudo apt-get install jq`.",
	}, &iss)
	key := iss["key"].(string)

	// Agent cannot release the safety screen (with or without force).
	if code, _ := agent.do("POST", "/api/v1/issues/"+key+"/safety/release", nil); code != 403 {
		t.Fatalf("agent safety release = %d, want 403", code)
	}
	if code, _ := agent.do("POST", "/api/v1/issues/"+key+"/safety/release", map[string]any{"force": true}); code != 403 {
		t.Fatalf("agent forced safety release = %d, want 403", code)
	}

	// Missing both expected_hash and force returns 400 Bad Request.
	if code, _ := human.do("POST", "/api/v1/issues/"+key+"/safety/release", nil); code != 400 {
		t.Fatalf("empty safety release = %d, want 400", code)
	}

	// Stale expected_hash returns 409 Conflict.
	if code, _ := human.do("POST", "/api/v1/issues/"+key+"/safety/release", map[string]any{"expected_hash": "wrong"}); code != 409 {
		t.Fatalf("stale expected_hash = %d, want 409", code)
	}

	// Human releases the safety screen with the current hash without marking the task reviewed.
	var detail map[string]any
	human.json("GET", "/api/v1/issues/"+key, nil, &detail)
	safetyHash := detail["safety"].(map[string]any)["hash"].(string)

	// The agents queue shows only the screen's reason, not the text, so it
	// must not hand out the hash that says a person read the text (2883.2).
	var queue map[string]any
	if code := human.json("GET", "/api/v1/agents/queue?project=SAF", nil, &queue); code != 200 {
		t.Fatalf("agents queue = %d", code)
	}
	found := false
	for _, raw := range queue["waiting"].([]any) {
		it := raw.(map[string]any)
		if it["issue"].(map[string]any)["key"] == key {
			found = true
			if it["reason"] != core.WaitSafety {
				t.Fatalf("queue wait reason = %v, want %s", it["reason"], core.WaitSafety)
			}
			if _, ok := it["safety_hash"]; ok {
				t.Errorf("queue row carries safety_hash: %+v", it)
			}
			if d, _ := it["detail"].(string); strings.Contains(d, safetyHash) || !strings.Contains(d, "wp show "+key) {
				t.Errorf("queue detail = %q, want it to point at wp show without the hash", d)
			}
		}
	}
	if !found || safetyHash == "" {
		t.Fatalf("held row found=%v, hash=%q", found, safetyHash)
	}

	var rel map[string]bool
	if code := human.json("POST", "/api/v1/issues/"+key+"/safety/release", map[string]any{"expected_hash": safetyHash}, &rel); code != 200 || !rel["released"] {
		t.Fatalf("human safety release = %d %+v", code, rel)
	}
	// Idempotent second call (with expected_hash or explicit force:true).
	if code := human.json("POST", "/api/v1/issues/"+key+"/safety/release", map[string]any{"expected_hash": safetyHash}, &rel); code != 200 || rel["released"] {
		t.Fatalf("second safety release = %d %+v, want released=false", code, rel)
	}
	if code := human.json("POST", "/api/v1/issues/"+key+"/safety/release", map[string]any{"force": true}, &rel); code != 200 || rel["released"] {
		t.Fatalf("forced second safety release = %d %+v, want released=false", code, rel)
	}

	// After safety release, JSON stays unreviewed and records who released the screen.
	var after map[string]any
	if code := human.json("GET", "/api/v1/issues/"+key, nil, &after); code != 200 {
		t.Fatalf("issue json after safety release = %d", code)
	}
	if after["reviewed_by"] != nil || after["reviewed_at"] != nil {
		t.Errorf("issue should stay unreviewed after safety release: reviewed_by=%v reviewed_at=%v", after["reviewed_by"], after["reviewed_at"])
	}
	safetyAfter, _ := after["safety"].(map[string]any)
	if safetyAfter["released_by"] == nil || safetyAfter["released_at"] == nil {
		t.Errorf("safety release metadata missing: %+v", safetyAfter)
	}
	// Text view still says unreviewed, and notes safety screen was released.
	if code, body := human.do("GET", "/api/v1/issues/"+key+"?format=text", nil); code != 200 {
		t.Fatalf("issue text after safety release = %d", code)
	} else {
		if !strings.Contains(string(body), "not yet reviewed by a person") {
			t.Errorf("issue text after safety release should stay unreviewed:\n%s", body)
		}
		if !strings.Contains(string(body), "Safety screen: released by") || !strings.Contains(string(body), "task not reviewed") {
			t.Errorf("issue text missing released safety line:\n%s", body)
		}
	}

	// Trace after safety release alone is still none.
	var tr map[string]any
	human.json("GET", "/api/v1/trace?ref="+key, nil, &tr)
	if tr["grounding"] != core.GroundNone {
		t.Errorf("trace after safety release = %v, want %s", tr["grounding"], core.GroundNone)
	}

	// Now mark reviewed: grounding becomes person_reviewed, NOT person_request.
	var rev map[string]int
	if code := human.json("POST", "/api/v1/review/issue/"+key, nil, &rev); code != 200 || rev["reviewed"] != 1 {
		t.Fatalf("review = %d %+v", code, rev)
	}
	human.json("GET", "/api/v1/trace?ref="+key, nil, &tr)
	if tr["grounding"] != core.GroundPersonReviewed {
		t.Errorf("trace after review = %v, want %s", tr["grounding"], core.GroundPersonReviewed)
	}
	_, traceText := human.do("GET", "/api/v1/trace?ref="+key+"&format=text", nil)
	if !strings.Contains(string(traceText), key) || !strings.Contains(string(traceText), "traces to no goal, but a person reviewed it") || !strings.Contains(string(traceText), "a person reviewed it") {
		t.Errorf("trace text after review:\n%s", traceText)
	}
}
