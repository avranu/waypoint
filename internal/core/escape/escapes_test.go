package escape

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/kernel/kerneltest"
	"git.jmann.me/claude/waypoint/internal/core/project"
	"git.jmann.me/claude/waypoint/internal/core/users"
)

type testIssue struct {
	id     int64
	number int64
	key    string
}

type rig struct {
	*kerneltest.Env
	users    *users.Store
	projects *project.Store
	projSvc  *project.Service
	svc      *Service
	admin    *kernel.Actor
	forge    int64
	proj     *project.Project
	places   map[string][]MachinePlace
	nextNum  map[int64]int64
}

func newRig(t *testing.T) *rig {
	t.Helper()
	e := kerneltest.New(t)
	ust := users.NewStore(e.K, users.Options{}, users.Hooks{})
	pst := project.NewStore(e.K, ust, project.Hooks{})
	psvc := project.New(pst)
	r := &rig{
		Env:      e,
		users:    ust,
		projects: pst,
		projSvc:  psvc,
		admin:    e.User("admin", true),
		places:   map[string][]MachinePlace{},
		nextNum:  map[int64]int64{},
	}
	r.svc = New(e.K, pst, psvc, Hooks{
		MachinePlaces: func(_ context.Context, _ int64, machine string) ([]MachinePlace, error) {
			return r.places[strings.ToLower(machine)], nil
		},
	})
	r.proj = r.createProject(t, r.admin, "Alpha", "ALPHA")
	res, err := e.K.DB.W.ExecContext(e.Ctx, `INSERT INTO forges(kind, name, base_url, token, created_at) VALUES ('forgejo','F','http://f.test','x',1)`)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	r.forge = id
	return r
}

func (r *rig) createProject(t *testing.T, actor *kernel.Actor, name, key string) *project.Project {
	t.Helper()
	p, err := r.projSvc.CreateProject(r.Ctx, actor, project.Input{
		Name: kernel.Ptr(name),
		Key:  kernel.Ptr(key),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (r *rig) insertIssue(t *testing.T, p *project.Project, reporter *kernel.Actor, title, kind string) testIssue {
	t.Helper()
	var statusID int64
	if err := r.K.DB.R.QueryRowContext(r.Ctx, `SELECT id FROM statuses WHERE project_id = ? ORDER BY position LIMIT 1`, p.ID).Scan(&statusID); err != nil {
		t.Fatal(err)
	}
	r.nextNum[p.ID]++
	num := r.nextNum[p.ID]
	now := r.K.NowMS()
	res, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO issues(project_id, number, type, title, status_id, reporter_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, p.ID, num, kind, title, statusID, reporter.ID(), now, now)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return testIssue{id: id, number: num, key: p.Key + "-" + strconv.FormatInt(num, 10)}
}

// mergedPR adds a merged pull request, returning its id.
func (r *rig) mergedPR(t *testing.T, n int, at time.Time, merge string) int64 {
	t.Helper()
	res, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, state, merge_sha, merged_at, created_at, updated_at)
		VALUES (?, 'o/r', ?, ?, 'merged', ?, ?, ?, ?)`, r.forge, n, "http://f.test/o/r/pulls/"+strconv.Itoa(n), merge, at.UnixMilli(), at.UnixMilli(), at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (r *rig) bug(t *testing.T, title string, pr int) testIssue {
	t.Helper()
	i := r.insertIssue(t, r.proj, r.admin, title, "bug")
	if pr > 0 {
		r.link(t, i.id, pr)
	}
	return i
}

func (r *rig) link(t *testing.T, issue int64, pr int) {
	t.Helper()
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		VALUES (?, 'forgejo', 'pull', ?, 'o/r', ?, 't', 'merged', 1)`, issue, "http://f.test/o/r/pulls/"+strconv.Itoa(pr), pr); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) record(t *testing.T, pr int64, intro FixIntroducerInput, method string) {
	t.Helper()
	in := FixTraceInput{PR: pr, Machine: "m", Commit: "placed", Method: method, Lines: intro.Lines, Files: []FixFileInput{{Path: "internal/core/forge.go", Lines: 2}}}
	if intro.Merge != "" {
		in.Introducers = []FixIntroducerInput{intro}
	}
	if err := r.svc.RecordFixTrace(r.Ctx, r.admin, in); err != nil {
		t.Fatal(err)
	}
}

func TestEscapesDueOnlyListsBugLinkedMergedFixes(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	bugPR := r.mergedPR(t, 1, now, "aaa")
	r.mergedPR(t, 2, now, "bbb")
	r.bug(t, "broken", 1)
	task := r.insertIssue(t, r.proj, r.admin, "Fix the wording", "task")
	r.link(t, task.id, 2)

	due, err := r.svc.EscapesDue(r.Ctx, r.admin, "", "o/r", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].PR != bugPR || due[0].Merge != "aaa" {
		t.Fatalf("due = %+v", due)
	}
	r.record(t, bugPR, FixIntroducerInput{}, "none")
	if due, err = r.svc.EscapesDue(r.Ctx, r.admin, "", "o/r", 0); err != nil || len(due) != 0 {
		t.Fatalf("after the trace: %+v %v", due, err)
	}
}

// mergedPRForRepo adds a merged pull request for repo, returning its id.
func (r *rig) mergedPRForRepo(t *testing.T, repo string, n int, at time.Time, merge string) int64 {
	t.Helper()
	res, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, state, merge_sha, merged_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'merged', ?, ?, ?, ?)`, r.forge, repo, n, "http://f.test/"+repo+"/pulls/"+strconv.Itoa(n), merge, at.UnixMilli(), at.UnixMilli(), at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (r *rig) linkRepo(t *testing.T, issue int64, repo string, pr int) {
	t.Helper()
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		VALUES (?, 'forgejo', 'pull', ?, ?, ?, 't', 'merged', 1)`, issue, "http://f.test/"+repo+"/pulls/"+strconv.Itoa(pr), repo, pr); err != nil {
		t.Fatal(err)
	}
}

