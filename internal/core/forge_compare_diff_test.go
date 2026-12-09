package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// c9141: Forgejo's API compare answers in JSON only, so a push's diff is its
// commits' diffs, oldest first, without the merge commits; a compare that
// fails is an error, not the last commit's diff passed off as the push's.
func TestCompareDiffForgejoJoinsThePushCommits(t *testing.T) {
	compareFails := false
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/repos/me/app/compare/prev...c3":
			if compareFails {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"total_commits":3,"commits":[
				{"sha":"c3","parents":[{"sha":"m2"}]},
				{"sha":"m2","parents":[{"sha":"c1"},{"sha":"base"}]},
				{"sha":"c1","parents":[{"sha":"prev"}]}]}`))
		case "/api/v1/repos/me/app/git/commits/c1.diff":
			_, _ = w.Write([]byte("diff --git a/a.go b/a.go\n+one\n"))
		case "/api/v1/repos/me/app/git/commits/c3.diff":
			_, _ = w.Write([]byte("diff --git a/a.go b/a.go\n+three"))
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &httpForgeClient{http: srv.Client()}
	f := &Forge{Kind: "forgejo", BaseURL: srv.URL}
	ctx := context.Background()

	got, err := c.CompareDiff(ctx, f, "me/app", "prev", "c3")
	if err != nil {
		t.Fatal(err)
	}
	if want := "diff --git a/a.go b/a.go\n+one\ndiff --git a/a.go b/a.go\n+three\n"; got != want {
		t.Errorf("push diff = %q; want %q", got, want)
	}
	for _, p := range asked {
		if strings.Contains(p, "m2") {
			t.Errorf("read the merge commit's diff: %s", p)
		}
	}

	compareFails = true
	if got, err := c.CompareDiff(ctx, f, "me/app", "prev", "c3"); err == nil {
		t.Errorf("a failed compare gave %q and no error", got)
	}

	compareFails = false
	if got, err := c.CompareDiff(ctx, f, "me/app", "", "c3"); err != nil || got != "diff --git a/a.go b/a.go\n+three" {
		t.Errorf("no base: %q, %v; want the head commit's diff", got, err)
	}
}
