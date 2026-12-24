package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// wp audit (WP-348): asking for one on the branch here, reading it, and
// recording verdicts on its findings.
func TestCLIAudit(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	e.svc.Forges = &openForge{}
	kind, base, token := "forgejo", "https://git.example.com", "tok"
	f, err := e.svc.CreateForge(ctx, core.SystemActor(), core.ForgeInput{Kind: &kind, BaseURL: &base, Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/waypoint", false); err != nil {
		t.Fatal(err)
	}
	box, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{t.TempDir()},
		CLIs: []core.RunnerCLI{{Name: "cursor"}}, Features: []string{core.FeatureAudit}})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	dir := gitRepo(t, "git@git.example.com:robin/waypoint.git")
	sh(t, dir, "checkout", "-q", "-b", "cache-fix")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "first")

	if out, code := e.run("audit", "nonsense"); code != 2 || !strings.Contains(out, "nonsense") {
		t.Errorf("a bare word: %d %s", code, out)
	}
	out := e.wp("audit", "-m", "Look at the cache.", "--json")
	var a1 auditView
	if err := json.Unmarshal([]byte(out), &a1); err != nil {
		t.Fatalf("wp audit --json: %v\n%s", err, out)
	}
	if a1.ID != 1 || a1.Repo != "robin/waypoint" || a1.Ref != "cache-fix" || a1.Base != "main" || !slices.Contains(a1.Models, "cursor/grok-4.7-medium") {
		t.Errorf("wp audit: %+v", a1)
	}
	lsRaw := e.wp("audit", "ls", "--json")
	var ls []auditView
	if err := json.Unmarshal([]byte(lsRaw), &ls); err != nil || len(ls) != 1 || ls[0].ID != 1 || ls[0].Ref != "cache-fix" || ls[0].Base != "main" {
		t.Errorf("wp audit ls: %v %+v\n%s", err, ls, lsRaw)
	}

	e.svc.Wait()
	zero := 0.0
	w, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: box.ID, Wait: &zero})
	if err != nil || w.Job == nil {
		t.Fatalf("poll: %v %+v", err, w)
	}
	res, _ := json.Marshal(map[string]any{"answer": "(structured)", "structured": map[string]any{"summary": "Two problems in the cache.", "findings": []any{
		map[string]any{"title": "Stale entries survive a write", "path": "cache.go", "line": 41, "severity": "high", "problem": "Put doesn't drop the old key.", "confirm": "Write twice, read once."},
		map[string]any{"title": "Unbounded growth", "path": "cache.go", "line": 9, "severity": "low", "problem": "Nothing evicts."},
	}}})
	if _, err := e.svc.FinishRunnerJob(ctx, me, w.Job.ID, core.RunnerFinish{State: "done", Result: res}); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	e.svc.Wait()

	var show1 auditView
	if raw := e.wp("audit", "show", "1", "--json"); json.Unmarshal([]byte(raw), &show1) != nil {
		t.Fatalf("wp audit show 1 --json:\n%s", raw)
	}
	if show1.Status != "done" || show1.Model != "cursor/grok-4.7-medium" ||
		show1.Counts.Total != 2 || show1.Counts.High != 1 || show1.Counts.Low != 1 || show1.Counts.Open != 2 ||
		show1.Summary != "Two problems in the cache." || !strings.Contains(show1.URL, "/audits/1") ||
		len(show1.Findings) != 2 || show1.Findings[0].ID != "1.1" || show1.Findings[0].Path != "cache.go" || show1.Findings[0].Line != 41 ||
		show1.Findings[0].Title != "Stale entries survive a write" || show1.Findings[0].Confirm != "Write twice, read once." ||
		show1.Findings[1].ID != "1.2" {
		t.Errorf("wp audit show 1: %+v", show1)
	}
	if out := e.wp("audit", "mark", "1.2", "rejected", "-m", "the cache is per request"); !strings.Contains(out, "1.2") || !strings.Contains(out, "rejected") {
		t.Errorf("mark: %s", out)
	}
	if out, code := e.run("audit", "mark", "1.1", "maybe"); code != 2 || !strings.Contains(out, "verdict") {
		t.Errorf("a bad verdict: %d %s", code, out)
	}
	if raw := e.wp("audit", "show", "1", "--json"); json.Unmarshal([]byte(raw), &show1) != nil ||
		show1.Counts.Open != 1 || show1.Findings[1].State != "rejected" || show1.Findings[1].Note != "the cache is per request" {
		t.Errorf("after marking:\n%s", raw)
	}
	if out, code := e.run("audit", "cancel", "1"); code == 0 || !strings.Contains(out, "has ended") {
		t.Errorf("cancel an ended audit: %d %s", code, out)
	}
	if out, code := e.run("audit", "cancel", "1,", "x"); code != 1 || !strings.Contains(out, "has ended") || !strings.Contains(out, "x") {
		t.Errorf("cancel two, both refused: %d %s", code, out)
	}

	var a2 auditView
	if raw := e.wp("audit", "--since", "2w", "--focus", "security,data", "--path", "internal", "--exclude", "*_test.go", "--min-severity", "high", "--show", "5", "--json"); json.Unmarshal([]byte(raw), &a2) != nil {
		t.Fatalf("wp audit --since --json:\n%s", raw)
	}
	if a2.ID != 2 || a2.Repo != "robin/waypoint" || a2.Ref != "main" || a2.Since != "2w" ||
		!slices.Equal(a2.Focus, []string{"security", "data"}) || !slices.Equal(a2.Paths, []string{"internal"}) ||
		!slices.Equal(a2.Exclude, []string{"*_test.go"}) || a2.MinSeverity != "high" || a2.MaxFindings != 5 {
		t.Errorf("wp audit --since: %+v", a2)
	}

	e.svc.Wait()
	if w, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: box.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("poll for audit 2: %v %+v", err, w)
	} else {
		var twelve []any
		for i := 1; i <= 12; i++ {
			twelve = append(twelve, map[string]any{"title": fmt.Sprintf("Hole %d", i), "path": "internal/a.go", "line": i, "severity": "high", "problem": "x", "confirm": "y"})
		}
		res, _ := json.Marshal(map[string]any{"answer": "(structured)", "structured": map[string]any{"summary": "A dozen.", "findings": twelve}})
		if _, err := e.svc.FinishRunnerJob(ctx, me, w.Job.ID, core.RunnerFinish{State: "done", Result: res}); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.Wait()
	e.svc.Wait()
	if out := e.wp("audit", "show", "2"); !strings.Contains(out, "Hole 5") || strings.Contains(out, "Hole 6") || !strings.Contains(out, "7 more") || !strings.Contains(out, "wp audit show 2 --all") {
		t.Errorf("wp audit show 2 (5 of 12):\n%s", out)
	}
	if out := e.wp("audit", "show", "2", "--all"); !strings.Contains(out, "Hole 12") || strings.Contains(out, "more:") {
		t.Errorf("wp audit show 2 --all:\n%s", out)
	}
	if out := e.wp("audit", "show", "2", "--json"); strings.Count(out, "Hole ") != 12 {
		t.Errorf("wp audit show 2 --json holds %d findings", strings.Count(out, "Hole "))
	}
	var a3 auditView
	if raw := e.wp("audit", "recent", "--max-findings", "7", "--json"); json.Unmarshal([]byte(raw), &a3) != nil || a3.ID != 3 || a3.MaxFindings != 7 {
		t.Errorf("wp audit recent --max-findings:\n%s", raw)
	}
	var a4 auditView
	if raw := e.wp("audit", "recent", "release", "--json"); json.Unmarshal([]byte(raw), &a4) != nil || a4.Repo != "robin/waypoint" || a4.Ref != "release" || a4.Since != "7d" {
		t.Errorf("wp audit recent release:\n%s", raw)
	}
	if out, code := e.run("audit", "commit", "abc1234", "--since", "7d"); code != 2 || !strings.Contains(out, "--since is for recent changes") {
		t.Errorf("--since on a commit: %d %s", code, out)
	}
	if out, code := e.run("audit", "recent", "--focus", "vibes"); code == 0 || !strings.Contains(out, "vibes") {
		t.Errorf("a bad focus: %d %s", code, out)
	}
}