type queryCounter struct {
	dueQueries atomic.Int64
	substr     string
}

type countingConnector struct {
	dsn    string
	driver driver.Driver
	count  *queryCounter
}

func (c *countingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: conn, count: c.count}, nil
}

func (c *countingConnector) Driver() driver.Driver { return c.driver }

type countingConn struct {
	driver.Conn
	count *queryCounter
}

func (c *countingConn) record(q string) {
	if c.count.substr == "" || strings.Contains(q, c.count.substr) {
		c.count.dueQueries.Add(1)
	}
}

func (c *countingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.record(query)
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *countingConn) Prepare(query string) (driver.Stmt, error) {
	c.record(query)
	return c.Conn.Prepare(query)
}

func (c *countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.record(query)
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

// attachReadQueryCounter wraps r.K.DB.R to count read queries containing substr.
func (r *rig) attachReadQueryCounter(t *testing.T, substr string) *queryCounter {
	t.Helper()
	var seq int
	var name, dbPath string
	rows, err := r.K.DB.R.QueryContext(r.Ctx, `PRAGMA database_list`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		if err := rows.Scan(&seq, &name, &dbPath); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		if name == "main" {
			break
		}
	}
	_ = rows.Close()
	if dbPath == "" {
		t.Fatal("main database has no file path")
	}
	probe, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	drv := probe.Driver()
	_ = probe.Close()

	orig := r.K.DB.R
	qc := &queryCounter{substr: substr}
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(dbPath)
	wrapped := sql.OpenDB(&countingConnector{
		dsn:    "file:" + esc + "?mode=ro&_pragma=busy_timeout(10000)",
		driver: drv,
		count:  qc,
	})
	wrapped.SetMaxOpenConns(1)
	r.K.DB.R = wrapped
	t.Cleanup(func() {
		r.K.DB.R = orig
		_ = wrapped.Close()
	})
	// Ensure countingConn satisfies io.Closer indirectly via embedded driver.Conn.
	var _ io.Closer = (*countingConn)(nil)
	return qc
}

func TestEscapesDueFiltersByMachinePlace(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	bugPR := r.mergedPR(t, 1, now, "aaa")
	r.bug(t, "broken", 1)
	r.places["other-box"] = []MachinePlace{
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: "/work/other"},
	}
	r.places["my-box"] = []MachinePlace{
		{ProjectID: r.proj.ID, Repo: "", Dir: "/work/legacy"},
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: "/work/alpha"},
	}

	due, err := r.svc.EscapesDue(r.Ctx, r.admin, "MY-BOX", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].PR != bugPR || due[0].Dir != "/work/alpha" || len(due[0].Dirs) != 0 {
		t.Fatalf("due = %+v", due)
	}
}

