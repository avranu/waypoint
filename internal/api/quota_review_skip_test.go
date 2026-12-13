package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestAPIQuotaReviewSkipToggleAndStats(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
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
	if code := web.json("POST", "/api/v1/projects", map[string]any{"key": "QS", "name": "Quota Skip"}, &proj); code != 200 {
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
	var added core.ProjectRepo
	if code := web.json("POST", "/api/v1/projects/"+proj.Key+"/repos", map[string]any{
		"forge_id": forge.ID, "repo": "acme/app", "sync_issues": false,
	}, &added); code != 200 {
		t.Fatalf("attach repo: %d", code)
	}
	if !added.SkipReviewOnLowQuota {
		t.Fatalf("expected attached repo SkipReviewOnLowQuota=true, got %+v", added)
	}
	repoID := added.ID

	// Default skip_review_on_low_quota is true.
	var repos []core.ProjectRepo
	if code := web.json("GET", "/api/v1/projects/"+proj.Key+"/repos", nil, &repos); code != 200 || len(repos) != 1 || !repos[0].SkipReviewOnLowQuota {
		t.Fatalf("initial repos: code=%d repos=%+v", code, repos)
	}

	// Toggle off via PATCH.
	if code, body := web.do("PATCH", fmt.Sprintf("/api/v1/projects/%s/repos/%d", proj.Key, repoID), map[string]any{
		"skip_review_on_low_quota": false,
	}); code != 204 {
		t.Fatalf("patch repo off: %d %s", code, body)
	}
	if code := web.json("GET", "/api/v1/projects/"+proj.Key+"/repos", nil, &repos); code != 200 || repos[0].SkipReviewOnLowQuota {
		t.Fatalf("after patch off: code=%d repos=%+v", code, repos)
	}

	// Toggle back on via PATCH.
	if code, body := web.do("PATCH", fmt.Sprintf("/api/v1/projects/%s/repos/%d", proj.Key, repoID), map[string]any{
		"skip_review_on_low_quota": true,
	}); code != 204 {
		t.Fatalf("patch repo on: %d %s", code, body)
	}
	if code := web.json("GET", "/api/v1/projects/"+proj.Key+"/repos", nil, &repos); code != 200 || !repos[0].SkipReviewOnLowQuota {
		t.Fatalf("after patch on: code=%d repos=%+v", code, repos)
	}

	// GET /api/v1/worklog/quota-skips returns structured stats.
	var stats core.ReviewQuotaStats
	if code := web.json("GET", "/api/v1/worklog/quota-skips?project="+proj.Key+"&days=30&rows=1", nil, &stats); code != 200 {
		t.Fatalf("quota-skips stats: %d", code)
	}
	if stats.Days != 30 {
		t.Fatalf("stats.Days = %d, want 30", stats.Days)
	}
}