// An agent's rejection shows its evidence and the model it ran as, with how
// that compared with the finder (WP-1825).
func TestAuditShowListsARejectionsEvidenceAndModel(t *testing.T) {
	a := auditView{ID: 9, Status: "done", Findings: []auditFinding{{ID: "9.1", Title: "Races", Severity: "high", State: "rejected", Note: "held", By: "claude",
		Evidence: "a.go:12 takes mu\nb.go:3 too", DecidedModel: "claude-opus-5-5", DecidedEffort: "high", DecidedStrength: "at_least: opus is a stronger family than sonnet"}}}
	out := a.text()
	for _, want := range []string{
		"         Evidence: a.go:12 takes mu\n         b.go:3 too\n",
		"claude-opus-5-5", "high", "at least", "opus is a stronger family than sonnet",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	a.Findings[0].Evidence, a.Findings[0].DecidedModel = "", ""
	if out := a.text(); strings.Contains(out, "Evidence:") || strings.Contains(out, "Rejected as:") {
		t.Errorf("a person's rejection:\n%s", out)
	}
}

// The server says how many findings are listed at a time (WP-1421): a check
// of a session's marks has more than its max_findings and lists every one,
// and an older server, which sends no number, gets the old rule.
func TestAuditShowListsWhatTheServerSaysIsShown(t *testing.T) {
	var fs []auditFinding
	for i := 1; i <= 5; i++ {
		fs = append(fs, auditFinding{ID: fmt.Sprintf("9.%d", i), Title: fmt.Sprintf("Mark %d", i), Severity: "low", State: "open"})
	}
	check := auditView{ID: 9, Status: "done", Purpose: "check", MaxFindings: 3, Shown: 100, Findings: fs}
	if out := check.text(); !strings.Contains(out, "Mark 5") || strings.Contains(out, "more: wp audit show") {
		t.Errorf("a check with max_findings 3 and 5 findings:\n%s", out)
	}
	for _, n := range []int{5, 4} {
		exact := auditView{ID: 9, Status: "done", Shown: 5, Findings: fs[:n]}
		if out := exact.text(); strings.Contains(out, "more: wp audit show") || !strings.Contains(out, fmt.Sprintf("Mark %d", n)) {
			t.Errorf("%d findings, shown 5:\n%s", n, out)
		}
	}
	if out := check.text(); strings.Contains(out, "shows 3 findings at a time") {
		t.Errorf("a check that lists every finding says it shows 3:\n%s", out)
	}
	set := auditView{ID: 9, Status: "done", MaxFindings: 4, Shown: 4, Findings: fs}
	if out := set.text(); !strings.Contains(out, "4 findings") || !strings.Contains(out, "1 more") || !strings.Contains(out, "wp audit show 9 --all") {
		t.Errorf("an audit set to show 4:\n%s", out)
	}
	var many []auditFinding
	for i := 1; i <= core.AuditDefaultShown+2; i++ {
		many = append(many, auditFinding{ID: fmt.Sprintf("9.%d", i), Title: fmt.Sprintf("Mark %d", i), Severity: "low", State: "open"})
	}
	bare := auditView{ID: 9, Status: "done", Findings: many}
	if out := bare.text(); !strings.Contains(out, "2 more") || !strings.Contains(out, "wp audit show 9 --all") || strings.Contains(out, "at a time") {
		t.Errorf("an audit with no number:\n%s", out)
	}
	older := auditView{ID: 9, Status: "done", MaxFindings: 3, Findings: fs}
	if out := older.text(); strings.Contains(out, "Mark 4") || !strings.Contains(out, "2 more") || !strings.Contains(out, "wp audit show 9 --all") {
		t.Errorf("an older server's audit:\n%s", out)
	}
}

func TestAuditStateSaysWhenNoRunnerHasTakenIt(t *testing.T) {
	a := auditView{Status: "running", JobState: "queued", Models: []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium"}}
	if got := a.state(); !strings.Contains(got, "waiting") || !strings.Contains(got, "cursor/grok-4.7-high") {
		t.Errorf("queued job: %q", got)
	}
	a.JobState, a.Slot = "running", 1
	if got := a.state(); !strings.Contains(got, "running") || !strings.Contains(got, "cursor/grok-4.7-medium") {
		t.Errorf("running job: %q", got)
	}
}

// A long audit says where it is and how far it got (WP-1064): a person
// asking whether an audit two hours in still works had to read the
// runner's API by hand.
func TestAuditJobText(t *testing.T) {
	started := time.Date(2026, 11, 13, 20, 37, 0, 0, time.UTC)
	log := "Fetching git.test/a/b.git\nPacked the checkout\nGateway took the audit as task task_a (queued)\nTask task_a is running\nGateway restarted under task task_a; sending the audit again\nGateway took the audit as task task_b (queued)\nTask task_b is running\n"
	j := auditJobView{ID: 4391, State: "running", Runner: "runner1", StartedAt: &started, Timeout: 15000, Log: &log}
	j.Gateway = &struct {
		ID           string `json:"id"`
		Status       string `json:"status"`
		InputTokens  int    `json:"input_tokens"`
		OutputTokens int    `json:"output_tokens"`
	}{ID: "task_b", Status: "running", InputTokens: 3509536, OutputTokens: 94281}
	got := j.text(started.Add(105 * time.Minute))
	for _, want := range []string{
		"4391", "runner1", "1h45m", "4h10m",
		"task_b", "running", "3,509,536", "94,281",
		"Task task_b is running",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Fetching") {
		t.Errorf("printed more than the last %d lines:\n%s", auditLogLines, got)
	}
	q := auditJobView{ID: 4398, State: "queued", Waiting: "runner1 runs 6 audits through the gateway at once beside its other jobs; it is running 6 audits."}
	if got := q.text(started); !strings.Contains(got, "4398") || !strings.Contains(got, q.Waiting) {
		t.Errorf("queued: %q", got)
	}
	if got := (&auditJobView{State: "done"}).text(started); got != "" {
		t.Errorf("done: %q", got)
	}
}

// wp audit report (WP-1320): the session's own review, reported as its
// round's findings. The CLI reads the file and says what the server made
// of it; what it can tell is wrong without asking, it says as usage.
func TestCLIAuditReport(t *testing.T) {
	var faked atomic.Bool
	var got atomic.Value
	e := newEnvServing(t, nil, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if faked.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/review-report") {
				raw, _ := io.ReadAll(r.Body)
				got.Store(r.URL.Path + " " + string(raw))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"audit": {"id": 7, "findings": [{"id": "7.1", "severity": "high", "state": "fixed", "title": "Merge loses an update"}]},
					"round": 3, "replaced": true, "dropped": 2, "next": "Run ` + "`wp ship`" + `."}`))
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	me := e.login()
	ctx := context.Background()
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	i, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: p.Key, Title: "First"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	file := filepath.Join(dir, "review.json")
	report := `{"findings": [{"title": "Merge loses an update", "severity": "high", "problem": "p", "outcome": "fixed", "note": "locked"}]}`
	if err := os.WriteFile(file, []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{i.Key}, "give the findings as JSON"},
		{[]string{i.Key, "--none"}, "say what the review covered"},
		{[]string{i.Key, "--none", "-m", "x", "-f", file}, "not both"},
		{[]string{i.Key, "extra", "-f", file}, `unexpected "extra"`},
		{[]string{i.Key, "-f", empty}, "is empty"},
	} {
		if out, code := e.run(append([]string{"audit", "report"}, tc.args...)...); code != 2 || !strings.Contains(out, tc.want) {
			t.Errorf("wp audit report %v: %d %s (want %q)", tc.args, code, out, tc.want)
		}
	}
	if _, code := e.run("audit", "report", i.Key, "--none", "-m", "Read the diff."); code == 0 || got.Load() != nil {
		t.Errorf("outside a session: code=%d got=%v", code, got.Load())
	}
	faked.Store(true)
	var rep struct {
		Audit    auditView `json:"audit"`
		Replaced bool      `json:"replaced"`
		Dropped  int       `json:"dropped"`
		Next     string    `json:"next"`
	}
	if raw := e.wp("audit", "report", i.Key, "-f", file, "--json"); json.Unmarshal([]byte(raw), &rep) != nil ||
		!rep.Replaced || rep.Dropped != 2 || rep.Audit.ID != 7 || len(rep.Audit.Findings) != 1 || rep.Next == "" {
		t.Errorf("wp audit report --json: %+v\n%s", rep, raw)
	}
	sent, _ := got.Load().(string)
	path, raw, _ := strings.Cut(sent, " ")
	var body struct {
		None    bool   `json:"none"`
		Summary string `json:"summary"`
		Report  string `json:"report"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil || path != "/api/v1/issues/"+i.Key+"/review-report" || body.None || body.Report != report {
		t.Errorf("sent %q: %+v, %v", sent, body, err)
	}
	e.wp("audit", "report", i.Key, "--none", "-m", "The subagent read the diff; nothing stood.")
	sent, _ = got.Load().(string)
	_, raw, _ = strings.Cut(sent, " ")
	body.Report = ""
	if err := json.Unmarshal([]byte(raw), &body); err != nil || !body.None || body.Summary != "The subagent read the diff; nothing stood." || body.Report != "" {
		t.Errorf("sent %q: %+v, %v", sent, body, err)
	}
}

// wp audit show of an audit that did not end done lists what the Haiku
// checks confirmed (the reviewing model's answer is missing); a done audit,
// a check that didn't end done and a problem the second read refuted are not
// listed (WP-1320).
func TestAuditShowListsThePanelOfAnAuditThatDidNotEndDone(t *testing.T) {
	runs := []core.AuditHelperRun{
		{Check: "goals", State: "done", Leads: []core.PanelLead{
			{ID: "goals.1", Title: "Check's title", Severity: "low", Path: "a.go", Line: 1, Problem: "check's problem", Confirmed: true,
				ReadTitle: "Read title", ReadPath: "b.go", ReadLine: 9, ReadSeverity: "high", ReadProblem: "read problem", Evidence: "b.go:9 shows it"},
			{ID: "goals.2", Title: "Refuted one", Severity: "low", Problem: "nope"}}},
		{Check: "tests", State: "failed", Leads: []core.PanelLead{{ID: "tests.1", Title: "From a failed check", Confirmed: true}}},
	}
	for _, status := range []string{"failed", "cancelled", "limited"} {
		a := auditView{Status: status, HelperRuns: runs}
		out := a.unansweredPanel()
		for _, want := range []string{"The reviewing model did not answer", "goals", "high", "b.go:9", "Read title", "read problem", "b.go:9 shows it"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s audit: output lacks %q:\n%s", status, want, out)
			}
		}
		for _, not := range []string{"Refuted one", "From a failed check", "Check's title"} {
			if strings.Contains(out, not) {
				t.Errorf("%s audit: output has %q:\n%s", status, not, out)
			}
		}
		if text := a.text(); !strings.Contains(text, "Read title") {
			t.Errorf("%s audit: wp audit show lacks the section:\n%s", status, text)
		}
	}
	if out := (&auditView{Status: "done", HelperRuns: runs}).unansweredPanel(); out != "" {
		t.Errorf("a done audit listed %q", out)
	}
	if out := (&auditView{Status: "failed"}).unansweredPanel(); out != "" {
		t.Errorf("an audit with no runs listed %q", out)
	}
	// Confirmed lead omitting ReadLine on the same file preserves the check's original line.
	samePathRuns := []core.AuditHelperRun{{Check: "goals", State: "done", Leads: []core.PanelLead{
		{ID: "goals.1", Title: "Check's title", Severity: "low", Path: "a.go", Line: 12, Problem: "check's problem", Confirmed: true,
			ReadTitle: "Read title", ReadPath: "a.go", ReadLine: 0, ReadSeverity: "high", ReadProblem: "read problem", Evidence: "a.go:12 shows it"},
	}}}
	if out := (&auditView{Status: "failed", HelperRuns: samePathRuns}).unansweredPanel(); !strings.Contains(out, "a.go:12: Read title") {
		t.Errorf("same-path omitted ReadLine lost original line:\n%s", out)
	}
}

// An audit that left the gateway for its size says so where it is read, and
// what the model wasn't given.
func TestAuditViewTriesAndLeftOut(t *testing.T) {
	type attempt = struct {
		Model   string `json:"model"`
		Round   int    `json:"round"`
		Outcome string `json:"outcome"`
		Error   string `json:"error"`
		LeftOut string `json:"left_out"`
	}
	a := auditView{ID: 9, Status: "done", Attempts: []attempt{
		{Model: "gateway/audit", Outcome: "error", Error: "The checkout packs to more than 20 MiB, the most the gateway takes."},
		{Model: "claude/opus", Outcome: "answered", LeftOut: "350 binary files (16.9 MiB)"},
	}}
	out := a.text()
	for _, want := range []string{"gateway/audit", "error", "claude/opus", "answered", "more than 20 MiB", "350 binary files (16.9 MiB)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	// The audit's own error isn't told twice.
	b := auditView{ID: 9, Status: "failed", Attempts: []attempt{{Model: "gateway/audit", Outcome: "error", Error: "too big"}}}
	b.Error = "too big"
	if out := b.text(); strings.Count(out, "too big") != 1 {
		t.Errorf("the error twice:\n%s", out)
	}
}

func TestCLIAuditModels(t *testing.T) {
	e := newEnv(t)
	me := e.login()

	// Agent token from e.login() can read but cannot modify audit models.
	var ms core.AuditModelSettings
	if raw := e.wp("audit", "models", "--json"); json.Unmarshal([]byte(raw), &ms) != nil ||
		len(ms.Models) != 0 || ms.AllowClaudeSonnet || ms.ClaudeSonnetFirst {
		t.Fatalf("default output:\n%s", raw)
	}
	if out, code := e.run("audit", "models", "--claude-sonnet", "first"); code == 0 || !strings.Contains(out, "not agents") {
		t.Fatalf("agent should be refused: code=%d out=%s", code, out)
	}

	// Switch to a human admin token for writes.
	humanTok, _, err := e.svc.CreateToken(context.Background(), me, core.TokenSpec{Name: "human"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_TOKEN", humanTok)
	t.Setenv("WAYPOINT_AGENT", "none")

	if raw := e.wp("audit", "models", "--claude-sonnet", "first", "--json"); json.Unmarshal([]byte(raw), &ms) != nil ||
		!ms.ClaudeSonnetFirst || len(ms.Effective) < 2 || ms.Effective[0] != "claude/sonnet" || ms.Effective[1] != "cursor/grok-4.7-medium" {
		t.Fatalf("first output:\n%s", raw)
	}

	if raw := e.wp("audit", "models", "--claude-sonnet", "fallback", "--json"); json.Unmarshal([]byte(raw), &ms) != nil ||
		!ms.AllowClaudeSonnet || ms.ClaudeSonnetFirst || len(ms.Effective) < 2 || ms.Effective[0] != "cursor/grok-4.7-medium" || ms.Effective[1] != "claude/sonnet" {
		t.Fatalf("fallback output:\n%s", raw)
	}

	if raw := e.wp("audit", "models", "--model", "claude/sonnet", "--model", "cursor/grok-4.7-high", "--json"); json.Unmarshal([]byte(raw), &ms) != nil ||
		!slices.Equal(ms.Models, []string{"claude/sonnet", "cursor/grok-4.7-high"}) {
		t.Fatalf("custom output:\n%s", raw)
	}

	// Turning Sonnet off replaces a custom chain too, rather than doing nothing.
	var msOff core.AuditModelSettings
	if raw := e.wp("audit", "models", "--claude-sonnet", "off", "--json"); json.Unmarshal([]byte(raw), &msOff) != nil ||
		len(msOff.Models) != 0 || msOff.AllowClaudeSonnet || msOff.ClaudeSonnetFirst || slices.Contains(msOff.Effective, "claude/sonnet") {
		t.Fatalf("off after custom output:\n%s", raw)
	}

	e.wp("audit", "models", "--model", "claude/sonnet")
	for _, args := range [][]string{
		{"--reset", "--model", "cursor/grok-4.7-high"},
		{"--reset", "--claude-sonnet", "first"},
		{"--claude-sonnet", "first", "--model", "cursor/grok-4.7-high"},
		{"--claude-sonnet", "", "--model", "cursor/grok-4.7-high"},
	} {
		if out, code := e.run(append([]string{"audit", "models"}, args...)...); code != 2 {
			t.Fatalf("%v: code=%d out=%s", args, code, out)
		}
	}
	// A blank value is refused, not taken for the flag left out.
	for _, args := range [][]string{{"--model", ""}, {"--model", " "}, {"--claude-sonnet", ""}} {
		if out, code := e.run(append([]string{"audit", "models"}, args...)...); code != 2 {
			t.Fatalf("%q: code=%d out=%s", args, code, out)
		}
	}
	ms = core.AuditModelSettings{}
	if raw := e.wp("audit", "models", "--json"); json.Unmarshal([]byte(raw), &ms) != nil || !slices.Equal(ms.Models, []string{"claude/sonnet"}) {
		t.Fatalf("a refused command changed the chain:\n%s", raw)
	}

	ms = core.AuditModelSettings{}
	if raw := e.wp("audit", "models", "--reset", "--json"); json.Unmarshal([]byte(raw), &ms) != nil ||
		len(ms.Models) != 0 || ms.AllowClaudeSonnet || ms.ClaudeSonnetFirst {
		t.Fatalf("reset output:\n%s", raw)
	}

	if out, code := e.run("audit", "models", "--claude-sonnet", "bogus"); code != 2 || !strings.Contains(out, "fallback, first, or off") || !strings.Contains(out, "first") || !strings.Contains(out, "off") {
		t.Fatalf("invalid flag: code=%d out=%s", code, out)
	}
}

func TestCLIAuditCancelRequeue(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	e.svc.Forges = &openForge{}
	kind, base, token := "forgejo", "https://git.example.com", "tok"
	f, err := e.svc.CreateForge(ctx, core.SystemActor(), core.ForgeInput{Kind: &kind, BaseURL: &base, Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/waypoint", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{t.TempDir()},
		CLIs: []core.RunnerCLI{{Name: "cursor"}}, Features: []string{core.FeatureAudit}}); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	dir := gitRepo(t, "git@git.example.com:robin/waypoint.git")
	sh(t, dir, "checkout", "-q", "-b", "requeue-fix")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "first")

	e.wp("audit", "-m", "Look closely.")
	e.svc.Wait()

	out := e.wp("audit", "cancel", "--requeue", "1")
	if !strings.Contains(out, "#1") || !strings.Contains(out, "Cancelled") || !strings.Contains(out, "#2") {
		t.Fatalf("wp audit cancel --requeue:\n%s", out)
	}
	var oldA, newA auditView
	if raw := e.wp("audit", "show", "1", "--json"); json.Unmarshal([]byte(raw), &oldA) != nil || oldA.Status != "cancelled" || oldA.RequeuedAs == nil || *oldA.RequeuedAs != 2 {
		t.Fatalf("old audit after requeue:\n%s", raw)
	}
	var ls []auditView
	if raw := e.wp("audit", "ls", "--json"); json.Unmarshal([]byte(raw), &ls) != nil {
		t.Fatalf("wp audit ls --json:\n%s", raw)
	}
	foundRequeued := false
	for _, item := range ls {
		if item.ID == 1 && item.Status == "cancelled" && item.RequeuedAs != nil && *item.RequeuedAs == 2 {
			foundRequeued = true
		}
	}
	if !foundRequeued {
		t.Fatalf("wp audit ls did not distinguish requeued cancel: %+v", ls)
	}
	if raw := e.wp("audit", "show", "2", "--json"); json.Unmarshal([]byte(raw), &newA) != nil || newA.ID != 2 || newA.Status == "cancelled" {
		t.Fatalf("new audit after requeue:\n%s", raw)
	}

	// --json returns the replacement audit JSON.
	jsonOut := e.wp("audit", "cancel", "--requeue", "2", "--json")
	var repl auditView
	if err := json.Unmarshal([]byte(jsonOut), &repl); err != nil || repl.ID != 3 {
		t.Fatalf("wp audit cancel --requeue --json = %s (%v)", jsonOut, err)
	}

	e.wp("audit", "cancel", "3")
	var a3 auditView
	if raw := e.wp("audit", "show", "3", "--json"); json.Unmarshal([]byte(raw), &a3) != nil || a3.Status != "cancelled" {
		t.Fatalf("plain cancel:\n%s", raw)
	}
}

func TestCLIAuditNothingOmitsBlankModel(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	e.svc.Forges = &openForge{}
	kind, base, token := "forgejo", "https://git.example.com", "tok"
	f, err := e.svc.CreateForge(ctx, core.SystemActor(), core.ForgeInput{Kind: &kind, BaseURL: &base, Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/waypoint", false); err != nil {
		t.Fatal(err)
	}
	box, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{t.TempDir()},
		CLIs: []core.RunnerCLI{{Name: "cursor"}}, Features: []string{core.FeatureAudit}})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	dir := gitRepo(t, "git@git.example.com:robin/waypoint.git")
	sh(t, dir, "checkout", "-q", "-b", "empty-diff")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "first")

	e.wp("audit", "-m", "Look for bugs.")
	e.svc.Wait()
	zero := 0.0
	w, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: box.ID, Wait: &zero})
	if err != nil || w.Job == nil {
		t.Fatalf("poll: %v %+v", err, w)
	}
	res, _ := json.Marshal(map[string]any{"nothing": "Nothing to audit: no commits from 42bfd380bc87 to d28258184f38."})
	if _, err := e.svc.FinishRunnerJob(ctx, me, w.Job.ID, core.RunnerFinish{State: "done", Result: res}); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	e.svc.Wait()

	showOut := e.wp("audit", "show", "1")
	if strings.Contains(showOut, "done by :") || !strings.Contains(showOut, "done (nothing to audit)") {
		t.Errorf("wp audit show 1 had blank model:\n%s", showOut)
	}
	lsOut := e.wp("audit", "ls")
	if strings.Contains(lsOut, "done by :") || !strings.Contains(lsOut, "done (nothing to audit)") {
		t.Errorf("wp audit ls had blank model:\n%s", lsOut)
	}
}

