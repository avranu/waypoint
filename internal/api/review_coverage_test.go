package api

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestReviewCoverageEndpoint(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()

	// Unauthenticated request is rejected.
	anon := &client{t: t, base: ts.URL, http: &http.Client{}}
	if code, _ := anon.do("GET", "/api/v1/worklog/coverage", nil); code != 401 {
		t.Fatalf("unauthenticated GET /api/v1/worklog/coverage = %d, want 401", code)
	}

	link, err := svc.BootstrapInvite(ctx)
	if err != nil || link == nil {
		t.Fatal("bootstrap invite:", err)
	}
	tok := link.URL[strings.LastIndex(link.URL, "/")+1:]
	jar, _ := cookiejar.New(nil)
	web := &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}, web: true}
	if code := web.json("POST", "/api/v1/auth/invite/"+tok, map[string]any{
		"username": "robin", "email": "robin@example.com", "password": "correct horse battery",
	}, nil); code != 200 {
		t.Fatalf("accept invite: %d", code)
	}

	var proj struct {
		ID  int64  `json:"id"`
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/projects", map[string]any{"key": "COV", "name": "Coverage"}, &proj); code != 200 {
		t.Fatalf("create project: %d", code)
	}
	var forge struct {
		ID int64 `json:"id"`
	}
	if code := web.json("POST", "/api/v1/forges", map[string]any{
		"name": "fg", "kind": "forgejo", "base_url": "http://127.0.0.1:1", "token": "tok",
	}, &forge); code != 200 {
		t.Fatalf("create forge: %d", code)
	}
	if code := web.json("POST", "/api/v1/projects/"+proj.Key+"/repos", map[string]any{
		"forge_id": forge.ID, "repo": "acme/cov", "sync_issues": false,
	}, nil); code != 200 {
		t.Fatalf("attach repo: %d", code)
	}

	var rep core.ReviewCoverageReport
	if code := web.json("GET", "/api/v1/worklog/coverage?project="+proj.Key+"&days=14&rows=1", nil, &rep); code != 200 {
		t.Fatalf("GET /api/v1/worklog/coverage = %d", code)
	}
	if rep.Days != 14 || rep.Project != proj.Key {
		t.Fatalf("unexpected report header: %+v", rep)
	}
	if rep.Summary.ReposTotal != 1 || len(rep.Repos) != 1 || rep.Repos[0].Repo != "acme/cov" {
		t.Fatalf("unexpected repos: %+v", rep.Repos)
	}
}