func TestEscapesDueDeduplicatesPlacesAndPreservesDirs(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	bugPR := r.mergedPR(t, 1, now, "aaa")
	r.bug(t, "broken", 1)

	places := []MachinePlace{
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: ""},
		{ProjectID: r.proj.ID, Repo: "O/R", Dir: "/work/primary"},
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: "/work/wt-2"},
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: "/work/wt-2"},
	}
	wantDirs := []string{"/work/wt-2"}
	for i := 3; i <= 16; i++ {
		dir := "/work/wt-" + strconv.Itoa(i)
		repo := "o/r"
		if i%2 == 0 {
			repo = "O/R"
		}
		places = append(places, MachinePlace{ProjectID: r.proj.ID, Repo: repo, Dir: dir})
		wantDirs = append(wantDirs, dir)
	}
	r.places["my-box"] = places

	qc := r.attachReadQueryCounter(t, "ROW_NUMBER() OVER (PARTITION BY lower(repo)")
	due, err := r.svc.EscapesDue(r.Ctx, r.admin, "MY-BOX", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := qc.dueQueries.Load(); got != 1 {
		t.Fatalf("escapesDueIn executed %d times for 16 duplicate (project, repo) places; want 1", got)
	}
	if len(due) != 1 || due[0].PR != bugPR {
		t.Fatalf("due = %+v", due)
	}
	if due[0].Dir != "/work/primary" {
		t.Fatalf("due[0].Dir = %q, want /work/primary (dirs=%v)", due[0].Dir, due[0].Dirs)
	}
	if !slices.Equal(due[0].Dirs, wantDirs) {
		t.Fatalf("due[0].Dirs = %v, want %v", due[0].Dirs, wantDirs)
	}
}

