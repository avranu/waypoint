package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func gaugeVal(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

func TestMergeSteps(t *testing.T) {
	at := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	m := func(n int) time.Time { return at.Add(time.Duration(n) * time.Minute) }
	run := ciFullRun{ok: true, trigger: m(10), start: m(15), end: m(40)}
	st := mergeSteps(m(0), m(5), run, m(50))
	want := CIMergeSteps{N: 1, Update: 300, BeforeFull: 300, RunnerWait: 300, FullRun: 1500, AfterGreen: 600, Total: 3000}
	if st != want {
		t.Errorf("steps = %+v, want %+v", st, want)
	}
	early := ciFullRun{ok: true, trigger: m(-60), start: m(-55), end: m(-30)}
	if st := mergeSteps(m(0), m(-70), early, m(20)); st.AfterGreen != 1200 || st.Update+st.BeforeFull+st.RunnerWait+st.FullRun != 0 {
		t.Errorf("an early run: %+v", st)
	}
	if st := mergeSteps(m(0), m(5), ciFullRun{}, m(30)); st.Total != 1800 || st.FullRun != 0 {
		t.Errorf("no run: %+v", st)
	}
	med := medianSteps([]CIMergeTiming{
		{Known: true, CIMergeSteps: CIMergeSteps{FullRun: 1000, Total: 2000}},
		{Known: true, CIMergeSteps: CIMergeSteps{FullRun: 3000, RunnerWait: 100, Total: 4000}},
		{Known: false, CIMergeSteps: CIMergeSteps{Total: 99999}},
	})
	if med.N != 2 || med.FullRun != 2000 || med.Total != 3000 {
		t.Errorf("medians = %+v", med)
	}
	if step, v := biggestStep(med); step != StepFullRun || v != 2000 {
		t.Errorf("biggest = %s %d", step, v)
	}
}

func TestFullRunOf(t *testing.T) {
	at := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	m := func(n int) time.Time { return at.Add(time.Duration(n) * time.Minute) }
	h := &ciHistory{runs: map[int64]ActionRun{11: {Index: 11, Created: m(-22), Draft: true}, 12: {Index: 12, Created: m(-2)}}, tasks: []ActionTask{
		{Name: "lint", RunNumber: 11, WorkflowID: "ci.yml", Event: "pull_request", SHA: "abc", Title: "Fix", Status: "success", Started: m(-20), Updated: m(-15)},
		{Name: "lint", RunNumber: 13, WorkflowID: "ci.yml", Event: "push", SHA: "abc", Title: "Fix", Status: "success", Started: m(30), Updated: m(40)},
		{Name: "lint", RunNumber: 12, WorkflowID: "ci.yml", Event: "pull_request", SHA: "abc", Title: "Fix", Status: "success", Started: m(0), Updated: m(5)},
		{Name: "e2e", RunNumber: 12, WorkflowID: "ci.yml", Event: "pull_request", SHA: "abc", Title: "Fix", Status: "failure", Started: m(1), Updated: m(10)},
		{Name: "e2e", RunNumber: 12, WorkflowID: "ci.yml", Event: "pull_request", SHA: "abc", Title: "Fix", Status: "success", Started: m(12), Updated: m(25)},
		{Name: "lint", RunNumber: 9, WorkflowID: "ci.yml", Event: "pull_request", SHA: "other", Title: "Fix", Status: "success", Started: m(-90), Updated: m(-80)},
	}}
	r := fullRunOf(h, "ABC")
	if !r.ok || !r.trigger.Equal(m(-2)) || !r.start.Equal(m(0)) || !r.end.Equal(m(25)) || r.reruns != 1 {
		t.Errorf("full run = %+v", r)
	}
	if r := fullRunOf(h, "nope"); r.ok {
		t.Errorf("an unknown head: %+v", r)
	}
}

func TestDoctorRules(t *testing.T) {
	for _, c := range []struct {
		runs, fail, cancel int
		want               bool
	}{{3, 3, 0, false}, {8, 2, 0, true}, {9, 2, 0, false}, {12, 0, 6, true}, {12, 1, 4, false}, {12, 8, 0, true}} {
		if got := unreliableJob(c.runs, c.fail, c.cancel); got != c.want {
			t.Errorf("unreliable(%d runs, %d failed, %d cancelled) = %v", c.runs, c.fail, c.cancel, got)
		}
	}
	for _, c := range []struct {
		p    CIDoctorPool
		want bool
	}{
		{CIDoctorPool{Capacity: 10, Busy3h: 0.3, WaitP50_3h: 60}, false},
		{CIDoctorPool{Capacity: 10, WaitP50_3h: 900}, true},
		{CIDoctorPool{Capacity: 10, Busy3h: 0.9, AvgWaiting3h: 3}, true},
		{CIDoctorPool{Capacity: 10, Busy3h: 0.9, AvgWaiting3h: 0.2}, false},
		{CIDoctorPool{Capacity: 4, Waiting: 5, OldestWait: 1200}, true},
	} {
		if got := poolSaturated(c.p); got != c.want {
			t.Errorf("saturated(%+v) = %v", c.p, got)
		}
	}
}

// The front's wait is when its state or wait last changed, not its last sync.
func TestBabysitWaitSince(t *testing.T) {
	be, pr := armedBabysit(t)
	b := be.babysit()
	start := be.clockNow()
	be.setClock(be.clockNow().Add(time.Hour))
	be.s.setState(be.ctx, b, pr, BabysitWatching, "waiting for the forge's new results")
	be.setClock(be.clockNow().Add(time.Hour))
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1}); err != nil {
		t.Fatal(err)
	}
	b = be.babysit()
	if !b.WaitSince.Equal(start.Add(time.Hour)) || !b.UpdatedAt.Equal(start.Add(2*time.Hour)) {
		t.Errorf("wait since %s, updated %s (started %s)", b.WaitSince, b.UpdatedAt, start)
	}
}

func TestCIDoctorStalledLine(t *testing.T) {
	be, pr := armedBabysit(t)
	now := be.clockNow()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []int{8, 9, 10} {
		p := bsPR
		p.Number, p.HeadRef, p.HeadSHA = n, "b"+string(rune('0'+n)), strings.Repeat(string(rune('a'+n)), 11)
		if n == 10 {
			p.Title = "Re-run flaky e2e shards once"
		}
		be.pullHook("opened", p)
		be.s.Wait()
	}
	exec(`UPDATE pull_requests SET state = 'merged', opened_at = ?, merged_at = ? WHERE number = 8`, ms(-6*time.Hour), ms(-5*time.Hour))
	exec(`UPDATE pull_requests SET state = 'merged', opened_at = ?, merged_at = ? WHERE number = 9`, ms(-6*time.Hour), ms(-270*time.Minute))
	exec(`UPDATE pull_requests SET queued_at = ?, armed_at = ? WHERE id = ?`, ms(-4*time.Hour), ms(-4*time.Hour), pr.ID)
	exec(`UPDATE babysits SET state = 'watching', wait = 'waiting for the forge''s new results', created_at = ?, wait_at = ? WHERE pr_id = ?`, ms(-4*time.Hour), ms(-3*time.Hour), pr.ID)
	p10 := be.pr(10)
	exec(`UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_style = 'merge' WHERE id = ?`, ms(-2*time.Hour), be.admin.User.ID, p10.ID)
	be.start(p10)
	exec(`UPDATE babysits SET state = 'needs_person', wait = '1 review comment waits for a person' WHERE pr_id = ? AND ended_at IS NULL`, p10.ID)

	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Lines) != 1 {
		t.Fatalf("lines: %+v", d.Lines)
	}
	l := d.Lines[0]
	if l.Armed != 2 || l.Moving != 1 || len(l.NeedsPerson) != 1 || l.Merges7d != 2 || l.Merges24h != 2 || l.PerMerge7d != 2700 {
		t.Errorf("line: %+v", l)
	}
	if l.Front == nil || l.Front.Number != 7 || l.Front.WaitFor != 3*3600 || l.AtFront != 4*3600 || !l.Stalled {
		t.Errorf("front: %+v at front %d stalled %v", l.Front, l.AtFront, l.Stalled)
	}
	if d.Verdict != "problem" || d.Bottleneck.Kind != "stalled" || !strings.Contains(d.Bottleneck.Summary, "#7") {
		t.Errorf("verdict %s, bottleneck %+v", d.Verdict, d.Bottleneck)
	}
	var kinds []string
	for _, f := range d.Findings {
		kinds = append(kinds, f.Kind)
	}
	if len(kinds) < 2 || kinds[0] != "line_stalled" || !slices.Contains(kinds, "needs_person") {
		t.Errorf("findings: %q", kinds)
	}
	if len(d.CIWork) != 1 || d.CIWork[0].Number != 10 || d.CIWork[0].Position != 0 {
		t.Errorf("CI work: %+v", d.CIWork)
	}
	if u := d.UrgentLane; len(u) != 1 || u[0].Command != "wp pr urgent 10 --repo "+p10.Repo || !strings.Contains(u[0].Text, "delays non-urgent CI") {
		t.Errorf("urgent lane: %+v", u)
	}
	exec(`UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = ?`, p10.ID)
	if d, err := be.s.CIDoctor(be.ctx, be.admin); err != nil || len(d.CIWork) != 1 || !d.CIWork[0].Urgent || len(d.UrgentLane) != 0 {
		t.Errorf("urgent #10: err %v, CI work %+v, urgent lane %+v", err, d.CIWork, d.UrgentLane)
	}
	exec(`UPDATE pull_requests SET labels = '[]' WHERE id = ?`, p10.ID)

	other := be.project(be.admin, "Secret", "")
	hidden := be.issue(be.admin, IssueInput{Project: other.Key, Title: "Speed up the merge queue"})
	exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, state, created_at) VALUES (?, 'github', 'pull', ?, ?, 11, 'open', 0)`, hidden.ID, "https://x.test/pull/11", p10.Repo)
	p11 := bsPR
	p11.Number, p11.HeadRef, p11.HeadSHA, p11.Title = 11, "b11", strings.Repeat("e", 11), "Tidy the docs"
	be.pullHook("opened", p11)
	be.s.Wait()
	exec(`UPDATE pull_requests SET armed_at = ?, armed_by = ? WHERE number = 11`, ms(-time.Hour), be.admin.User.ID)
	sam := be.user("sam", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "sam", "viewer"); err != nil {
		t.Fatal(err)
	}
	work := func(a *Actor) []int {
		d, err := be.s.CIDoctor(be.ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		var ns []int
		for _, w := range d.CIWork {
			ns = append(ns, w.Number)
		}
		return ns
	}
	if got := work(be.admin); !slices.Contains(got, 11) {
		t.Errorf("admin's CI work: %v", got)
	}
	if got := work(sam); slices.Contains(got, 11) || !slices.Contains(got, 10) {
		t.Errorf("sam's CI work: %v", got)
	}
	exec(`UPDATE pull_requests SET armed_at = NULL WHERE number = 11`)

	exec(`UPDATE pull_requests SET armed_at = ? WHERE id = ?`, ms(-10*time.Minute), pr.ID)
	if d, err = be.s.CIDoctor(be.ctx, be.admin); err != nil {
		t.Fatal(err)
	}
	if l := d.Lines[0]; l.AtFront != 600 || l.Stalled {
		t.Errorf("just armed: at front %d stalled %v", l.AtFront, l.Stalled)
	}
	if len(d.UrgentLane) != 0 {
		t.Errorf("not stuck, yet the urgent lane is suggested: %+v", d.UrgentLane)
	}

	exec(`UPDATE pull_requests SET state = 'merged', merged_at = ?, armed_at = NULL, queued_at = NULL WHERE id = ?`, ms(0), pr.ID)
	exec(`UPDATE babysits SET state = 'merged', ended_at = ? WHERE pr_id = ?`, ms(0), pr.ID)
	d, err = be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if d.Bottleneck.Kind != "none" || d.Verdict != "warn" || d.Lines[0].Merges24h != 3 {
		t.Errorf("after the merge: %s %+v %+v", d.Verdict, d.Bottleneck, d.Lines)
	}
}

// WP-1707: the doctor counts candidates by end_reason and the re-runs, and
// StackFates breaks the failed and the cancelled ones down by reason.
func TestCIDoctorStackEndReasons(t *testing.T) {
	be, pr := armedBabysit(t)
	now := be.clockNow()
	insert := func(state, reason, note string, reran any, ago time.Duration, ended bool) {
		t.Helper()
		var end any
		if ended {
			end = now.UnixMilli()
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, branch, commit_sha, state, note, run_url, created_at, ended_at, end_reason, reran)
			VALUES (?,?,?,?,'b','wp-queue/main/1','c',?,?,'',?,?,?,?)`,
			pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, state, note, now.Add(-ago).UnixMilli(), end, reason, reran); err != nil {
			t.Fatal(err)
		}
	}
	add := func(state, reason string, reran any, ago time.Duration) {
		t.Helper()
		insert(state, reason, "", reran, ago, state != stackRunning)
	}
	// reran is when the failed jobs were run again (0187_merge_line_candidates.sql).
	at := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	add("cancelled", endBaseMoved, 0, time.Hour)
	add("cancelled", endBaseMoved, 0, 2*time.Hour)
	add("cancelled", endBaseRed, at(170*time.Minute), 3*time.Hour)
	add("cancelled", endNoRun, 0, 3*time.Hour)
	add("failed", endFailed, at(230*time.Minute), 4*time.Hour)
	add("failed", endFailed, 0, 5*time.Minute)
	add(stackRefused, endRefused, 0, 6*time.Minute)
	add("failed", endNoMerge, 0, 7*time.Minute)
	add(stackConflict, endConflict, 0, 8*time.Minute)
	insert(stackMerged, endMerged, "merged as abcdef1", at(8*time.Minute), 9*time.Minute, true) // a re-run saved it
	// Its heads merged on their own: the re-run's run never went green (audit 1701.3).
	insert(stackMerged, endMerged, "every head merged", at(12*time.Minute), 13*time.Minute, true)
	add(stackRunning, "", at(time.Minute), 2*time.Minute) // re-run, not ended: no reason yet
	// Not ended: a reason it carries isn't counted yet, its re-run is (audit 1697.10, 1670.10).
	insert(stackRunning, endBaseMoved, "", at(time.Minute), 3*time.Minute, false)
	// Before the window: neither its reason nor its re-run counts.
	add("cancelled", endBaseRed, at(7*time.Hour), 7*time.Hour)
	add("cancelled", "", 0, 10*time.Minute) // from before 0187_merge_line_candidates.sql
	// A value no production path writes (audit 1671.1): the doctor still answers.
	add("cancelled", endBaseMoved, "x", 11*time.Minute)
	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	st := d.Lines[0].Stacks
	want := map[string]int{endBaseMoved: 3, endBaseRed: 1, endNoRun: 1, endFailed: 2, endRefused: 1, endNoMerge: 1, endConflict: 1, endMerged: 2}
	if !reflect.DeepEqual(st.Reasons, want) || st.Reran != 6 || st.RerunPassed != 1 || st.Passed != 2 || st.Cancelled != 6 || st.Failed != 4 || st.Running != 2 {
		t.Errorf("stacks = %+v", st)
	}
	if !reflect.DeepEqual(st.FailedBy, map[string]int{endFailed: 2, endRefused: 1, endNoMerge: 1}) ||
		!reflect.DeepEqual(st.CancelledBy, map[string]int{endBaseMoved: 3, endBaseRed: 1, endNoRun: 1}) {
		t.Errorf("failed by %v, cancelled by %v", st.FailedBy, st.CancelledBy)
	}
	if got := StackFates(st); got != "1 conflict, 4 failed (1 no merge, 1 refused), 6 cancelled (3 base moved, 1 base red, 1 no run, 1 unrecorded)" {
		t.Errorf("fates = %q", got)
	}
	// The JSON form carries the same breakdown the text prints (audit 1671.19).
	js, err := json.Marshal(st)
	if err != nil || !strings.Contains(string(js), `"cancelled_by":{"base_moved":3,"base_red":1,"no_run":1}`) || !strings.Contains(string(js), `"failed_by":`) {
		t.Errorf("json = %s, %v", js, err)
	}
}

