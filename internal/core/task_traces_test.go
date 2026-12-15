package core

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func (e *uaEnv) trace(key, session string, seq int, started int64, calls int64, ended string) UsageTrace {
	ce := int64(60000)
	return UsageTrace{Key: key, Session: session, Seq: seq, Started: started, Last: started + 1000*calls, Ended: ended, Model: "claude-opus-5-5",
		Calls: calls, Reads: calls, PreCalls: calls, CtxStart: 40000, CtxFirstEdit: &ce,
		Files: []TraceFile{{Path: "internal/a.go", Repo: "acme/app", Nav: 2, Read: true, Edited: true, Seen: true}}}
}

func (e *uaEnv) ingestTraces(a *Actor, id, machine string, tr ...UsageTrace) *UsageIngestResult {
	e.t.Helper()
	return e.ingest(a, id, machine, UsageChunk{Traces: tr})
}

func TestTaskTracesIngest(t *testing.T) {
	e := newAnalyticsEnv(t)
	p := e.project(e.admin, "Web", "")
	if err := e.s.SetMember(e.ctx, e.admin, p.Key, "pat", "editor"); err != nil {
		t.Fatal(err)
	}
	secret := e.project(e.admin, "Secret", "")
	i := e.issue(e.admin, IssueInput{Project: p.Key, Title: "first"})
	hidden := e.issue(e.admin, IssueInput{Project: secret.Key, Title: "hidden"})
	var landed [][]int64
	e.s.tracesLanded = func(ids []int64) { landed = append(landed, ids) }
	h := e.hour(-3) + 500

	r := e.ingestTraces(e.me, "c1", "m1", e.trace(i.Key, "s1", 1, h, 3, ""))
	if r.Traces != 1 || r.TracesDropped != 0 {
		t.Fatalf("result = %+v", r)
	}
	if want := [][]int64{{i.ID}}; !reflect.DeepEqual(landed, want) {
		t.Fatalf("landed = %v, want %v", landed, want)
	}
	r = e.ingestTraces(e.me, "c2", "m1", e.trace(i.Key, "s1", 1, h, 5, "ship"))
	if r.Traces != 1 || len(landed) != 2 {
		t.Fatalf("grown: %+v landed %v", r, landed)
	}
	r = e.ingestTraces(e.me, "c3", "m1", e.trace(i.Key, "s1", 1, h, 4, ""))
	if r.Traces != 0 || len(landed) != 2 {
		t.Fatalf("older copy: %+v landed %v", r, landed)
	}
	r = e.ingestTraces(e.me, "c4", "m1", e.trace(i.Key, "s1", 1, h, 5, "ship"))
	if r.Traces != 0 || len(landed) != 2 {
		t.Fatalf("identical copy: %+v landed %v", r, landed)
	}
	got, err := e.s.taskTraces(e.ctx, i.ID)
	if err != nil || len(got) != 1 {
		t.Fatalf("taskTraces = %v, %v", got, err)
	}
	if g := got[0]; g.Calls != 5 || g.Ended != "ship" || g.Machine != "m1" || len(g.Files) != 1 || !g.Files[0].Edited || g.Files[0].Repo != "acme/app" || g.CtxFirstEdit == nil {
		t.Errorf("stored = %+v", g)
	}
	e.ingestTraces(e.me, "c5", "m2", e.trace(i.Key, "s1", 1, h-5000, 2, ""))
	got, _ = e.s.taskTraces(e.ctx, i.ID)
	if len(got) != 2 || got[0].Machine != "m2" {
		t.Fatalf("two machines, oldest first: %+v", got)
	}

	bad := e.trace(i.Key, "s2", 1, h, 1, "")
	bad.Files = []TraceFile{{Path: "/home/pat/x.go"}, {Path: "../x.go"}, {Path: "ok.go", Repo: "not a repository"}}
	badEnd := e.trace(i.Key, "s3", 1, h, 1, "bogus")
	before := len(landed)
	r = e.ingestTraces(e.me, "c6", "m1", e.trace("WEB-999", "s2", 1, h, 1, ""), e.trace(hidden.Key, "s2", 2, h, 1, ""), badEnd, bad)
	if r.Traces != 1 || r.TracesDropped != 3 {
		t.Fatalf("drops: %+v", r)
	}
	if len(landed) != before+1 {
		t.Errorf("landed %v", landed)
	}
	if n, _ := e.s.taskTraces(e.ctx, hidden.ID); len(n) != 0 {
		t.Errorf("a trace of an unreadable task was stored: %+v", n)
	}
	all, _ := e.s.taskTraces(e.ctx, i.ID)
	for _, g := range all {
		if g.Session == "s2" && (len(g.Files) != 1 || g.Files[0].Path != "ok.go" || g.Files[0].Repo != "") {
			t.Errorf("absolute and outside paths kept: %+v", g.Files)
		}
	}

	again := e.trace(i.Key, "s1", 1, h, 5, "ship")
	again.PreCalls, again.Edits = 2, 1
	if r = e.ingestTraces(e.me, "c8", "m1", again); r.Traces != 1 {
		t.Errorf("read again: %+v", r)
	}
	huge := e.trace(i.Key, "s4", 1, h, 1, "")
	huge.Calls, huge.PreCalls, huge.Reads, huge.CtxStart = 1<<62, 1<<62, 1<<62, 1<<62
	huge.Files[0].Nav = 1 << 62
	early := e.trace(i.Key, "s5", 1, h, 1, "")
	fe := h - 1
	early.FirstEditAt = &fe
	if r = e.ingestTraces(e.me, "c9", "m1", huge, early); r.Traces != 1 || r.TracesDropped != 1 {
		t.Errorf("bounds: %+v", r)
	}
	all, _ = e.s.taskTraces(e.ctx, i.ID)
	for _, g := range all {
		if g.Session == "s4" && (g.Calls != traceMaxCount || g.PreCalls != traceMaxCount || g.CtxStart != traceMaxCtx || g.Files[0].Nav != traceMaxCount) {
			t.Errorf("unbounded counts kept: %+v", g)
		}
	}

	r = e.ingest(e.me, "c7", "m1", UsageChunk{Messages: []UsageMessageRow{msg(h, "s9", "a/b", "claude-opus-5-5", "main", 1, 1, 1, 0, 0, 0)}})
	if r.Traces != 0 || len(landed) != before+3 {
		t.Errorf("no traces: %+v", r)
	}
}

