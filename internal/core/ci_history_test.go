package core

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCIBucketStart(t *testing.T) {
	wed := time.Date(2026, 11, 4, 15, 30, 0, 0, time.UTC)
	if d := ciBucketStart(wed, "day"); !d.Equal(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("day = %s", d)
	}
	if w := ciBucketStart(wed, "week"); !w.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("week = %s", w)
	}
	sun := time.Date(2026, 11, 8, 23, 0, 0, 0, time.UTC)
	if w := ciBucketStart(sun, "week"); !w.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a Sunday's week = %s", w)
	}
}

// The board's reads keep finished runs and jobs once each; the backfill
// reads a repo's older ones once; the history buckets them with the merges,
// for the repos the reader can see.
func TestCIHistory(t *testing.T) {
	e := newEnv(t)
	e.setClock(time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC))
	p := e.project(e.admin, "Alpha", "kanban")
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
	e.s.Forges = cl
	at := func(day, hm string) string { return "2026-10-" + day + "T" + hm + ":00Z" }
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50&status=waiting&status=running&status=blocked", map[string]any{"workflow_runs": []map[string]any{}})
	a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50&status=running", map[string]any{"workflow_runs": []map[string]any{}})
	a.setReply("GET /admin/actions/runners?page=1&limit=50", 403)
	task := func(id, run int, name, status, title, day, start, end string) map[string]any {
		return map[string]any{"id": id, "name": name, "run_number": run, "workflow_id": "ci.yml", "status": status, "display_title": title,
			"created_at": at(day, start), "run_started_at": at(day, start), "updated_at": at(day, end)}
	}
	run := func(n int, status, title, day, created, stopped string) map[string]any {
		return map[string]any{"id": 100 + n, "index_in_repo": n, "workflow_id": "ci.yml", "status": status, "title": title,
			"created": at(day, created), "started": at(day, created), "stopped": at(day, stopped)}
	}
	draftRun := run(4, "success", "Add", "28", "07:58", "08:01")
	draftRun["event_payload"] = `{"action":"opened","pull_request":{"title":"WIP: Add"}}`
	fixRun := run(6, "failure", "WIP: Fix", "28", "10:00", "10:33")
	fixRun["event_payload"] = `{"action":"synchronized","pull_request":{"title":"Fix"}}`
	recent := []map[string]any{
		{"id": 900, "name": "backend", "run_number": 7, "workflow_id": "ci.yml", "status": "running", "created_at": at("28", "11:55"), "updated_at": at("28", "11:59"), "run_started_at": at("28", "11:55")},
		task(803, 6, "lint", "failure", "WIP: Fix", "28", "10:31", "10:33"),
		task(802, 6, "backend", "success", "WIP: Fix", "28", "10:05", "10:19"),
		task(801, 5, "lint", "success", "Add", "28", "09:40", "09:42"),
		task(800, 5, "backend", "success", "Add", "28", "09:00", "09:10"),
		task(799, 4, "backend", "success", "Add", "28", "08:00", "08:01"),
	}
	a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50", map[string]any{"workflow_runs": recent})
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50", map[string]any{"workflow_runs": []map[string]any{
		fixRun,
		run(5, "success", "Add", "28", "08:55", "09:42"),
		draftRun,
	}})
	count := func(table string) int {
		t.Helper()
		var n int
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if _, err := e.s.CIBoard(e.ctx, e.admin); err != nil {
		t.Fatal(err)
	}
	if n, r := count("ci_jobs"), count("ci_runs"); n != 5 || r != 3 {
		t.Fatalf("kept %d jobs and %d runs, want the 5 finished and 3", n, r)
	}
	var wait int64
	var tier string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT wait_s FROM ci_jobs WHERE task_id = 803`).Scan(&wait); err != nil || wait != 12*60 {
		t.Errorf("lint waited from the backend's end (10:19 → 10:31): %d %v", wait, err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT tier FROM ci_jobs WHERE task_id = 799`).Scan(&tier); err != nil || tier != "draft" {
		t.Errorf("a draft pull request's job is the draft tier: %q %v", tier, err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT tier FROM ci_jobs WHERE task_id = 803`).Scan(&tier); err != nil || tier != "" {
		t.Errorf("a job whose commit subject says WIP is still full tier: %q %v", tier, err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT tier FROM ci_runs WHERE number = 4`).Scan(&tier); err != nil || tier != ciDraftTier {
		t.Errorf("the draft run's tier: %q %v", tier, err)
	}

	e.setClock(e.clockNow().Add(5 * time.Minute))
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50", map[string]any{"workflow_runs": []map[string]any{
		run(6, "success", "Fix", "28", "10:00", "11:00"),
		run(5, "success", "Add", "28", "08:55", "09:42"),
	}})
	recent = append([]map[string]any{task(804, 6, "lint", "success", "Fix", "28", "10:50", "11:00")}, recent...)
	a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50", map[string]any{"workflow_runs": recent})
	e.s.RecordCIHistory(e.ctx)
	var status string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT status FROM ci_runs WHERE number = 6`).Scan(&status); err != nil || status != "success" {
		t.Errorf("the re-run run: %q %v", status, err)
	}
	if n := count("ci_jobs"); n != 6 {
		t.Errorf("after a second read: %d jobs, want 6", n)
	}

	old := []map[string]any{task(700, 2, "backend", "success", "Old", "22", "09:05", "09:25"), task(701, 2, "lint", "failure", "Old", "22", "09:06", "09:07")}
	a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50", map[string]any{"workflow_runs": append(recent, old...)})
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50", map[string]any{"workflow_runs": []map[string]any{run(2, "failure", "Old", "22", "09:00", "09:25")}})
	e.s.BackfillCIHistory(e.ctx)
	if n := count("ci_jobs"); n != 8 {
		t.Fatalf("after the backfill: %d jobs, want 8", n)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT wait_s FROM ci_jobs WHERE task_id = 700`).Scan(&wait); err != nil || wait != 5*60 {
		t.Errorf("a backfilled job's wait, from its run's creation: %d %v", wait, err)
	}
	a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50", map[string]any{"workflow_runs": []map[string]any{task(600, 1, "backend", "success", "Older", "21", "09:00", "09:10")}})
	e.s.BackfillCIHistory(e.ctx)
	if n := count("ci_jobs"); n != 8 {
		t.Errorf("a second backfill read the repo again: %d jobs", n)
	}

	ms := func(day int, hm string) int64 {
		tm, _ := time.Parse(time.RFC3339, at(map[int]string{27: "27", 28: "28"}[day], hm))
		return tm.UnixMilli()
	}
	exec(`INSERT INTO pull_requests(forge_id, repo, number, url, base_ref, state, created_at, updated_at, opened_at, merged_at) VALUES (?, 'acme/app', 1, 'u1', 'main', 'merged', 0, 0, ?, ?)`,
		f.ID, ms(28, "09:00"), ms(28, "10:00"))
	exec(`INSERT INTO pull_requests(forge_id, repo, number, url, base_ref, state, created_at, updated_at, opened_at, merged_at) VALUES (?, 'acme/app', 2, 'u2', 'main', 'merged', 0, 0, ?, ?)`,
		f.ID, ms(27, "09:00"), ms(28, "10:20"))

	h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if h.Bucket != "day" || len(h.Points) != 7 || !h.Points[0].At.Equal(time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("buckets: %s, %d points from %v", h.Bucket, len(h.Points), h.Points[0].At)
	}
	if len(h.Repos) != 1 || h.Repos[0] != "acme/app" || h.Since == nil || h.Since.Format("01-02 15:04") != "10-22 09:05" {
		t.Errorf("repos %v since %v", h.Repos, h.Since)
	}
	old22, today := h.Points[0], h.Points[6]
	if old22.Jobs != 2 || old22.Failed != 1 || old22.Runs != 1 || old22.RunP50 != nil {
		t.Errorf("the 22nd: %+v", old22)
	}
	if today.Jobs != 6 || today.Failed != 1 || today.Busy != 39*60 || today.Runs != 2 || *today.RunP50 != int64(53.5*60) || today.Merges != 2 || *today.MergeP50 != 40*60 {
		t.Errorf("today: %+v run p50 %v merge p50 %v", today.CIHistoryStats, today.RunP50, today.MergeP50)
	}
	if h.Now.Jobs != 8 || h.Before.Jobs != 0 || h.Now.WaitP50 == nil {
		t.Errorf("now %+v before %+v", h.Now, h.Before)
	}
	if len(h.Jobs) != 2 || h.Jobs[0].Name != "backend" || h.Jobs[0].Runs != 3 || *h.Jobs[0].P50 != 14*60 {
		t.Errorf("jobs: %+v", h.Jobs)
	}

	if h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 14, Bucket: "week"}); err != nil || len(h.Points) != 3 || h.Points[0].At.Weekday() != time.Monday {
		t.Errorf("weeks: %v %+v", err, h)
	}
	if h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Repo: "acme/other"}); err != nil || h.Now.Jobs != 0 || h.Since != nil {
		t.Errorf("another repo: %v %+v", err, h)
	}
	vera := e.user("vera", false)
	if h, err := e.s.CIHistory(e.ctx, vera, CIHistoryInput{}); err != nil || len(h.Repos) != 0 || h.Now.Jobs != 0 || h.Now.Merges != 0 {
		t.Errorf("hidden: %v %+v", err, h)
	}
	if _, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Bucket: "hour"}); err == nil {
		t.Error("an hourly bucket was taken")
	}
	if _, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 1000}); err == nil {
		t.Error("1000 days were taken")
	}
}

// A run's tier comes from the event's pull request, not the commit's subject.
func TestRunDraft(t *testing.T) {
	for _, c := range []struct {
		name, payload string
		want          bool
	}{
		{"a draft", `{"pull_request":{"title":"WIP: Add"}}`, true},
		{"a ready pull request", `{"pull_request":{"title":"Add"}}`, false},
		{"another draft prefix", `{"pull_request":{"title":"Draft: Add"}}`, false},
		{"lower case", `{"pull_request":{"title":"wip: Add"}}`, false},
		{"a push", `{"ref":"refs/heads/main","head_commit":{"message":"WIP: notes"}}`, false},
		{"not JSON", `{"pull_request":`, false},
		{"empty", ``, false},
	} {
		body, err := json.Marshal(map[string]any{"title": "WIP: the commit", "event_payload": c.payload})
		if err != nil {
			t.Fatal(err)
		}
		var r ActionRun
		if err := json.Unmarshal(body, &r); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if bool(r.Draft) != c.want {
			t.Errorf("%s: draft = %v", c.name, r.Draft)
		}
	}
	var r ActionRun
	if err := json.Unmarshal([]byte(`{"event_payload":null}`), &r); err != nil || r.Draft {
		t.Errorf("no payload: %v %v", r.Draft, err)
	}
}