func TestStackFatesReasons(t *testing.T) {
	for _, c := range []struct {
		st   CIStackStats
		want string
	}{
		{CIStackStats{Conflicts: 1, Failed: 2, Cancelled: 5}, "1 conflict, 2 failed, 5 cancelled"},
		{CIStackStats{Failed: 2, Cancelled: 5, FailedBy: map[string]int{endFailed: 2}}, "2 failed, 5 cancelled"},
		{CIStackStats{Failed: 2, Cancelled: 5, FailedBy: map[string]int{endFailed: 2},
			CancelledBy: map[string]int{endBaseRed: 2, endBaseMoved: 2, endNoRun: 1}}, "2 failed, 5 cancelled (2 base moved, 2 base red, 1 no run)"},
		{CIStackStats{Failed: 2, FailedBy: map[string]int{endRefused: 2}}, "2 failed (2 refused)"},
		{CIStackStats{Failed: 1}, "1 failed"},
		{CIStackStats{}, "none failed"},
	} {
		if got := StackFates(c.st); got != c.want {
			t.Errorf("StackFates(%+v) = %q, want %q", c.st, got, c.want)
		}
	}
}

// A line whose stacks all end on conflicts or failures says so.
func TestCIDoctorStacksFailing(t *testing.T) {
	be, pr := armedBabysit(t)
	now := be.clockNow()
	add := func(state string, ago time.Duration, ended bool) {
		t.Helper()
		var end any
		if ended {
			end = now.UnixMilli()
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, branch, commit_sha, state, note, run_url, created_at, ended_at)
			VALUES (?,?,?,?,'b','wp-queue/main/1','c',?,?,'https://x.test/run/9',?,?)`,
			pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, state, "#7 (abcdef1) doesn't merge cleanly onto the base + #6", now.Add(-ago).UnixMilli(), end); err != nil {
			t.Fatal(err)
		}
	}
	add(stackConflict, time.Hour, true)
	add(stackConflict, 2*time.Hour, true)
	add("failed", 3*time.Hour, true)
	add("cancelled", 4*time.Hour, true)
	add("running", 10*time.Minute, false)
	add("passed", 8*time.Hour, true)
	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	st := d.Lines[0].Stacks
	// These rows have no end_reason: none is counted (audit 1670.10).
	if !reflect.DeepEqual(st, CIStackStats{Tried: 5, Running: 1, Conflicts: 2, Failed: 1, Cancelled: 1, LastFail: st.LastFail, LastRun: "https://x.test/run/9"}) || !strings.Contains(st.LastFail, "doesn't merge") {
		t.Errorf("stacks = %+v", st)
	}
	i := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "stacks_failing" })
	if i < 0 || !strings.Contains(d.Findings[i].Title, "2 conflicts, 1 failed, 1 cancelled") {
		t.Fatalf("findings = %+v", d.Findings)
	}
	// The Detail says what a candidate costs, the latest failure and what a conflict means (audit 1670.13).
	f := d.Findings[i]
	if !strings.HasPrefix(f.Detail, "A candidate is built from the base and the first places of the merge line and gets a full run") ||
		!strings.Contains(f.Detail, "\nLatest: #7 (abcdef1) doesn't merge cleanly") || !strings.Contains(f.Detail, "\nConflicts: the pull requests touch the same lines") ||
		f.Next != "open the latest failed stack run: https://x.test/run/9" {
		t.Errorf("finding = %+v", f)
	}
}

// The urgent lane is suggested only where CI is stuck, once a place, and
// not while a pull request about CI there is urgent already (WP-544).
func TestDoctorUrgentLane(t *testing.T) {
	d := &CIDoctor{
		Lines: []CILine{{Repo: "o/a", Stalled: true}, {Repo: "o/b"}},
		Mains: []CIMain{{Repo: "o/a", Branch: "main", Status: "failure"}, {Repo: "o/c", Branch: "main", Status: "failure"}, {Repo: "o/d", Branch: "main", Status: "success"}},
		CIWork: []CIWorkPR{
			{Repo: "o/a", Number: 1, Position: 1},
			{Repo: "o/a", Number: 2, Position: 4},
			{Repo: "o/b", Number: 3, Urgent: true},
		},
	}
	doctorUrgentLane(d)
	var got []string
	for _, u := range d.UrgentLane {
		got = append(got, u.Repo+": "+u.Command)
	}
	want := []string{`o/a: wp pr urgent 2 --repo o/a`, `o/c: wp ship --urgent -m "SUMMARY"`}
	if !slices.Equal(got, want) {
		t.Errorf("urgent lane = %q, want %q", got, want)
	}
	if u := d.UrgentLane[0]; u.Why != "its merge line is stalled" || !strings.Contains(u.Text, "puts #2 on the urgent lane: it delays non-urgent CI so the fix can cut the line") {
		t.Errorf("o/a: %+v", u)
	}

	d = &CIDoctor{Pool: CIDoctorPool{Saturated: true}, CIWork: []CIWorkPR{{Repo: "o/b", Number: 3}}}
	if doctorUrgentLane(d); len(d.UrgentLane) != 1 || d.UrgentLane[0].Repo != "" || d.UrgentLane[0].Command != "wp pr urgent 3 --repo o/b" {
		t.Errorf("runners: %+v", d.UrgentLane)
	}
	d = &CIDoctor{Pool: CIDoctorPool{Saturated: true}, CIWork: []CIWorkPR{{Repo: "o/b", Number: 3, Urgent: true}}}
	if doctorUrgentLane(d); len(d.UrgentLane) != 0 {
		t.Errorf("runners with an urgent fix: %+v", d.UrgentLane)
	}
	d = &CIDoctor{Lines: []CILine{{Repo: "o/a", Moving: 5}}, CIWork: []CIWorkPR{{Repo: "o/a", Number: 2, Position: 3}}}
	if doctorUrgentLane(d); len(d.UrgentLane) != 0 {
		t.Errorf("not stuck: %+v", d.UrgentLane)
	}
}

// stacks_paused shows only while the line's fallback is on, with when it
// ends and what it means.
func TestCIDoctorStacksPaused(t *testing.T) {
	be, pr := armedBabysit(t)
	now := be.clockNow()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, branch, commit_sha, state, end_reason, created_at, ended_at)
		VALUES (?,?,?,?,'b','wp-queue/main/1','c','cancelled',?,?,?)`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, endNoRun, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	finding := func() (CIFinding, *CILine) {
		t.Helper()
		d, err := be.s.CIDoctor(be.ctx, be.admin)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "stacks_paused" })
		if i < 0 {
			return CIFinding{}, &d.Lines[0]
		}
		return d.Findings[i], &d.Lines[0]
	}
	f, l := finding()
	until := now.Add(lineFallbackFor)
	if f.Kind != "stacks_paused" || l.Stacks.PausedUntil == nil || !l.Stacks.PausedUntil.Equal(until.Truncate(time.Millisecond)) {
		t.Fatalf("finding %+v, paused until %v, want %v", f, l.Stacks.PausedUntil, until)
	}
	if f.Detail != stacksPausedNote(until, now) {
		t.Errorf("detail %q", f.Detail)
	}
	be.setClock(now.Add(lineFallbackFor + time.Minute))
	if f, l := finding(); f.Kind != "" || l.Stacks.PausedUntil != nil {
		t.Errorf("after the fallback: %+v, %v", f, l.Stacks.PausedUntil)
	}
}

