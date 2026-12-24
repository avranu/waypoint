package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// 5990.1, 6000.1: a GitLab merge request's diff names its base blobs, so two
// that edit distant lines of one file on the same base aren't an overlap, and
// two on different bases are. Without the raw diff the content is unchanged.
func TestGitLabDiffCarriesBaseBlobs(t *testing.T) {
	const file = "pkg/hub.go"
	hunk := func(line int) string {
		return fmt.Sprintf("@@ -%d,3 +%d,3 @@\n context line %d\n-old line %d\n+index new line %d\n closing line %d\n", line, line, line, line, line, line)
	}
	const old1, old2 = "31525ad523553c8d7eff163db3e539058efd6d3a", "aa525ad523553c8d7eff163db3e539058efd6d3a"
	mrs := map[string]struct {
		line int
		old  string
	}{"1": {10, old1}, "2": {400, old1}, "3": {400, old2}, "4": {400, ""}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, rest, _ := strings.Cut(r.URL.Path, "/merge_requests/")
		number, what, _ := strings.Cut(rest, "/")
		mr, ok := mrs[number]
		switch {
		case ok && what == "diffs":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"old_path": file, "new_path": file, "diff": hunk(mr.line)}})
		case ok && what == "raw_diffs" && mr.old != "":
			fmt.Fprintf(w, "diff --git a/%s b/%s\nindex %s..%040s 100644\n--- a/%s\n+++ b/%s\n%s", file, file, mr.old, number+"f", file, file, hunk(mr.line))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &httpForgeClient{http: srv.Client()}
	f := &Forge{Kind: "gitlab", BaseURL: srv.URL, token: "tok"}
	diff := func(n int) string {
		t.Helper()
		d, err := c.PRDiff(context.Background(), f, "me/app", &ForgePR{Number: n})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	pr := func(n int) proverlap.PRSummary {
		return proverlap.PRSummary{ID: int64(n), Number: n, State: "open", BaseRef: "main", HeadRef: fmt.Sprintf("f%d", n), Files: []string{file}}
	}
	for _, tc := range []struct {
		other int
		want  bool
	}{{2, false}, {3, true}, {4, true}} {
		if got := proverlap.DetectOverlap(pr(1), pr(tc.other), nil, diff(1), diff(tc.other)) != nil; got != tc.want {
			t.Errorf("!1 and !%d overlap = %v, want %v", tc.other, got, tc.want)
		}
	}
	if got, want := diff(4), "diff --git a/"+file+" b/"+file+"\n--- a/"+file+"\n+++ b/"+file+"\n"+hunk(400); got != want {
		t.Errorf("diff without raw_diffs = %q, want %q", got, want)
	}
}