// WP-2851 / Audit #6416.1: ActionRun.UnmarshalJSON tolerates non-string
// event_payload values (bools from marshaled ActionRuns, inline objects, null,
// numbers, arrays) and extracts Draft, EventHasPR, and EventUrgent cleanly.
func TestActionRunUnmarshalEventPayload(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantDraft  bool
		wantHasPR  bool
		wantUrgent bool
	}{
		{
			name:       "json string with urgent draft PR",
			raw:        `{"id":1,"event_payload":"{\"pull_request\":{\"title\":\"WIP: Urgent\",\"labels\":[{\"name\":\"ci-urgent\"}]}}"}`,
			wantDraft:  true,
			wantHasPR:  true,
			wantUrgent: true,
		},
		{
			name:       "json string with non-urgent PR",
			raw:        `{"id":2,"event_payload":"{\"pull_request\":{\"title\":\"Fix\",\"labels\":[{\"name\":\"bug\"}]}}"}`,
			wantDraft:  false,
			wantHasPR:  true,
			wantUrgent: false,
		},
		{
			name:       "inline json object with urgent draft PR",
			raw:        `{"id":3,"event_payload":{"pull_request":{"title":"WIP: Inline","labels":[{"name":"CI-URGENT"}]}}}`,
			wantDraft:  true,
			wantHasPR:  true,
			wantUrgent: true,
		},
		{
			name:      "bool false",
			raw:       `{"id":4,"event_payload":false}`,
			wantDraft: false,
		},
		{
			name:      "bool true",
			raw:       `{"id":5,"event_payload":true}`,
			wantDraft: true,
		},
		{
			name: "null",
			raw:  `{"id":6,"event_payload":null}`,
		},
		{
			name: "missing",
			raw:  `{"id":7}`,
		},
		{
			name: "number tolerated",
			raw:  `{"id":8,"event_payload":42}`,
		},
		{
			name: "array tolerated",
			raw:  `{"id":9,"event_payload":[1,2]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var r ActionRun
			if err := json.Unmarshal([]byte(tc.raw), &r); err != nil {
				t.Fatalf("Unmarshal(%s): %v", tc.raw, err)
			}
			if bool(r.Draft) != tc.wantDraft || r.EventHasPR != tc.wantHasPR || r.EventUrgent != tc.wantUrgent {
				t.Errorf("got Draft=%v EventHasPR=%v EventUrgent=%v, want %v %v %v",
					r.Draft, r.EventHasPR, r.EventUrgent, tc.wantDraft, tc.wantHasPR, tc.wantUrgent)
			}
		})
	}

	// Marshaling an ActionRun emits event_payload as bool; round-tripping must
	// succeed and preserve Draft without error.
	for _, draft := range []runDraft{false, true} {
		orig := ActionRun{ID: 99, Index: 10, WorkflowID: "ci.yml", Status: "running", Draft: draft}
		b, err := json.Marshal(orig)
		if err != nil {
			t.Fatalf("Marshal(draft=%v): %v", draft, err)
		}
		var got ActionRun
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal round-trip(draft=%v): %v", draft, err)
		}
		if got.ID != orig.ID || got.Draft != orig.Draft {
			t.Errorf("round-trip(draft=%v) = %+v, want ID=%d Draft=%v", draft, got, orig.ID, orig.Draft)
		}
	}
}

// Kept history moves from full to draft once, for that repo's draft runs only.
func TestRetierCIHistory(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Forges = cl
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
	keep := func(repo string, run, task, test int64) {
		exec(`INSERT INTO ci_runs(forge_id, repo, number, status, created_at) VALUES (?, ?, ?, 'success', 1)`, f.ID, repo, run)
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, name, status, started_at, ended_at) VALUES (?, ?, ?, ?, 'backend', 'success', 1, 2)`, f.ID, repo, task, run)
		exec(`INSERT INTO ci_tests(id, forge_id, repo, package, name) VALUES (?, ?, ?, 'p', ?)`, test, f.ID, repo, repo+strconv.FormatInt(run, 10))
		exec(`INSERT INTO ci_test_runs(test_id, task_id, sha, outcome, ms, at) VALUES (?, ?, 'abc', 'pass', 1, 1)`, test, task)
	}
	keep("acme/app", 4, 40, 1)
	keep("acme/app", 5, 50, 2)
	keep("acme/other", 4, 60, 3)
	list := "GET /repos/acme/app/actions/runs?page=1&limit=50"
	runsReply := map[string]any{"workflow_runs": []map[string]any{
		{"index_in_repo": 4, "status": "success", "event_payload": `{"pull_request":{"title":"WIP: Add"}}`},
		{"index_in_repo": 5, "status": "success", "event_payload": `{"pull_request":{"title":"Add"}}`},
	}}
	tiers := func() string {
		t.Helper()
		var got []string
		for _, q := range []string{
			`SELECT repo || number || ':' || tier FROM ci_runs ORDER BY repo, number`,
			`SELECT repo || run_number || ':' || tier FROM ci_jobs ORDER BY repo, run_number`,
			`SELECT t.repo || r.task_id || ':' || r.tier FROM ci_test_runs r JOIN ci_tests t ON t.id = r.test_id ORDER BY t.repo, r.task_id`,
		} {
			rows, err := e.s.db.R.QueryContext(e.ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					t.Fatal(err)
				}
				got = append(got, s)
			}
			rows.Close()
		}
		return strings.Join(got, " ")
	}
	for i := int64(0); i <= ciRetierBatch; i++ {
		exec(`INSERT INTO ci_tests(id, forge_id, repo, package, name) VALUES (?, ?, 'acme/app', 'many', ?)`, 1000+i, f.ID, strconv.FormatInt(i, 10))
		exec(`INSERT INTO ci_test_runs(test_id, task_id, sha, outcome, ms, at) VALUES (?, 40, 'abc', 'pass', 1, 1)`, 1000+i)
	}
	e.s.RetierCIHistory(e.ctx)
	var marked int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM server_settings WHERE key LIKE ?`, ciRetierKey+"%").Scan(&marked); err != nil || marked != 0 {
		t.Fatalf("after a 404 the repo is marked done: %d %v", marked, err)
	}
	a.setReply(list, runsReply)
	e.s.RetierCIHistory(e.ctx)
	var left int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM ci_test_runs WHERE task_id = 40 AND tier = ''`).Scan(&left); err != nil || left != 0 {
		t.Errorf("results of a draft job still full: %d %v", left, err)
	}
	exec(`DELETE FROM ci_test_runs WHERE test_id >= 1000`)
	exec(`DELETE FROM ci_tests WHERE id >= 1000`)
	want := "acme/app4:draft acme/app5: acme/other4: acme/app4:draft acme/app5: acme/other4: acme/app40:draft acme/app50: acme/other60:"
	if got := tiers(); got != want {
		t.Errorf("after the re-tier:\n got %s\nwant %s", got, want)
	}

	a.setReply(list, map[string]any{"workflow_runs": []map[string]any{{"index_in_repo": 5, "status": "success", "event_payload": `{"pull_request":{"title":"WIP: Add"}}`}}})
	e.s.RetierCIHistory(e.ctx)
	if got := tiers(); got != want {
		t.Errorf("a second pass changed rows:\n got %s\nwant %s", got, want)
	}

	drafts, err := e.s.keptDraftRuns(e.ctx, f.ID, "acme/app", []ActionTask{{RunNumber: 4}, {RunNumber: 5}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := ciHistory{draftRuns: drafts}
	if h.tierOf(ActionTask{RunNumber: 4}) != ciDraftTier || h.tierOf(ActionTask{RunNumber: 5}) != "" {
		t.Errorf("kept tiers: %v", drafts)
	}
}

func TestIsRevertTitle(t *testing.T) {
	for _, tc := range []struct {
		title string
		want  bool
	}{
		{`Revert "Add feature"`, true},
		{`Revert 'Add feature'`, true},
		{`revert: add feature`, true},
		{`revert(core): add feature`, true},
		{`WIP: Revert "Add feature"`, true},
		{`Merge pull request 'Revert "Add feature"' (#42) from me/revert`, true},
		{`Revertible migration`, false},
		{`Fix revert button`, false},
		{`Add feature`, false},
		{``, false},
	} {
		if got := isRevertTitle(tc.title); got != tc.want {
			t.Errorf("isRevertTitle(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}
}

// WP-2520: CIHistory computes first-attempt CI pass rate (from ci_runs,
// ci_jobs failures, ci_heads.manual_reruns, and queue_stacks.reran),
// main-branch green rate, and default-branch revert / red-to-green repair rate.
func TestCIHistoryHealthRates(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	e.setClock(now)
	p := e.project(e.admin, "Alpha", "kanban")
	a, _, _ := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
	ts := func(hoursAgo int) int64 { return now.Add(-time.Duration(hoursAgo) * time.Hour).UnixMilli() }

	addRun := func(num int64, event, ref, sha, title, tier, status string, hoursAgo int) {
		t.Helper()
		t0 := ts(hoursAgo)
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at, stopped_at)
			VALUES (?, 'acme/app', ?, 'ci.yml', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			f.ID, num, event, ref, sha, title, tier, status, t0, t0, t0+60000)
	}
	addJob := func(taskID, runNum int64, sha, status string, hoursAgo int) {
		t.Helper()
		t0 := ts(hoursAgo)
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
			VALUES (?, 'acme/app', ?, ?, 'ci.yml', 'backend', 'push', 'main', ?, '', ?, ?, ?)`,
			f.ID, taskID, runNum, sha, status, t0, t0+60000)
	}
	addPR := func(num int, title, mergeSHA string, hoursAgo int) {
		t.Helper()
		t0 := ts(hoursAgo)
		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, merge_sha, state, created_at, updated_at, opened_at, merged_at)
			VALUES (?, 'acme/app', ?, ?, ?, 'main', ?, 'merged', 0, 0, ?, ?)`,
			f.ID, num, "u"+strconv.Itoa(num), title, mergeSHA, t0-3600000, t0)
	}

	// 1. Default-branch (main) timeline (6 distinct landings):
	// sha1: green landing (first-attempt pass)
	addPR(10, "Add feature", "sha1", 20)
	addRun(1, "push", "main", "sha1", "Add feature", "", "success", 20)
	addJob(101, 1, "sha1", "success", 20)

	// sha2: breaks main (failure)
	addPR(11, "Break build", "sha2", 18)
	addRun(2, "push", "main", "sha2", "Break build", "", "failure", 18)
	addJob(102, 2, "sha2", "failure", 18)

	// sha2 verified plain-cancelled run on main (step_failed=0): excluded from
	// main green rate & first-attempt rate
	addRun(3, "push", "refs/heads/main", "sha2", "Break build", "", "cancelled", 17)
	exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
		VALUES (?, 'acme/app', 103, 3, 'ci.yml', 'backend', 'push', 'main', 'sha2', '', 'cancelled', ?, ?, 0)`, f.ID, ts(17), ts(17)+60000)

	// sha3: red-to-green repair merge (first-attempt pass)
	addPR(12, "Fix build", "sha3", 16)
	addRun(4, "push", "refs/heads/main", "sha3", "Fix build", "", "success", 16)
	addJob(104, 4, "sha3", "success", 16)

	// sha4: revert PR + matching Forgejo merge commit run -> counted ONCE as revert (first-attempt pass)
	addPR(13, `Revert "Add feature"`, "sha4", 14)
	addRun(5, "push", "main", "sha4", `Merge pull request 'Revert "Add feature"' (#13) from me/rev`, "", "success", 14)
	addJob(105, 5, "sha4", "success", 14)

	// sha5: breaks main again (failure)
	addPR(14, "Break again", "sha5", 12)
	addRun(6, "push", "main", "sha5", "Break again", "", "failure", 12)
	addJob(106, 6, "sha5", "failure", 12)

	// sha6: revert PR that ALSO repairs red-to-green -> reverts=2, repairs=2, union=3
	addPR(15, `Revert "Break again"`, "sha6", 10)
	addRun(7, "push", "main", "sha6", `Revert "Break again"`, "", "success", 10)
	addJob(107, 7, "sha6", "success", 10)

	// 2. Non-main runs exercising all rerun disqualifiers for first-attempt pass rate:
	// Run 8: full-tier PR run passed, but ci_heads.manual_reruns = 1 -> NOT first-attempt pass
	addRun(8, "pull_request", "refs/pull/20/merge", "prsha8", "PR 20", "", "success", 8)
	exec(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, settled_at, manual_reruns) VALUES (?, 'acme/app', 'prsha8', 'passed', ?, ?, 1)`, f.ID, ts(8), ts(8))

	// Run 9: PR run passed after a failed job was rerun (ci_jobs has failure on run 9) -> NOT first-attempt pass
	addRun(9, "pull_request", "refs/pull/21/merge", "prsha9", "PR 21", "", "success", 7)
	addJob(109, 9, "prsha9", "failure", 7)
	addJob(110, 9, "prsha9", "success", 7)

	// Run 10: merge-line candidate passed after candRerun (queue_stacks.reran > 0) -> NOT first-attempt pass
	addRun(10, "push", "wp-queue/main/22-1", "candsha10", "cand", "", "success", 6)
	exec(`INSERT INTO pull_requests(id, forge_id, repo, number, url, base_ref, state, created_at, updated_at) VALUES (220, ?, 'acme/app', 22, 'u22', 'main', 'open', 0, 0)`, f.ID)
	exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, reran, created_at)
		VALUES (?, 'acme/app', 'main', 220, 'sha6', '[]', 0, 'wp-queue/main/22-1', 'candsha10', 'passed', ?, ?)`, f.ID, ts(6), ts(6))

	// Run 11: full-tier PR run passed cleanly on first attempt -> first-attempt pass
	addRun(11, "pull_request", "refs/pull/23/merge", "prsha11", "PR 23", "", "success", 5)

	// Run 12: draft-tier run -> excluded from full-tier Runs and FirstAttemptTotal (c10634)
	addRun(12, "pull_request", "refs/pull/24/merge", "prsha12", "PR 24", "draft", "failure", 4)

	h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	st := h.Now
	// Main-branch green rate: runs 1(pass), 2(fail), 4(pass), 5(pass), 6(fail), 7(pass) => 4/6 (run 3 cancelled excluded)
	if st.MainRuns != 6 || st.MainRunsPassed != 4 || st.MainGreenRate == nil || *st.MainGreenRate != 4.0/6.0 {
		t.Errorf("main green: %d/%d rate=%v, want 4/6", st.MainRunsPassed, st.MainRuns, st.MainGreenRate)
	}
	// First-attempt pass rate (full-tier non-cancelled runs):
	// 1(pass1), 2(fail), 4(pass1), 5(pass1), 6(fail), 7(pass1), 8(manual_reruns), 9(failed job), 10(candRerun), 11(pass1) = 10 runs (5 pass1)
	// Run 3 (cancelled) and Run 12 (draft tier) are excluded.
	if st.FirstAttemptTotal != 10 || st.FirstAttemptPassed != 5 || st.FirstAttemptRate == nil || *st.FirstAttemptRate != 5.0/10.0 {
		t.Errorf("first-attempt: %d/%d rate=%v, want 5/10", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptRate)
	}
	// Revert / main-repair rate:
	// Landings: sha1..sha6 = 6
	// Reverts: sha4, sha6 = 2
	// MainRepairs: sha3, sha6 = 2
	// Combined union (RevertRepair): sha3, sha4, sha6 = 3 => 3/6 = 0.5
	if st.MainLandings != 6 || st.Reverts != 2 || st.MainRepairs != 2 || st.RevertRepair != 3 || st.RevertRepairRate == nil || *st.RevertRepairRate != 0.5 {
		t.Errorf("revert/repair: landings=%d reverts=%d repairs=%d union=%d rate=%v, want 6/2/2/3/0.5",
			st.MainLandings, st.Reverts, st.MainRepairs, st.RevertRepair, st.RevertRepairRate)
	}
}

// Audit #4967 regressions for CIHistory health rates:
// - 4967.1: cancelled PR run whose ci_heads settled to failed must not leak into FirstAttemptTotal
// - 4967.2: schedule/workflow_dispatch runs on main must not skew MainGreenRate, MainRepairs, or MainLandings
// - 4967.3: empty pull_requests.merge_sha must not double-count reverts, revert-repairs, or MainLandings
// - 4967.6: fail-fast cancelled job with step_failed=1 must disqualify first-attempt pass
func TestCIHistoryHealthRatesAudit4967(t *testing.T) {
	t.Run("cancelled run does not leak via settledHeads (4967.1)", func(t *testing.T) {
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, _ := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		t0 := now.Add(-5 * time.Hour).UnixMilli()
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 1, 'ci.yml', 'pull_request', 'refs/pull/1/merge', 's1', 'PR 1', '', 'cancelled', ?)`, f.ID, t0)
		exec(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, settled_at, manual_reruns)
			VALUES (?, 'acme/app', 's1', 'failed', ?, ?, 0)`, f.ID, t0, t0)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 0 || h.Now.FirstAttemptPassed != 0 || h.Now.FirstAttemptRate != nil {
			t.Errorf("cancelled run leaked into FirstAttempt: %d/%d rate=%v, want 0/0 nil", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal, h.Now.FirstAttemptRate)
		}
	})

	t.Run("schedule and dispatch runs excluded from main metrics (4967.2)", func(t *testing.T) {
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, _ := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'P1', '', 'success', ?),
			(?, 'acme/app', 2, 'ci.yml', 'schedule', 'main', 'sha1', 'Nightly', '', 'failure', ?),
			(?, 'acme/app', 3, 'ci.yml', 'workflow_dispatch', 'main', 'sha1', 'Manual', '', 'failure', ?),
			(?, 'acme/app', 4, 'ci.yml', 'push', 'main', 'sha2', 'P2', '', 'success', ?)`,
			f.ID, ts(6), f.ID, ts(5), f.ID, ts(4), f.ID, ts(3))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainRuns != 2 || h.Now.MainRunsPassed != 2 || h.Now.MainRepairs != 0 || h.Now.MainLandings != 2 {
			t.Errorf("schedule/dispatch polluted main metrics: main=%d/%d repairs=%d landings=%d, want 2/2 0 2",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.MainRepairs, h.Now.MainLandings)
		}
	})

	t.Run("empty merge_sha does not double-count reverts or landings (4967.3)", func(t *testing.T) {
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, _ := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		// PR #10 has merge_sha='sha1', PR #13 (revert) has empty merge_sha='', PR #14 (normal, custom subject) has empty merge_sha=''.
		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, merge_sha, state, created_at, updated_at, opened_at, merged_at) VALUES
			(?, 'acme/app', 10, 'u10', 'Add feature', 'main', 'sha1', 'merged', 0, 0, ?, ?),
			(?, 'acme/app', 13, 'u13', 'Revert "Add feature"', 'main', '', 'merged', 0, 0, ?, ?),
			(?, 'acme/app', 14, 'u14', 'Cleanup', 'main', '', 'merged', 0, 0, ?, ?)`,
			f.ID, ts(9), ts(8), f.ID, ts(7), ts(6), f.ID, ts(5), ts(4))
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'Add feature (#10)', '', 'failure', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha4', 'Merge pull request ''Revert "Add feature"'' (#13) from me/rev', '', 'success', ?),
			(?, 'acme/app', 3, 'ci.yml', 'push', 'main', 'sha5', 'Cleanup commit without pr number', '', 'success', ?)`,
			f.ID, ts(8), f.ID, ts(6), f.ID, ts(4))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.Reverts != 1 || h.Now.MainRepairs != 1 || h.Now.RevertRepair != 1 || h.Now.MainLandings != 3 {
			t.Errorf("empty merge_sha double-counted: reverts=%d repairs=%d union=%d landings=%d, want 1/1/1/3",
				h.Now.Reverts, h.Now.MainRepairs, h.Now.RevertRepair, h.Now.MainLandings)
		}
	})

	t.Run("fail-fast cancelled job with step_failed=1 disqualifies first-attempt pass (4967.6)", func(t *testing.T) {
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, _ := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		t0 := now.Add(-5 * time.Hour).UnixMilli()
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 20, 'ci.yml', 'pull_request', 'refs/pull/20/merge', 's20', 'PR 20', '', 'success', ?)`, f.ID, t0)
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed) VALUES
			(?, 'acme/app', 1, 20, 'ci.yml', 'backend', 'pull_request', 'refs/pull/20/merge', 's20', '', 'cancelled', ?, ?, 1),
			(?, 'acme/app', 2, 20, 'ci.yml', 'backend', 'pull_request', 'refs/pull/20/merge', 's20', '', 'success', ?, ?, NULL)`,
			f.ID, t0, t0+60000, f.ID, t0+120000, t0+180000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 1 || h.Now.FirstAttemptPassed != 0 {
			t.Errorf("fail-fast rerun counted as first-attempt pass: %d/%d, want 0/1", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
	})
}

// Audit #5042 & c10634 regressions for single-source CIHistory health rates:
// - 5042.3: empty merge_sha with revert run title lacking (#N) does not double-count reverts
// - 5042.5: a later commit mentioning (#N) does not attach the wrong SHA or corrupt landings/reverts
// - 5042.6: a cancelled job with step_failed IS NULL is no first-attempt pass, and no failure either until its log says which (c10849)
// - 5042.7: cancelled ci_runs + ci_heads does not leak or distort first-attempt counts; real full-tier runs count cleanly
// - 5042.9: unlinked PRs with cancelled/missing runs do not collapse or distort MainLandings
// - c10634: draft-tier runs are excluded from FirstAttemptTotal and MainRuns
func TestCIHistoryHealthRatesAudit5042(t *testing.T) {
	setup := func(t *testing.T) (*env, *Forge, time.Time, func(string, ...any)) {
		t.Helper()
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, _ := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		return e, f, now, exec
	}

	t.Run("empty merge_sha revert without PR number in run title counts once (5042.3)", func(t *testing.T) {
		e, f, now, exec := setup(t)
		t0 := now.Add(-4 * time.Hour).UnixMilli()
		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, merge_sha, state, created_at, updated_at, opened_at, merged_at)
			VALUES (?, 'acme/app', 13, 'u13', 'Revert "Add feature"', 'main', '', 'merged', 0, 0, ?, ?)`, f.ID, t0-3600000, t0)
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha13', 'Revert "Add feature"', '', 'success', ?)`, f.ID, t0)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.Reverts != 1 || h.Now.RevertRepair != 1 || h.Now.MainLandings != 1 {
			t.Errorf("got reverts=%d union=%d landings=%d, want 1/1/1", h.Now.Reverts, h.Now.RevertRepair, h.Now.MainLandings)
		}
	})

	t.Run("follow-up commit mentioning (#N) does not corrupt earlier PR landing or revert (5042.5)", func(t *testing.T) {
		e, f, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, merge_sha, state, created_at, updated_at, opened_at, merged_at)
			VALUES (?, 'acme/app', 13, 'u13', 'Revert "Add feature"', 'main', '', 'merged', 0, 0, ?, ?)`, f.ID, ts(7), ts(6))
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha13', 'Revert "Add feature" (#13)', '', 'success', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha14', 'Follow-up (#13)', '', 'success', ?)`,
			f.ID, ts(6), f.ID, ts(4))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.Reverts != 1 || h.Now.MainLandings != 2 {
			t.Errorf("got reverts=%d landings=%d, want 1/2", h.Now.Reverts, h.Now.MainLandings)
		}
	})

	t.Run("a passed run's cancelled job is no first-attempt pass, nor a failure before its log is read (5042.6, c10849)", func(t *testing.T) {
		e, f, now, exec := setup(t)
		t0 := now.Add(-3 * time.Hour).UnixMilli()
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 20, 'ci.yml', 'pull_request', 'refs/pull/20/merge', 's20', 'PR 20', '', 'success', ?)`, f.ID, t0)
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed) VALUES
			(?, 'acme/app', 1, 20, 'ci.yml', 'backend', 'pull_request', 'refs/pull/20/merge', 's20', '', 'cancelled', ?, ?, NULL),
			(?, 'acme/app', 2, 20, 'ci.yml', 'backend', 'pull_request', 'refs/pull/20/merge', 's20', '', 'success', ?, ?, NULL)`,
			f.ID, t0, t0+60000, f.ID, t0+120000, t0+180000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		// Unread: the attempt before the re-run in place may have failed fast
		// or been only stopped. It is neither a pass nor a failure.
		if h.Now.FirstAttemptTotal != 0 || h.Now.FirstAttemptPassed != 0 || h.Now.FirstAttemptUnverified != 1 {
			t.Errorf("unread: first-attempt = %d/%d, %d unverified, want 0/0 and 1", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal, h.Now.FirstAttemptUnverified)
		}
		for _, c := range []struct {
			name                    string
			stepFailed              int
			passed, total, unverify int
		}{
			{"a step failed first: the first attempt failed", 1, 0, 1, 0},
			{"only stopped: the pass is the first attempt", 0, 1, 1, 0},
			{"its log is gone: nothing says which", -1, 0, 0, 1},
		} {
			exec(`UPDATE ci_jobs SET step_failed = ? WHERE task_id = 1`, c.stepFailed)
			h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
			if err != nil {
				t.Fatal(err)
			}
			if h.Now.FirstAttemptPassed != c.passed || h.Now.FirstAttemptTotal != c.total || h.Now.FirstAttemptUnverified != c.unverify {
				t.Errorf("%s: first-attempt = %d/%d, %d unverified, want %d/%d and %d", c.name,
					h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal, h.Now.FirstAttemptUnverified, c.passed, c.total, c.unverify)
			}
		}
		// A re-run of failed jobs recorded for its commit is word enough that
		// the first attempt failed, whatever is left of the log.
		exec(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, settled_at, manual_reruns)
			VALUES (?, 'acme/app', 's20', 'passed', ?, ?, 1)`, f.ID, t0, t0)
		h, err = e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 1 || h.Now.FirstAttemptPassed != 0 || h.Now.FirstAttemptUnverified != 0 {
			t.Errorf("re-run recorded: first-attempt = %d/%d, %d unverified, want 0/1 and 0", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal, h.Now.FirstAttemptUnverified)
		}
	})

	t.Run("cancelled run and later passing run on same SHA counts the passing run (5042.7)", func(t *testing.T) {
		e, f, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'pull_request', 'refs/pull/1/merge', 's1', 'PR 1', '', 'cancelled', ?),
			(?, 'acme/app', 2, 'ci.yml', 'pull_request', 'refs/pull/1/merge', 's1', 'PR 1', '', 'success', ?)`,
			f.ID, ts(5), f.ID, ts(4))
		exec(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, settled_at, manual_reruns)
			VALUES (?, 'acme/app', 's1', 'passed', ?, ?, 0)`, f.ID, ts(5), ts(4))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 1 || h.Now.FirstAttemptPassed != 1 {
			t.Errorf("got %d/%d, want 1/1", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
	})

	t.Run("MainLandings counts completed default-branch push runs cleanly (5042.9)", func(t *testing.T) {
		e, f, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, merge_sha, state, created_at, updated_at, opened_at, merged_at) VALUES
			(?, 'acme/app', 1, 'u1', 'PR 1', 'main', '', 'merged', 0, 0, ?, ?),
			(?, 'acme/app', 2, 'u2', 'PR 2', 'main', '', 'merged', 0, 0, ?, ?)`,
			f.ID, ts(7), ts(6), f.ID, ts(6), ts(5))
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'PR 1', '', 'cancelled', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha2', 'Direct push', '', 'success', ?)`,
			f.ID, ts(6), f.ID, ts(4))
		// Verified plain cancel (step_failed=0) on sha1: excluded from MainRuns,
		// while sha1 still counts as a landing on main.
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
			VALUES (?, 'acme/app', 1, 1, 'ci.yml', 'backend', 'push', 'main', 'sha1', '', 'cancelled', ?, ?, 0)`, f.ID, ts(6), ts(6)+60000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainLandings != 2 || h.Now.MainRuns != 1 || h.Now.MainRunsPassed != 1 {
			t.Errorf("got landings=%d main=%d/%d, want 2 and 1/1", h.Now.MainLandings, h.Now.MainRunsPassed, h.Now.MainRuns)
		}
	})

	t.Run("draft-tier runs excluded from FirstAttemptTotal and MainRuns (c10634)", func(t *testing.T) {
		e, f, now, exec := setup(t)
		t0 := now.Add(-2 * time.Hour).UnixMilli()
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'pull_request', 'refs/pull/1/merge', 's1', 'Draft PR', 'draft', 'failure', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 's2', 'Draft push', 'draft', 'failure', ?)`,
			f.ID, t0, f.ID, t0)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.Runs != 0 || h.Now.FirstAttemptTotal != 0 || h.Now.MainRuns != 0 {
			t.Errorf("draft-tier runs leaked: runs=%d first=%d main=%d, want 0/0/0", h.Now.Runs, h.Now.FirstAttemptTotal, h.Now.MainRuns)
		}
	})
}