// A main push run whose only failed job is advisories is a warning that
// doesn't say the tip is held back; any other failed job is main_red as before
// (WP-1660).
func TestDoctorMainAdvisories(t *testing.T) {
	now := time.Now()
	fail := func(run int64, names ...string) []ActionTask {
		var ts []ActionTask
		for _, n := range names {
			ts = append(ts, ActionTask{Name: n, RunNumber: run, Status: "failure"})
		}
		return append(ts, ActionTask{Name: "lint", RunNumber: run, Status: "success"}, ActionTask{Name: "backend shard 1", RunNumber: run + 1, Status: "failure"})
	}
	if !onlyAdvisoriesFailed(fail(7, "advisories"), 7) {
		t.Error("only advisories failed: want true")
	}
	if onlyAdvisoriesFailed(fail(7, "advisories", "backend shard 2"), 7) {
		t.Error("advisories and a shard failed: want false")
	}
	if onlyAdvisoriesFailed(nil, 7) {
		t.Error("no jobs on record: want false")
	}
	if onlyAdvisoriesFailed([]ActionTask{{Name: "advisories", RunNumber: 7, Status: "cancelled"}}, 7) {
		t.Error("advisories cancelled: it found nothing, want false")
	}

	main := func(status string, h *ciHistory) CIMain {
		h.runs = map[int64]ActionRun{7: {Index: 7, Event: "push", PrettyRef: "main", Status: status, Created: now}}
		d := &CIDoctor{}
		snap := &ciSnapshot{repos: []*ciRepoData{{ref: ciRepoRef{forge: &Forge{ID: 1}, repo: "o/a"}, hist: h}}}
		doctorMains(d, snap, now, func(int64, string) (string, bool) { return "o/a", true })
		if len(d.Mains) != 1 {
			t.Fatalf("mains = %+v", d.Mains)
		}
		return d.Mains[0]
	}
	if m := main("failure", &ciHistory{tasks: fail(7, "advisories")}); !m.OnlyAdvisories {
		t.Errorf("read from the run's jobs: %+v", m)
	}
	if m := main("failure", &ciHistory{tasks: fail(7, "advisories"), kept: []ciKeptJob{{ActionTask: ActionTask{Name: "backend shard 2", RunNumber: 7, Status: "failure"}}}}); m.OnlyAdvisories {
		t.Errorf("a kept failed shard: %+v", m)
	}
	if m := main("cancelled", &ciHistory{tasks: fail(7, "advisories")}); m.OnlyAdvisories {
		t.Errorf("a cancelled run: %+v", m)
	}

	kinds := func(only bool) []CIFinding {
		d := &CIDoctor{Mains: []CIMain{{Repo: "o/a", Branch: "main", Run: 7, Status: "failure", OnlyAdvisories: only}}}
		doctorFindings(d, &CIBoard{}, now)
		return d.Findings
	}
	got := kinds(true)
	i := slices.IndexFunc(got, func(f CIFinding) bool { return f.Kind == "main_advisories" })
	if i < 0 || slices.ContainsFunc(got, func(f CIFinding) bool { return f.Kind == "main_red" }) {
		t.Fatalf("only advisories: findings = %+v", got)
	}
	f := got[i]
	if f.Level != "warn" || f.Title != "o/a main has known advisories (run #7)" || !strings.Contains(f.Detail, "still released and deployed") || f.Next != "wp ci log --repo o/a --run 7 --job advisories" {
		t.Errorf("finding = %+v", f)
	}
	if !strings.Contains(f.Detail, advisoriesTaskTitle("o/a", "main")) {
		t.Errorf("the finding doesn't name its task: %s", f.Detail)
	}
	got = kinds(false)
	if len(got) != 1 || got[0].Kind != "main_red" || got[0].Level != "problem" {
		t.Errorf("advisories and another job: findings = %+v", got)
	}

	// main_red says what the red base cost that base's merge line, and only it.
	red := func(lines ...CILine) string {
		d := &CIDoctor{Lines: lines, Mains: []CIMain{{Repo: "o/a", Branch: "main", Run: 7, Status: "failure"}}}
		doctorFindings(d, &CIBoard{}, now)
		i := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "main_red" })
		if i < 0 {
			t.Fatalf("no main_red: %+v", d.Findings)
		}
		return d.Findings[i].Detail
	}
	ended := CIStackStats{Reasons: map[string]int{endBaseRed: 2, endBaseMoved: 4}}
	if got := red(CILine{Repo: "o/a", Base: "main", Stacks: ended}); !strings.Contains(got, "Merge line: 2 candidates started in the last "+ShortDuration(doctorTrend)+" ended because main was red") {
		t.Errorf("detail = %q", got)
	}
	// One candidate is singular (audit 1670.11).
	if got := red(CILine{Repo: "o/a", Base: "main", Stacks: CIStackStats{Reasons: map[string]int{endBaseRed: 1}}}); !strings.Contains(got, "Merge line: 1 candidate started in the last ") {
		t.Errorf("one: detail = %q", got)
	}
	// Two forges can hold a repo of one name: each main counts its own line (audit 1671.4).
	if got := red(CILine{ForgeID: 2, Repo: "o/a", Base: "main", Stacks: ended}); strings.Contains(got, "Merge line") {
		t.Errorf("another forge's line: detail = %q", got)
	}
	for _, l := range []CILine{{Repo: "o/a", Base: "release", Stacks: ended}, {Repo: "o/b", Base: "main", Stacks: ended},
		{Repo: "o/a", Base: "main", Stacks: CIStackStats{Reasons: map[string]int{endBaseMoved: 4}}}} {
		if got := red(l); strings.Contains(got, "Merge line") {
			t.Errorf("line %s %s: detail = %q", l.Repo, l.Base, got)
		}
	}

	// Not stuck: an advisories-only red main doesn't suggest the urgent lane.
	d := &CIDoctor{Mains: []CIMain{{Repo: "o/a", Branch: "main", Status: "failure", OnlyAdvisories: true}}}
	if doctorUrgentLane(d); len(d.UrgentLane) != 0 {
		t.Errorf("urgent lane for advisories: %+v", d.UrgentLane)
	}
}

// A scheduled run newer than the newest push that failed in its advisories job
// shows main_advisories naming that run, whatever the push run was (WP-1660).
func TestDoctorScheduledAdvisories(t *testing.T) {
	now := time.Now()
	hist := func(runs ...ActionRun) *ciHistory {
		h := &ciHistory{runs: map[int64]ActionRun{}, tasks: []ActionTask{{Name: "advisories", RunNumber: 9, Status: "failure"}, {Name: "advisories", RunNumber: 3, Status: "failure"}}}
		for _, r := range runs {
			r.PrettyRef, r.Created = "main", now
			h.runs[r.Index] = r
		}
		return h
	}
	mains := func(h *ciHistory) CIMain {
		d := &CIDoctor{}
		snap := &ciSnapshot{repos: []*ciRepoData{{ref: ciRepoRef{forge: &Forge{ID: 1}, repo: "o/a"}, hist: h}}}
		doctorMains(d, snap, now, func(int64, string) (string, bool) { return "o/a", true })
		if len(d.Mains) != 1 {
			t.Fatalf("mains = %+v", d.Mains)
		}
		return d.Mains[0]
	}
	m := mains(hist(ActionRun{Index: 7, Event: "push", Status: "success"}, ActionRun{Index: 9, Event: "schedule", Status: "failure", HTMLURL: "https://x/9"}))
	if m.Run != 7 || m.Status != "success" || m.SchedAdvRun != 9 {
		t.Fatalf("scheduled run after a green push: %+v", m)
	}
	if m := mains(hist(ActionRun{Index: 7, Event: "push", Status: "success"}, ActionRun{Index: 9, Event: "schedule", Status: "running"})); m.SchedAdvRun != 0 {
		t.Errorf("a running scheduled run: %+v", m)
	}
	if m := mains(hist(ActionRun{Index: 10, Event: "push", Status: "success"}, ActionRun{Index: 9, Event: "schedule", Status: "failure"})); m.SchedAdvRun != 0 {
		t.Errorf("a scheduled run older than the push: %+v", m)
	}
	if m := mains(hist(ActionRun{Index: 2, Event: "push", Status: "success"}, ActionRun{Index: 4, Event: "workflow_dispatch", Status: "failure"})); m.SchedAdvRun != 0 {
		t.Errorf("a run whose advisories job passed: %+v", m)
	}
	d := &CIDoctor{Mains: []CIMain{{Repo: "o/a", Branch: "main", Run: 7, Status: "success", SchedAdvRun: 9, SchedAdvEvent: "schedule", SchedAdvURL: "https://x/9"}}}
	doctorFindings(d, &CIBoard{}, now)
	if len(d.Findings) != 1 || d.Findings[0].Kind != "main_advisories" || d.Findings[0].Title != "o/a main has known advisories (run #9)" ||
		!strings.Contains(d.Findings[0].Detail, "Run #9 (schedule) found it.") || d.Findings[0].URL != "https://x/9" {
		t.Fatalf("findings = %+v", d.Findings)
	}
	d = &CIDoctor{Mains: []CIMain{{Repo: "o/a", Branch: "main", Run: 7, Status: "failure", SchedAdvRun: 9}}}
	doctorFindings(d, &CIBoard{}, now)
	if len(d.Findings) != 2 {
		t.Fatalf("findings = %+v", d.Findings)
	}
}

// The advisories job the doctor, the base-fix rule and the runner-fault
// re-runs know by name is the one ci.yml has (WP-1660).
func TestAdvisoriesJobIsInWorkflow(t *testing.T) {
	src, err := os.ReadFile("../../.forgejo/workflows/ci.yml")
	if os.IsNotExist(err) {
		t.Skip("the mirror's checkout has no .forgejo/ (WP-1624)")
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "\n  "+advisoriesJob+":\n") {
		t.Errorf("ci.yml has no job %q: advisoriesJob and the workflow disagree", advisoriesJob)
	}
}