// WP-1364: bare `wp audits` lists audits instead of starting one, while
// `wp audit` / `wp audit <target>` still starts one and prints how to list
// audits and cancel it.
func TestCLIBareAuditsListsInsteadOfStarting(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	e.svc.Forges = &openForge{}
	kind, base, token := "forgejo", "https://git.example.com", "tok"
	f, err := e.svc.CreateForge(ctx, core.SystemActor(), core.ForgeInput{Kind: &kind, BaseURL: &base, Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/waypoint", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{t.TempDir()},
		CLIs: []core.RunnerCLI{{Name: "cursor"}}, Features: []string{core.FeatureAudit}}); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	dir := gitRepo(t, "git@git.example.com:robin/waypoint.git")
	sh(t, dir, "checkout", "-q", "-b", "plural-test")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "first")

	// Bare `wp audits` lists (empty) and must not start an audit.
	e.wp("audits")
	var listedJSON []auditView
	if raw := e.wp("audit", "ls", "--json"); json.Unmarshal([]byte(raw), &listedJSON) != nil || len(listedJSON) != 0 {
		t.Fatalf("bare wp audits unexpectedly created an audit: %s", raw)
	}

	// Bare singular `wp audit` still starts an audit and prints list & cancel hints.
	started := e.wp("audit")
	for _, want := range []string{"#1", "wp audit ls", "wp audit cancel 1"} {
		if !strings.Contains(started, want) {
			t.Errorf("wp audit lacks %q:\n%s", want, started)
		}
	}

	// Bare `wp audits` now lists Audit #1 and does not start Audit #2.
	if raw := e.wp("audits", "--json"); json.Unmarshal([]byte(raw), &listedJSON) != nil || len(listedJSON) != 1 || listedJSON[0].ID != 1 || listedJSON[0].Ref != "plural-test" {
		t.Fatalf("bare wp audits after start:\n%s", raw)
	}
	if raw := e.wp("audit", "ls", "--json"); json.Unmarshal([]byte(raw), &listedJSON) != nil || len(listedJSON) != 1 {
		t.Fatalf("bare wp audits started a second audit:\n%s", raw)
	}

	// Explicit target subcommand starts an audit and prints list & cancel hints.
	branchOut := e.wp("audit", "branch", "plural-test")
	for _, want := range []string{"#2", "wp audit ls", "wp audit cancel 2"} {
		if !strings.Contains(branchOut, want) {
			t.Errorf("wp audit branch lacks %q:\n%s", want, branchOut)
		}
	}

	// Plural alias with flags (e.g. -p, --active, --json) lists instead of starting an audit (WP-1364 / 5653.2).
	if raw := e.wp("audits", "-p", p.Key, "--json"); json.Unmarshal([]byte(raw), &listedJSON) != nil || len(listedJSON) == 0 || listedJSON[len(listedJSON)-1].ID != 1 {
		t.Errorf("wp audits -p %s did not list:\n%s", p.Key, raw)
	}
	if raw := e.wp("audits", "--active", "--json"); json.Unmarshal([]byte(raw), &listedJSON) != nil || len(listedJSON) == 0 {
		t.Errorf("wp audits --active did not list:\n%s", raw)
	}
	if out := e.wp("audits", "--json"); !strings.HasPrefix(strings.TrimSpace(out), "[") {
		t.Errorf("wp audits --json did not return a JSON list:\n%s", out)
	}
	// Audit-start-only flag on plural alias is refused by ls, not silently starting an audit.
	if out, code := e.run("audits", "-m", "Check lock."); code != 2 {
		t.Errorf("wp audits -m should be refused as an ls flag, not start an audit: code=%d\n%s", code, out)
	}
	// Confirm none of the above created Audit #3.
	if raw := e.wp("audit", "ls", "--json"); json.Unmarshal([]byte(raw), &listedJSON) != nil || len(listedJSON) != 2 {
		t.Fatalf("plural alias calls unexpectedly created Audit #3:\n%s", raw)
	}

	// Plural alias with a subcommand, help flag, or unknown positional word is not rewritten to ls.
	var shown1 auditView
	if raw := e.wp("audits", "show", "1", "--json"); json.Unmarshal([]byte(raw), &shown1) != nil || shown1.ID != 1 {
		t.Errorf("wp audits show 1:\n%s", raw)
	}
	if out := e.wp("audits", "-h"); !strings.Contains(out, "Subcommands:") || !strings.Contains(out, "audits") {
		t.Errorf("wp audits -h:\n%s", out)
	}
	if out, code := e.run("audits", "bogus"); code != 2 || !strings.Contains(out, "bogus") {
		t.Errorf("wp audits bogus: code=%d\n%s", code, out)
	}
}