// Audit #5080 regressions:
//   - 5080.1: fail-fast Forgejo runs ending status='cancelled' count as failures
//     in CI health rates (MainRuns, FirstAttemptTotal, MainLandings, MainRepairs,
//     Reverts) and disqualify later passing runs on the same workflow+SHA.
//   - 5080.2: non-main/master default branches (e.g., develop, trunk) work even
//     when ci_coverage is empty, via forge DefaultBranch and server_settings cache.
func TestCIHistoryHealthRatesAudit5080(t *testing.T) {
	setup := func(t *testing.T) (*env, *apiFake, *Forge, *httpForgeClient, time.Time, func(string, ...any)) {
		t.Helper()
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, cl := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		return e, a, f, cl, now, exec
	}

	t.Run("fail-fast cancelled main push with step_failed=1 counts as red, landing, revert, and triggers repair (5080.1)", func(t *testing.T) {
		e, _, f, _, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		// Run 1: Forgejo fail-fast failure on main (status='cancelled', cancelled job with step_failed=1)
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'Revert "Bad change"', '', 'cancelled', ?)`, f.ID, ts(6))
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
			VALUES (?, 'acme/app', 101, 1, 'ci.yml', 'browser', 'push', 'main', 'sha1', '', 'cancelled', ?, ?, 1)`, f.ID, ts(6), ts(6)+60000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainRuns != 1 || h.Now.MainRunsPassed != 0 || h.Now.FirstAttemptTotal != 1 || h.Now.FirstAttemptPassed != 0 || h.Now.MainLandings != 1 || h.Now.Reverts != 1 {
			t.Fatalf("fail-fast main run omitted: main=%d/%d first=%d/%d landings=%d reverts=%d, want 0/1, 0/1, 1, 1",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal, h.Now.MainLandings, h.Now.Reverts)
		}

		// Run 2: later passing run on the SAME sha1 -> must NOT count as first-attempt pass or repair
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha1', 'Revert "Bad change"', '', 'success', ?)`, f.ID, ts(5))
		// Run 3: sha3 fails fail-fast on main (step_failed=1), Run 4: sha4 passes -> sha4 IS a red-to-green repair!
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 3, 'ci.yml', 'push', 'main', 'sha3', 'Break main', '', 'cancelled', ?),
			(?, 'acme/app', 4, 'ci.yml', 'push', 'main', 'sha4', 'Fix main', '', 'success', ?)`, f.ID, ts(4), f.ID, ts(3))
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
			VALUES (?, 'acme/app', 103, 3, 'ci.yml', 'browser', 'push', 'main', 'sha3', '', 'cancelled', ?, ?, 1)`, f.ID, ts(4), ts(4)+60000)

		h, err = e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		// MainRuns: run 1 (fail), run 2 (pass), run 3 (fail), run 4 (pass) = 2/4
		// FirstAttempt: sha1 (0/1, run 2 doesn't pass or double-count), sha3 (0/1), sha4 (1/1) = 1/3
		// Landings: sha1, sha3, sha4 = 3; Reverts: sha1 = 1; MainRepairs: sha4 = 1
		if h.Now.MainRuns != 4 || h.Now.MainRunsPassed != 2 {
			t.Errorf("main green = %d/%d, want 2/4", h.Now.MainRunsPassed, h.Now.MainRuns)
		}
		if h.Now.FirstAttemptTotal != 3 || h.Now.FirstAttemptPassed != 1 {
			t.Errorf("first-attempt = %d/%d, want 1/3", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
		if h.Now.MainLandings != 3 || h.Now.Reverts != 1 || h.Now.MainRepairs != 1 {
			t.Errorf("landings/reverts/repairs = %d/%d/%d, want 3/1/1", h.Now.MainLandings, h.Now.Reverts, h.Now.MainRepairs)
		}
	})

	t.Run("fail-fast cancelled PR run counts and disqualifies later pass, while cancelled stack does not (5080.1)", func(t *testing.T) {
		e, _, f, _, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		// PR 1: fail-fast cancelled run with step_failed=1, followed by a passing run on the same SHA
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 10, 'ci.yml', 'pull_request', 'refs/pull/10/merge', 'pr10', 'PR 10', '', 'cancelled', ?),
			(?, 'acme/app', 11, 'ci.yml', 'pull_request', 'refs/pull/10/merge', 'pr10', 'PR 10', '', 'success', ?)`,
			f.ID, ts(6), f.ID, ts(5))
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
			VALUES (?, 'acme/app', 201, 10, 'ci.yml', 'backend', 'pull_request', 'refs/pull/10/merge', 'pr10', '', 'cancelled', ?, ?, 1)`,
			f.ID, ts(6), ts(6)+60000)

		// PR 2: fail-fast cancelled run proven by ci_checks failedThenStopped
		// (it ran: a run the forge never started has no job to fail first)
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at)
			VALUES (?, 'acme/app', 12, 'ci.yml', 'pull_request', 'refs/pull/12/merge', 'pr12', 'PR 12', '', 'cancelled', ?, ?)`, f.ID, ts(4), ts(4))
		exec(`INSERT INTO ci_heads(id, forge_id, repo, sha, state, seen_at, settled_at, manual_reruns)
			VALUES (50, ?, 'acme/app', 'pr12', 'failed', ?, ?, 0)`, f.ID, ts(4), ts(4))
		exec(`INSERT INTO ci_checks(head_id, name, state, description, updated_at)
			VALUES (50, 'ci / backend', 'failed', ?, ?)`, failedThenStopped, ts(4))

		// Merge-line candidate cancelled by Waypoint (base moved): must NOT count as a failure
		exec(`INSERT INTO pull_requests(id, forge_id, repo, number, url, base_ref, state, created_at, updated_at)
			VALUES (300, ?, 'acme/app', 30, 'u30', 'main', 'open', 0, 0)`, f.ID)
		exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, created_at)
			VALUES (?, 'acme/app', 'main', 300, 'base1', '[]', 0, 'wp-queue/main/30-1', 'cand30', 'cancelled', ?)`, f.ID, ts(3))
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 13, 'ci.yml', 'push', 'wp-queue/main/30-1', 'cand30', 'cand', '', 'cancelled', ?)`, f.ID, ts(3))
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
			VALUES (?, 'acme/app', 202, 13, 'ci.yml', 'backend', 'push', 'wp-queue/main/30-1', 'cand30', '', 'cancelled', ?, ?, NULL)`,
			f.ID, ts(3), ts(3)+60000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 2 || h.Now.FirstAttemptPassed != 0 {
			t.Errorf("first-attempt = %d/%d, want 0/2", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
		// The dropped candidate's job log isn't read yet: the drop doesn't
		// say it was only stopped either (5200.1), so it has no verdict.
		if h.Now.FirstAttemptUnverified != 1 {
			t.Errorf("first-attempt unverified = %d, want 1 (the dropped candidate's unread run)", h.Now.FirstAttemptUnverified)
		}
	})

	t.Run("non-main/master default branch works without ci_coverage via forge DefaultBranch (5080.2)", func(t *testing.T) {
		e, a, f, cl, now, exec := setup(t)
		e.s.Forges = cl
		a.setReply("GET /repos/acme/app", map[string]any{"default_branch": "develop"})
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'develop', 'd1', 'Break develop', '', 'failure', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'develop', 'd2', 'Revert "Break develop"', '', 'success', ?),
			(?, 'acme/app', 3, 'ci.yml', 'push', 'main', 'm1', 'Side branch named main', '', 'failure', ?)`,
			f.ID, ts(6), f.ID, ts(4), f.ID, ts(2))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainRuns != 2 || h.Now.MainRunsPassed != 1 || h.Now.MainLandings != 2 || h.Now.MainRepairs != 1 || h.Now.Reverts != 1 {
			t.Errorf("develop default branch missed: main=%d/%d landings=%d repairs=%d reverts=%d, want 1/2, 2, 1, 1",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.MainLandings, h.Now.MainRepairs, h.Now.Reverts)
		}
	})

	t.Run("RecordCIHistory caches non-main default branch in server_settings for offline CIHistory (5080.2)", func(t *testing.T) {
		e, a, f, cl, now, exec := setup(t)
		e.s.Forges = cl
		a.setReply("GET /repos/acme/app", map[string]any{"default_branch": "trunk"})
		a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50", map[string]any{"workflow_runs": []map[string]any{}})
		a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50", map[string]any{"workflow_runs": []map[string]any{}})
		e.s.RecordCIHistory(e.ctx)

		// Now drop Forges and keep ci_coverage empty; CIHistory must still use cached "trunk".
		e.s.Forges = nil
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 1, 'ci.yml', 'push', 'trunk', 't1', 'Land on trunk', '', 'success', ?)`, f.ID, ts(3))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainRuns != 1 || h.Now.MainRunsPassed != 1 || h.Now.MainLandings != 1 {
			t.Errorf("cached trunk default branch missed: main=%d/%d landings=%d, want 1/1, 1",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.MainLandings)
		}
	})
}

