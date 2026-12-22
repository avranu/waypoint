package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestWP2690BareRequestDisambiguatesByCurrentProject(t *testing.T) {
	s := newSessionEnv(t)
	ctx := context.Background()
	other, err := s.svc.CreateProject(ctx, s.me, core.ProjectInput{Name: ptr("JobHub"), Key: ptr("JOBH")})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.svc.CreateRequest(ctx, s.me, core.RequestInput{Kind: core.RequestAction, Title: "JobHub deploy", Project: other.Key}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.svc.CreateRequest(ctx, s.me, core.RequestInput{Kind: core.RequestAction, Title: "JobHub second", Project: other.Key}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.svc.CreateRequest(ctx, s.me, core.RequestInput{Kind: core.RequestAction, Title: "Acme deploy", Project: s.project.Key}); err != nil {
		t.Fatal(err)
	}

	// Subagent with no WAYPOINT_SESSION inside Acme's repo worktree.
	s.asAgent()
	t.Setenv("WAYPOINT_SESSION", "")
	t.Chdir(s.repo)

	if out := s.wp("request", "show", "R-1"); !strings.Contains(out, s.project.Key+":R-1") || !strings.Contains(out, "Acme deploy") {
		t.Fatalf("bare R-1 in Acme repo:\n%s", out)
	}
	if out := s.wp("show", "R-1"); !strings.Contains(out, s.project.Key+":R-1") || !strings.Contains(out, "Acme deploy") {
		t.Fatalf("wp show R-1 in Acme repo:\n%s", out)
	}
	// Explicit PROJ:R-1 and -p PROJ R-1 still target the named project.
	if out := s.wp("request", "show", "JOBH:R-1"); !strings.Contains(out, "JOBH:R-1") || !strings.Contains(out, "JobHub deploy") {
		t.Fatalf("explicit JOBH:R-1:\n%s", out)
	}
	if out := s.wp("request", "show", "-p", "JOBH", "R-1"); !strings.Contains(out, "JOBH:R-1") || !strings.Contains(out, "JobHub deploy") {
		t.Fatalf("-p JOBH R-1:\n%s", out)
	}
	// Unambiguous cross-project R-2 still resolves from Acme's repo.
	if out := s.wp("request", "show", "R-2"); !strings.Contains(out, "JOBH:R-2") || !strings.Contains(out, "JobHub second") {
		t.Fatalf("unambiguous cross-project R-2:\n%s", out)
	}
	// Mutating request commands also disambiguate to current project, leaving JOBH:R-1 untouched.
	s.asHuman()
	if out := s.wp("request", "withdraw", "R-1", "-m", "moot"); !strings.Contains(out, "Withdrew "+s.project.Key+":R-1") {
		t.Fatalf("withdraw bare R-1:\n%s", out)
	}
	if got, err := s.svc.GetRequest(ctx, s.me, "JOBH:R-1", 0); err != nil || got.State != core.RequestOpen {
		t.Fatalf("JOBH:R-1 should remain open: %+v %v", got, err)
	}

	// Outside any project directory, bare R-1 remains ambiguous.
	t.Chdir(t.TempDir())
	if out, code := s.run("request", "show", "R-1"); code == 0 || !strings.Contains(out, "R-1 could be") {
		t.Fatalf("outside repo bare R-1 should be ambiguous: %d %s", code, out)
	}
}

func TestWP2690LsCount(t *testing.T) {
	s := newSessionEnv(t)
	s.asHuman()
	s.wp("new", "Open one")
	s.wp("new", "Open two")
	s.wp("new", "Open three")
	s.wp("new", "Closed one", "--status", "Done")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"ls", "--count"}, &stdout, &stderr); code != 0 || strings.TrimSpace(stdout.String()) != "3" {
		t.Errorf("wp ls --count: code=%d stdout=%q stderr=%q, want 3", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "--count", "--any-status"}, &stdout, &stderr); code != 0 || strings.TrimSpace(stdout.String()) != "4" {
		t.Errorf("wp ls --count --any-status: code=%d stdout=%q stderr=%q, want 4", code, stdout.String(), stderr.String())
	}
	var payload struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal([]byte(s.wp("ls", "--count", "--json")), &payload); err != nil || payload.Total != 3 {
		t.Errorf("wp ls --count --json = %+v, err=%v", payload, err)
	}

	// Verify exact counts past the 1,000-row listing cap are returned verbatim.
	var gotLimit string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = w.Write([]byte(`[{"id":1,"key":"WP","name":"Waypoint","matched_by":"key"}]`))
		case "/api/v1/issues":
			gotLimit = r.URL.Query().Get("limit")
			_, _ = w.Write([]byte(`{"issues":[],"total":1089,"limit":1,"offset":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")

	var out, errb bytes.Buffer
	if code := run([]string{"ls", "-p", "WP", "--count"}, &out, &errb); code != 0 || strings.TrimSpace(out.String()) != "1089" {
		t.Fatalf("wp ls --count past 1000: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if gotLimit != "1" {
		t.Errorf("expected limit=1 for --count query, got %q", gotLimit)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"ls", "-p", "WP", "--count", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("wp ls --count --json: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	payload.Total = 0
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil || payload.Total != 1089 {
		t.Fatalf("wp ls --count --json past 1000: %+v err=%v raw=%q", payload, err, out.String())
	}
}

func TestWP2690PageEditAcceptsProjectFlag(t *testing.T) {
	s := newSessionEnv(t)
	s.asHuman()
	ctx := context.Background()
	other, err := s.svc.CreateProject(ctx, s.me, core.ProjectInput{Name: ptr("Other"), Key: ptr("OTH")})
	if err != nil {
		t.Fatal(err)
	}
	s.wp("page", "new", "plan", "Acme Plan", "-d", "acme body")
	s.wp("page", "new", "plan", "Other Plan", "-p", other.Key, "-d", "other body")

	// From inside Acme's repo, edit OTH's PL1 using -p OTH.
	out := s.wp("page", "edit", "PL1", "-p", other.Key, "--title", "Other Plan Updated", "-d", "updated body")
	if !strings.Contains(out, "Other Plan Updated") {
		t.Fatalf("wp page edit -p OTH:\n%s", out)
	}
	if got := s.wp("page", "show", "PL1", "-p", other.Key, "--raw"); strings.TrimSpace(got) != "updated body" {
		t.Errorf("OTH PL1 body = %q, want updated body", got)
	}
	if got := s.wp("page", "show", "PL1", "--raw"); strings.TrimSpace(got) != "acme body" {
		t.Errorf("Acme PL1 body was modified: %q", got)
	}
}

func TestWP2690CLIErrorHints(t *testing.T) {
	s := newSessionEnv(t)
	s.asHuman()

	// 1. Wrong-code hints: wp design edit PL2 -> wp page edit PL2, and vice versa.
	if out, code := s.run("design", "edit", "PL2", "-d", "hello"); code == 0 || !strings.Contains(out, "wp page edit PL2") {
		t.Errorf("wp design edit PL2: code=%d out=%s", code, out)
	}
	if out, code := s.run("design", "show", "PL2"); code == 0 || !strings.Contains(out, "wp page show PL2") {
		t.Errorf("wp design show PL2: code=%d out=%s", code, out)
	}
	if out, code := s.run("page", "edit", "ADR7", "-d", "hello"); code == 0 || !strings.Contains(out, "wp design edit ADR7") {
		t.Errorf("wp page edit ADR7: code=%d out=%s", code, out)
	}

	// 2. Bare number in wp show 1085 -> hints #1085 and <KEY>-1085.
	if out, code := s.run("show", "1085"); code != 2 || !strings.Contains(out, "#1085") || !strings.Contains(out, s.project.Key+"-1085") {
		t.Errorf("wp show 1085 in repo: code=%d out=%s", code, out)
	}
	t.Chdir(t.TempDir())
	if out, code := s.run("show", "1085"); code != 2 || !strings.Contains(out, "#1085") || !strings.Contains(out, "KEY-1085") {
		t.Errorf("wp show 1085 outside repo: code=%d out=%s", code, out)
	}

	// 3. HTTP 502 server errors hint wp server log.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
	}))
	defer ts.Close()
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	if out, code := s.run("project", "ls"); code != 1 || !strings.Contains(out, "HTTP 502") || !strings.Contains(out, "wp server log") {
		t.Errorf("HTTP 502 error output: code=%d out=%s", code, out)
	}

	// 4. Unknown top-level command and subcommand suggestions ("did you mean ...?").
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"shwo"}, `did you mean "show"?`},
		{[]string{"tetsum"}, `did you mean "testsum"?`},
		{[]string{"requset"}, `did you mean "request"?`},
		{[]string{"page", "edti"}, `did you mean "edit"?`},
		{[]string{"design", "edti"}, `did you mean "edit"?`},
		{[]string{"request", "wihdraw"}, `did you mean "withdraw"?`},
		{[]string{"pr", "chek"}, `did you mean "check"?`},
	}
	for _, tc := range cases {
		var out, errb bytes.Buffer
		code := run(tc.args, &out, &errb)
		combined := out.String() + errb.String()
		if code != 2 || !strings.Contains(combined, tc.want) {
			t.Errorf("wp %v: code=%d want %q in:\n%s", tc.args, code, tc.want, combined)
		}
	}
	// Distant gibberish should not emit a bogus suggestion.
	var out, errb bytes.Buffer
	if code := run([]string{"zzzzzzz"}, &out, &errb); code != 2 || strings.Contains(errb.String(), "did you mean") {
		t.Errorf("wp zzzzzzz: code=%d err=%q", code, errb.String())
	}
}