// WP-1364: any command's bare plural alias (or plural alias with listing flags)
// routes to its ls subcommand instead of printing help or starting work.
func TestCLIBarePluralAliasesRunLs(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	t.Setenv("WAYPOINT_PROJECT", p.Key)

	// wp pages / wp docs list pages (bare and with flags); bare wp page still shows help.
	e.wp("page", "new", "note", "Release checklist", "-p", p.Key)
	for _, args := range [][]string{{"pages"}, {"docs"}, {"pages", "-p", p.Key}} {
		if out := e.wp(args...); !strings.Contains(out, "Release checklist") || strings.Contains(out, "Subcommands:") {
			t.Errorf("wp %v did not list pages:\n%s", args, out)
		}
	}
	if out := e.wp("page"); !strings.Contains(out, "Subcommands:") || !strings.Contains(out, "Also: pages (lists), doc, docs (lists)") {
		t.Errorf("bare wp page should still print help:\n%s", out)
	}

	// wp requests lists requests (bare and with flags); bare wp request still shows help.
	for _, args := range [][]string{{"requests"}, {"requests", "--open"}} {
		if out := e.wp(args...); !strings.Contains(out, "No requests") || strings.Contains(out, "Subcommands:") {
			t.Errorf("wp %v did not list requests:\n%s", args, out)
		}
	}
	if out := e.wp("request"); !strings.Contains(out, "Subcommands:") || !strings.Contains(out, "Also: requests (lists), req") {
		t.Errorf("bare wp request should still print help:\n%s", out)
	}

	// wp health-reviews lists runs (exact empty-state text, bare and with flags); bare wp health-review still shows help.
	for _, args := range [][]string{{"health-reviews"}, {"health-reviews", "-n", "5"}} {
		if out := e.wp(args...); !strings.Contains(out, "No periodic health review runs found.") || strings.Contains(out, "Subcommands:") {
			t.Errorf("wp %v did not run ls:\n%s", args, out)
		}
	}
	if out := e.wp("health-review"); !strings.Contains(out, "Subcommands:") {
		t.Errorf("bare wp health-review should still print help:\n%s", out)
	}

	// Nested plural alias: wp project repos (bare and with flags) lists; -h prints help.
	for _, args := range [][]string{{"project", "repos"}, {"project", "repos", "-p", p.Key}, {"project", "repo"}} {
		if out := e.wp(args...); strings.Contains(out, "Subcommands:") {
			t.Errorf("wp %v printed help instead of listing:\n%s", args, out)
		}
	}
	if out := e.wp("project", "repos", "-h"); !strings.Contains(out, "Subcommands:") || !strings.Contains(out, "Also: repos (lists)") {
		t.Errorf("wp project repos -h:\n%s", out)
	}

	// Table check covering every command with a plural alias and ls subcommand,
	// plus non-rewritten singulars, help flags, subcommands, and positionals.
	linkCommands()
	for _, tc := range []struct {
		in   []string
		want []string
	}{
		{[]string{"audits"}, []string{"audit", "ls"}},
		{[]string{"audits", "-p", "WP"}, []string{"audit", "ls", "-p", "WP"}},
		{[]string{"audits", "--active"}, []string{"audit", "ls", "--active"}},
		{[]string{"audits", "-h"}, []string{"audits", "-h"}},
		{[]string{"audits", "--help"}, []string{"audits", "--help"}},
		{[]string{"audits", "help"}, []string{"audits", "help"}},
		{[]string{"audits", "show", "1"}, []string{"audits", "show", "1"}},
		{[]string{"audits", "bogus"}, []string{"audits", "bogus"}},
		{[]string{"audits", "42"}, []string{"audits", "42"}},
		{[]string{"audit"}, []string{"audit"}},
		{[]string{"audit", "-p", "WP"}, []string{"audit", "-p", "WP"}},
		{[]string{"pages"}, []string{"page", "ls"}},
		{[]string{"docs"}, []string{"page", "ls"}},
		{[]string{"requests"}, []string{"request", "ls"}},
		{[]string{"requests", "--open"}, []string{"request", "ls", "--open"}},
		{[]string{"req"}, []string{"req"}},
		{[]string{"health-reviews"}, []string{"health-review", "ls"}},
		{[]string{"prs"}, []string{"pr", "ls"}},
		{[]string{"envs"}, []string{"env", "ls"}},
		{[]string{"environments"}, []string{"env", "ls"}},
		{[]string{"instructions"}, []string{"instruction", "ls"}},
		{[]string{"automations"}, []string{"automation", "ls"}},
		{[]string{"projects"}, []string{"project", "ls"}},
		{[]string{"designs"}, []string{"design", "ls"}},
		{[]string{"decisions"}, []string{"design", "ls"}},
		{[]string{"project", "repos"}, []string{"project", "repo", "ls"}},
		{[]string{"project", "repos", "-p", "WP"}, []string{"project", "repo", "ls", "-p", "WP"}},
		{[]string{"project", "repos", "-h"}, []string{"project", "repos", "-h"}},
		{[]string{"project", "repo"}, []string{"project", "repo"}},
		{[]string{"followups"}, []string{"followups"}}, // no ls subcommand
	} {
		got := pluralToLs(tc.in)
		if strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
			t.Errorf("pluralToLs(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// parseWPInvocation agrees with run (and leaves help invocations untouched).
	if got := parseWPInvocation([]string{"wp", "audits"}); got.Head != "wp audit ls" || got.Help {
		t.Errorf("parseWPInvocation(wp audits) = %+v, want Head=\"wp audit ls\"", got)
	}
	if got := parseWPInvocation([]string{"wp", "audits", "-p", "WP"}); got.Head != "wp audit ls" || got.Help {
		t.Errorf("parseWPInvocation(wp audits -p WP) = %+v, want Head=\"wp audit ls\"", got)
	}
	if got := parseWPInvocation([]string{"wp", "audits", "-h"}); got.Head != "wp audit" || !got.Help {
		t.Errorf("parseWPInvocation(wp audits -h) = %+v, want Head=\"wp audit\" Help=true", got)
	}
	if got := parseWPInvocation([]string{"wp", "help", "audits"}); got.Head != "wp audit" || !got.Help {
		t.Errorf("parseWPInvocation(wp help audits) = %+v, want Head=\"wp audit\" Help=true", got)
	}
}

func TestIsPluralAlias(t *testing.T) {
	for _, tc := range []struct {
		word, singular string
		want           bool
	}{
		{"audits", "audit", true},
		{"branches", "branch", true},
		{"policies", "policy", true},
		{"audit", "audit", false},
		{"gloss", "glossary", false},
		{"s", "", false},
	} {
		if got := isPluralOf(tc.word, tc.singular); got != tc.want {
			t.Errorf("isPluralOf(%q, %q) = %v, want %v", tc.word, tc.singular, got, tc.want)
		}
	}
	fake := &command{name: "policy", aliases: []string{"policies", "pol", "box", "boxes"}}
	for _, tc := range []struct {
		word string
		want bool
	}{
		{"policy", false},
		{"policies", true},
		{"pol", false},
		{"box", false},
		{"boxes", true},
	} {
		if got := isPluralAlias(fake, tc.word); got != tc.want {
			t.Errorf("isPluralAlias(%q) = %v, want %v", tc.word, got, tc.want)
		}
	}
}

// WP-1364 / Audit #5653.1: the shell guard's unwrapWP calls commandWords with
// an aligned open-mask and must never panic on bare plural aliases.
func TestGuardDoesNotPanicOnPluralAliases(t *testing.T) {
	linkCommands()
	g, _ := guardTestSite(t)
	for _, cmd := range []string{
		"wp audits",
		"wp audits -p WP",
		"wp pages",
		"wp requests",
		"wp health-reviews",
		"wp project repos",
	} {
		if hit := g.bashHit(cmd); hit != nil {
			t.Errorf("g.bashHit(%q) = %+v, want nil", cmd, hit)
		}
	}
	for _, tc := range []struct {
		args []string
		open []bool
	}{
		{[]string{"audits"}, []bool{false}},
		{[]string{"pages"}, []bool{false}},
		{[]string{"project", "repos"}, []bool{false, false}},
	} {
		if _, _, _, ok := unwrapWP(tc.args, tc.open); ok {
			t.Errorf("unwrapWP(%v) = ok, want false", tc.args)
		}
	}
}