func TestEscapesDueStopsAtLimit(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	for i, repo := range []string{"o/a", "o/b", "o/c"} {
		r.mergedPRForRepo(t, repo, i+1, now, "m"+strconv.Itoa(i+1))
		bug := r.insertIssue(t, r.proj, r.admin, "bug "+repo, "bug")
		r.linkRepo(t, bug.id, repo, i+1)
		r.places["my-box"] = append(r.places["my-box"], MachinePlace{
			ProjectID: r.proj.ID,
			Repo:      repo,
			Dir:       "/work/" + repo,
		})
	}

	qc := r.attachReadQueryCounter(t, "ROW_NUMBER() OVER (PARTITION BY lower(repo)")
	due, err := r.svc.EscapesDue(r.Ctx, r.admin, "MY-BOX", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 {
		t.Fatalf("len(due) = %d, want 1", len(due))
	}
	if got := qc.dueQueries.Load(); got != 1 {
		t.Fatalf("escapesDueIn executed %d times with limit=1; want 1", got)
	}
}

func TestEscapeLedgerNumbers(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	day := 24 * time.Hour
	r.mergedPR(t, 1, now.Add(-20*day), "m1")
	fix := r.mergedPR(t, 2, now.Add(-10*day), "m2")
	fix2 := r.mergedPR(t, 3, now.Add(-day), "m3")
	first := r.bug(t, "first", 2)
	r.bug(t, "second, found by grok review", 3)

	r.record(t, fix, FixIntroducerInput{Merge: "m1", PR: 1, Lines: 4, Share: 1, At: now.Add(-20 * day).UnixMilli()}, "szz")
	r.record(t, fix2, FixIntroducerInput{Merge: "m2", Lines: 1, Share: 0.8, At: now.Add(-10 * day).UnixMilli()}, "szz")

	st, err := r.svc.EscapeSummary(r.Ctx, r.admin, EscapeQuery{Project: r.proj.Key, Days: 90})
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 2 || st.Traced != 2 || st.Confident != 2 {
		t.Fatalf("stats = %+v", st)
	}
	if st.MedianDays == nil || *st.MedianDays < 9 || *st.MedianDays > 10 {
		t.Fatalf("median = %v", st.MedianDays)
	}
	if len(st.Tags) != 1 || st.Tags[0].Name != "forge" || st.Tags[0].Count != 2 {
		t.Fatalf("tags = %+v", st.Tags)
	}
	if st.FixOfFix != 1 || len(st.Chains) != 1 || len(st.Chains[0]) != 2 || !strings.HasSuffix(st.Chains[0][0], "-"+kernel.Itoa64(first.number)) {
		t.Fatalf("chains = %d %+v", st.FixOfFix, st.Chains)
	}
	if len(st.Detectors) != 1 || st.Detectors[0].Name != "person" {
		t.Fatalf("detectors = %+v", st.Detectors)
	}
	if len(st.Weeks) == 0 {
		t.Fatal("no weeks")
	}

	files, err := r.svc.EscapeFilesFor(r.Ctx, r.admin, "O/R")
	if err != nil {
		t.Fatal(err)
	}
	if files.Total != 2 || len(files.Files) != 1 || files.Files[0].Escapes != 2 {
		t.Fatalf("files = %+v", files)
	}

	shown, err := r.svc.EscapeList(r.Ctx, r.admin, EscapeQuery{Key: first.key})
	if err != nil || len(shown) != 1 || len(shown[0].Introducers) != 1 || shown[0].Introducers[0].Number != 1 {
		t.Fatalf("show = %+v %v", shown, err)
	}
}

func TestEscapeLateLinkAndContextConfidence(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	day := 24 * time.Hour
	fix := r.mergedPR(t, 2, now.Add(-day), "m2")
	r.bug(t, "linked first", 2)
	r.record(t, fix, FixIntroducerInput{Merge: "m1", Lines: 2, Share: 1, At: now.Add(-3 * day).UnixMilli()}, "context")

	late := r.bug(t, "linked after the trace", 0)
	r.link(t, late.id, 2)
	if _, err := r.svc.EscapesDue(r.Ctx, r.admin, "", "o/r", 0); err != nil {
		t.Fatal(err)
	}
	list, err := r.svc.EscapeList(r.Ctx, r.admin, EscapeQuery{Project: r.proj.Key})
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v %v", list, err)
	}
	for _, row := range list {
		if row.Confidence != contextWeight {
			t.Fatalf("confidence of %s = %v", row.Key, row.Confidence)
		}
	}
	st, err := r.svc.EscapeSummary(r.Ctx, r.admin, EscapeQuery{Project: r.proj.Key})
	if err != nil || st.Confident != 0 || st.MedianDays != nil || st.MedianAllDays == nil {
		t.Fatalf("stats = %+v %v", st, err)
	}
}

func TestEscapesHideOtherProjects(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	fix := r.mergedPR(t, 2, now, "m2")
	r.bug(t, "private bug", 2)
	r.record(t, fix, FixIntroducerInput{}, "none")

	zed := r.User("zed", false)
	st, err := r.svc.EscapeSummary(r.Ctx, zed, EscapeQuery{})
	if err != nil || st.Total != 0 {
		t.Fatalf("stats = %+v %v", st, err)
	}
	if err := r.svc.RecordFixTrace(r.Ctx, zed, FixTraceInput{PR: fix, Method: "none"}); err == nil {
		t.Fatal("an outsider recorded a trace")
	}
}