// WP-1707: the stacks_failing title counts what its trigger counts (failed and
// conflicts), not the cancelled ones, which StackFates breaks down by reason.
func TestCIDoctorStacksFailingTitleCount(t *testing.T) {
	be, pr := armedBabysit(t)
	now := be.clockNow()
	n := 0
	add := func(state, reason string) {
		t.Helper()
		n++
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, branch, commit_sha, state, note, run_url, created_at, ended_at, end_reason)
			VALUES (?,?,?,?,'b','wp-queue/main/1','c',?,'','',?,?,?)`,
			pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, state, now.Add(-time.Duration(n)*10*time.Minute).UnixMilli(), now.UnixMilli(), reason); err != nil {
			t.Fatal(err)
		}
	}
	add("failed", endFailed)
	add("failed", endFailed)
	add(stackConflict, "")
	for range 3 {
		add("cancelled", endBaseRed)
	}
	for range 2 {
		add("cancelled", endBaseMoved)
	}
	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "stacks_failing" })
	if i < 0 {
		t.Fatalf("no stacks_failing finding: %+v", d.Findings)
	}
	// Conflicts aren't called failed, and the breakdown's parentheses aren't
	// nested in the title's own (audit 1670.9).
	want := pr.Repo + ": 3 candidates failed or conflicted and none passed in the last " + ShortDuration(doctorTrend) +
		": 1 conflict, 2 failed, 5 cancelled (3 base red, 2 base moved); the line merges one full run at a time"
	if title := d.Findings[i].Title; title != want {
		t.Errorf("title = %q\nwant    %q", title, want)
	}
	// No red main carries the 3 base_red ends: they are a finding of their own.
	if !slices.ContainsFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "stacks_base_red" }) {
		t.Errorf("no stacks_base_red: %+v", d.Findings)
	}
}

// Candidates that only ended cancelled, base_red among them, had no verdict
// on their heads: no stacks_failing (audit 1670.14). The base_red ones are
// stacks_base_red, or main_red's while that main is red, joined on the
// line's own forge, repo and base (audit 1670.5, 1670.11, 1670.22).
func TestCIDoctorStacksBaseRed(t *testing.T) {
	be, pr := armedBabysit(t)
	now := be.clockNow()
	add := func(reason string, ago time.Duration) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, branch, commit_sha, state, note, run_url, created_at, ended_at, end_reason)
			VALUES (?,?,?,?,'b','wp-queue/main/1','c','cancelled','','',?,?,?)`,
			pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, now.Add(-ago).UnixMilli(), now.UnixMilli(), reason); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
		add(endBaseRed, time.Duration(i+1)*10*time.Minute)
	}
	add(endBaseMoved, time.Hour)
	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	kinds := func(d *CIDoctor) map[string]CIFinding {
		out := map[string]CIFinding{}
		for _, f := range d.Findings {
			out[f.Kind] = f
		}
		return out
	}
	got := kinds(d)
	if _, ok := got["stacks_failing"]; ok {
		t.Errorf("cancelled only: %+v", got["stacks_failing"])
	}
	says := "4 candidates started in the last " + ShortDuration(doctorTrend) + " ended because " + pr.BaseRef + " was red, a full run each"
	if f, ok := got["stacks_base_red"]; !ok || f.Level != "info" || f.Title != pr.Repo+" "+pr.BaseRef+": "+says {
		t.Errorf("stacks_base_red = %+v", got)
	}
	// The same rows with the line's main red: main_red carries the count instead.
	l := d.Lines[0]
	red := &CIDoctor{Lines: []CILine{l}, Mains: []CIMain{{ForgeID: l.ForgeID, Repo: strings.ToUpper(l.Repo), Branch: l.Base, Run: 7, Status: "failure"}}}
	doctorFindings(red, &CIBoard{}, now)
	got = kinds(red)
	if _, ok := got["stacks_base_red"]; ok || !strings.Contains(got["main_red"].Detail, "\nMerge line: "+says+".") {
		t.Errorf("red main: %+v", got)
	}
	// The branch must match exactly: another branch's red is not this line's.
	other := &CIDoctor{Lines: []CILine{l}, Mains: []CIMain{{ForgeID: l.ForgeID, Repo: l.Repo, Branch: strings.ToUpper(l.Base), Run: 7, Status: "failure"}}}
	doctorFindings(other, &CIBoard{}, now)
	if got := kinds(other); strings.Contains(got["main_red"].Detail, "Merge line") || got["stacks_base_red"].Kind == "" {
		t.Errorf("another branch: %+v", got)
	}
	// Fewer than doctorStacksFailing: no finding of its own.
	l.Stacks.Reasons = map[string]int{endBaseRed: doctorStacksFailing - 1}
	few := &CIDoctor{Lines: []CILine{l}}
	doctorFindings(few, &CIBoard{}, now)
	if _, ok := kinds(few)["stacks_base_red"]; ok {
		t.Errorf("below the threshold: %+v", few.Findings)
	}
}

func TestIsActionableStepStop(t *testing.T) {
	for _, benign := range []string{"", "shipped", "prompted", "yours", "off", "working", "kept", "ended", "cleared", "left", "stopped", "done", "reviewed"} {
		if IsActionableStepStop(benign) {
			t.Errorf("IsActionableStepStop(%q) = true, want false", benign)
		}
	}
	for _, bad := range []string{StopLoop, WaitNoTmux, StopUnshipped, StopGuard, " LOOP "} {
		if !IsActionableStepStop(bad) {
			t.Errorf("IsActionableStepStop(%q) = false, want true", bad)
		}
	}
}