// Audit #5089 & PR #834 review regressions:
//   - 5089.1: unverified main-branch cancels (step_failed IS NULL, >48h/backfilled,
//     or no recorded jobs) do not count as CI failures in MainRuns/FirstAttemptTotal.
//   - 5089.2: a later passing rerun on the same workflow+SHA across windows/buckets
//     is skipped globally rather than reported as a failed first attempt in Now.
//   - c10655/c10656: draft-tier ci_jobs rows do not affect full-tier first-attempt rates.
//   - c10659: live DefaultBranch takes precedence over stale ci_coverage ref.
//   - c10661: consecutive main runs with empty SHAs are not reported as repairs.
func TestCIHistoryHealthRatesAudit5089(t *testing.T) {
	setup := func(t *testing.T) (*env, *apiFake, *Forge, *httpForgeClient, time.Time, func(string, ...any)) {
		t.Helper()
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, cl := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		return e, a, f, cl, now, exec
	}

	t.Run("unverified main-branch cancels do not count as CI failures (5089.1)", func(t *testing.T) {
		e, _, f, _, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		// Older (>48h) superseded main push with step_failed IS NULL, plus a
		// cancelled main push with no recorded jobs, followed by a passing push.
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'Superseded push', '', 'cancelled', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha2', 'No-job cancel', '', 'cancelled', ?),
			(?, 'acme/app', 3, 'ci.yml', 'push', 'main', 'sha3', 'Green push', '', 'success', ?)`,
			f.ID, ts(72), f.ID, ts(60), f.ID, ts(48))
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
			VALUES (?, 'acme/app', 101, 1, 'ci.yml', 'backend', 'push', 'main', 'sha1', '', 'cancelled', ?, ?, NULL)`,
			f.ID, ts(72), ts(72)+60000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainRuns != 1 || h.Now.MainRunsPassed != 1 || h.Now.FirstAttemptTotal != 1 || h.Now.FirstAttemptPassed != 1 {
			t.Errorf("unverified main cancels counted as failures: main=%d/%d first=%d/%d, want 1/1 and 1/1",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
		if h.Now.MainLandings != 3 || h.Now.MainRepairs != 0 {
			t.Errorf("landings/repairs = %d/%d, want 3/0", h.Now.MainLandings, h.Now.MainRepairs)
		}
		// Run 1 ran a job whose log is unread, so it is shown as unverified
		// rather than dropped unseen (5096.1); run 2 never started, so it
		// was only stopped.
		if h.Now.MainRunsUnverified != 1 || h.Now.FirstAttemptUnverified != 1 {
			t.Errorf("unverified main/first = %d/%d, want 1/1", h.Now.MainRunsUnverified, h.Now.FirstAttemptUnverified)
		}
	})

	t.Run("cross-window rerun pass is not counted as a failed first attempt (5089.2)", func(t *testing.T) {
		e, _, f, _, now, exec := setup(t)
		daysAgo := func(d int) int64 { return now.AddDate(0, 0, -d).UnixMilli() }
		// Run 1 fails 10 days ago (in Before), Run 2 succeeds 2 days ago (in Now) on the same workflow+SHA.
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'pull_request', 'refs/pull/1/merge', 'sha1', 'PR 1', '', 'failure', ?),
			(?, 'acme/app', 2, 'ci.yml', 'pull_request', 'refs/pull/1/merge', 'sha1', 'PR 1', '', 'success', ?)`,
			f.ID, daysAgo(10), f.ID, daysAgo(2))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 30})
		if err != nil {
			t.Fatal(err)
		}
		if h.Before.FirstAttemptTotal != 1 || h.Before.FirstAttemptPassed != 0 {
			t.Errorf("Before first-attempt = %d/%d, want 0/1", h.Before.FirstAttemptPassed, h.Before.FirstAttemptTotal)
		}
		if h.Now.FirstAttemptTotal != 0 || h.Now.FirstAttemptPassed != 0 {
			t.Errorf("Now counted cross-window rerun pass as failure: %d/%d, want 0/0", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
		// Verify daily buckets agree: only the day of Run 1 records the first attempt.
		totalPts := 0
		for _, pt := range h.Points {
			totalPts += pt.FirstAttemptTotal
		}
		if totalPts != 1 {
			t.Errorf("daily points sum FirstAttemptTotal = %d, want 1", totalPts)
		}
	})

	t.Run("draft-tier ci_jobs do not taint full-tier first-attempt rates (c10655/c10656)", func(t *testing.T) {
		e, _, f, _, now, exec := setup(t)
		t0 := now.Add(-3 * time.Hour).UnixMilli()
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 10, 'ci.yml', 'pull_request', 'refs/pull/10/merge', 'sha10', 'PR 10', '', 'success', ?)`, f.ID, t0)
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
			VALUES (?, 'acme/app', 1, 10, 'ci.yml', 'draft-lint', 'pull_request', 'refs/pull/10/merge', 'sha10', 'draft', 'failure', ?, ?)`,
			f.ID, t0, t0+60000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 1 || h.Now.FirstAttemptPassed != 1 {
			t.Errorf("draft-tier job tainted full-tier first-attempt pass: %d/%d, want 1/1", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
	})

	t.Run("live DefaultBranch takes precedence over stale ci_coverage ref (c10659)", func(t *testing.T) {
		e, a, f, cl, now, exec := setup(t)
		e.s.Forges = cl
		a.setReply("GET /repos/acme/app", map[string]any{"default_branch": "develop"})
		t0 := now.Add(-2 * time.Hour).UnixMilli()
		// Stale ci_coverage row claims master was default.
		exec(`INSERT INTO ci_coverage(forge_id, repo, sha, ref, event, on_default, shards, complete, stmts, covered, updated_at)
			VALUES (?, 'acme/app', 'oldsha', 'master', 'push', 1, 1, 1, 10, 8, ?)`, f.ID, t0)
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'develop', 'd1', 'On develop', '', 'success', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'master', 'm1', 'Stale master', '', 'failure', ?)`,
			f.ID, t0, f.ID, t0)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainRuns != 1 || h.Now.MainRunsPassed != 1 || h.Now.MainLandings != 1 {
			t.Errorf("stale ci_coverage masked live default branch: main=%d/%d landings=%d, want 1/1, 1",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.MainLandings)
		}
	})

	t.Run("empty SHAs do not trigger false red-to-green main repairs (c10661)", func(t *testing.T) {
		e, _, f, _, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', '', 'Fail without sha', '', 'failure', ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', '', 'Pass without sha', '', 'success', ?)`,
			f.ID, ts(4), f.ID, ts(2))

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainRuns != 2 || h.Now.MainRunsPassed != 1 || h.Now.MainRepairs != 0 {
			t.Errorf("empty SHAs reported as repair: main=%d/%d repairs=%d, want 1/2 and 0",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.MainRepairs)
		}
	})
}

// Audit #5096.1: a cancelled run whose proof was never collected is neither
// counted as a failure (5089.1) nor dropped unseen (5080.1): it is counted
// as unverified.
func TestCIHistoryHealthRatesAudit5096(t *testing.T) {
	setup := func(t *testing.T) (*env, *apiFake, *Forge, time.Time, func(string, ...any)) {
		t.Helper()
		e := newEnv(t)
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		a, _, cl := newAPIFake(t, "forgejo")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
		if err != nil {
			t.Fatal(err)
		}
		e.s.Forges = cl
		if f, err = e.s.forgeByID(e.ctx, f.ID); err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		exec(`INSERT INTO server_settings(key, value) VALUES (?, 'main')`, ciDefaultBranchKey+strconv.FormatInt(f.ID, 10)+"|acme/app")
		return e, a, f, now, exec
	}
	history := func(t *testing.T, e *env, days int) CIHistoryStats {
		t.Helper()
		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: days})
		if err != nil {
			t.Fatal(err)
		}
		return h.Now
	}

	t.Run("an unread fail-fast cancel older than the doctor's window stays unverified", func(t *testing.T) {
		e, a, f, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		// Five days ago (past the doctor's two days): main run 1 failed fast,
		// so the forge calls it and its job cancelled; nothing read its log,
		// no check and no stack say more. The same commit then passed on a
		// second run, and the next commit passed.
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at, stopped_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'Break main', '', 'cancelled', ?, ?, ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha1', 'Break main', '', 'success', ?, ?, ?),
			(?, 'acme/app', 3, 'ci.yml', 'push', 'main', 'sha3', 'Fix main', '', 'success', ?, ?, ?)`,
			f.ID, ts(120), ts(120), ts(119), f.ID, ts(118), ts(118), ts(117), f.ID, ts(100), ts(100), ts(99))
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
			VALUES (?, 'acme/app', 101, 1, 'ci.yml', 'backend', 'push', 'main', 'sha1', '', 'cancelled', ?, ?, NULL)`, f.ID, ts(120), ts(119))

		st := history(t, e, 7)
		if st.MainRuns != 2 || st.MainRunsPassed != 2 || st.MainRunsUnverified != 1 {
			t.Errorf("unread: main = %d/%d, %d unverified, want 2/2 and 1", st.MainRunsPassed, st.MainRuns, st.MainRunsUnverified)
		}
		// The pass on sha1 came after a first attempt nothing vouches for: it
		// is no first-attempt pass. Only sha3 is.
		if st.FirstAttemptTotal != 1 || st.FirstAttemptPassed != 1 || st.FirstAttemptUnverified != 1 {
			t.Errorf("unread: first-attempt = %d/%d, %d unverified, want 1/1 and 1", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptUnverified)
		}

		// The history pass reads only the doctor's two days, so this job, five
		// days old, stays unread and unverified rather than being guessed at.
		a.setReply("GET /repos/acme/app/actions/runs?run_number=1&limit=1", map[string]any{"workflow_runs": []map[string]any{{"id": 9001, "index_in_repo": 1}}})
		a.setReply("GET /repos/acme/app/actions/runs/9001/jobs", []map[string]any{{"id": 77, "run_id": 9001, "name": "backend", "task_id": 101, "status": "cancelled"}})
		a.setReply("GET /repos/acme/app/actions/jobs/77/logs", "--- FAIL: TestThing\n⚙️ [runner]: exitcode '1': failure\n🏁  Job failed\ncontext canceled\n")
		if err := e.s.readStepFailed(e.ctx, f, "acme/app"); err != nil {
			t.Fatal(err)
		}
		st = history(t, e, 7)
		if st.MainRuns != 2 || st.MainRunsPassed != 2 || st.MainRunsUnverified != 1 {
			t.Errorf("after read: main = %d/%d, %d unverified, want 2/2 and 1", st.MainRunsPassed, st.MainRuns, st.MainRunsUnverified)
		}
	})

	t.Run("a cancel read as only stopped, or one that never started, is neither a failure nor unverified", func(t *testing.T) {
		e, _, f, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at, stopped_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'Stopped by a person', '', 'cancelled', ?, ?, ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha2', 'Stopped while waiting', '', 'cancelled', ?, NULL, ?),
			(?, 'acme/app', 3, 'ci.yml', 'push', 'main', 'sha3', 'One log read, one gone', '', 'cancelled', ?, ?, ?),
			(?, 'acme/app', 4, 'ci.yml', 'push', 'main', 'sha1', 'Stopped by a person', '', 'success', ?, ?, ?)`,
			f.ID, ts(100), ts(100), ts(99), f.ID, ts(90), ts(89), f.ID, ts(80), ts(80), ts(79), f.ID, ts(70), ts(70), ts(69))
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed) VALUES
			(?, 'acme/app', 101, 1, 'ci.yml', 'backend', 'push', 'main', 'sha1', '', 'cancelled', ?, ?, 0),
			(?, 'acme/app', 102, 1, 'ci.yml', 'browser', 'push', 'main', 'sha1', '', 'cancelled', ?, ?, 0),
			(?, 'acme/app', 103, 3, 'ci.yml', 'backend', 'push', 'main', 'sha3', '', 'cancelled', ?, ?, 0),
			(?, 'acme/app', 104, 3, 'ci.yml', 'browser', 'push', 'main', 'sha3', '', 'cancelled', ?, ?, -1)`,
			f.ID, ts(100), ts(99), f.ID, ts(100), ts(99), f.ID, ts(80), ts(79), f.ID, ts(80), ts(79))

		st := history(t, e, 7)
		// Run 4 passes sha1 after a run that was only stopped: a first attempt.
		if st.MainRuns != 1 || st.MainRunsPassed != 1 || st.FirstAttemptTotal != 1 || st.FirstAttemptPassed != 1 {
			t.Errorf("main = %d/%d first = %d/%d, want 1/1 and 1/1", st.MainRunsPassed, st.MainRuns, st.FirstAttemptPassed, st.FirstAttemptTotal)
		}
		// Run 3: one of its two cancelled jobs has no readable log, so
		// nothing says it didn't fail first.
		if st.MainRunsUnverified != 1 || st.FirstAttemptUnverified != 1 {
			t.Errorf("unverified main/first = %d/%d, want 1/1 (run 3 alone)", st.MainRunsUnverified, st.FirstAttemptUnverified)
		}
	})

	t.Run("a check read as failed-then-stopped proves the failure on a head first seen long before the window", func(t *testing.T) {
		e, _, f, now, exec := setup(t)
		ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at, stopped_at)
			VALUES (?, 'acme/app', 12, 'ci.yml', 'pull_request', 'refs/pull/12/merge', 'pr12', 'PR 12', '', 'cancelled', ?, ?, ?)`, f.ID, ts(4), ts(4), ts(3))
		exec(`INSERT INTO ci_heads(id, forge_id, repo, sha, state, seen_at, settled_at, manual_reruns)
			VALUES (50, ?, 'acme/app', 'pr12', 'failed', ?, ?, 0)`, f.ID, ts(20*24), ts(3))
		exec(`INSERT INTO ci_checks(head_id, name, state, description, updated_at)
			VALUES (50, 'ci / backend', 'failed', ?, ?)`, failedThenStopped, ts(3))

		st := history(t, e, 7)
		if st.FirstAttemptTotal != 1 || st.FirstAttemptPassed != 0 || st.FirstAttemptUnverified != 0 {
			t.Errorf("first-attempt = %d/%d, %d unverified, want 0/1 and 0", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptUnverified)
		}
	})
}

