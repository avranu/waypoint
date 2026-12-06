package api

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestSuggestAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "jess", Email: "jess@example.com", Password: "correct-horse-battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	me := &core.Actor{User: u}
	tok, _, _ := svc.CreateAPIToken(ctx, me, "jess", false, 0)
	roTok, _, _ := svc.CreateAPIToken(ctx, me, "jess-ro", true, 0)
	human := &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	ro := &client{t: t, base: ts.URL, http: http.DefaultClient, token: roTok}

	if code, b := human.do("POST", "/api/v1/projects", map[string]any{"name": "Alpha", "key": "ALP"}); code != 200 {
		t.Fatalf("create project: %d %s", code, b)
	}
	var iss1, iss2 map[string]any
	human.json("POST", "/api/v1/issues", map[string]any{"project": "ALP", "title": "Run A/B test on onboarding"}, &iss1)
	human.json("POST", "/api/v1/issues", map[string]any{"project": "ALP", "title": "Run A/B testing migration"}, &iss2)

	// GET /api/v1/suggest works even with a read-only token and ranks exact "A/B test" first.
	var res core.SuggestResult
	q := url.Values{
		"q":       {`"A/B test"`},
		"project": {"ALP"},
		"mode":    {"general"},
	}
	if code := ro.json("GET", "/api/v1/suggest?"+q.Encode(), nil, &res); code != 200 {
		t.Fatalf("GET /api/v1/suggest: status %d", code)
	}
	if len(res.Items) < 1 || res.Items[0].Key != iss1["key"] {
		t.Errorf("GET /api/v1/suggest = %+v, want %v first", res.Items, iss1["key"])
	}

	// POST /api/v1/suggest works with a full token and supports structured options.
	var postRes core.SuggestResult
	if code := human.json("POST", "/api/v1/suggest", core.SuggestRequest{
		Query:   "ALP-1",
		Context: core.SuggestContext{Project: "ALP", Mode: "general"},
	}, &postRes); code != 200 {
		t.Fatalf("POST /api/v1/suggest: status %d", code)
	}
	if len(postRes.Items) == 0 || postRes.Items[0].Key != iss1["key"] {
		t.Errorf("POST /api/v1/suggest = %+v, want %v first", postRes.Items, iss1["key"])
	}
}