func TestCIFindingCanonicalKeys(t *testing.T) {
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	oldest := now.Add(-10 * time.Minute)
	started := now.Add(-40 * time.Minute)
	b := &CIBoard{
		GeneratedAt: now,
		Summary:     CISummary{Waiting: 2, Running: 0, OldestWaiting: &oldest},
		Pools: []CIPool{
			{ForgeID: 1, Runners: []CIPoolRunner{{Name: "runner-1", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}}},
		},
		Runs: []CIRun{
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", Workflow: "ci.yml", RunID: 901, RunNumber: 1, Event: "pull_request", Ref: "feat-1", PR: &CIPRRef{Number: 10, Urgent: true}}},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", Workflow: "ci.yml", RunID: 902, RunNumber: 2, Event: "pull_request", Ref: "feat-1", PR: &CIPRRef{Number: 10, Urgent: true}}},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", Workflow: "CI.yml", RunID: 903, RunNumber: 3, Event: "pull_request", Ref: "feat-1", PR: &CIPRRef{Number: 10, Urgent: true}}},
		},
		Running: []CIJob{
			{CIRef: CIRef{ForgeID: 1, Hidden: true}, JobID: 501, Name: "test", Duration: 1800, Typical: 300, Slow: 600, Overrun: true, Started: &started},
			{CIRef: CIRef{ForgeID: 1, Hidden: true}, JobID: 502, Name: "test", Duration: 1800, Typical: 300, Slow: 600, Overrun: true, Started: &started},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", Workflow: "ci.yml", RunID: 700}, JobID: 601, Name: "build", Duration: 1800, Typical: 300, Slow: 600, Overrun: true},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", Workflow: "CI.yml", RunID: 701}, JobID: 602, Name: "Build", Duration: 1800, Typical: 300, Slow: 600, Overrun: true},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", Workflow: "ci.yml"}, Name: "build", Duration: 1800, Typical: 300, Slow: 600, Overrun: true},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", Workflow: "CI.yml"}, Name: "Build", Duration: 1800, Typical: 300, Slow: 600, Overrun: true},
		},
		Queued: []CIJob{
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", RunID: 901}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", RunID: 902}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}},
			{CIRef: CIRef{ForgeID: 1, Repo: "acme/app", RunID: 903}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}},
			{RunsOn: []string{"ubuntu-22.04"}, NoRunner: true},
			{RunsOn: []string{"Ubuntu-22.04"}, NoRunner: true},
			{RunsOn: []string{"ubuntu-24.04"}, NoRunner: true},
		},
		Hosts: []CIHost{
			{ForgeID: 1, Name: "build-1", Health: "low_disk", Why: "2 GiB free"},
			{ForgeID: 2, Name: "build-1", Health: "low_disk", Why: "1 GiB free"},
			{ForgeID: 1, Name: "build-2", Health: "ok", DiskTotal: 100 << 30, DiskFree: 5 << 30},
		},
	}
	b.Alerts = ciAlerts(b, &ciSnapshot{})
	d := &CIDoctor{
		Lines: []CILine{
			{ForgeID: 1, Repo: "Acme/App", Base: "Release", Stalled: true, AtFront: 7200, Moving: 2, Front: &CILinePR{Number: 11, State: BabysitWatching}},
			{ForgeID: 1, Repo: "Acme/App", Base: "release", Stalled: true, AtFront: 7200, Moving: 2, Front: &CILinePR{Number: 12, State: BabysitWatching}},
			{ForgeID: 2, Repo: "Acme/App", Base: "Release", Stalled: true, AtFront: 7200, Moving: 2, Front: &CILinePR{Number: 11, State: BabysitWatching}},
		},
		Mains: []CIMain{
			{ForgeID: 1, Repo: "acme/waypoint", Branch: "main", Run: 42, Status: "failure", At: now.Add(-5 * time.Minute)},
			{ForgeID: 2, Repo: "acme/waypoint", Branch: "main", Run: 43, Status: "failure", At: now.Add(-5 * time.Minute)},
			{ForgeID: 1, Repo: "acme/waypoint", Branch: "Release", Run: 44, Status: "failure", At: now.Add(-5 * time.Minute)},
			{ForgeID: 1, Repo: "acme/waypoint", Branch: "release", Run: 45, Status: "failure", At: now.Add(-5 * time.Minute)},
		},
		Jobs: []CIDoctorJob{
			{Repo: "acme/app", Workflow: "ci.yml", Name: "test", Unreliable: true, Runs: 4, Success: 1, OnePR: 12},
			{Repo: "acme/app", Workflow: "CI.yml", Name: "Test", Unreliable: true, Runs: 4, Success: 1, OnePR: 12},
			{Repo: "acme/app", Workflow: "nightly.yml", Name: "test", Unreliable: true, Runs: 4, Success: 1, OnePR: 12},
		},
	}
	doctorFindings(d, b, now)
	doctorBottleneck(d)
	if d.Bottleneck.Kind != "stalled" || d.Bottleneck.ForgeID != 1 || d.Bottleneck.Base != "Release" {
		t.Errorf("doctorBottleneck = %+v, want kind=stalled forge_id=1 base=Release", d.Bottleneck)
	}
	raw, err := json.Marshal(d.Findings)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []struct {
		Kind string `json:"kind"`
		Key  string `json:"key"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, f := range decoded {
		if f.Key == "" {
			t.Errorf("finding kind=%q serialized empty JSON key", f.Kind)
		}
		seen[f.Key]++
	}
	// Two urgent runs of the same workflow (RunID 901 and 902) must share ONE stable
	// workflow-scoped key rather than re-alerting per RunID (c12101).
	if seen["urgent_lane_missed:1:acme/app:ci.yml"] != 2 {
		t.Errorf("urgent_lane_missed workflow key count = %d, want 2 (same key across both runs): %+v", seen["urgent_lane_missed:1:acme/app:ci.yml"], decoded)
	}
	for _, want := range []string{
		"urgent_lane_missed:1:acme/app:CI.yml",
		"line_stalled:1:acme/app:Release",
		"line_stalled:1:acme/app:release",
		"line_stalled:2:acme/app:Release",
		"main_red:1:acme/waypoint:main",
		"main_red:2:acme/waypoint:main",
		"main_red:1:acme/waypoint:Release",
		"main_red:1:acme/waypoint:release",
		"pool_idle_with_queue",
		"no_runner:ubuntu-22.04",
		"no_runner:Ubuntu-22.04",
		"no_runner:ubuntu-24.04",
		"host:1:build-1:low_disk",
		"host:2:build-1:low_disk",
		"host:1:build-2:docker_disk",
		"job_overrun:hidden:1:501",
		"job_overrun:hidden:1:502",
		"job_overrun:1:acme/app:ci.yml:700:601",
		"job_overrun:1:acme/app:CI.yml:701:602",
		"job_overrun:1:acme/app:ci.yml:build",
		"job_overrun:1:acme/app:CI.yml:Build",
		"unreliable_job:acme/app:ci.yml:test",
		"unreliable_job:acme/app:CI.yml:Test",
		"unreliable_job:acme/app:nightly.yml:test",
		"job_fails_with_pr:acme/app:ci.yml:test:12",
		"job_fails_with_pr:acme/app:CI.yml:Test:12",
		"job_fails_with_pr:acme/app:nightly.yml:test:12",
	} {
		if seen[want] != 1 {
			t.Errorf("canonical key %q count = %d, want 1 in %+v", want, seen[want], decoded)
		}
	}

	// c12100: host_no_progress keys include forge_id so same host name on two forges stays distinct.
	stuckStart := now.Add(-2 * doctorNoProgress).UnixMilli()
	oldEnd := now.Add(-3 * doctorNoProgress).UnixMilli()
	freshRep := now.Add(-time.Minute).UnixMilli()
	noProg := noProgressFindings(
		[]ciHostRun{
			{forgeID: 1, host: "runner1", job: "j1", started: stuckStart, reported: freshRep},
			{forgeID: 1, host: "runner1", job: "j0", started: oldEnd - 1000, ended: oldEnd},
			{forgeID: 2, host: "runner1", job: "j2", started: stuckStart, reported: freshRep},
			{forgeID: 2, host: "runner1", job: "j0", started: oldEnd - 1000, ended: oldEnd},
		},
		map[int64][]CIHost{
			1: {{ForgeID: 1, Name: "runner1", Health: "ok", Running: 1}},
			2: {{ForgeID: 2, Name: "runner1", Health: "ok", Running: 1}},
		},
		CIDoctorPool{},
		now,
		func(int64, string) bool { return true },
	)
	npKeys := map[string]bool{}
	for _, f := range noProg {
		npKeys[f.Key] = true
	}
	if !npKeys["host_no_progress:1:runner1"] || !npKeys["host_no_progress:2:runner1"] {
		t.Errorf("host_no_progress keys = %v, want distinct per-forge keys", npKeys)
	}

	// stacks_churning (PR #963 + PR #913 reconciliation): canonical Key stays
	// stable across changing pass/churn counts while preserving ForgeID and
	// case-sensitive Base so wp report digest does not emit delta churn.
	churnDoc := func(forgeID int64, repo, base string, passed, lineChanged, batchSplit int) CIFinding {
		t.Helper()
		ended := passed + lineChanged + batchSplit + 1
		doc := &CIDoctor{
			Lines: []CILine{{
				ForgeID: forgeID, Repo: repo, Base: base, Project: "APP",
				Stacks: CIStackStats{
					Tried:     ended,
					Passed:    passed,
					Failed:    1,
					Cancelled: lineChanged + batchSplit,
					Reasons: map[string]int{
						endLineChanged: lineChanged,
						endBatchSplit:  batchSplit,
					},
				},
			}},
		}
		doctorFindings(doc, &CIBoard{}, now)
		for _, f := range doc.Findings {
			if f.Kind == "stacks_churning" {
				return f
			}
		}
		t.Fatalf("expected stacks_churning finding for %s %s, got %+v", repo, base, doc.Findings)
		return CIFinding{}
	}
	ch1 := churnDoc(1, "Acme/App", "Release", 2, 5, 2)
	ch2 := churnDoc(1, "acme/app", "Release", 3, 7, 1)
	if ch1.Key != "stacks_churning:1:acme/app:Release" {
		t.Errorf("stacks_churning key = %q, want %q", ch1.Key, "stacks_churning:1:acme/app:Release")
	}
	if ch1.Key != ch2.Key {
		t.Errorf("stacks_churning key drifted across count changes: %q vs %q", ch1.Key, ch2.Key)
	}
	if ch1.Title == ch2.Title {
		t.Errorf("test setup should vary stacks_churning Title across counts: both %q", ch1.Title)
	}
	chLower := churnDoc(1, "Acme/App", "release", 2, 5, 2)
	chForge2 := churnDoc(2, "Acme/App", "Release", 2, 5, 2)
	if chLower.Key != "stacks_churning:1:acme/app:release" || chForge2.Key != "stacks_churning:2:acme/app:Release" {
		t.Errorf("stacks_churning base/forge scoping failed: lower=%q forge2=%q", chLower.Key, chForge2.Key)
	}
}

func TestAutopilotOverviewStepsTruncatedAndPausedReason(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	e.setClock(now)
	p := e.project(e.admin, "Alpha", "kanban")

	// Insert 105 recent autopilot steps (> autopilotStepsLimit=100) so AutopilotOverview
	// must report StepsTruncated=true and return 100 steps.
	for i := 0; i < autopilotStepsLimit+5; i++ {
		ts := now.Add(-time.Duration(i) * time.Minute).UnixMilli()
		if _, err := e.s.db.W.ExecContext(e.ctx,
			`INSERT INTO autopilot_steps(user_id, project_id, stop_at, state, reason, detail, due_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.admin.User.ID, p.ID, ts, StepStopped, StopLoop, fmt.Sprintf("step %d", i), ts, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	// Trigger a five-hour quota pause on the default active pool so Meter.PausedReason is populated canonically.
	fiveReset := now.Add(2 * time.Hour).UnixMilli()
	if err := e.s.RecordQuota(e.ctx, e.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     waypointAutopilotDefaults().autopilotModelSpec().QuotaPool,
		Session:  "usage-1",
		FiveHour: &QuotaWindow{Percent: 99, ResetsAt: fiveReset},
	}); err != nil {
		t.Fatal(err)
	}
	ov, err := e.s.AutopilotOverview(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !ov.StepsTruncated {
		t.Errorf("AutopilotOverview.StepsTruncated = false, want true when > %d steps exist", autopilotStepsLimit)
	}
	gotSteps := 0
	for _, ap := range ov.Projects {
		gotSteps += len(ap.Steps)
	}
	if gotSteps != autopilotStepsLimit {
		t.Errorf("AutopilotOverview returned %d steps, want cap %d", gotSteps, autopilotStepsLimit)
	}
	if ov.Meter == nil || ov.Meter.PausedBecause == "" || ov.Meter.PausedReason != PauseFiveHour {
		t.Errorf("AutopilotOverview.Meter paused=(%q, reason=%q), want non-empty reason=%q",
			ov.Meter.PausedBecause, ov.Meter.PausedReason, PauseFiveHour)
	}
}

// WP-2851: CIDoctor flags when an urgent merge-queue candidate push run is
// active on a forge that offers forgejo-ci-urgent, yet its waiting/running jobs
// did not ask for forgejo-ci-urgent.
func TestCIDoctorDetectsUrgentCandidateNotOnUrgentLane(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 25, 18, 40, 0, 0, time.UTC)
	e.setClock(now)
	p := e.project(e.admin, "Alpha", "kanban")
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID); err != nil {
		t.Fatal(err)
	}
	e.s.Forges = cl
	if err := e.s.SetCIPool(e.ctx, e.admin, f.ID, []CIPoolRunner{
		{Name: "runner-1", Labels: []string{"forgejo-ci", "forgejo-ci-heavy", "forgejo-ci-urgent"}, Capacity: 4},
	}); err != nil {
		t.Fatal(err)
	}
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50&status=waiting&status=running&status=blocked", map[string]any{"workflow_runs": []map[string]any{
		{"id": 200, "index_in_repo": 8170, "workflow_id": "ci.yml", "status": "waiting", "created": at(-2 * time.Minute),
			"stopped": "1970-01-01T00:00:00Z", "commit_sha": "bbb", "prettyref": "wp-queue/main/900-my3bj76t-urgent", "trigger_event": "push", "title": "Merge line candidate: main + #900",
			"html_url": "https://forge/acme/app/actions/runs/8170"},
	}})
	a.setReply("GET /repos/acme/app/actions/runs/200/jobs", []map[string]any{
		{"id": 2001, "run_id": 200, "name": "backend shard 1", "status": "waiting", "runs_on": []string{"forgejo-ci-heavy"}},
	})
	none := map[string]any{"workflow_runs": []map[string]any{}}
	a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50&status=running", none)
	a.setReply("GET /repos/acme/app/actions/tasks?page=1&limit=50", none)
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50", none)
	a.setReply("GET /admin/actions/runners?page=1&limit=50", 403)

	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	var missed, dupPool int
	var missedFinding CIFinding
	for _, f := range d.Findings {
		if f.Kind == "urgent_lane_missed" && f.Repo == "acme/app" {
			missed++
			missedFinding = f
		}
		if f.Kind == "pool" && strings.Contains(f.Title, "not on "+ciUrgentRunnerLabel) {
			dupPool++
		}
	}
	if missed != 1 || dupPool != 0 {
		t.Fatalf("expected 1 urgent_lane_missed and 0 duplicate pool findings, got missed=%d dupPool=%d (%+v)", missed, dupPool, d.Findings)
	}
	rawMissed, err := json.Marshal(missedFinding)
	if err != nil {
		t.Fatal(err)
	}
	var decodedMissed struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(rawMissed, &decodedMissed); err != nil {
		t.Fatal(err)
	}
	if decodedMissed.Key == "" || !strings.HasPrefix(decodedMissed.Key, "urgent_lane_missed:") {
		t.Errorf("urgent_lane_missed JSON key = %q, want canonical urgent_lane_missed:* key", decodedMissed.Key)
	}
	// wp ci status (CIBoard.Alerts) surfaces the same warning directly.
	b, err := e.s.CIBoard(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !hasAlert(b, "not on "+ciUrgentRunnerLabel) {
		t.Errorf("CIBoard missing urgent_lane_missed alert: %+v", b.Alerts)
	}
	// Audit #6237.2: global Prometheus gauge tracks fleet-wide urgent lane runs
	// from the unfiltered snapshot and is NOT clobbered when a non-admin user
	// without project access calls CIBoard.
	if got := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); got != 1 {
		t.Errorf("missed gauge after admin read = %v, want 1", got)
	}
	vera := e.user("vera", false)
	vb, err := e.s.CIBoard(e.ctx, vera)
	if err != nil {
		t.Fatal(err)
	}
	if hasAlert(vb, "not on "+ciUrgentRunnerLabel) {
		t.Errorf("hidden project leaked urgent_lane_missed alert to non-member: %+v", vb.Alerts)
	}
	if got := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); got != 1 {
		t.Errorf("missed gauge clobbered by non-admin read = %v, want 1", got)
	}

	// Audit #6237.1: SweepCIHealth automatically notifies admins when urgent
	// lane routing fails, and deduplicates repeat sweeps.
	e.s.SweepCIHealth(e.ctx)
	e.s.SweepCIHealth(e.ctx)
	var notified int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM notifications WHERE kind = ? AND user_id = ? AND title LIKE ?`,
		NotifyCI, e.admin.User.ID, "%not on "+ciUrgentRunnerLabel+"%").Scan(&notified); err != nil || notified != 1 {
		t.Errorf("SweepCIHealth urgent_lane_missed notifications = %d (err=%v), want 1", notified, err)
	}

	// Audit #6237.3: event mismatches (push to main matching urgent PR SHA,
	// pull_request on wp-queue/*-urgent without label, workflow_dispatch, and
	// schedule) must not fire urgent_lane_missed.
	dMismatch := &CIDoctor{}
	doctorFindings(dMismatch, &CIBoard{
		Pools: []CIPool{{ForgeID: f.ID, Runners: []CIPoolRunner{{Name: "runner-1", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}}}},
		Runs: []CIRun{
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 201, RunNumber: 8171, Event: "push", Ref: "main", PR: &CIPRRef{Number: 900, Urgent: true}}},
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 202, RunNumber: 8172, Event: "pull_request", Ref: "wp-queue/main/900-abc-urgent"}},
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 203, RunNumber: 8173, Event: "workflow_dispatch", Ref: "feat-urgent", PR: &CIPRRef{Number: 900, Urgent: true}}},
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 204, RunNumber: 8174, Event: "schedule", Ref: "main", PR: &CIPRRef{Number: 900, Urgent: true}}},
		},
		Queued: []CIJob{
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 201}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}},
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 202}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}},
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 203}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}},
			{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 204}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}},
		},
	}, now)
	if slices.ContainsFunc(dMismatch.Findings, func(f CIFinding) bool { return f.Kind == "urgent_lane_missed" }) {
		t.Errorf("unexpected urgent_lane_missed on event mismatch: %+v", dMismatch.Findings)
	}

	// Stale snapshot (d.forgeUnread): SweepCIHealth must not send stale
	// urgent_lane_missed notifications when the forge cannot be refreshed, even
	// though CIDoctor still carries the stale snapshot's urgent_lane_missed finding.
	if _, err := e.s.db.W.ExecContext(e.ctx, `DELETE FROM notifications; DELETE FROM server_settings WHERE key LIKE ?`, ciNotifiedKey+"%"); err != nil {
		t.Fatal(err)
	}
	e.s.ciBoard.mu.Lock()
	e.s.ciBoard.at = now.Add(-time.Hour)
	e.s.ciBoard.staleWhy = errors.New("forge timeout")
	e.s.ciBoard.retryAfter = now.Add(5 * time.Minute)
	e.s.ciBoard.mu.Unlock()
	dStale, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !dStale.forgeUnread || !slices.ContainsFunc(dStale.Findings, func(f CIFinding) bool { return f.Kind == "urgent_lane_missed" }) {
		t.Fatalf("expected stale urgent_lane_missed with forgeUnread=true, got forgeUnread=%v findings=%+v", dStale.forgeUnread, dStale.Findings)
	}
	e.s.SweepCIHealth(e.ctx)
	var staleNotified int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM notifications WHERE kind = ? AND user_id = ? AND title LIKE ?`,
		NotifyCI, e.admin.User.ID, "%not on "+ciUrgentRunnerLabel+"%").Scan(&staleNotified); err != nil || staleNotified != 0 {
		t.Errorf("SweepCIHealth sent %d stale urgent_lane_missed notifications while forge unread (err=%v), want 0", staleNotified, err)
	}
	e.s.ciBoard.mu.Lock()
	e.s.ciBoard.staleWhy = nil
	e.s.ciBoard.retryAfter = time.Time{}
	e.s.ciBoard.mu.Unlock()

	// Once routed to forgejo-ci-urgent, the finding disappears and the gauge
	// flips from missed=1 to routed=1.
	a.setReply("GET /repos/acme/app/actions/runs/200/jobs", []map[string]any{
		{"id": 2001, "run_id": 200, "name": "backend shard 1", "status": "waiting", "runs_on": []string{"forgejo-ci-urgent"}},
	})
	e.setClock(now.Add(2 * time.Minute))
	d, err = e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "urgent_lane_missed" }) {
		t.Errorf("unexpected urgent_lane_missed once routed to forgejo-ci-urgent: %+v", d.Findings)
	}
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 1 || gotM != 0 {
		t.Errorf("gauges once routed = (routed=%v, missed=%v), want (1, 0)", gotR, gotM)
	}

	// Observed (empty-labels) pools do not advertise forgejo-ci-urgent, so no
	// false alarm is emitted.
	dObs := &CIDoctor{}
	doctorFindings(dObs, &CIBoard{
		Pools:  []CIPool{{ForgeID: f.ID, Runners: []CIPoolRunner{{Name: "pool", Capacity: 4}}}},
		Runs:   []CIRun{{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 200, RunNumber: 8170, Ref: "wp-queue/main/900-my3bj76t-urgent", Urgent: true}}},
		Queued: []CIJob{{CIRef: CIRef{ForgeID: f.ID, Repo: "acme/app", RunID: 200, RunNumber: 8170}, Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}}},
	}, now)
	if slices.ContainsFunc(dObs.Findings, func(f CIFinding) bool { return f.Kind == "urgent_lane_missed" }) {
		t.Errorf("unexpected urgent_lane_missed on observed pool: %+v", dObs.Findings)
	}

	// Pre-label PR run: PR is now labeled ci-urgent in DB, but the active run's
	// event_payload had no ci-urgent label when it started -> no false alarm;
	// a run whose event_payload had ci-urgent -> detected. Also verify unknown
	// jobs are ignored consistently by both noteUrgentLaneMetrics and doctor.
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, head_sha, url, labels, created_at, updated_at)
		VALUES (?, 'acme/app', 901, 'Late urgent PR', 'open', 'ccc', 'https://forge/acme/app/pulls/901', '["ci-urgent"]', ?, ?)`,
		f.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50&status=waiting&status=running&status=blocked", map[string]any{"workflow_runs": []map[string]any{
		{"id": 300, "index_in_repo": 8180, "workflow_id": "ci.yml", "status": "waiting", "created": at(-1 * time.Minute),
			"stopped": "1970-01-01T00:00:00Z", "commit_sha": "ccc", "prettyref": "feat-901", "trigger_event": "pull_request",
			"title": "Late urgent PR", "html_url": "https://forge/acme/app/actions/runs/8180",
			"event_payload": `{"pull_request":{"title":"Late urgent PR","labels":[]}}`},
		{"id": 301, "index_in_repo": 8181, "workflow_id": "ci.yml", "status": "waiting", "created": at(-1 * time.Minute),
			"stopped": "1970-01-01T00:00:00Z", "commit_sha": "ddd", "prettyref": "wp-queue/main/902-abc-urgent", "trigger_event": "push",
			"title": "Merge line candidate: main + #902", "html_url": "https://forge/acme/app/actions/runs/8181"},
	}})
	a.setReply("GET /repos/acme/app/actions/runs/300/jobs", []map[string]any{
		{"id": 3001, "run_id": 300, "name": "backend shard 1", "status": "waiting", "runs_on": []string{"forgejo-ci-heavy"}},
	})
	a.setReply("GET /repos/acme/app/actions/runs/301/jobs", []map[string]any{
		{"id": 3011, "run_id": 301, "name": "backend shard 1", "status": "waiting", "runs_on": []string{"forgejo-ci-heavy"}},
		{"id": 3012, "run_id": 301, "name": "lint", "status": "unknown", "runs_on": []string{"forgejo-ci-urgent"}},
	})
	e.setClock(now.Add(4 * time.Minute))
	dPre, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	var preLabelFired, unknownMissed int
	for _, fn := range dPre.Findings {
		if fn.Kind != "urgent_lane_missed" {
			continue
		}
		if strings.Contains(fn.Title, "#8180") {
			preLabelFired++
		}
		if strings.Contains(fn.Title, "#8181") {
			unknownMissed++
		}
	}
	if preLabelFired != 0 {
		t.Errorf("pre-label PR run #8180 falsely triggered urgent_lane_missed: %+v", dPre.Findings)
	}
	if unknownMissed != 1 {
		t.Errorf("run #8181 with waiting heavy + unknown urgent job: doctor missed=%d, want 1", unknownMissed)
	}
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("gauges for #8180 (pre-label) + #8181 (unknown urgent job) = (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}

	// Audit #6416.2: a blocked downstream job on forgejo-ci-urgent must not
	// suppress urgent_lane_missed while an active (waiting/running) upstream job
	// waits on a regular runner.
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50&status=waiting&status=running&status=blocked", map[string]any{"workflow_runs": []map[string]any{
		{"id": 302, "index_in_repo": 8182, "workflow_id": "ci.yml", "status": "waiting", "created": at(-1 * time.Minute),
			"stopped": "1970-01-01T00:00:00Z", "commit_sha": "eee", "prettyref": "wp-queue/main/903-abc-urgent", "trigger_event": "push",
			"title": "Merge line candidate: main + #903", "html_url": "https://forge/acme/app/actions/runs/8182"},
	}})
	a.setReply("GET /repos/acme/app/actions/runs/302/jobs", []map[string]any{
		{"id": 3021, "run_id": 302, "name": "backend shard 1", "status": "waiting", "runs_on": []string{"forgejo-ci-heavy"}},
		{"id": 3022, "run_id": 302, "name": "backend", "status": "blocked", "runs_on": []string{"forgejo-ci-urgent"}},
	})
	e.setClock(now.Add(6 * time.Minute))
	dBlocked, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(dBlocked.Findings, func(fn CIFinding) bool {
		return fn.Kind == "urgent_lane_missed" && strings.Contains(fn.Title, "#8182")
	}) {
		t.Errorf("blocked urgent job suppressed urgent_lane_missed for #8182: %+v", dBlocked.Findings)
	}
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("gauges for #8182 (waiting heavy + blocked urgent) = (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}

	// Audit #6416.4: noteUrgentLaneMetrics must not clobber gauges to 0 when
	// ciHosts fails, and must still count populated active/jobs on a repo whose
	// d.err reflects a history-only error.
	canceledCtx, cancel := context.WithCancel(e.ctx)
	cancel()
	e.s.noteUrgentLaneMetrics(canceledCtx, &ciSnapshot{
		repos: []*ciRepoData{{ref: ciRepoRef{forge: f, repo: "acme/app"}}},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("cancelled ctx clobbered urgent-lane gauges to (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		pools: map[int64][]CIPoolRunner{
			f.ID: {{Name: "runner-1", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}},
		},
		repos: []*ciRepoData{{
			ref: ciRepoRef{forge: f, repo: "acme/app"},
			err: errors.New("history read failed"),
			active: []ActionRun{{
				ID: 303, Index: 8183, WorkflowID: "ci.yml", Status: "waiting",
				PrettyRef: "wp-queue/main/904-abc-urgent", Event: "push",
			}},
			jobs: map[int64][]ActionJob{
				303: {{ID: 3031, RunID: 303, Name: "backend shard 1", Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}}},
			},
		}},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("history-error repo clobbered gauges to (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	// c12230: failed ActionRuns (d.err != nil, d.jobs == nil) or failed
	// ActionJobs (missing run entry in d.jobs) must not clobber gauges to 0.
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		pools: map[int64][]CIPoolRunner{
			f.ID: {{Name: "runner-1", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}},
		},
		repos: []*ciRepoData{{
			ref: ciRepoRef{forge: f, repo: "acme/app"},
			err: errors.New("ActionRuns 502"),
		}},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("ActionRuns failure clobbered gauges to (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		pools: map[int64][]CIPoolRunner{
			f.ID: {{Name: "runner-1", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}},
		},
		repos: []*ciRepoData{{
			ref: ciRepoRef{forge: f, repo: "acme/app"},
			err: errors.New("ActionJobs 502"),
			active: []ActionRun{{
				ID: 304, Index: 8184, WorkflowID: "ci.yml", Status: "waiting",
				PrettyRef: "wp-queue/main/905-abc-urgent", Event: "push",
			}},
			jobs: map[int64][]ActionJob{},
		}},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("ActionJobs failure clobbered gauges to (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	// c12441: with no configured or reported pool, a failed runner read says
	// nothing about the lane and must not clobber the gauges either.
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		runners: map[int64]ciRunners{f.ID: {err: errors.New("ActionRunners 502")}},
		repos:   []*ciRepoData{{ref: ciRepoRef{forge: f, repo: "acme/app"}}},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("ActionRunners failure clobbered gauges to (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	// Likewise a failed pull request read, for a run only labels could place.
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		prsUnread: true,
		pools: map[int64][]CIPoolRunner{
			f.ID: {{Name: "runner-1", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}},
		},
		repos: []*ciRepoData{{
			ref:    ciRepoRef{forge: f, repo: "acme/app"},
			active: []ActionRun{{ID: 305, Status: "waiting", Event: "pull_request"}},
		}},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("pull request read failure clobbered gauges to (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	// A token that may not list runners never will: the gauges still follow.
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		runners: map[int64]ciRunners{f.ID: {err: errRunnersHidden}},
		repos:   []*ciRepoData{{ref: ciRepoRef{forge: f, repo: "acme/app"}}},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 0 {
		t.Errorf("hidden runners kept gauges at (routed=%v, missed=%v), want (0, 0)", gotR, gotM)
	}

	// Audit #6858.1: per-repo caching isolates partial read failures so one
	// repo's failed ActionRuns/ActionJobs/prsUnread or one forge's failed
	// runner discovery preserves that repo's last complete reading without
	// freezing unrelated healthy repos on the same or another forge.
	urgentPool := map[int64][]CIPoolRunner{
		f.ID: {{Name: "runner-1", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}},
	}
	// Seed acme/app with missed=1 and acme/other with (0, 0).
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		pools: urgentPool,
		repos: []*ciRepoData{
			{
				ref: ciRepoRef{forge: f, repo: "acme/app"},
				active: []ActionRun{{
					ID: 401, Index: 8201, WorkflowID: "ci.yml", Status: "waiting",
					PrettyRef: "wp-queue/main/910-abc-urgent", Event: "push",
				}},
				jobs: map[int64][]ActionJob{
					401: {{ID: 4011, RunID: 401, Name: "lint", Status: "waiting", RunsOn: []string{"forgejo-ci-heavy"}}},
				},
			},
			{ref: ciRepoRef{forge: f, repo: "acme/other"}},
		},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Fatalf("seed multi-repo gauges = (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	// acme/app ActionRuns fails while acme/other starts a routed urgent run:
	// acme/app keeps missed=1 AND acme/other updates routed=1.
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		pools: urgentPool,
		repos: []*ciRepoData{
			{
				ref: ciRepoRef{forge: f, repo: "acme/app"},
				err: errors.New("ActionRuns 502"),
			},
			{
				ref: ciRepoRef{forge: f, repo: "acme/other"},
				active: []ActionRun{{
					ID: 402, Index: 8202, WorkflowID: "ci.yml", Status: "running",
					PrettyRef: "wp-queue/main/911-abc-urgent", Event: "push",
				}},
				jobs: map[int64][]ActionJob{
					402: {{ID: 4021, RunID: 402, Name: "lint", Status: "running", RunsOn: []string{"forgejo-ci-urgent"}}},
				},
			},
		},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 1 || gotM != 1 {
		t.Errorf("one repo ActionRuns failure froze sibling repo: gauges = (routed=%v, missed=%v), want (1, 1)", gotR, gotM)
	}
	// acme/app ActionJobs fails while acme/other goes idle: acme/app keeps
	// missed=1 AND acme/other drops routed back to 0.
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		pools: urgentPool,
		repos: []*ciRepoData{
			{
				ref: ciRepoRef{forge: f, repo: "acme/app"},
				active: []ActionRun{{
					ID: 403, Index: 8203, WorkflowID: "ci.yml", Status: "waiting",
					PrettyRef: "wp-queue/main/912-abc-urgent", Event: "push",
				}},
				jobs: map[int64][]ActionJob{},
			},
			{ref: ciRepoRef{forge: f, repo: "acme/other"}},
		},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 0 || gotM != 1 {
		t.Errorf("one repo ActionJobs failure froze sibling repo: gauges = (routed=%v, missed=%v), want (0, 1)", gotR, gotM)
	}
	// Cross-forge isolation: forge f runner discovery fails transiently while
	// forge f2 has a routed urgent run.
	f2 := &Forge{ID: f.ID + 100, Name: "Forge2"}
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		runners: map[int64]ciRunners{f.ID: {err: errors.New("ActionRunners 502")}},
		pools: map[int64][]CIPoolRunner{
			f2.ID: {{Name: "runner-2", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}},
		},
		repos: []*ciRepoData{
			{ref: ciRepoRef{forge: f, repo: "acme/app"}},
			{
				ref: ciRepoRef{forge: f2, repo: "beta/svc"},
				active: []ActionRun{{
					ID: 501, Index: 9001, WorkflowID: "ci.yml", Status: "running",
					PrettyRef: "wp-queue/main/12-xyz-urgent", Event: "push",
				}},
				jobs: map[int64][]ActionJob{
					501: {{ID: 5011, RunID: 501, Name: "lint", Status: "running", RunsOn: []string{"forgejo-ci-urgent"}}},
				},
			},
		},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 1 || gotM != 1 {
		t.Errorf("one forge runner failure froze other forge: gauges = (routed=%v, missed=%v), want (1, 1)", gotR, gotM)
	}
	// Detaching acme/app prunes its cached missed=1 even while beta/svc stays live.
	e.s.noteUrgentLaneMetrics(e.ctx, &ciSnapshot{
		pools: map[int64][]CIPoolRunner{
			f2.ID: {{Name: "runner-2", Labels: []string{"forgejo-ci-urgent"}, Capacity: 2}},
		},
		repos: []*ciRepoData{
			{
				ref: ciRepoRef{forge: f2, repo: "beta/svc"},
				active: []ActionRun{{
					ID: 501, Index: 9001, WorkflowID: "ci.yml", Status: "running",
					PrettyRef: "wp-queue/main/12-xyz-urgent", Event: "push",
				}},
				jobs: map[int64][]ActionJob{
					501: {{ID: 5011, RunID: 501, Name: "lint", Status: "running", RunsOn: []string{"forgejo-ci-urgent"}}},
				},
			},
		},
	})
	if gotR, gotM := gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("routed")), gaugeVal(t, ciUrgentLaneRuns.WithLabelValues("missed")); gotR != 1 || gotM != 0 {
		t.Errorf("detached repo was not pruned: gauges = (routed=%v, missed=%v), want (1, 0)", gotR, gotM)
	}
}

// WP-2867: CIDoctor's merge-line front selection follows the canonical merge-line
// ordering (queueHolder -> red-base fixer -> ci-urgent -> armed_at -> number)
// without outbound forge calls, keeps queued/held PRs ahead of unqueued moving
// PRs, and keeps doctorCIWork positions consistent with Front.
func TestCIDoctorLineFrontCanonicalOrder(t *testing.T) {
	be, pr7 := armedBabysit(t)
	be.s.Wait()
	now := be.clockNow()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	openArmed := func(num int, title, sha string, armedAgo, queuedAgo time.Duration, queued bool) *PullRequest {
		t.Helper()
		p := bsPR
		p.Number, p.Title, p.HeadRef, p.HeadSHA = num, title, "branch-"+strings.Repeat("x", num), sha
		p.State = "draft"
		be.pullHook("opened", p)
		be.s.Wait()
		pr := be.pr(num)
		exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = ?, armed_by = ?, armed_style = 'merge' WHERE id = ?`,
			ms(-armedAgo), be.admin.User.ID, pr.ID)
		be.start(pr)
		be.s.Wait()
		var q any
		if queued {
			q = ms(-queuedAgo)
		}
		exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = ?, queued_at = ? WHERE id = ?`,
			ms(-armedAgo), q, pr.ID)
		exec(`UPDATE babysits SET state = 'watching', wait = 'in the merge line for main', created_at = ?, wait_at = ? WHERE pr_id = ? AND ended_at IS NULL`,
			ms(-armedAgo), ms(-armedAgo), pr.ID)
		return pr
	}
	setHeadCheck := func(sha, headState, checkName, checkState string) {
		t.Helper()
		exec(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = excluded.state, seen_at = excluded.seen_at`,
			pr7.ForgeID, pr7.Repo, sha, headState, now.UnixMilli())
		var id int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM ci_heads WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND sha = ?`,
			pr7.ForgeID, pr7.Repo, sha).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO ci_checks(head_id, name, state, updated_at) VALUES (?, ?, ?, ?)`, id, checkName, checkState, now.UnixMilli())
	}
	doctor := func() (*CIDoctor, CILine) {
		t.Helper()
		d, err := be.s.CIDoctor(be.ctx, be.admin)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Lines) != 1 {
			t.Fatalf("lines: %+v", d.Lines)
		}
		return d, d.Lines[0]
	}

	// #8: newer ci-urgent queued PR (10m old, about CI).
	pr8 := openArmed(8, "Fix flaky CI shard", "88888888888", 10*time.Minute, 5*time.Minute, true)
	exec(`UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = ?`, pr8.ID)

	// #7: older regular queued PR (4h old, about CI — would look stalled if picked as front).
	// Set after openArmed(#8) so #8's background start cannot clear #7's queued_at.
	exec(`UPDATE pull_requests SET title = 'Speed up CI pipeline', state = 'draft', wip_auto = 1, ready_at = NULL, armed_at = ?, queued_at = ? WHERE id = ?`,
		ms(-4*time.Hour), ms(-4*time.Hour), pr7.ID)
	exec(`UPDATE babysits SET state = 'watching', wait = 'in the merge line for main: 2nd', created_at = ?, wait_at = ? WHERE pr_id = ? AND ended_at IS NULL`,
		ms(-4*time.Hour), ms(-4*time.Hour), pr7.ID)

	// 1. Newer ci-urgent queued PR beats older regular queued PR, avoids false stall,
	// and assigns unique positions in CIWork (no duplicate Position: 1).
	d, l := doctor()
	if l.Front == nil || l.Front.Number != 8 || l.Front.Position != 1 {
		t.Fatalf("urgent queued PR: front = %+v, want #8 at position 1", l.Front)
	}
	if l.AtFront != 10*60 || l.Stalled {
		t.Errorf("urgent queued PR: at_front = %d, stalled = %v; want 600, false", l.AtFront, l.Stalled)
	}
	posByNum := map[int]int{}
	for _, w := range d.CIWork {
		posByNum[w.Number] = w.Position
	}
	if posByNum[8] != 1 || posByNum[7] != 2 {
		t.Errorf("CIWork positions = %v, want #8->1 #7->2", posByNum)
	}

	// 2. Red-base fixer queued PR beats both ci-urgent (#8) and older regular (#7),
	// while doctorLines makes ZERO outbound forge Contains calls (using s.baseRed cache).
	const baseTip = "base0red0tip"
	exec(`INSERT INTO branch_activity(forge_id, repo, branch, head_sha, pushed_at) VALUES (?, ?, 'main', ?, ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha`,
		pr7.ForgeID, pr7.Repo, baseTip, now.UnixMilli())
	setHeadCheck(baseTip, "failed", "ci / test (push)", CheckFailed)

	pr9 := openArmed(9, "Fix red main CI build", "99999999999", 5*time.Minute, 2*time.Minute, true)
	// Re-assert #7 and #8 remain queued after #9's background start.
	exec(`UPDATE pull_requests SET queued_at = ? WHERE id = ?`, ms(-4*time.Hour), pr7.ID)
	exec(`UPDATE pull_requests SET queued_at = ? WHERE id = ?`, ms(-5*time.Minute), pr8.ID)
	setHeadCheck(pr9.HeadSHA, "passed", "ci / test (pull_request)", CheckSuccess)

	containsCalls := 0
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		containsCalls++
		return sha == baseTip && headSHA == pr9.HeadSHA, nil
	})
	be.s.baseRed.Clear()

	// Cold cache: CIDoctor and collectMergeLineStatuses must NOT issue outbound Contains calls.
	_, l = doctor()
	if containsCalls != 0 {
		t.Fatalf("cold cache CIDoctor made %d forge Contains calls, want 0", containsCalls)
	}
	if l.Front == nil || l.Front.Number != 8 {
		t.Fatalf("cold cache without ancestry cache: front = %+v, want ci-urgent #8", l.Front)
	}
	if _, _, pErr, fErr := be.s.collectMergeLineStatuses(be.ctx, be.p.ID, now, true); pErr != nil || fErr != nil {
		t.Fatalf("collectMergeLineStatuses: projErr=%v fleetErr=%v", pErr, fErr)
	}
	if containsCalls != 0 {
		t.Fatalf("cold cache collectMergeLineStatuses made %d forge Contains calls, want 0", containsCalls)
	}

	// Warm the ancestry cache via canonical lineOrder (as the merge line does in production),
	// then verify CIDoctor picks fixer #9 with zero additional forge calls and unique positions.
	if _, _, err := be.s.lineOrder(be.ctx, []*PullRequest{be.pr(7), be.pr(8), be.pr(9)}, baseTip); err != nil {
		t.Fatal(err)
	}
	containsCalls = 0
	d, l = doctor()
	if containsCalls != 0 {
		t.Fatalf("warm cache CIDoctor made %d forge Contains calls, want 0", containsCalls)
	}
	if l.Front == nil || l.Front.Number != 9 {
		t.Fatalf("red-base fixer queued PR: front = %+v, want #9", l.Front)
	}
	if l.AtFront != 5*60 || l.Stalled {
		t.Errorf("red-base fixer queued PR: at_front = %d, stalled = %v; want 300, false", l.AtFront, l.Stalled)
	}
	posByNum = map[int]int{}
	for _, w := range d.CIWork {
		posByNum[w.Number] = w.Position
	}
	if posByNum[9] != 1 || posByNum[8] != 2 || posByNum[7] != 3 {
		t.Errorf("CIWork positions with fixer = %v, want #9->1 #8->2 #7->3", posByNum)
	}

	// 3. Marked-ready queueHolder (#7) beats both fixer (#9) and ci-urgent (#8),
	// even when queueHolder has queued_at = NULL.
	exec(`UPDATE pull_requests SET state = 'open', wip_auto = 1, ready_at = ?, queued_at = NULL WHERE id = ?`, ms(-2*time.Minute), pr7.ID)
	_, l = doctor()
	if l.Front == nil || l.Front.Number != 7 {
		t.Fatalf("marked-ready holder (unqueued): front = %+v, want #7", l.Front)
	}

	// 4. Queued regular PR (#7) beats unqueued ci-urgent (#8) and unqueued fixer (#9),
	// and an unqueued fixer (#9) does not steal the fixer slot from a queued fixer (#10).
	exec(`UPDATE pull_requests SET state = 'draft', ready_at = NULL, queued_at = ? WHERE id = ?`, ms(-4*time.Hour), pr7.ID)
	exec(`UPDATE pull_requests SET queued_at = NULL WHERE id IN (?, ?)`, pr8.ID, pr9.ID)
	_, l = doctor()
	if l.Front == nil || l.Front.Number != 7 {
		t.Fatalf("queued regular vs unqueued urgent/fixer: front = %+v, want #7", l.Front)
	}

	pr10 := openArmed(10, "Fix red main too", "aaaaaaaaaaa", 3*time.Minute, time.Minute, true)
	exec(`UPDATE pull_requests SET queued_at = ? WHERE id = ?`, ms(-4*time.Hour), pr7.ID)
	setHeadCheck(pr10.HeadSHA, "passed", "ci / test (pull_request)", CheckSuccess)
	be.s.baseRed.Store("holds:"+baseTip+":"+pr9.HeadSHA, true)
	be.s.baseRed.Store("holds:"+baseTip+":"+pr10.HeadSHA, true)
	_, l = doctor()
	if l.Front == nil || l.Front.Number != 10 {
		t.Fatalf("queued fixer behind unqueued fixer: front = %+v, want #10", l.Front)
	}

	// 5. When no PR is queued yet, canonical order still applies among unqueued moving PRs.
	exec(`UPDATE pull_requests SET queued_at = NULL WHERE id IN (?, ?)`, pr7.ID, pr10.ID)
	be.s.baseRed.Clear()
	_, l = doctor()
	if l.Front == nil || l.Front.Number != 8 {
		t.Fatalf("all unqueued with ci-urgent: front = %+v, want #8", l.Front)
	}

	// 6. A DB error reading branch_activity degrades gracefully to lineSort(candidates, 0)
	// rather than dropping lines from CIDoctor or aborting collectMergeLineStatuses,
	// while surfacing the incomplete fixer ordering in CIDoctor.Missing (c12291).
	exec(`ALTER TABLE branch_activity RENAME TO branch_activity_away`)
	t.Cleanup(func() {
		_, _ = be.s.db.W.ExecContext(be.ctx, `ALTER TABLE branch_activity_away RENAME TO branch_activity`)
	})
	d, l = doctor()
	if l.Front == nil || l.Front.Number != 8 {
		t.Fatalf("branch_activity error fallback: front = %+v, want ci-urgent #8", l.Front)
	}
	if !slices.ContainsFunc(d.Missing, func(m string) bool { return strings.Contains(m, "red-base fixer order") }) {
		t.Errorf("branch_activity error: Missing = %q, want red-base fixer order notice", d.Missing)
	}
	if !slices.ContainsFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "doctor_partial" }) {
		t.Errorf("branch_activity error: expected doctor_partial finding, got %+v", d.Findings)
	}
	if _, _, pErr, fErr := be.s.collectMergeLineStatuses(be.ctx, be.p.ID, now, true); pErr != nil || fErr != nil {
		t.Fatalf("collectMergeLineStatuses on branch_activity error: projErr=%v fleetErr=%v", pErr, fErr)
	}
	exec(`ALTER TABLE branch_activity_away RENAME TO branch_activity`)
}