// A merge-line candidate's state is of its commit, not of a run there: the
// line stops every run still going when the candidate ends, dropped or
// failed. So neither state answers for a run's own job logs (5200.1).
func TestCIHistoryCandidateStateIsNoRunVerdict(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	e.setClock(now)
	p := e.project(e.admin, "Alpha", "kanban")
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Forges = cl
	if f, err = e.s.forgeByID(e.ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
	exec(`INSERT INTO server_settings(key, value) VALUES (?, 'main')`, ciDefaultBranchKey+strconv.FormatInt(f.ID, 10)+"|acme/app")
	ts := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).UnixMilli() }
	history := func() CIHistoryStats {
		t.Helper()
		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		return h.Now
	}
	exec(`INSERT INTO pull_requests(id, forge_id, repo, number, url, base_ref, state, created_at, updated_at) VALUES
		(300, ?, 'acme/app', 30, 'u30', 'main', 'open', 0, 0), (310, ?, 'acme/app', 31, 'u31', 'main', 'open', 0, 0)`, f.ID, f.ID)

	// Candidate 30: its run failed fast (the forge calls run and job
	// cancelled), and the line dropped it for a moved base before it polled
	// the failure and before the job's log was read.
	exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, created_at)
		VALUES (?, 'acme/app', 'main', 300, 'base1', '[]', 0, 'wp-queue/main/30-1', 'cand30', ?, ?)`, f.ID, stackCancelled, ts(10))
	exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at, stopped_at)
		VALUES (?, 'acme/app', 1, 'ci.yml', 'push', 'wp-queue/main/30-1', 'cand30', 'cand', '', 'cancelled', ?, ?, ?)`, f.ID, ts(10), ts(10), ts(9))
	exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed)
		VALUES (?, 'acme/app', 101, 1, 'ci.yml', 'backend', 'push', 'wp-queue/main/30-1', 'cand30', '', 'cancelled', ?, ?, NULL)`, f.ID, ts(10), ts(9))

	// Candidate 31 failed on its ci.yml run (2). Ending it, the line stopped
	// the two other runs still going at its commit: e2e.yml (3), whose log is
	// still to be read, and docs.yml (4), which hadn't started.
	exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, created_at)
		VALUES (?, 'acme/app', 'main', 310, 'base1', '[]', 0, 'wp-queue/main/31-1', 'cand31', ?, ?)`, f.ID, stackFailed, ts(8))
	exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at, stopped_at) VALUES
		(?, 'acme/app', 2, 'ci.yml', 'push', 'wp-queue/main/31-1', 'cand31', 'cand', '', 'failure', ?, ?, ?),
		(?, 'acme/app', 3, 'e2e.yml', 'push', 'wp-queue/main/31-1', 'cand31', 'cand', '', 'cancelled', ?, ?, ?),
		(?, 'acme/app', 4, 'docs.yml', 'push', 'wp-queue/main/31-1', 'cand31', 'cand', '', 'cancelled', ?, NULL, ?)`,
		f.ID, ts(8), ts(8), ts(7), f.ID, ts(8), ts(8), ts(7), f.ID, ts(8), ts(7))
	exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, step_failed) VALUES
		(?, 'acme/app', 102, 2, 'ci.yml', 'backend', 'push', 'wp-queue/main/31-1', 'cand31', '', 'failure', ?, ?, NULL),
		(?, 'acme/app', 103, 3, 'e2e.yml', 'browser', 'push', 'wp-queue/main/31-1', 'cand31', '', 'cancelled', ?, ?, NULL)`,
		f.ID, ts(8), ts(7), f.ID, ts(8), ts(7))

	// Before any log is read: only run 2 is a failure. Runs 1 and 3 wait for
	// their logs, whatever their candidates' states; run 4 never ran.
	st := history()
	if st.FirstAttemptTotal != 1 || st.FirstAttemptPassed != 0 || st.FirstAttemptUnverified != 2 {
		t.Errorf("unread: first-attempt = %d/%d, %d unverified, want 0/1 and 2", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptUnverified)
	}

	// The logs are read: the dropped candidate's job had failed first, the
	// failed candidate's other run was only stopped.
	a.setReply("GET /repos/acme/app/actions/runs?run_number=1&limit=1", map[string]any{"workflow_runs": []map[string]any{{"id": 9001, "index_in_repo": 1}}})
	a.setReply("GET /repos/acme/app/actions/runs/9001/jobs", []map[string]any{{"id": 71, "run_id": 9001, "name": "backend", "task_id": 101, "status": "cancelled"}})
	a.setReply("GET /repos/acme/app/actions/jobs/71/logs", "--- FAIL: TestThing\n⚙️ [runner]: exitcode '1': failure\n🏁  Job failed\ncontext canceled\n")
	a.setReply("GET /repos/acme/app/actions/runs?run_number=3&limit=1", map[string]any{"workflow_runs": []map[string]any{{"id": 9003, "index_in_repo": 3}}})
	a.setReply("GET /repos/acme/app/actions/runs/9003/jobs", []map[string]any{{"id": 73, "run_id": 9003, "name": "browser", "task_id": 103, "status": "cancelled"}})
	a.setReply("GET /repos/acme/app/actions/jobs/73/logs", "running tests\ncontext canceled\n")
	if err := e.s.readStepFailed(e.ctx, f, "acme/app"); err != nil {
		t.Fatal(err)
	}
	st = history()
	if st.FirstAttemptTotal != 2 || st.FirstAttemptPassed != 0 || st.FirstAttemptUnverified != 0 {
		t.Errorf("read: first-attempt = %d/%d, %d unverified, want 0/2 (runs 1 and 2) and 0", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptUnverified)
	}

	// Logs the forge no longer has: the candidate's failure is run 2's, which
	// failed by its own word, so it says nothing of run 3 that the line
	// stopped with it (c10849). The drop still says nothing of run 1.
	exec(`UPDATE ci_jobs SET step_failed = -1 WHERE task_id IN (101, 103)`)
	st = history()
	if st.FirstAttemptTotal != 1 || st.FirstAttemptPassed != 0 || st.FirstAttemptUnverified != 2 {
		t.Errorf("logs gone: first-attempt = %d/%d, %d unverified, want 0/1 (run 2) and 2 (runs 1 and 3)", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptUnverified)
	}

	// Run 2's own failure gone too (a fail-fast the forge calls cancelled,
	// its log gone): two runs at the commit could be the one that failed,
	// and nothing says which, so neither is called failed.
	exec(`UPDATE ci_runs SET status = 'cancelled' WHERE number = 2`)
	exec(`UPDATE ci_jobs SET status = 'cancelled', step_failed = -1 WHERE task_id = 102`)
	st = history()
	if st.FirstAttemptTotal != 0 || st.FirstAttemptUnverified != 3 {
		t.Errorf("two runs with no word of their own: first-attempt = %d/%d, %d unverified, want 0/0 and 3", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptUnverified)
	}

	// Alone at its commit with no word of its own, the candidate's failure
	// is that run's.
	exec(`DELETE FROM ci_runs WHERE number = 3`)
	exec(`DELETE FROM ci_jobs WHERE task_id = 103`)
	st = history()
	if st.FirstAttemptTotal != 1 || st.FirstAttemptPassed != 0 || st.FirstAttemptUnverified != 1 {
		t.Errorf("one run with no word of its own: first-attempt = %d/%d, %d unverified, want 0/1 (run 2) and 1 (run 1)", st.FirstAttemptPassed, st.FirstAttemptTotal, st.FirstAttemptUnverified)
	}
}

