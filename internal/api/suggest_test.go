package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestSuggestAPI(t *testing.T) {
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
	roTok, _, _ := svc.CreateAPIToken(ctx, me, "robin-ro", true, 0)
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

	// Audit #3033.10, #3033.21 & #3072.16: unauthenticated 401, malformed JSON POST 400, and GET query parameters.
	anon := &client{t: t, base: ts.URL, http: http.DefaultClient}
	if code, _ := anon.do("GET", "/api/v1/suggest?q=test", nil); code != 401 {
		t.Errorf("unauthenticated GET /api/v1/suggest = %d, want 401", code)
	}
	reqBad, _ := http.NewRequest("POST", ts.URL+"/api/v1/suggest", strings.NewReader("{bad json"))
	reqBad.Header.Set("Authorization", "Bearer "+tok)
	reqBad.Header.Set("Content-Type", "application/json")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != 400 {
		t.Errorf("malformed POST /api/v1/suggest = %d, want 400", respBad.StatusCode)
	}

	if code, b := human.do("POST", "/api/v1/projects", map[string]any{"name": "Beta", "key": "BET"}); code != 200 {
		t.Fatalf("create Beta: %d %s", code, b)
	}
	var betaIss map[string]any
	human.json("POST", "/api/v1/issues", map[string]any{"project": "BET", "title": "Unique Beta Target"}, &betaIss)

	// Positive control (3072.16): omitted allow_cross_project DOES return exact-title Beta target.
	var withCross core.SuggestResult
	qWithCross := url.Values{
		"q":       {"Unique Beta Target"},
		"project": {"ALP"},
		"limit":   {"5"},
	}
	if code := ro.json("GET", "/api/v1/suggest?"+qWithCross.Encode(), nil, &withCross); code != 200 {
		t.Fatalf("GET /api/v1/suggest cross positive control: status %d", code)
	}
	if len(withCross.Items) == 0 || withCross.Items[0].Key != betaIss["key"] {
		t.Fatalf("3072.16 positive control: expected %v, got %+v", betaIss["key"], withCross.Items)
	}

	// allow_cross_project=no (3033.10) must be treated as false, suppressing cross-project exact title.
	var noCross core.SuggestResult
	qNoCross := url.Values{
		"q":                   {"Unique Beta Target"},
		"project":             {"ALP"},
		"allow_cross_project": {"no"},
		"limit":               {"5"},
	}
	if code := ro.json("GET", "/api/v1/suggest?"+qNoCross.Encode(), nil, &noCross); code != 200 {
		t.Fatalf("GET /api/v1/suggest allow_cross_project=no: status %d", code)
	}
	if len(noCross.Items) != 0 {
		t.Errorf("3033.10: allow_cross_project=no leaked cross-project items: %+v", noCross.Items)
	}

	// exclude + hard_project + kinds + limit parameters on GET.
	var exclRes core.SuggestResult
	qExcl := url.Values{
		"q":            {"A/B"},
		"project":      {"ALP"},
		"hard_project": {"1"},
		"kinds":        {"issue"},
		"exclude":      {iss1["key"].(string)},
		"prefer_types": {"epic,story"},
		"limit":        {"1"},
	}
	if code := ro.json("GET", "/api/v1/suggest?"+qExcl.Encode(), nil, &exclRes); code != 200 {
		t.Fatalf("GET /api/v1/suggest exclude: status %d", code)
	}
	if len(exclRes.Items) != 1 || exclRes.Items[0].Key != iss2["key"] {
		t.Errorf("GET /api/v1/suggest exclude/limit = %+v, want only %v", exclRes.Items, iss2["key"])
	}
}
