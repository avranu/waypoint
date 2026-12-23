package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestPullsAndReviewNoteAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	admin, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	sam, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "sam", Email: "sam@example.com", Password: "correct-horse-battery"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, _ := svc.CreateAPIToken(ctx, &core.Actor{User: admin}, "robin", false, 0)
	samTok, _, _ := svc.CreateAPIToken(ctx, &core.Actor{User: sam}, "sam", false, 0)
	robin := &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	other := &client{t: t, base: ts.URL, http: http.DefaultClient, token: samTok}

	var list struct {
		Totals map[string]any   `json:"totals"`
		Pulls  []map[string]any `json:"pulls"`
	}
	if code := robin.json("GET", "/api/v1/pulls?days=7&state=open", nil, &list); code != 200 || list.Pulls == nil {
		t.Fatalf("list: %d %+v", code, list)
	}
	if code, b := robin.do("GET", "/api/v1/pulls?state=weird", nil); code != 400 {
		t.Errorf("bad state: %d %s", code, b)
	}
	if code, _ := robin.do("GET", "/api/v1/pulls/99", nil); code != 404 {
		t.Errorf("missing pull request: %d", code)
	}

	var note map[string]any
	if code := robin.json("GET", "/api/v1/admin/review-note", nil, &note); code != 200 || note["custom"] != false {
		t.Fatalf("note: %d %v", code, note)
	}
	if code := robin.json("PUT", "/api/v1/admin/review-note", map[string]string{"note": "Bot review by {models}."}, &note); code != 200 || note["note"] != "Bot review by {models}." {
		t.Errorf("set note: %d %v", code, note)
	}
	if code, b := other.do("PUT", "/api/v1/admin/review-note", map[string]string{"note": "x"}); code != 403 {
		t.Errorf("non-admin set the note: %d %s", code, b)
	}
	if code, b := other.do("GET", "/api/v1/admin/review-note", nil); code != 403 || !strings.Contains(string(b), "admins") {
		t.Errorf("non-admin read the note: %d %s", code, b)
	}

	// Admin relayed review-bot allowlist API (WP-2705).
	var bots struct {
		Bots    []string `json:"bots"`
		Default []string `json:"default"`
		Custom  bool     `json:"custom"`
	}
	if code := robin.json("GET", "/api/v1/admin/relayed-review-bots", nil, &bots); code != 200 || bots.Custom || len(bots.Bots) != 1 || bots.Bots[0] != "coderabbitai[bot]" {
		t.Fatalf("get default relayed bots: %d %+v", code, bots)
	}
	if code := robin.json("PUT", "/api/v1/admin/relayed-review-bots", map[string]any{"bots": []string{"coderabbitai[bot]", "custom-reviewer[bot]"}}, &bots); code != 200 || !bots.Custom || len(bots.Bots) != 2 {
		t.Fatalf("set custom relayed bots: %d %+v", code, bots)
	}
	if code, b := robin.do("PUT", "/api/v1/admin/relayed-review-bots", map[string]any{"bots": []string{"coderabbitai"}}); code != 400 {
		t.Errorf("bare bot login should return 400: %d %s", code, b)
	}
	if code, b := other.do("GET", "/api/v1/admin/relayed-review-bots", nil); code != 403 {
		t.Errorf("non-admin GET relayed bots: %d %s", code, b)
	}
	if code, b := other.do("PUT", "/api/v1/admin/relayed-review-bots", map[string]any{"bots": []string{"x[bot]"}}); code != 403 {
		t.Errorf("non-admin PUT relayed bots: %d %s", code, b)
	}
	// Reset back to default with empty list.
	if code := robin.json("PUT", "/api/v1/admin/relayed-review-bots", map[string]any{"bots": []string{}}, &bots); code != 200 || bots.Custom || len(bots.Bots) != 1 || bots.Bots[0] != "coderabbitai[bot]" {
		t.Fatalf("reset relayed bots: %d %+v", code, bots)
	}
}
