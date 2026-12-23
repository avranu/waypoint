package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestForgeDiscoverUnignoreHTTP(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	mk := func(name string, admin bool) *core.Actor {
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
			Username: name,
			Email:    name + "@example.com",
			Password: "correct horse battery",
			IsAdmin:  admin,
		})
		if err != nil {
			t.Fatal(err)
		}
		return &core.Actor{User: u}
	}
	robin, bob := mk("robin", true), mk("bob", false)
	as := func(a *core.Actor, readOnly bool) *client {
		tok, _, err := svc.CreateAPIToken(ctx, a, "t", readOnly, 0)
		if err != nil {
			t.Fatal(err)
		}
		return &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}

	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v3/user/repos" && r.URL.Query().Get("page") == "1" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "full_name": "kept/a", "owner": map[string]any{"login": "kept", "type": "User"}},
				{"id": 2, "full_name": "gone/old", "owner": map[string]any{"login": "gone", "type": "User"}},
			})
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer fakeGH.Close()

	kind, base, name, token := "github", fakeGH.URL, "GH", "tok"
	f, err := svc.CreateForge(ctx, robin, core.ForgeInput{Kind: &kind, BaseURL: &base, Name: &name, Token: &token})
	if err != nil {
		t.Fatal(err)
	}

	admin := as(robin, false)
	member := as(bob, false)
	readOnly := as(robin, true)

	discoverPath := fmt.Sprintf("/api/v1/forges/%d/discover", f.ID)
	unignorePath := discoverPath + "/unignore"

	if code, b := admin.do("POST", discoverPath, map[string]any{"repos": []string{}, "skip": []string{"gone/old"}}); code != 200 {
		t.Fatalf("skip discover: %d %s", code, b)
	}

	var before []core.DiscoveredRepo
	admin.json("GET", discoverPath, nil, &before)
	if len(before) != 2 || before[0].Repo != "kept/a" || before[0].Ignored || before[1].Repo != "gone/old" || !before[1].Ignored {
		t.Fatalf("GET discover before = %+v", before)
	}

	for _, tc := range []struct {
		who  string
		c    *client
		body any
		want int
	}{
		{"member", member, map[string]string{"repo": "gone/old"}, 403},
		{"read-only admin", readOnly, map[string]string{"repo": "gone/old"}, 403},
		{"malformed repo", admin, map[string]string{"repo": "owner"}, 400},
		{"empty repo", admin, map[string]string{"repo": " / "}, 400},
		{"valid admin", admin, map[string]string{"repo": "GONE/OLD"}, 204},
	} {
		if code, b := tc.c.do("POST", unignorePath, tc.body); code != tc.want {
			t.Errorf("%s: got %d (%s), want %d", tc.who, code, b, tc.want)
		}
	}

	var after []core.DiscoveredRepo
	admin.json("GET", discoverPath, nil, &after)
	if len(after) != 2 || after[0].Ignored || after[1].Ignored {
		t.Fatalf("GET discover after unignore = %+v, want both offered", after)
	}
}