func TestCancelledRunFate(t *testing.T) {
	for _, c := range []struct {
		name                  string
		js                    *ciRunJobs
		started, commitFailed bool
		want                  int
	}{
		{"a job failed", &ciRunJobs{failed: true, cancelled: 2, onlyStopped: 1}, true, false, ciCancelFailed},
		{"a job failed, another unread", &ciRunJobs{failed: true, cancelled: 2, unread: 1}, true, false, ciCancelFailed},
		{"every cancelled job read as stopped", &ciRunJobs{cancelled: 2, onlyStopped: 2}, true, false, ciCancelStopped},
		{"read as stopped, though its commit failed", &ciRunJobs{cancelled: 2, onlyStopped: 2}, true, true, ciCancelStopped},
		{"one cancelled job unread", &ciRunJobs{cancelled: 2, onlyStopped: 1, unread: 1}, true, false, ciCancelUnverified},
		{"unread, though its commit failed", &ciRunJobs{cancelled: 1, unread: 1}, true, true, ciCancelUnverified},
		{"no start kept but a job ran unread", &ciRunJobs{cancelled: 1, unread: 1}, false, false, ciCancelUnverified},
		{"never started, no job kept", nil, false, false, ciCancelStopped},
		{"never started, though its commit failed", nil, false, true, ciCancelStopped},
		{"its commit failed, no job kept", nil, true, true, ciCancelFailed},
		{"its commit failed, its log gone", &ciRunJobs{cancelled: 2, onlyStopped: 1}, true, true, ciCancelFailed},
		{"its log gone", &ciRunJobs{cancelled: 2, onlyStopped: 1}, true, false, ciCancelUnverified},
		{"started, no job kept", nil, true, false, ciCancelUnverified},
		{"started, jobs kept, none cancelled", &ciRunJobs{}, true, false, ciCancelUnverified},
	} {
		if got := cancelledRunFate(c.js, c.started, c.commitFailed); got != c.want {
			t.Errorf("%s: fate = %d, want %d", c.name, got, c.want)
		}
	}
}