// An upload is all or nothing: the client advances its offsets only after a
// successful POST and its chunk ids hash the byte range, so a failure late in
// the upload must leave nothing behind. Otherwise a retry over a grown range
// counts the early rows twice and their traces never land. Shortening the
// writer's hold by committing an upload in batches breaks this.
func TestIngestUsageUploadIsAtomic(t *testing.T) {
	e := newAnalyticsEnv(t)
	p := e.project(e.admin, "Web", "")
	if err := e.s.SetMember(e.ctx, e.admin, p.Key, "pat", "editor"); err != nil {
		t.Fatal(err)
	}
	i := e.issue(e.admin, IssueInput{Project: p.Key, Title: "first"})
	var landed [][]int64
	e.s.tracesLanded = func(ids []int64) { landed = append(landed, ids) }
	h := e.hour(-3)
	chunks := func(prefix string) []UsageChunk {
		var cs []UsageChunk
		for n := range 60 {
			c := UsageChunk{ID: fmt.Sprintf("%s-%02d", prefix, n), Messages: []UsageMessageRow{{Hour: h, Session: "s1", Model: "claude-opus-5-5", N: 1, Input: 10}}}
			if n == 0 {
				c.Traces = []UsageTrace{e.trace(i.Key, "s1", 1, h+500, 3, "")}
			}
			cs = append(cs, c)
		}
		cs[59].Messages[0].Session = "boom"
		return cs
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `CREATE TRIGGER fail_ingest BEFORE INSERT ON usage_hours WHEN NEW.session = 'boom' BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.IngestUsage(e.ctx, e.me, UsageIngest{Machine: "m1", Chunks: chunks("a"), Parsed: 7}); err == nil {
		t.Fatal("IngestUsage succeeded past the failing trigger")
	}
	var msgs, chunkRows, traceRows int64
	sum := func() {
		t.Helper()
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT coalesce(sum(messages), 0) FROM usage_hours WHERE user_id = ?`, e.me.User.ID).Scan(&msgs); err != nil {
			t.Fatal(err)
		}
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM usage_chunks WHERE user_id = ?`, e.me.User.ID).Scan(&chunkRows); err != nil {
			t.Fatal(err)
		}
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM task_traces`).Scan(&traceRows); err != nil {
			t.Fatal(err)
		}
	}
	sum()
	if msgs != 0 || chunkRows != 0 || traceRows != 0 || len(landed) != 0 {
		t.Fatalf("after failed upload: messages=%d chunks=%d traces=%d landed=%v, want nothing kept", msgs, chunkRows, traceRows, landed)
	}

	if _, err := e.s.db.W.ExecContext(e.ctx, `DROP TRIGGER fail_ingest`); err != nil {
		t.Fatal(err)
	}
	// The retry covers a grown range, so every chunk id is new.
	r, err := e.s.IngestUsage(e.ctx, e.me, UsageIngest{Machine: "m1", Chunks: chunks("b"), Parsed: 7})
	if err != nil {
		t.Fatal(err)
	}
	sum()
	if r.Accepted != 60 || msgs != 60 || traceRows != 1 {
		t.Fatalf("retry: res=%+v messages=%d traces=%d, want 60 accepted, 60 messages, 1 trace", r, msgs, traceRows)
	}
	if want := [][]int64{{i.ID}}; !reflect.DeepEqual(landed, want) {
		t.Fatalf("landed = %v, want %v", landed, want)
	}
}

