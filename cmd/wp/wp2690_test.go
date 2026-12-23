package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/api"
	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/db"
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
	// 5678.7: cover watch, snooze, answer/decide, wait, promote (cwd-home & -p), and withdraw.
	if _, _, err := s.svc.CreateRequest(ctx, s.me, core.RequestInput{Kind: core.RequestQuestion, Title: "Acme question?", Project: s.project.Key, Questions: []core.Question{{Question: "Acme question?"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.svc.CreateRequest(ctx, s.me, core.RequestInput{Kind: core.RequestQuestion, Title: "JobHub third?", Project: other.Key, Questions: []core.Question{{Question: "JobHub third?"}}}); err != nil {
		t.Fatal(err)
	}
	s.asHuman()
	if out := s.wp("request", "watch", "R-1", "url-ok=https://example.com/ok"); !strings.Contains(out, s.project.Key+":R-1") {
		t.Fatalf("watch bare R-1:\n%s", out)
	}
	if out := s.wp("request", "snooze", "R-1", "--for", "1h"); !strings.Contains(out, "Snoozed "+s.project.Key+":R-1") {
		t.Fatalf("snooze bare R-1:\n%s", out)
	}
	if out := s.wp("request", "answer", "R-2", "Use SQLite"); !strings.Contains(out, s.project.Key+":R-2 is now answered") {
		t.Fatalf("answer bare R-2:\n%s", out)
	}
	if out := s.wp("request", "wait", "R-2", "--timeout", "1s"); !strings.Contains(out, s.project.Key+":R-2") || !strings.Contains(out, "Use SQLite") {
		t.Fatalf("wait bare R-2:\n%s", out)
	}
	// Promote bare R-2 without -p (cwd-home path).
	if out := s.wp("request", "promote", "R-2", "--to", "decision"); !strings.Contains(out, "Promoted "+s.project.Key+":R-2") {
		t.Fatalf("promote bare R-2 without -p:\n%s", out)
	}
	// Promote bare R-2 with -p JOBH: -p names the destination project only, so
	// bare R-2 still resolves to Acme's R-2 (not JOBH:R-2) and creates the note in JOBH.
	if out := s.wp("request", "promote", "R-2", "--to", "decision", "-p", other.Key, "--title", "Cross-project promoted decision"); !strings.Contains(out, "Promoted "+s.project.Key+":R-2") {
		t.Fatalf("promote bare R-2 with -p %s:\n%s", other.Key, out)
	}
	if out := s.wp("design", "show", "ADR1", "-p", other.Key); !strings.Contains(out, "Cross-project promoted decision") {
		t.Fatalf("promoted decision not created in %s:\n%s", other.Key, out)
	}
	if out := s.wp("request", "withdraw", "R-1", "-m", "moot"); !strings.Contains(out, "Withdrew "+s.project.Key+":R-1") {
		t.Fatalf("withdraw bare R-1:\n%s", out)
	}
	if got, err := s.svc.GetRequest(ctx, s.me, "JOBH:R-1", 0); err != nil || got.State != core.RequestOpen || len(got.Watches) != 0 {
		t.Fatalf("JOBH:R-1 should remain open with no watches: %+v %v", got, err)
	}
	if got, err := s.svc.GetRequest(ctx, s.me, "JOBH:R-2", 0); err != nil || got.State != core.RequestOpen {
		t.Fatalf("JOBH:R-2 should remain open: %+v %v", got, err)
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

	// 5678.23: Prove exact count past the 1,000-row listing cap against a real
	// SQLite database + real API server + real wp ls --count CLI.
	ctx := context.Background()
	d, err := db.OpenFresh(ctx, filepath.Join(t.TempDir(), "wp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	svc := core.New(d, core.Config{BaseURL: "http://wp.test", TranscriptDir: t.TempDir()}, nil)
	svc.StartHub()
	t.Cleanup(svc.Wait)
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "robin", Email: "robin@example.com", DisplayName: "Robin", Password: "password123", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	me := &core.Actor{User: u}
	tok, _, err := svc.CreateAPIToken(ctx, me, "robin", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	proj, err := svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Bulk"), Key: ptr("BLK")})
	if err != nil {
		t.Fatal(err)
	}
	var statusID int64
	if err := d.R.QueryRow(`SELECT id FROM statuses WHERE project_id = ? AND category = 'todo' LIMIT 1`, proj.ID).Scan(&statusID); err != nil {
		t.Fatal(err)
	}
	tx, err := d.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO issues (project_id, number, title, status_id, priority, type, rank, reporter_id, created_at, updated_at) VALUES (?, ?, ?, ?, 0, 'task', ?, ?, 1, 1)`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	for n := 1; n <= 1005; n++ {
		if _, err := stmt.Exec(proj.ID, n, "Bulk issue", statusID, float64(n), u.ID); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(api.New(svc, api.Config{BaseURL: "http://wp.test", Version: "test"}, svc.Log()).Handler())
	t.Cleanup(ts.Close)
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	t.Setenv("WAYPOINT_TOKEN", tok)
	t.Setenv("WAYPOINT_AGENT", "none")

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "-p", proj.Key, "--count"}, &stdout, &stderr); code != 0 || strings.TrimSpace(stdout.String()) != "1005" {
		t.Fatalf("real DB wp ls --count past 1000: code=%d stdout=%q stderr=%q, want 1005", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "-p", proj.Key, "--count", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("real DB wp ls --count --json: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	payload.Total = 0
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil || payload.Total != 1005 {
		t.Fatalf("real DB wp ls --count --json past 1000: %+v err=%v raw=%q", payload, err, stdout.String())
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

	// 5678.13: wp page edit -p PROJ "Title" must scope title lookup to PROJ and
	// never silently edit another project's page.
	s.wp("page", "new", "note", "Roadmap", "-d", "acme roadmap")
	if out, code := s.run("page", "edit", "-p", other.Key, "Roadmap", "-d", "overwritten"); code == 0 {
		t.Fatalf("wp page edit -p %s Roadmap unexpectedly succeeded: %s", other.Key, out)
	}
	if got := s.wp("page", "show", "Roadmap", "--raw"); strings.TrimSpace(got) != "acme roadmap" {
		t.Errorf("Acme Roadmap was modified by -p %s edit: %q", other.Key, got)
	}
}

func TestWP2690CLIErrorHints(t *testing.T) {
	s := newSessionEnv(t)
	s.asHuman()

	// 1. Wrong-code hints: wp design edit PL2 -> wp page edit PL2, and vice versa;
	// plus request-code and issue-key hints in noteIDIn (5678.16).
	if out, code := s.run("design", "edit", "PL2", "-d", "hello"); code == 0 || !strings.Contains(out, "wp page edit PL2") {
		t.Errorf("wp design edit PL2: code=%d out=%s", code, out)
	}
	if out, code := s.run("design", "show", "PL2"); code == 0 || !strings.Contains(out, "wp page show PL2") {
		t.Errorf("wp design show PL2: code=%d out=%s", code, out)
	}
	if out, code := s.run("design", "show", "R-12"); code == 0 || !strings.Contains(out, "wp request show R-12") {
		t.Errorf("wp design show R-12: code=%d out=%s", code, out)
	}
	if out, code := s.run("design", "edit", "WP-12", "-d", "hello"); code == 0 || !strings.Contains(out, "wp edit WP-12") {
		t.Errorf("wp design edit WP-12: code=%d out=%s", code, out)
	}
	if out, code := s.run("design", "show", "WP-12"); code == 0 || !strings.Contains(out, "wp show WP-12") {
		t.Errorf("wp design show WP-12: code=%d out=%s", code, out)
	}
	if out, code := s.run("design", "show", "PL-12"); code == 0 || !strings.Contains(out, "wp show PL-12") {
		t.Errorf("wp design show PL-12: code=%d out=%s", code, out)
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

	// 3. Bare/generic HTTP 502 server errors hint wp server log.
	body := "<html>502 Bad Gateway</html>"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	for _, b := range []string{"<html>502 Bad Gateway</html>", `{"error":"bad gateway"}`} {
		body = b
		if out, code := s.run("project", "ls"); code != 1 || !strings.Contains(out, "HTTP 502") || !strings.Contains(out, "wp server log") {
			t.Errorf("HTTP 502 (%s) error output: code=%d out=%s", b, code, out)
		}
	}

	// 4. Unknown top-level command and subcommand suggestions ("did you mean ...?"),
	// including unique-prefix fallback and glossary subcommands (5678.17).
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"shwo"}, `did you mean "show"?`},
		{[]string{"tetsum"}, `did you mean "testsum"?`},
		{[]string{"requset"}, `did you mean "request"?`},
		{[]string{"statusl"}, `did you mean "statusline"?`},
		{[]string{"page", "edti"}, `did you mean "edit"?`},
		{[]string{"design", "edti"}, `did you mean "edit"?`},
		{[]string{"glossary", "edti"}, `did you mean "edit"?`},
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