// Audit #5230.1 / c10772: a revert PR whose merged_at falls in a different
// bucket (or just before nowFrom/from) than its default-branch push run still
// counts as a revert in the bucket holding that push run; and a long-lived PR
// head with manual_reruns seen before the lookback window still disqualifies a
// first-attempt pass.
func TestCIHistoryHealthRatesAudit5230(t *testing.T) {
	setup := func(t *testing.T, now time.Time) (*env, *Forge, func(string, ...any)) {
		t.Helper()
		e := newEnv(t)
		e.setClock(now)
		p := e.project(e.admin, "Alpha", "kanban")
		f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("f"), BaseURL: ptr("http://forge.test"), Token: ptr("t")})
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
		exec(`INSERT INTO server_settings(key, value) VALUES (?, 'main')`, ciDefaultBranchKey+strconv.FormatInt(f.ID, 10)+"|acme/app")
		return e, f, exec
	}

	t.Run("revert PR merged on previous UTC day still marks next day's push run", func(t *testing.T) {
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e, f, exec := setup(t, now)
		mergedAt := time.Date(2026, 11, 8, 23, 59, 59, 0, time.UTC)
		runAt := time.Date(2026, 11, 9, 0, 0, 1, 0, time.UTC)

		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, state, merge_sha, opened_at, merged_at, created_at, updated_at)
			VALUES (?, 'acme/app', 10, 'u10', 'Revert "Add feature"', 'main', 'merged', 'sha1', ?, ?, ?, ?)`,
			f.ID, mergedAt.Add(-time.Hour).UnixMilli(), mergedAt.UnixMilli(), mergedAt.Add(-time.Hour).UnixMilli(), mergedAt.UnixMilli())
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha1', 'Restore baseline', '', 'success', ?)`,
			f.ID, runAt.UnixMilli())

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainLandings != 1 || h.Now.Reverts != 1 || h.Now.RevertRepair != 1 {
			t.Errorf("Now: landings=%d reverts=%d revert_repair=%d, want 1/1/1", h.Now.MainLandings, h.Now.Reverts, h.Now.RevertRepair)
		}
		var day8, day9 *CIHistoryStats
		for i := range h.Points {
			switch h.Points[i].At.Format("2006-01-02") {
			case "2026-11-08":
				day8 = &h.Points[i].CIHistoryStats
			case "2026-11-09":
				day9 = &h.Points[i].CIHistoryStats
			}
		}
		if day8 == nil || day9 == nil {
			t.Fatalf("missing day buckets: %+v", h.Points)
		}
		if day8.Merges != 1 || day8.MainLandings != 0 || day8.Reverts != 0 {
			t.Errorf("2026-11-08: merges=%d landings=%d reverts=%d, want 1/0/0", day8.Merges, day8.MainLandings, day8.Reverts)
		}
		if day9.MainLandings != 1 || day9.Reverts != 1 || day9.RevertRepair != 1 || day9.RevertRepairRate == nil || *day9.RevertRepairRate != 1.0 {
			t.Errorf("2026-11-09: landings=%d reverts=%d revert_repair=%d rate=%v, want 1/1/1 and 1.0",
				day9.MainLandings, day9.Reverts, day9.RevertRepair, day9.RevertRepairRate)
		}
	})

	t.Run("revert PR merged just before nowFrom or from still marks its push run", func(t *testing.T) {
		now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		nowFrom := now.Add(-7 * 24 * time.Hour)
		beforeFrom := now.Add(-14 * 24 * time.Hour)
		e, f, exec := setup(t, now)

		// Straddles nowFrom: merged 1s before nowFrom, push run 1s after nowFrom.
		m1 := nowFrom.Add(-time.Second)
		r1 := nowFrom.Add(time.Second)
		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, state, merge_sha, opened_at, merged_at, created_at, updated_at)
			VALUES (?, 'acme/app', 11, 'u11', 'Revert "Break now"', 'main', 'merged', 'sha-now', ?, ?, ?, ?)`,
			f.ID, m1.Add(-time.Hour).UnixMilli(), m1.UnixMilli(), m1.Add(-time.Hour).UnixMilli(), m1.UnixMilli())
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 1, 'ci.yml', 'push', 'main', 'sha-now', 'Restore baseline', '', 'success', ?)`,
			f.ID, r1.UnixMilli())

		// Straddles from (= beforeFrom for Days=7): merged 1s before from, push run 1s after from.
		m2 := beforeFrom.Add(-time.Second)
		r2 := beforeFrom.Add(time.Second)
		exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, state, merge_sha, opened_at, merged_at, created_at, updated_at)
			VALUES (?, 'acme/app', 12, 'u12', 'Revert "Break before"', 'main', 'merged', 'sha-before', ?, ?, ?, ?)`,
			f.ID, m2.Add(-time.Hour).UnixMilli(), m2.UnixMilli(), m2.Add(-time.Hour).UnixMilli(), m2.UnixMilli())
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'sha-before', 'Restore older', '', 'success', ?)`,
			f.ID, r2.UnixMilli())

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.MainLandings != 1 || h.Now.Reverts != 1 {
			t.Errorf("Now: landings=%d reverts=%d, want 1/1", h.Now.MainLandings, h.Now.Reverts)
		}
		if h.Before.MainLandings != 1 || h.Before.Reverts != 1 {
			t.Errorf("Before: landings=%d reverts=%d, want 1/1", h.Before.MainLandings, h.Before.Reverts)
		}
	})

	t.Run("long-lived PR head with manual_reruns seen before lookback disqualifies first-attempt pass", func(t *testing.T) {
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		e, f, exec := setup(t, now)
		oldSeen := now.Add(-45 * 24 * time.Hour).UnixMilli()
		runAt := now.Add(-2 * time.Hour).UnixMilli()

		exec(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, checked_at, manual_reruns)
			VALUES (?, 'acme/app', 'oldsha', 'passed', ?, ?, 1)`, f.ID, oldSeen, runAt)
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at)
			VALUES (?, 'acme/app', 1, 'ci.yml', 'pull_request', 'feature', 'oldsha', 'Long lived PR', '', 'success', ?)`,
			f.ID, runAt)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 1 || h.Now.FirstAttemptPassed != 0 {
			t.Errorf("Now first-attempt = %d/%d, want 0/1", h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal)
		}
	})
}