// A fix the runner couldn't place (a squash whose merge commit the forge
// hadn't reported) comes back once the merge commit is known, and the
// corrected trace reaches the escape already made.
func TestEscapeUnplacedFixIsTracedAgainWhenTheMergeIsKnown(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	fix := r.mergedPR(t, 2, now, "")
	bug := r.bug(t, "squashed", 2)
	unplaced := FixTraceInput{PR: fix, Method: "none", Note: "the head isn't on the base branch"}
	if err := r.svc.RecordFixTrace(r.Ctx, r.admin, unplaced); err != nil {
		t.Fatal(err)
	}
	if due, err := r.svc.EscapesDue(r.Ctx, r.admin, "", "o/r", 0); err != nil || len(due) != 0 {
		t.Fatalf("with the same merge commit: %+v %v", due, err)
	}
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `UPDATE pull_requests SET merge_sha = 'squash' WHERE id = ?`, fix); err != nil {
		t.Fatal(err)
	}
	due, err := r.svc.EscapesDue(r.Ctx, r.admin, "", "o/r", 0)
	if err != nil || len(due) != 1 || due[0].Merge != "squash" {
		t.Fatalf("once the merge commit is known: %+v %v", due, err)
	}
	st, err := r.svc.EscapeSummary(r.Ctx, r.admin, EscapeQuery{Project: r.proj.Key})
	if err != nil || st.Pending != 1 {
		t.Fatalf("pending = %+v %v", st, err)
	}
	in := FixTraceInput{PR: fix, TriedMerge: "squash", Commit: "squash", Method: "szz", Lines: 1,
		Introducers: []FixIntroducerInput{{Merge: "m1", Lines: 1, Share: 1, At: now.Add(-48 * time.Hour).UnixMilli()}}}
	if err := r.svc.RecordFixTrace(r.Ctx, r.admin, in); err != nil {
		t.Fatal(err)
	}
	list, err := r.svc.EscapeList(r.Ctx, r.admin, EscapeQuery{Key: bug.key})
	if err != nil || len(list) != 1 || list[0].IntroMerge != "m1" || list[0].Confidence != 1 {
		t.Fatalf("after the corrected trace: %+v %v", list, err)
	}
}

// A fix with no code files says nothing about any file, so it can't be what
// tips a repo over to the ledger.
func TestEscapeFilesTotalNeedsFiles(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	empty := r.mergedPR(t, 2, now, "m2")
	r.bug(t, "tests only", 2)
	if err := r.svc.RecordFixTrace(r.Ctx, r.admin, FixTraceInput{PR: empty, Commit: "m2", Method: "none", Note: "the fix changes only tests or docs"}); err != nil {
		t.Fatal(err)
	}
	withFile := r.mergedPR(t, 3, now, "m3")
	r.bug(t, "code", 3)
	r.record(t, withFile, FixIntroducerInput{}, "none")
	got, err := r.svc.EscapeFilesFor(r.Ctx, r.admin, "o/r")
	if err != nil || got.Total != 1 {
		t.Fatalf("files = %+v %v", got, err)
	}
}

// One fix, two bugs filed apart: a change between the two filings can only
// have caused the later bug.
func TestEscapeIntroducerMustPredateEachBug(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	day := 24 * time.Hour
	fix := r.mergedPR(t, 2, now, "m2")
	early := r.bug(t, "early", 2)
	late := r.bug(t, "late", 2)
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `UPDATE issues SET created_at = ? WHERE id = ?`, now.Add(-10*day).UnixMilli(), early.id); err != nil {
		t.Fatal(err)
	}
	r.record(t, fix, FixIntroducerInput{Merge: "between", Lines: 1, Share: 1, At: now.Add(-5 * day).UnixMilli()}, "szz")
	for key, want := range map[string]string{early.key: "", late.key: "between"} {
		list, err := r.svc.EscapeList(r.Ctx, r.admin, EscapeQuery{Key: key})
		if err != nil || len(list) != 1 || list[0].IntroMerge != want {
			t.Fatalf("%s: %+v %v", key, list, err)
		}
	}
}