// WP-2867 / PR #923 c12108, c12290, c12292, c12293, audit #6491.1, #6491.2, #6523.1:
// doctorCIWork refreshes canonical positions via orderDoctorMoving whenever a
// line has no precomputed positions (synthetic CILine) or its moving membership
// drifted after doctorLine ran — never returning a stale non-zero position for
// a PR that became needs_person/resting/unwatched (c12292), never mixing
// canonical positions with armed-time lineAhead ranks (c12293), and always
// scoping lookups by each line's ForgeID + Base rather than repo name alone.
func TestDoctorCIWorkCanonicalPositionsAndScoping(t *testing.T) {
	be, pr7 := armedBabysit(t)
	be.s.Wait()
	now := be.clockNow()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	openArmedOn := func(num int, title, base, sha string, armedAgo time.Duration, state string) *PullRequest {
		t.Helper()
		p := bsPR
		p.Number, p.Title, p.HeadRef, p.BaseRef, p.HeadSHA = num, title, "br-"+strings.Repeat("y", num), base, sha
		p.State = "draft"
		be.pullHook("opened", p)
		be.s.Wait()
		pr := be.pr(num)
		exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = ?, armed_by = ?, armed_style = 'merge', queued_at = ? WHERE id = ?`,
			ms(-armedAgo), be.admin.User.ID, ms(-armedAgo), pr.ID)
		be.start(pr)
		be.s.Wait()
		exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = ?, queued_at = ? WHERE id = ?`,
			ms(-armedAgo), ms(-armedAgo), pr.ID)
		exec(`UPDATE babysits SET state = ?, wait = 'waiting', created_at = ?, wait_at = ? WHERE pr_id = ? AND ended_at IS NULL`,
			state, ms(-armedAgo), ms(-armedAgo), pr.ID)
		return pr
	}

	// #7 on main (regular, oldest, watching);
	// #9 on main (regular, 2nd armed, currently needs_person);
	// #8 on main (ci-urgent, newest armed, watching);
	// #10 on release (watching, unmapped synthetic line).
	pr9 := openArmedOn(9, "Fix CI workflow lint", "main", "9999999aaaa", 2*time.Hour, BabysitNeedsPerson)
	pr8 := openArmedOn(8, "Fix CI merge line order", "main", "8888888aaaa", time.Hour, BabysitWatching)
	openArmedOn(10, "Fix CI release pipeline", "release", "1010101aaaa", 30*time.Minute, BabysitWatching)
	// Set pr7/pr9/pr8 queued_at and states after all openArmedOn background starts settle
	// so earlier background sweeps cannot clear queued_at.
	exec(`UPDATE pull_requests SET title = 'Fix CI runner queue', state = 'draft', wip_auto = 1, ready_at = NULL, armed_at = ?, queued_at = ? WHERE id = ?`,
		ms(-3*time.Hour), ms(-3*time.Hour), pr7.ID)
	exec(`UPDATE babysits SET state = 'watching', wait = 'waiting', created_at = ?, wait_at = ? WHERE pr_id = ? AND ended_at IS NULL`,
		ms(-3*time.Hour), ms(-3*time.Hour), pr7.ID)
	exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, ready_at = NULL, armed_at = ?, queued_at = ? WHERE id = ?`,
		ms(-2*time.Hour), ms(-2*time.Hour), pr9.ID)
	exec(`UPDATE babysits SET state = ?, wait = 'waiting', created_at = ?, wait_at = ? WHERE pr_id = ? AND ended_at IS NULL`,
		BabysitNeedsPerson, ms(-2*time.Hour), ms(-2*time.Hour), pr9.ID)
	exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', state = 'draft', wip_auto = 1, ready_at = NULL, armed_at = ?, queued_at = ? WHERE id = ?`,
		ms(-time.Hour), ms(-time.Hour), pr8.ID)
	exec(`UPDATE babysits SET state = ?, wait = 'waiting', created_at = ?, wait_at = ? WHERE pr_id = ? AND ended_at IS NULL`,
		BabysitWatching, ms(-time.Hour), ms(-time.Hour), pr8.ID)

	// Second forge with the same owner/repo ("me/app") and PR #7 on main to verify ForgeID scoping.
	f2, err := be.s.CreateForge(be.ctx, be.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("f2"), BaseURL: ptr("https://git2.example.com"), Token: ptr("t2")})
	if err != nil {
		t.Fatal(err)
	}
	f2PR := ForgePR{
		Number:  7,
		Title:   "Fix CI mirror runner",
		Author:  "sam",
		URL:     "https://git2.example.com/me/app/pulls/7",
		HeadRef: "mirror-7",
		HeadSHA: "fffffff1111",
		BaseRef: "main",
		State:   "draft",
	}
	f2Rec, err := be.s.recordPR(be.ctx, f2, pr7.Repo, &f2PR, false)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE pull_requests SET title = 'Fix CI mirror runner', outside = 0, state = 'draft', wip_auto = 1, armed_at = ?, armed_by = ?, armed_style = 'merge', queued_at = ? WHERE id = ?`,
		ms(-10*time.Minute), be.admin.User.ID, ms(-10*time.Minute), f2Rec.ID)
	exec(`INSERT INTO babysits(pr_id, owner_id, state, wait, head_sha, created_at, wait_at, updated_at) VALUES (?, ?, ?, 'waiting', 'fffffff1111', ?, ?, ?)`,
		f2Rec.ID, be.admin.User.ID, BabysitWatching, ms(-10*time.Minute), ms(-10*time.Minute), now.UnixMilli())

	// Case 1 (c12290, c12292, 6523.1): stale l.positions still lists #9 (now needs_person)
	// at position 2; doctorCIWork must report #9 present with Position == 0 (never stale 2),
	// refresh #8 -> 1 and #7 -> 2, keep unmapped release line (#10 -> 1) independent,
	// and keep forge 2 (#7 -> 4) isolated from forge 1.
	d := &CIDoctor{
		Lines: []CILine{
			{
				ForgeID:   pr7.ForgeID,
				Repo:      pr7.Repo,
				Base:      "main",
				Armed:     3,
				Front:     &CILinePR{Number: 8},
				positions: map[int]int{8: 1, 9: 2, 7: 3}, // #9 transitioned to needs_person after doctorLine
			},
			{
				ForgeID:   pr7.ForgeID,
				Repo:      pr7.Repo,
				Base:      "release",
				Armed:     1,
				Front:     &CILinePR{Number: 10},
				positions: nil, // mixed synthetic struct: unmapped line alongside mapped line for same repo
			},
			{
				ForgeID:   f2.ID,
				Repo:      pr7.Repo,
				Base:      "main",
				Armed:     1,
				positions: map[int]int{7: 4}, // distinct position on forge 2 for same repo + PR number
			},
		},
	}
	if err := be.s.doctorCIWork(be.ctx, be.admin, d, now); err != nil {
		t.Fatalf("doctorCIWork (stale needs_person): %v", err)
	}
	posByURL := map[string]int{}
	for _, w := range d.CIWork {
		posByURL[w.URL] = w.Position
	}
	assertPos := func(label, url string, want int) {
		t.Helper()
		got, ok := posByURL[url]
		if !ok {
			t.Errorf("%s (%s) missing from CIWork; got %+v", label, url, posByURL)
			return
		}
		if got != want {
			t.Errorf("%s position = %d, want %d", label, got, want)
		}
	}
	assertPos("forge1 #8 (ci-urgent)", pr8.URL, 1)
	assertPos("forge1 #7 (regular)", pr7.URL, 2)
	assertPos("forge1 #9 (needs_person)", pr9.URL, 0)
	assertPos("forge1 #10 (unmapped release line)", be.pr(10).URL, 1)
	assertPos("forge2 #7 (distinct forge)", "https://git2.example.com/me/app/pulls/7", 4)

	// Case 2 (c12293): #9 resumes moving (watching) after doctorLine computed
	// l.positions = {#8: 1, #7: 2}. Recomputing with canonical ordering must give
	// #8 -> 1 (ci-urgent), #7 -> 2 (armed first), #9 -> 3 (armed second) — never
	// mixing canonical ranks with armed-time lineAhead (which would give #9 -> 2).
	exec(`UPDATE babysits SET state = ? WHERE pr_id = ? AND ended_at IS NULL`, BabysitWatching, pr9.ID)
	d2 := &CIDoctor{
		Lines: []CILine{
			{
				ForgeID:   pr7.ForgeID,
				Repo:      pr7.Repo,
				Base:      "main",
				Armed:     3,
				Front:     &CILinePR{Number: 8},
				positions: map[int]int{8: 1, 7: 2}, // #9 absent because it resumed after doctorLine
			},
		},
	}
	if err := be.s.doctorCIWork(be.ctx, be.admin, d2, now); err != nil {
		t.Fatalf("doctorCIWork (resumed PR): %v", err)
	}
	posByURL = map[string]int{}
	for _, w := range d2.CIWork {
		posByURL[w.URL] = w.Position
	}
	assertPos("resumed case #8 (ci-urgent)", pr8.URL, 1)
	assertPos("resumed case #7 (regular, oldest)", pr7.URL, 2)
	assertPos("resumed case #9 (regular, resumed)", pr9.URL, 3)
}