// Audit #5244.1: CIHistory must never scan unbounded growing tables (ci_heads,
// ci_checks, queue_stacks, ci_coverage). Auxiliary lookups must be scoped to
// the window's ci_runs SHAs via indexes while still matching long-lived PR
// heads/stacks whose seen_at/created_at predates the lookback window.
func TestCIHistoryHealthRatesAudit5244(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	e := newEnv(t)
	e.setClock(now)
	p := e.project(e.admin, "Alpha", "kanban")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("f"), BaseURL: ptr("http://forge.test"), Token: ptr("t")})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
	exec(`INSERT INTO server_settings(key, value) VALUES (?, 'main')`, ciDefaultBranchKey+strconv.FormatInt(f.ID, 10)+"|acme/app")

	// Seed a PR for queue_stacks FK and 200 historical rows in ci_heads,
	// ci_checks, queue_stacks, and ci_coverage far outside the 7-day window.
	oldAt := now.Add(-120 * 24 * time.Hour).UnixMilli()
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, title, base_ref, state, opened_at, created_at, updated_at)
		VALUES (?, 'acme/app', 1, 'u1', 'Old PR', 'main', 'open', ?, ?, ?)`, f.ID, oldAt, oldAt, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	prID, _ := res.LastInsertId()

	for i := 0; i < 200; i++ {
		sha := "oldsha-" + strconv.Itoa(i)
		r, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, checked_at, manual_reruns)
			VALUES (?, 'acme/app', ?, 'passed', ?, ?, 2)`, f.ID, sha, oldAt, oldAt)
		if err != nil {
			t.Fatal(err)
		}
		hid, _ := r.LastInsertId()
		exec(`INSERT INTO ci_checks(head_id, name, state, description, updated_at)
			VALUES (?, 'ci / backend', 'failed', ?, ?)`, hid, failedThenStopped, oldAt)
		exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, reran, created_at, ended_at)
			VALUES (?, 'acme/app', 'main', ?, 'base0', '[]', 0, ?, ?, ?, 1, ?, ?)`,
			f.ID, prID, "wp-queue/main/old-"+strconv.Itoa(i), sha, stackFailed, oldAt, oldAt)
		if i < 50 {
			exec(`INSERT INTO ci_coverage(forge_id, repo, sha, ref, event, on_default, shards, complete, stmts, covered, updated_at)
				VALUES (?, 'acme/app', ?, 'main', 'push', 1, 1, 1, 10, 8, ?)`, f.ID, sha, oldAt+int64(i))
		}
	}
	exec(`ANALYZE`)

	plan := func(t *testing.T, query string, args ...any) string {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n")
	}

	t.Run("query plans use indexes and never full-scan auxiliary tables", func(t *testing.T) {
		checks := []struct {
			name      string
			query     string
			args      []any
			wantIndex string
			forbid    string
		}{
			{
				name:      "ci_heads by window SHAs",
				query:     ciHistoryHeadsBySHASQL(2),
				args:      []any{"win-sha-1", "win-sha-2"},
				wantIndex: "ci_heads_sha",
				forbid:    "SCAN ci_heads",
			},
			{
				name:      "ci_checks by cancelled head_ids",
				query:     ciHistorySelfStoppedChecksSQL(2),
				args:      []any{int64(1), int64(2), failedThenStopped},
				wantIndex: "SEARCH ci_checks USING",
				forbid:    "SCAN ci_checks",
			},
			{
				name:      "queue_stacks by window SHAs",
				query:     ciHistoryStacksBySHASQL(2),
				args:      []any{"win-sha-1", "win-sha-2", stackFailed},
				wantIndex: "queue_stacks_commit",
				forbid:    "SCAN queue_stacks",
			},
			{
				name:      "ci_coverage lazy default fallback",
				query:     ciHistoryCoverageDefaultSQL,
				args:      []any{f.ID, "acme/app"},
				wantIndex: "ci_coverage_updated",
				forbid:    "SCAN ci_coverage",
			},
		}
		for _, tc := range checks {
			p := plan(t, tc.query, tc.args...)
			if !strings.Contains(p, tc.wantIndex) {
				t.Errorf("%s: expected %q in plan:\n%s", tc.name, tc.wantIndex, p)
			}
			if strings.Contains(p, tc.forbid) {
				t.Errorf("%s: forbidden %q in plan:\n%s", tc.name, tc.forbid, p)
			}
		}
	})

	t.Run("long-lived PR head, self-stopped check, and failed stack still match window runs", func(t *testing.T) {
		runAt := now.Add(-2 * time.Hour).UnixMilli()
		// Reuse three of the 120-day-old SHAs in current-window ci_runs:
		// 1) oldsha-0 passed on a PR run, but its 120-day-old ci_heads row has manual_reruns=2 -> not first-attempt pass.
		// 2) oldsha-1 cancelled on a main push with no ci_jobs, proven failed by its 120-day-old ci_checks failedThenStopped -> red main run, not unverified.
		// 3) fresh-sha passed cleanly with no aux rows -> first-attempt pass and green main run.
		exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at) VALUES
			(?, 'acme/app', 1, 'ci.yml', 'pull_request', 'feat', 'oldsha-0', 'Long-lived PR', '', 'success', ?, ?),
			(?, 'acme/app', 2, 'ci.yml', 'push', 'main', 'oldsha-1', 'Fail-fast main', '', 'cancelled', ?, ?),
			(?, 'acme/app', 3, 'ci.yml', 'push', 'main', 'fresh-sha', 'Clean main', '', 'success', ?, ?)`,
			f.ID, runAt, runAt,
			f.ID, runAt+1000, runAt+1000,
			f.ID, runAt+2000, runAt+2000)

		h, err := e.s.CIHistory(e.ctx, e.admin, CIHistoryInput{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if h.Now.FirstAttemptTotal != 3 || h.Now.FirstAttemptPassed != 1 || h.Now.FirstAttemptUnverified != 0 {
			t.Errorf("Now first-attempt = %d/%d (%d unverified), want 1/3 (0 unverified)",
				h.Now.FirstAttemptPassed, h.Now.FirstAttemptTotal, h.Now.FirstAttemptUnverified)
		}
		if h.Now.MainRuns != 2 || h.Now.MainRunsPassed != 1 || h.Now.MainRunsUnverified != 0 {
			t.Errorf("Now main = %d/%d (%d unverified), want 1/2 (0 unverified)",
				h.Now.MainRunsPassed, h.Now.MainRuns, h.Now.MainRunsUnverified)
		}
	})
}