// The expired usage_chunks prune removes every expired marker of the user in
// one ingest, however many there are, and keeps fresh ones and other users'.
func TestIngestUsagePrunesAllExpiredChunks(t *testing.T) {
	e := newAnalyticsEnv(t)
	old := e.clockNow().Add(-usageChunkKeep - time.Hour).UnixMilli()
	for n := range 1201 {
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO usage_chunks(user_id, id, created_at) VALUES (?,?,?), (?,?,?)`,
			e.me.User.ID, fmt.Sprintf("old-%d", n), old, e.admin.User.ID, fmt.Sprintf("old-%d", n), old); err != nil {
			t.Fatal(err)
		}
	}
	e.ingest(e.me, "fresh", "m1", UsageChunk{})
	count := func(uid int64) (n int) {
		t.Helper()
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM usage_chunks WHERE user_id = ?`, uid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if mine, theirs := count(e.me.User.ID), count(e.admin.User.ID); mine != 1 || theirs != 1201 {
		t.Fatalf("usage_chunks after ingest: mine=%d (want 1 fresh) theirs=%d (want 1201 untouched)", mine, theirs)
	}
}

// The expired otlp_seen prune, like the usage_chunks one, removes every
// expired marker of the exporting user in batches after the export commits,
// and keeps fresh ones and other users'.
func TestIngestOTLPPrunesAllExpiredMarkers(t *testing.T) {
	e := newAnalyticsEnv(t)
	old := e.clockNow().Add(-otlpSeenKeep - time.Hour).UnixMilli()
	for n := range 1201 {
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO otlp_seen(user_id, key, created_at) VALUES (?,?,?), (?,?,?)`,
			e.me.User.ID, fmt.Sprintf("old-%d", n), old, e.admin.User.ID, fmt.Sprintf("old-%d", n), old); err != nil {
			t.Fatal(err)
		}
	}
	if r := e.otlp(e.me, apiReq(e.hour(-1)+5000, "s1", "100", "40")); r.Ignored != 0 || r.Rejected != 0 {
		t.Fatalf("export result %+v, want the event applied", r)
	}
	count := func(uid int64) (n int) {
		t.Helper()
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM otlp_seen WHERE user_id = ?`, uid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if mine, theirs := count(e.me.User.ID), count(e.admin.User.ID); mine != 1 || theirs != 1201 {
		t.Fatalf("otlp_seen after export: mine=%d (want 1 fresh) theirs=%d (want 1201 untouched)", mine, theirs)
	}
}