// A trace becomes the ledger of every project with a bug on the fix, so an
// editor of only one of them can neither be asked for it nor upload it.
func TestEscapeTraceNeedsEveryLinkedProject(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	fix := r.mergedPR(t, 2, now, "m2")
	r.bug(t, "in alpha", 2)
	other := r.createProject(t, r.admin, "Beta", "BETA")
	b := r.insertIssue(t, other, r.admin, "in beta", "bug")
	r.link(t, b.id, 2)
	ed := r.User("ed", false)
	if err := r.projSvc.SetMember(r.Ctx, r.admin, r.proj.Key, "ed", "editor"); err != nil {
		t.Fatal(err)
	}
	if due, err := r.svc.EscapesDue(r.Ctx, ed, "", "o/r", 0); err != nil || len(due) != 0 {
		t.Fatalf("due = %+v %v", due, err)
	}
	if err := r.svc.RecordFixTrace(r.Ctx, ed, FixTraceInput{PR: fix, Method: "none"}); err == nil {
		t.Fatal("an editor of one project wrote the other's ledger")
	}
	if due, err := r.svc.EscapesDue(r.Ctx, r.admin, "", "o/r", 0); err != nil || len(due) != 1 {
		t.Fatalf("admin due = %+v %v", due, err)
	}
}

// A fix closing several bugs is one fix of a fix, not several.
func TestEscapeFixOfFixCountsPullRequests(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	day := 24 * time.Hour
	first := r.mergedPR(t, 1, now.Add(-20*day), "m1")
	r.bug(t, "first", 1)
	second := r.mergedPR(t, 2, now.Add(-day), "m2")
	for _, title := range []string{"a", "b", "c"} {
		r.bug(t, title, 2)
	}
	r.record(t, first, FixIntroducerInput{}, "none")
	r.record(t, second, FixIntroducerInput{Merge: "m1", PR: 1, Lines: 1, Share: 1, At: now.Add(-20 * day).UnixMilli()}, "szz")
	st, err := r.svc.EscapeSummary(r.Ctx, r.admin, EscapeQuery{Project: r.proj.Key})
	if err != nil || st.FixOfFix != 1 || len(st.Chains) != 1 {
		t.Fatalf("fix of fix = %+v %v", st, err)
	}
}

func TestClassifyFinding(t *testing.T) {
	cases := []struct {
		name            string
		f               findingFacts
		stage, detector string
	}{
		{"audit label", findingFacts{labels: []string{"audit"}, textAgent: "grok"}, foundAudit, "audit"},
		{"flaky", findingFacts{labels: []string{"flaky"}, textAgent: "waypoint"}, foundPRCI, "ci_flake"},
		{"ci fault", findingFacts{labels: []string{"ci"}, textAgent: "waypoint"}, foundPRCI, "ci_fault"},
		{"ci label by a person isn't a fault", findingFacts{labels: []string{"ci"}}, foundPerson, "person"},
		{"automation", findingFacts{automation: "Watch logs", textAgent: "x", description: "seen in the server log"}, foundProdLog, "automation:Watch logs"},
		{"forge stranger", findingFacts{outside: true, textAgent: "forge"}, foundPerson, "forge"},
		{"person", findingFacts{title: "CodeRabbit is wrong"}, foundPerson, "person"},
		{"agent prod log", findingFacts{textAgent: "claude", description: "WARN forge sync failed"}, foundProdLog, "agent"},
		{"agent review", findingFacts{textAgent: "claude", title: "Grok found a nil deref"}, foundReview, "agent"},
		{"agent main ci", findingFacts{textAgent: "claude", title: "This broke main"}, foundMainCI, "agent"},
		{"words alone never say pr ci", findingFacts{textAgent: "claude", title: "PR CI failed"}, foundUse, "agent"},
		{"lowercase warn is a word", findingFacts{textAgent: "claude", title: "warn users"}, foundUse, "agent"},
		{"waypoint filer", findingFacts{textAgent: "waypoint", title: "Stuck"}, foundUse, "waypoint"},
	}
	for _, c := range cases {
		if s, d := classifyFinding(c.f); s != c.stage || d != c.detector {
			t.Errorf("%s: got %s/%s, want %s/%s", c.name, s, d, c.stage, c.detector)
		}
	}
}

func TestEscapeTags(t *testing.T) {
	got := escapeTags([]FixFileInput{{Path: "internal/db/migrations/1.sql"}, {Path: "cmd/wp/x.go"}, {Path: ".forgejo/workflows/ci.yml"}, {Path: "web/src/a.ts"}, {Path: "internal/forge/f.go"}})
	if strings.Join(got, ",") != "ci,cli,forge,migration,web" {
		t.Fatalf("tags = %v", got)
	}
}
