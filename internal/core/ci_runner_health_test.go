package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The line one project's jobs really ended on (2026-11-10): the job ran out
// of its own timeout-minutes, and its logs say so only through act's cleanup
// failing.
func TestTimeLimitIsItsOwnFault(t *testing.T) {
	log := `⚙️ [runner]: context deadline exceeded\nunable to copy "/var/run/act/workflow/SUMMARY.md" from container`
	f := logRunnerFault("--- running tests\n" + log + "\n")
	if f == nil || f.Kind != faultTimeLimit || !strings.Contains(f.What, "time limit") {
		t.Fatalf("time limit: %+v", f)
	}
	if !strings.Contains(f.Advice(), "timeout-minutes") {
		t.Errorf("advice: %q", f.Advice())
	}
	if d := logRunnerFault("Error response from daemon: context deadline exceeded while pulling image\n"); d != nil && d.Kind == faultTimeLimit {
		t.Errorf("a Docker timeout read as a time limit: %+v", d)
	}
}

// Both of the forge's log lines name the runner or its task.
func TestRunnerNameLines(t *testing.T) {
	for _, tt := range []struct{ line, name, task string }{
		{"Runner runner2 (version:v12.1.0) received task 29432 of job backend", "", "29432"},
		{"31623632-aaaa(version:v12.1.0) received task 29464 of job backend", "31623632-aaaa", "29464"},
	} {
		m := runnerNameRE.FindStringSubmatch(tt.line)
		if m == nil || m[1] != tt.name || m[2] != tt.task {
			t.Errorf("%q: %q", tt.line, m)
		}
	}
}

func TestFaultRerunState(t *testing.T) {
	r := faultRerun{sha: "abc", n: 3, first: 5, last: 6, streak: 2, kinds: "disk,dns"}
	if got := parseFaultRerun(r.String()); got != r {
		t.Fatalf("round trip: %+v", got)
	}
	if got := parseFaultRerun("abc 2 5 6"); got != (faultRerun{sha: "abc", n: 2, first: 5, last: 6}) {
		t.Fatalf("old state: %+v", got)
	}
	if b := parseBaseFault("abc 2 5 6 " + baseFaultAsked); b.n != 2 || b.ended != baseFaultAsked {
		t.Fatalf("old base state: %+v", b)
	}
	base := baseFault{faultRerun{sha: "abc", n: 3, first: 5, last: 6, streak: 3, kinds: "dns"}, baseFaultReported}
	if got := parseBaseFault(base.String()); got != base {
		t.Fatalf("base round trip: %+v", got)
	}
	noKinds := faultRerun{sha: "abc", n: 1, first: 5, last: 6, streak: 1}
	if got := parseFaultRerun(noKinds.String()); got != noKinds {
		t.Fatalf("no kinds: %+v", got)
	}
}

func TestFaultBackoff(t *testing.T) {
	for streak, want := range map[int]time.Duration{0: 0, 1: 5 * time.Minute, 2: 10 * time.Minute, 3: 20 * time.Minute, 5: 80 * time.Minute, 6: 2 * time.Hour, 60: 2 * time.Hour} {
		if got := faultBackoff(streak); got != want {
			t.Errorf("streak %d: %v, want %v", streak, got, want)
		}
	}
	r := faultRerun{sha: "abc", n: 4, last: 1000, streak: 4, kinds: "disk"}
	if r.noteKinds("disk") || r.streak != 4 {
		t.Fatalf("same kinds: %+v", r)
	}
	if !r.noteKinds("dns") || r.streak != 0 || r.n != 4 || !r.nextTry().IsZero() || r.kinds != "disk,dns" {
		t.Fatalf("new kinds: %+v", r)
	}
	r.streak = 2
	if r.noteKinds("disk") || r.noteKinds("dns,disk") || r.streak != 2 || !r.coversKinds("disk") || r.coversKinds("disk,lost") {
		t.Fatalf("seen kinds: %+v", r)
	}
	if got := parseFaultRerun(r.String()); got != r {
		t.Fatalf("round trip: %+v", got)
	}
}

// A runner whose failures alternate between kinds backs off like one that
// fails the same way: only a kind not seen yet starts the wait over, and
// checks that pass end the streak.
func TestBabysitAlternatingFaultsBackOff(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	lost := "runner2(version:v6.3.1) received task 4322 of job backend, be triggered by event: pull_request\n" +
		"##[error]The runner has received a shutdown signal. This can happen when the runner service is stopped.\n" + runnerEnd
	run := 0
	log := func(l string) {
		run++
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = l
		be.sg.sm.Unlock()
		be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckFailed, URL: fmt.Sprintf("https://ci.example.com/run/%d", run)})
		be.runnerOnline()
		be.s.refreshPRChecks(be.ctx, pr.ID)
		be.s.Wait()
	}
	log(enospcLog)
	be.step()
	be.setClock(be.clockNow().Add(faultRerunAfter))
	be.runnerOnline()
	be.step()
	if len(be.retries()) != 1 {
		t.Fatalf("disk: retries %v wait %q", be.retries(), be.babysit().Wait)
	}
	log(lost)
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.runnerOnline()
	be.step()
	if len(be.retries()) != 2 {
		t.Fatalf("lost: retries %v wait %q", be.retries(), be.babysit().Wait)
	}
	log(enospcLog)
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.runnerOnline()
	be.step()
	if b := be.babysit(); len(be.retries()) != 2 || !strings.Contains(b.Wait, "failed again after attempt 2") {
		t.Fatalf("disk again: retries %v wait %q", be.retries(), b.Wait)
	}
	be.setClock(be.clockNow().Add(faultBackoffBase))
	be.runnerOnline()
	be.step()
	if len(be.retries()) != 3 {
		t.Fatalf("after the back-off: retries %v wait %q", be.retries(), be.babysit().Wait)
	}
	if st := parseFaultRerun(be.babysit().faultReruns); st.kinds != "disk,lost" || st.streak != 2 {
		t.Fatalf("one streak: %+v", st)
	}
	b := be.babysit()
	be.s.faultSpellOver(be.ctx, b, be.pr(7))
	if st := parseFaultRerun(be.babysit().faultReruns); st.streak != 0 || st.kinds != "" || st.n != 3 || st.first != 0 {
		t.Fatalf("after a pass: %+v", st)
	}
}

// A job that only ran out of its own time is re-run a few times, then is
// the code's to fix: a round takes it, and no runner task is filed.
func TestBabysitTimeLimitGoesToRound(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = `[runner]: context deadline exceeded\nunable to copy "/var/run/act/workflow/SUMMARY.md" from container` + "\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	be.step()
	be.setClock(be.clockNow().Add(faultRerunAfter))
	be.step()
	if b := be.babysit(); !strings.Contains(b.Wait, "hit its time limit") || len(be.retries()) != 1 {
		t.Fatalf("first: %q retries %v", b.Wait, be.retries())
	}
	for i := 1; i <= faultTimeLimitReruns; i++ {
		be.setClock(be.clockNow().Add(faultBackoff(i)))
		be.runnerOnline()
		be.step()
	}
	if got := len(be.retries()); got != faultTimeLimitReruns {
		t.Fatalf("re-runs: %d", got)
	}
	if len(be.jobs()) != 1 || len(be.runnerFaultTexts()) != 0 {
		t.Fatalf("hand-back: %+v jobs %v tasks %q", be.babysit(), be.jobs(), be.runnerFaultTexts())
	}
}

// A re-run whose attempt can't be recorded isn't asked for: unrecorded, its
// back-off would be lost and the jobs re-run on every pass (#3792). Once the
// record is written, the re-run goes ahead.
func TestFaultRerunUnrecordedIsNotAsked(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = `[runner]: context deadline exceeded\nunable to copy "/var/run/act/workflow/SUMMARY.md" from container` + "\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	be.step()
	if _, err := be.s.db.W.ExecContext(be.ctx, `CREATE TRIGGER no_fault_reruns BEFORE UPDATE OF fault_reruns ON babysits
		WHEN substr(NEW.fault_reruns, instr(NEW.fault_reruns, ' ') + 1, 2) != '0 ' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		be.setClock(be.clockNow().Add(faultRerunAfter))
		be.runnerOnline()
		be.step()
	}
	if b := be.babysit(); len(be.retries()) != 0 || !strings.Contains(b.Wait, "couldn't record its re-runs") {
		t.Fatalf("unrecorded: %q retries %v", b.Wait, be.retries())
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `DROP TRIGGER no_fault_reruns`); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(faultRerunAfter))
	be.runnerOnline()
	be.step()
	if len(be.retries()) != 1 {
		t.Fatalf("recorded: %q retries %v", be.babysit().Wait, be.retries())
	}
}

func allVisible(int64, string) bool { return true }

func TestNoProgressFindings(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	hosts := map[int64][]CIHost{1: {{Name: "runner2", Running: 1, Health: "ok"}}}
	stuck := ciHostRun{forgeID: 1, host: "runner2", job: "backend", repo: "me/app", name: "ci / backend", started: at(3 * time.Hour), reported: at(10 * time.Second)}
	ended := func(host string, ago, took time.Duration) ciHostRun {
		return ciHostRun{forgeID: 1, host: host, job: "backend", repo: "me/app", name: "ci / backend", started: at(ago + took), ended: at(ago)}
	}
	got := noProgressFindings([]ciHostRun{stuck, ended("runner2", 2*time.Hour, 10*time.Minute)}, hosts, CIDoctorPool{}, now, allVisible)
	if len(got) != 1 || got[0].Kind != "host_no_progress" || got[0].Level != "problem" || !strings.Contains(got[0].Detail, "me/app ci / backend") {
		t.Fatalf("stuck: %+v", got)
	}
	days := stuck
	days.started = at(4 * 24 * time.Hour)
	if got := noProgressFindings([]ciHostRun{days}, hosts, CIDoctorPool{}, now, allVisible); len(got) != 1 {
		t.Fatalf("hung for days: %+v", got)
	}
	gone := stuck
	gone.reported = at(time.Hour)
	if got := noProgressFindings([]ciHostRun{gone, ended("runner2", 2*time.Hour, 10*time.Minute)}, hosts, CIDoctorPool{}, now, allVisible); len(got) != 0 {
		t.Fatalf("no longer reported: %+v", got)
	}
	if got := noProgressFindings([]ciHostRun{stuck, ended("runner2", 10*time.Minute, 10*time.Minute)}, hosts, CIDoctorPool{}, now, allVisible); len(got) != 0 {
		t.Fatalf("moving: %+v", got)
	}
	young := stuck
	young.job, young.started = "e2e", at(10*time.Minute)
	if got := noProgressFindings([]ciHostRun{stuck, young, ended("runner2", 2*time.Hour, 10*time.Minute)}, hosts, CIDoctorPool{}, now, allVisible); len(got) != 0 {
		t.Fatalf("a young job: %+v", got)
	}
	long := stuck
	long.started = at(time.Hour)
	if got := noProgressFindings([]ciHostRun{long, ended("runner2", 5*time.Hour, 90*time.Minute)}, hosts, CIDoctorPool{}, now, allVisible); len(got) != 0 {
		t.Fatalf("a long job: %+v", got)
	}
	got = noProgressFindings([]ciHostRun{stuck}, hosts, CIDoctorPool{}, now, func(int64, string) bool { return false })
	if len(got) != 1 || strings.Contains(got[0].Title+got[0].Detail, "me/app") || !strings.Contains(got[0].Detail, "1 job") {
		t.Fatalf("hidden: %+v", got)
	}
	pool := CIDoctorPool{Waiting: 3, OldestWait: 3600}
	got = noProgressFindings([]ciHostRun{ended("runner1", 2*time.Hour, time.Minute)}, nil, pool, now, allVisible)
	if len(got) != 1 || got[0].Kind != "pool_no_progress" {
		t.Fatalf("pool: %+v", got)
	}
	if got := noProgressFindings([]ciHostRun{ended("runner1", time.Minute, time.Minute)}, nil, pool, now, allVisible); len(got) != 0 {
		t.Fatalf("pool moving: %+v", got)
	}
}

func TestSlowHostFindings(t *testing.T) {
	run := func(host string, seconds int64) ciHostRun {
		return ciHostRun{forgeID: 1, host: host, job: "backend", repo: "me/app", workflow: "ci.yml", name: "ci / backend", started: 1000, ended: 1000 + seconds*1000}
	}
	var runs []ciHostRun
	for range 5 {
		runs = append(runs, run("runner2", 900), run("runner1", 450))
	}
	got := slowHostFindings(runs, allVisible)
	if len(got) != 1 || got[0].Kind != "host_slow" || got[0].Level != "warn" || !strings.Contains(got[0].Title, "runner2") || !strings.Contains(got[0].Detail, "me/app ci / backend") {
		t.Fatalf("slow: %+v", got)
	}
	if got := slowHostFindings(runs, func(int64, string) bool { return false }); len(got) != 0 {
		t.Fatalf("hidden: %+v", got)
	}
	if got := slowHostFindings(runs[:6], allVisible); len(got) != 0 {
		t.Fatalf("too few runs: %+v", got)
	}
	var short []ciHostRun
	for range 5 {
		short = append(short, run("runner2", 40), run("runner1", 20))
	}
	if got := slowHostFindings(short, allVisible); len(got) != 0 {
		t.Fatalf("short: %+v", got)
	}
}

// The same trouble tells the admins once per ciNotifyEvery, and a cleared
// finding can tell them again when it comes back.
func TestNotifyCIHealthOncePerWindow(t *testing.T) {
	be := newBabysitEnv(t)
	admins := []int64{be.admin.User.ID}
	f := CIFinding{Kind: "host_no_progress", Title: "CI host runner2 has made no progress", key: "host_no_progress:runner2"}
	count := func() int {
		t.Helper()
		var n int
		if err := be.s.db.R.QueryRowContext(context.Background(), `SELECT count(*) FROM notifications WHERE kind = ?`, NotifyCI).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	be.s.notifyCIHealth(be.ctx, admins, []CIFinding{f}, true)
	be.s.notifyCIHealth(be.ctx, admins, []CIFinding{f}, true)
	if n := count(); n != 1 {
		t.Fatalf("told %d times", n)
	}
	be.setClock(be.clockNow().Add(ciNotifyEvery + time.Minute))
	be.s.notifyCIHealth(be.ctx, admins, []CIFinding{f}, true)
	if n := count(); n != 2 {
		t.Fatalf("still happening after the window: told %d times", n)
	}
	be.setClock(be.clockNow().Add(ciNotifyEvery + time.Minute))
	be.s.notifyCIHealth(be.ctx, admins, nil, true)
	var left int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM server_settings WHERE key LIKE 'ci_notified:%'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("kept %d keys", left)
	}
}

// fix_ci leaves a job's time limit to the babysit while it re-runs it, and
// takes it once those re-runs are spent or nobody re-runs it (c4413): an
// agent's round on the first sighting would race the re-runs, and change
// code a re-run on a faster host makes pass.
func TestTimeLimitRerunningHoldsFixCI(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = `[runner]: context deadline exceeded\nunable to copy "/var/run/act/workflow/SUMMARY.md" from container` + "\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	rerunning := func() bool {
		t.Helper()
		cur := be.pr(7)
		faults := be.s.headRunnerFaults(be.ctx, cur)
		if !timeLimitOnly(faults) {
			t.Fatalf("faults: %+v", faults)
		}
		return be.s.timeLimitRerunning(be.ctx, cur, faults)
	}
	if !rerunning() {
		t.Fatal("before the first re-run: fix_ci would take it")
	}
	be.step()
	be.setClock(be.clockNow().Add(faultRerunAfter))
	be.step()
	if len(be.retries()) != 1 || !rerunning() {
		t.Fatalf("after the first re-run: retries %v", be.retries())
	}
	for i := 1; i <= faultTimeLimitReruns; i++ {
		be.setClock(be.clockNow().Add(faultBackoff(i)))
		be.runnerOnline()
		be.step()
	}
	if len(be.retries()) != faultTimeLimitReruns || rerunning() {
		t.Fatalf("re-runs spent: retries %v, still held", be.retries())
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET fault_reruns = ''`); err != nil {
		t.Fatal(err)
	}
	if !rerunning() {
		t.Fatal("a new streak: not held")
	}
	if _, err := be.s.StopBabysit(be.ctx, be.agent, be.pr(7).ID); err != nil {
		t.Fatal(err)
	}
	if rerunning() {
		t.Fatal("no babysit: still held")
	}
}

// Finding a runner fault's host, and the doctor's time-limit findings, query
// only once the rows they read are closed (c4414): one reader held open while
// asking for another hangs when no other is free.
func TestFaultHostsWithOneReader(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "Runner 3162aaaa(version:v13.2.0) received task 29485 of job backend\n" +
		`[runner]: context deadline exceeded\nunable to copy "/var/run/act/workflow/SUMMARY.md" from container` + "\n"
	be.sg.sm.Unlock()
	be.ci(pr.HeadSHA, CheckFailed)
	at := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_job_usage(forge_id, host, container, task_id, job, started_at, reported_at) VALUES (?, 'runner2', 'c1', 29485, 'backend', ?, ?)`,
		be.f.ID, at, at); err != nil {
		t.Fatal(err)
	}
	be.s.db.R.SetMaxOpenConns(1)
	defer be.s.db.R.SetMaxOpenConns(max(4, runtime.NumCPU()))
	ctx, cancel := context.WithTimeout(be.ctx, 5*time.Second)
	defer cancel()
	faults := be.s.headRunnerFaults(ctx, be.pr(7))
	if f := faults["ci / test"]; f == nil || f.Runner != "runner2" {
		t.Fatalf("head's faults: %+v (%v)", f, ctx.Err())
	}
	show := func(int64, string) bool {
		var n int
		return be.s.db.R.QueryRowContext(ctx, `SELECT 1`).Scan(&n) == nil
	}
	got, err := be.s.timeLimitFindings(ctx, be.clockNow(), show)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Detail, "On runner2.") {
		t.Fatalf("time limits: %+v (%v)", got, ctx.Err())
	}
}

const timeLimitLog = "runner1(version:v6.3.1) received task 5001 of job test, be triggered by event: pull_request\n" +
	`⚙️ [runner]: context deadline exceeded\nunable to copy "/var/run/act/workflow/SUMMARY.md" from container` + "\n"

func TestTimeLimitOnlyEmptyIsFalse(t *testing.T) {
	if timeLimitOnly(nil) || timeLimitOnly(map[string]*RunnerFault{}) {
		t.Fatal("empty faults map must not report timeLimitOnly")
	}
}

// On healthy runners, two consecutive timeout-minutes failures on the same SHA
// (initial failure + 1 automatic re-run) escalate to a babysitter fix round
// with the timeout evidence rather than burning 3 re-runs (WP-2156). Another
// PR in the same repo timing out does not count as broad runner degradation.
func TestBabysitTimeLimitEscalatesAfterTwoConsecutiveFailures(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
		Forge: be.f.Name, Host: "runner1", Capacity: 2, CPUs: 4, Load1: 1.0,
		DiskTotal: 100 << 30, DiskFree: 80 << 30,
	}); err != nil {
		t.Fatal(err)
	}
	// Another commit in the same repo hitting timeout-minutes indicates a slow
	// suite in this repo, not broad runner degradation.
	be.s.runnerFaults.add(seenFault{
		at: be.clockNow(), forgeID: be.f.ID, repo: "me/app", check: "ci / test",
		fault: RunnerFault{Kind: faultTimeLimit, What: "the job hit its workflow's time limit (timeout-minutes)", Runner: "runner1"},
	})
	pr := be.open()
	be.start(pr)
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = timeLimitLog
	be.sg.sm.Unlock()
	// Failure #1 on healthy runner1 -> immediate 1st automatic re-run.
	be.ci("7777777aaaa", CheckFailed)
	be.step()
	if got := len(be.retries()); got != 1 || len(be.jobs()) != 0 {
		t.Fatalf("after 1st timeout: retries=%d jobs=%d wait=%q", got, len(be.jobs()), be.babysit().Wait)
	}
	// Failure #2 on the same SHA after settle window -> escalate immediately
	// without triggering a 2nd re-run.
	be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
	be.runnerOnline()
	if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
		Forge: be.f.Name, Host: "runner1", Capacity: 2, CPUs: 4, Load1: 1.0,
		DiskTotal: 100 << 30, DiskFree: 80 << 30,
	}); err != nil {
		t.Fatal(err)
	}
	be.step()
	if got := len(be.retries()); got != 1 {
		t.Fatalf("after 2nd consecutive timeout on healthy runner: retries=%d, want 1 (wait=%q)", got, be.babysit().Wait)
	}
	jobs := be.jobs()
	if len(jobs) != 1 || len(be.runnerFaultTexts()) != 0 {
		t.Fatalf("expected 1 babysit fix round and 0 runner-fault tasks: jobs=%v tasks=%q wait=%q", jobs, be.runnerFaultTexts(), be.babysit().Wait)
	}
	prompt := be.jobInput(jobs[0]).Prompt
	if !strings.Contains(prompt, "2 consecutive times") || !strings.Contains(prompt, "timeout-minutes") {
		t.Errorf("fix round prompt lacks repeated timeout evidence:\n%s", prompt)
	}
	todo, err := be.s.PRWorkPacket(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(todo.Text, "2 consecutive times") || strings.Contains(todo.Text, timeLimitAdvice) {
		t.Errorf("work packet lacks exhausted timeout evidence:\n%s", todo.Text)
	}
	wait, err := be.s.prWaitState(be.ctx, pr.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if wait.Verdict != PRWaitFailed || !strings.Contains(wait.Why, "2 consecutive times") {
		t.Errorf("prWaitState = %+v, want failed with repeated timeout evidence", wait)
	}
}

// When runners are broadly degraded (multiple other repos hitting
// timeout-minutes, or an actively unhealthy/saturated host), time-limit
// failures keep extra automatic re-runs before escalating, while still
// capping retries. An old retired stale host does not count as active
// degradation (WP-2156).
func TestBabysitTimeLimitDegradedRunnersKeepExtraReruns(t *testing.T) {
	t.Run("cross-repo timeouts keep 3 reruns then escalate", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		// Seed 2 other repos on the same forge hitting timeout-minutes in DB
		// (verifies durable detection even without in-memory runnerFaults).
		nowMS := be.clockNow().UnixMilli()
		for i, repo := range []string{"other/repo-a", "other/repo-b"} {
			var hid int64
			if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, checked_at) VALUES (?,?,?,?,?,?) RETURNING id`,
				be.f.ID, repo, fmt.Sprintf("aaa000%d", i), CIFailed, nowMS, nowMS).Scan(&hid); err != nil {
				t.Fatal(err)
			}
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, log, updated_at) VALUES (?,?,?,?,?)`,
				hid, "ci / test", CheckFailed, timeLimitLog, nowMS); err != nil {
				t.Fatal(err)
			}
		}
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		be.setClock(be.clockNow().Add(faultRerunAfter))
		be.runnerOnline()
		be.step()
		if len(be.retries()) != 1 {
			t.Fatalf("after 1st timeout: retries=%d", len(be.retries()))
		}
		// 2nd failure under broad degradation -> re-runs again instead of escalating early.
		be.setClock(be.clockNow().Add(faultBackoff(1)))
		be.runnerOnline()
		be.step()
		if len(be.retries()) != 2 || len(be.jobs()) != 0 {
			t.Fatalf("degraded 2nd failure: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
		// 3rd failure -> 3rd re-run; 4th failure -> capped and escalated.
		be.setClock(be.clockNow().Add(faultBackoff(2)))
		be.runnerOnline()
		be.step()
		if len(be.retries()) != 3 || len(be.jobs()) != 0 {
			t.Fatalf("degraded 3rd failure: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
		be.setClock(be.clockNow().Add(faultBackoff(3)))
		be.runnerOnline()
		be.step()
		if len(be.retries()) != 3 || len(be.jobs()) != 1 {
			t.Fatalf("degraded cap exhausted: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
	})

	t.Run("old retired stale host does not suppress fast escalation", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		oldAt := be.clockNow().Add(-3 * 24 * time.Hour).UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_hosts(forge_id, name, labels, capacity, cpus, memory, pool_cpus, pool_memory, job_cpus, job_memory,
			disk_total, disk_free, load1, running, version, reported_at) VALUES (?,'retired','[]',2,4,0,0,0,0,0,100,80,0.5,0,'v1',?)`,
			be.f.ID, oldAt); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
			Forge: be.f.Name, Host: "runner1", Capacity: 2, CPUs: 4, Load1: 0.5,
			DiskTotal: 100 << 30, DiskFree: 80 << 30,
		}); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		be.start(pr)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		if len(be.retries()) != 1 {
			t.Fatalf("1st failure: retries=%d", len(be.retries()))
		}
		be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
		be.runnerOnline()
		if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
			Forge: be.f.Name, Host: "runner1", Capacity: 2, CPUs: 4, Load1: 0.5,
			DiskTotal: 100 << 30, DiskFree: 80 << 30,
		}); err != nil {
			t.Fatal(err)
		}
		be.step()
		if len(be.retries()) != 1 || len(be.jobs()) != 1 {
			t.Fatalf("old stale host should not delay escalation: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
	})

	t.Run("overloaded fault host keeps degraded reruns", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
			Forge: be.f.Name, Host: "runner1", Capacity: 2, CPUs: 4, Load1: 10.0,
			DiskTotal: 100 << 30, DiskFree: 80 << 30,
		}); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		be.start(pr)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		if len(be.retries()) != 1 {
			t.Fatalf("1st failure: retries=%d", len(be.retries()))
		}
		be.setClock(be.clockNow().Add(faultBackoff(1)))
		be.runnerOnline()
		if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
			Forge: be.f.Name, Host: "runner1", Capacity: 2, CPUs: 4, Load1: 10.0,
			DiskTotal: 100 << 30, DiskFree: 80 << 30,
		}); err != nil {
			t.Fatal(err)
		}
		be.step()
		if len(be.retries()) != 2 || len(be.jobs()) != 0 {
			t.Fatalf("overloaded host should get extra rerun: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
	})
}

// When timeout-minutes escalates and either the author session is waiting in
// wp ship or no runner can take a fix round, the watching session is woken
// with the timeout evidence (WP-2156).
func TestBabysitTimeLimitWakesWatchingSessionWithEvidence(t *testing.T) {
	t.Run("waiting author session", func(t *testing.T) {
		be, pr, _ := authorEnv(t)
		be.openWait(pr.ID)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		be.later(faultRerunAfter)
		be.step()
		if len(be.retries()) != 1 || len(be.ciNews(pr.ID)) != 0 {
			t.Fatalf("1st timeout should re-run before waking author: retries=%d news=%v", len(be.retries()), be.ciNews(pr.ID))
		}
		be.later(faultRerunSettle + time.Minute)
		be.step()
		if len(be.retries()) != 1 || len(be.jobs()) != 0 || len(be.ciNews(pr.ID)) != 1 {
			t.Fatalf("2nd timeout should wake waiting author: retries=%d jobs=%d news=%v wait=%q", len(be.retries()), len(be.jobs()), be.ciNews(pr.ID), be.babysit().Wait)
		}
		var body string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT body FROM session_messages WHERE step_key = ?`, ciNewsKey(pr.ID, "7777777aaaa")).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body, "2 consecutive times") || !strings.Contains(body, "timeout-minutes") {
			t.Errorf("author wake message lacks timeout evidence:\n%s", body)
		}
	})

	t.Run("no runner hands over to watching session", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.start(pr)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		be.setClock(be.clockNow().Add(faultRerunAfter))
		be.step()
		if len(be.retries()) != 1 || len(be.told()) != 0 {
			t.Fatalf("1st timeout: retries=%d told=%v", len(be.retries()), be.told())
		}
		be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
		be.step()
		if len(be.retries()) != 1 || len(be.told()) != 1 {
			t.Fatalf("2nd timeout should hand over to watching session: retries=%d told=%v wait=%q", len(be.retries()), be.told(), be.babysit().Wait)
		}
		msg := lastOf(be.told())
		if !strings.Contains(msg, "2 consecutive times") || !strings.Contains(msg, "timeout-minutes") {
			t.Errorf("handover message lacks timeout evidence:\n%s", msg)
		}
	})
}

// When waitForRunner refreshes a failed head whose webhook was missed and the
// re-run failed with a code error (no longer timeout-minutes), escalation must
// use the refreshed failure rather than claiming repeated timeout-minutes.
func TestBabysitTimeLimitRefreshChangesFailureToCodeError(t *testing.T) {
	be, pr, _ := authorEnv(t)
	be.openWait(pr.ID)
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = timeLimitLog
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	be.step()
	be.later(faultRerunAfter)
	be.step()
	if len(be.retries()) != 1 {
		t.Fatalf("1st timeout: retries=%d", len(be.retries()))
	}
	// Simulate the re-run failing with a normal test failure on a new run URL
	// whose webhook was missed (so DB still holds the old time_limit log until
	// waitForRunner calls rereadHead).
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\n    export_test.go:12: got 1, want 2\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/2"})
	be.later(faultRerunSettle + time.Minute)
	be.step()
	// Because faults became nil after refresh, flake rerun runs once; settle it
	// as failed to reach author handoff and verify no false repeated-timeout message.
	be.rerunFails()
	if len(be.ciNews(pr.ID)) != 1 {
		t.Fatalf("expected author handoff after code failure: news=%v wait=%q", be.ciNews(pr.ID), be.babysit().Wait)
	}
	var body string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT body FROM session_messages WHERE step_key = ?`, ciNewsKey(pr.ID, "7777777aaaa")).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "2 consecutive times") || strings.Contains(body, "timeout-minutes") {
		t.Errorf("code failure after refresh falsely claimed repeated timeout-minutes:\n%s", body)
	}
}

// A transient RetryChecks API error on a time-limit fault must not consume
// st.streak or falsely claim 2 consecutive timeouts after 0 actual re-runs,
// while persistent API errors still cap at faultTimeLimitDegradedReruns.
func TestBabysitTimeLimitRefusedRerunDoesNotConsumeBudget(t *testing.T) {
	t.Run("transient error retries and then escalates truthfully", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.retryErr = errors.New("502 bad gateway")
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		be.setClock(be.clockNow().Add(faultRerunAfter))
		be.runnerOnline()
		be.step()
		if len(be.retries()) != 1 || len(be.jobs()) != 0 {
			t.Fatalf("refused attempt: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
		if st := parseFaultRerun(be.babysit().faultReruns); st.n != 1 || st.streak != 0 {
			t.Fatalf("refused attempt must keep n=1 and roll back streak=0: %+v", st)
		}
		// Forge recovers: next step after settle window retries instead of escalating early.
		be.sg.sm.Lock()
		be.sg.retryErr = nil
		be.sg.sm.Unlock()
		be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
		be.runnerOnline()
		be.step()
		if len(be.retries()) != 2 || len(be.jobs()) != 0 {
			t.Fatalf("recovered retry: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
		// Now the actual re-run fails -> escalates with truthful "2 consecutive times".
		be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
		be.runnerOnline()
		be.step()
		if len(be.jobs()) != 1 {
			t.Fatalf("after real rerun failed: jobs=%v wait=%q", be.jobs(), be.babysit().Wait)
		}
		if prompt := be.jobInput(be.jobs()[0]).Prompt; !strings.Contains(prompt, "2 consecutive times") {
			t.Errorf("prompt lacks truthful timeout evidence:\n%s", prompt)
		}
	})

	t.Run("persistent errors cap without false consecutive-timeout claim", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.start(pr)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.retryErr = errors.New("502 bad gateway")
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		be.setClock(be.clockNow().Add(faultRerunAfter))
		be.step()
		for range faultTimeLimitDegradedReruns {
			be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
			be.step()
		}
		if len(be.told()) != 1 {
			t.Fatalf("persistent refused reruns should cap and hand over: retries=%d told=%v wait=%q", len(be.retries()), be.told(), be.babysit().Wait)
		}
		if msg := lastOf(be.told()); strings.Contains(msg, "consecutive times") || strings.Contains(msg, "automatic re-run") {
			t.Errorf("handover after 0 real re-runs falsely claimed re-runs happened:\n%s", msg)
		}
	})
}

// When babysitRoundBy hands over because of a merge conflict while a time-limit
// re-run is still settling, the handover message must not falsely claim that
// automatic re-runs are exhausted.
func TestBabysitTimeLimitHandoverDuringSettleDoesNotClaimExhausted(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	be.start(pr)
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = timeLimitLog
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	be.step()
	be.setClock(be.clockNow().Add(faultRerunAfter))
	be.step()
	if len(be.retries()) != 1 {
		t.Fatalf("1st retry: %d", len(be.retries()))
	}
	// Still within faultRerunSettle; introduce a merge conflict to bypass waitForRunner.
	be.conflicts(pr.ID)
	be.setClock(be.clockNow().Add(time.Minute))
	be.step()
	if len(be.told()) != 1 {
		t.Fatalf("expected conflict handover: told=%v wait=%q", be.told(), be.babysit().Wait)
	}
	if msg := lastOf(be.told()); strings.Contains(msg, "automatic re-runs are exhausted") {
		t.Errorf("handover during settle falsely claimed exhaustion:\n%s", msg)
	}
}

// Additional runner-degradation branches (low_disk, recent stale, infra faults,
// cross-forge isolation) and base-branch time-limit handling.
func TestBabysitTimeLimitDegradedBranchesAndBaseFault(t *testing.T) {
	t.Run("low_disk and recent stale and infraFaultRepos and forge isolation", func(t *testing.T) {
		be := newBabysitEnv(t)
		faults := map[string]*RunnerFault{"ci / test": {Kind: faultTimeLimit, Runner: "runner1"}}
		if be.s.runnersBroadlyDegraded(be.ctx, be.f.ID, "me/app", faults) {
			t.Fatal("fresh env should not be degraded")
		}
		// Faults on another forge must not mark this forge degraded.
		be.s.runnerFaults.add(seenFault{at: be.clockNow(), forgeID: be.f.ID + 99, repo: "other/a", fault: RunnerFault{Kind: faultDisk, Runner: "runner1"}})
		be.s.runnerFaults.add(seenFault{at: be.clockNow(), forgeID: be.f.ID + 99, repo: "other/b", fault: RunnerFault{Kind: faultDisk, Runner: "runner2"}})
		if be.s.runnersBroadlyDegraded(be.ctx, be.f.ID, "me/app", faults) {
			t.Fatal("other forge's faults must not affect this forge")
		}
		// Low-disk host on this forge marks it degraded.
		if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
			Forge: be.f.Name, Host: "runner2", Capacity: 2, CPUs: 4, Load1: 0.5,
			DiskTotal: 100 << 30, DiskFree: 2 << 30,
		}); err != nil {
			t.Fatal(err)
		}
		if !be.s.runnersBroadlyDegraded(be.ctx, be.f.ID, "me/app", faults) {
			t.Fatal("low_disk host should mark forge degraded")
		}
		// Recover disk, then let host go recently stale (within runnerFaultWindow).
		if _, err := be.s.ReportCIHost(be.ctx, be.admin, CIHostReport{
			Forge: be.f.Name, Host: "runner2", Capacity: 2, CPUs: 4, Load1: 0.5,
			DiskTotal: 100 << 30, DiskFree: 80 << 30,
		}); err != nil {
			t.Fatal(err)
		}
		if be.s.runnersBroadlyDegraded(be.ctx, be.f.ID, "me/app", faults) {
			t.Fatal("healthy host should clear degradation")
		}
		be.setClock(be.clockNow().Add(ciHostFresh + time.Minute))
		if !be.s.runnersBroadlyDegraded(be.ctx, be.f.ID, "me/app", faults) {
			t.Fatal("recently stale host should mark forge degraded")
		}
		// After runnerFaultWindow, stale host ages out; cross-repo infra faults still trigger.
		be.setClock(be.clockNow().Add(runnerFaultWindow))
		if be.s.runnersBroadlyDegraded(be.ctx, be.f.ID, "me/app", faults) {
			t.Fatal("old stale host should age out")
		}
		be.s.runnerFaults.add(seenFault{at: be.clockNow(), forgeID: be.f.ID, repo: "other/x", fault: RunnerFault{Kind: faultDNS, Runner: "runner9"}})
		be.s.runnerFaults.add(seenFault{at: be.clockNow(), forgeID: be.f.ID, repo: "other/y", fault: RunnerFault{Kind: faultLost, Runner: "runner8"}})
		if !be.s.runnersBroadlyDegraded(be.ctx, be.f.ID, "me/app", faults) {
			t.Fatal("cross-repo infra faults should mark forge degraded")
		}
	})

	t.Run("base branch time_limit stops after 1 rerun on healthy runners", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
		se.s.Forges = af
		af.add(1, "main", "aaaaaaa1111", "failure", timeLimitLog, se.clockNow().Add(-5*time.Minute))
		se.s.RecordCIHistory(se.ctx)
		if got := len(af.rerun()); got != 1 {
			t.Fatalf("1st base timeout should re-run once: reruns=%d", got)
		}
		af.end(1, "failure")
		se.setClock(se.clockNow().Add(faultRerunSettle + time.Minute))
		se.s.RecordCIHistory(se.ctx)
		if got := len(af.rerun()); got != 1 {
			t.Fatalf("2nd base timeout on healthy runners should stop re-running: reruns=%d", got)
		}
		if st := se.s.baseFaults(se.ctx, se.f.ID, "me/app")["main"]; st.ended != baseFaultOther {
			t.Fatalf("base fault state = %+v, want ended=%q", st, baseFaultOther)
		}
	})

	t.Run("earlier other-kind reruns do not skip a fresh time_limit rerun", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		// Seed 3 earlier disk re-runs on the same head before a time_limit failure.
		st := faultRerun{sha: "7777777aaaa", n: 3, first: be.clockNow().Add(-time.Hour).UnixMilli(), last: be.clockNow().Add(-10 * time.Minute).UnixMilli(), streak: 3, kinds: faultDisk}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET fault_reruns = ?`, st.String()); err != nil {
			t.Fatal(err)
		}
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitLog
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.step()
		if len(be.retries()) != 1 || len(be.jobs()) != 0 {
			t.Fatalf("fresh time_limit after 3 disk reruns should still get 1 rerun: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
		be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
		be.runnerOnline()
		be.step()
		if len(be.retries()) != 1 || len(be.jobs()) != 1 {
			t.Fatalf("2nd time_limit after mixed streak should escalate: retries=%d jobs=%d wait=%q", len(be.retries()), len(be.jobs()), be.babysit().Wait)
		}
		// Mixed-kind streak must not falsely claim "2 consecutive times".
		if prompt := be.jobInput(be.jobs()[0]).Prompt; strings.Contains(prompt, "consecutive times") || !strings.Contains(prompt, "automatic re-runs are exhausted") {
			t.Errorf("mixed-kind prompt wording wrong:\n%s", prompt)
		}
	})
}

// WP-2237: registered agent runners offline >= 30m produce a deterministic
// runner_offline finding when queued jobs/audits match their capabilities or
// they ran a job recently, scoped to the caller's visibility.
func TestCIDoctorRunnerOfflineDetection(t *testing.T) {
	yes := true
	agentInput := func(cli string) json.RawMessage {
		raw, err := json.Marshal(AgentJob{CLI: cli, Prompt: "run tests", Repo: "https://git.example.com/me/app.git"})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	findOffline := func(t *testing.T, s *Service, ctx context.Context, a *Actor) []CIFinding {
		t.Helper()
		d, err := s.CIDoctor(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		var out []CIFinding
		for _, f := range d.Findings {
			if f.Kind == "runner_offline" {
				out = append(out, f)
			}
		}
		return out
	}

	t.Run("threshold and capability matching for queued jobs", func(t *testing.T) {
		be := newBabysitEnv(t)
		chiron := be.runner(be.admin, "chiron", func(r *RunnerRegistration) {
			r.Hostname = "chiron.home"
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			r.Features = []string{FeatureAudit}
		})
		codexBox := be.runner(be.admin, "codex-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "codex", Version: "1.0", SignedIn: &yes}}
		})
		if _, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{
			Kind: JobAgent, Input: agentInput("claude"), Source: "manual",
		}); err != nil {
			t.Fatal(err)
		}
		if got := findOffline(t, be.s, be.ctx, be.admin); len(got) != 0 {
			t.Fatalf("online runner flagged: %+v", got)
		}
		be.setClock(be.clockNow().Add(runnerOfflineAfter - time.Minute))
		if got := findOffline(t, be.s, be.ctx, be.admin); len(got) != 0 {
			t.Fatalf("offline < 30m flagged: %+v", got)
		}
		be.setClock(be.clockNow().Add(time.Minute))
		got := findOffline(t, be.s, be.ctx, be.admin)
		if len(got) != 1 || got[0].Level != "problem" || got[0].key != runnerOfflineFindingKey(chiron.ID) ||
			!strings.Contains(got[0].Title, "chiron") || !strings.Contains(got[0].Title, "1 job waiting") ||
			!strings.Contains(got[0].Detail, "no online runner") || !strings.Contains(got[0].Detail, "chiron.home") {
			t.Fatalf("want chiron runner_offline only, got: %+v", got)
		}
		// Targeting codex-box specifically also surfaces codex-box.
		if _, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{
			Kind: JobAgent, Input: agentInput("codex"), RunnerID: codexBox.ID, Source: "manual",
		}); err != nil {
			t.Fatal(err)
		}
		got = findOffline(t, be.s, be.ctx, be.admin)
		if len(got) != 2 {
			t.Fatalf("want both chiron and codex-box, got: %+v", got)
		}
	})

	t.Run("another online runner suppresses fresh queue until waiting threshold", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "chiron", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		be.setClock(be.clockNow().Add(runnerOfflineAfter + 10*time.Minute))
		// hyperion is online and has the same CLI; a brand-new job shouldn't flag chiron.
		be.runner(be.admin, "hyperion", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		if _, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{
			Kind: JobAgent, Input: agentInput("claude"), Source: "manual",
		}); err != nil {
			t.Fatal(err)
		}
		if got := findOffline(t, be.s, be.ctx, be.admin); len(got) != 0 {
			t.Fatalf("fresh job with online peer should not flag offline runner: %+v", got)
		}
		// Once the job waits >= runnerJobWaitingAfter while hyperion stays online, chiron is flagged.
		be.setClock(be.clockNow().Add(runnerJobWaitingAfter))
		be.runner(be.admin, "hyperion", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		got := findOffline(t, be.s, be.ctx, be.admin)
		if len(got) != 1 || !strings.Contains(got[0].Title, "chiron") || !strings.Contains(got[0].Detail, "waiting for a runner") {
			t.Fatalf("backlog waiting >= 5m should flag chiron: %+v", got)
		}
	})

	t.Run("queued code_audits without a job row", func(t *testing.T) {
		be := newBabysitEnv(t)
		chiron := be.runner(be.admin, "chiron", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			r.Features = []string{FeatureAudit}
		})
		be.runner(be.admin, "no-audit", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		nowMS := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, title, prompt, models, slot, owner_id, status, created_at)
			VALUES (?, ?, 'me/app', 'repo', 'Audit', 'check', '[{"cli":"claude","model":"opus"}]', 0, ?, 'queued', ?)`,
			be.p.ID, be.f.ID, be.admin.User.ID, nowMS); err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(runnerOfflineAfter + 5*time.Minute))
		got := findOffline(t, be.s, be.ctx, be.admin)
		if len(got) != 1 || got[0].key != runnerOfflineFindingKey(chiron.ID) || !strings.Contains(got[0].Title, "1 audit waiting") {
			t.Fatalf("want chiron flagged for queued audit only, got: %+v", got)
		}
	})

	t.Run("recently active without queued work vs retired runner", func(t *testing.T) {
		be := newBabysitEnv(t)
		chiron := be.runner(be.admin, "chiron", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		nowMS := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO runner_jobs(kind, title, input, state, owner_id, runner_id, runner_name, timeout, source, created_at, started_at, finished_at)
			VALUES (?, 'ran job', '{}', 'done', ?, ?, 'chiron', 600, 'manual', ?, ?, ?)`,
			JobAgent, be.admin.User.ID, chiron.ID, nowMS, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(runnerOfflineAfter + 15*time.Minute))
		got := findOffline(t, be.s, be.ctx, be.admin)
		if len(got) != 1 || !strings.Contains(got[0].Title, "chiron") || !strings.Contains(got[0].Detail, "Last ran a job") {
			t.Fatalf("recently active offline runner should be flagged: %+v", got)
		}
		// Past runnerRecentActive with no waiting work -> retired, no finding.
		be.setClock(be.clockNow().Add(runnerRecentActive + time.Hour))
		if got := findOffline(t, be.s, be.ctx, be.admin); len(got) != 0 {
			t.Fatalf("retired runner with no waiting work should not be flagged: %+v", got)
		}
	})

	t.Run("visibility and one-reader safety", func(t *testing.T) {
		be := newBabysitEnv(t)
		sam := be.user("sam", false)
		be.runner(be.admin, "admin-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		samBox := be.runner(sam, "sam-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		if _, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{Kind: JobAgent, Input: agentInput("claude"), Source: "manual"}); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.EnqueueRunnerJob(be.ctx, sam, RunnerJobInput{Kind: JobAgent, Input: agentInput("claude"), Source: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(runnerOfflineAfter + 5*time.Minute))

		be.s.db.R.SetMaxOpenConns(1)
		defer be.s.db.R.SetMaxOpenConns(max(4, runtime.NumCPU()))
		ctx, cancel := context.WithTimeout(be.ctx, 5*time.Second)
		defer cancel()

		samGot := findOffline(t, be.s, ctx, sam)
		if len(samGot) != 1 || samGot[0].key != runnerOfflineFindingKey(samBox.ID) {
			t.Fatalf("non-admin should see only own offline runner, got: %+v", samGot)
		}
		adminGot := findOffline(t, be.s, ctx, be.admin)
		if len(adminGot) != 2 {
			t.Fatalf("admin should see both offline runners, got: %+v", adminGot)
		}
	})
}

// WP-2237: SweepCIHealth notifies admins on runner_offline at most once per 6h,
// holds the dedupe key while still offline, auto-clears immediately when the
// runner returns online, and files zero cross-project issues.
func TestSweepCIHealthRunnerOfflineDedupeAndAutoClear(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	chiron := be.runner(be.admin, "chiron", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	raw, _ := json.Marshal(AgentJob{CLI: "claude", Prompt: "fix", Repo: "https://git.example.com/me/app.git"})
	job, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{Kind: JobAgent, Input: raw, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	key := ciNotifiedKey + runnerOfflineFindingKey(chiron.ID)
	notifCount := func() int {
		t.Helper()
		var n int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM notifications WHERE kind = ? AND user_id = ?`, NotifyCI, be.admin.User.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	hasKey := func() bool {
		t.Helper()
		var n int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM server_settings WHERE key = ?`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	var issuesBefore int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM issues`).Scan(&issuesBefore); err != nil {
		t.Fatal(err)
	}

	// Below 30m: no notification.
	be.setClock(be.clockNow().Add(20 * time.Minute))
	be.s.SweepCIHealth(be.ctx)
	if n := notifCount(); n != 0 || hasKey() {
		t.Fatalf("below threshold: notifs=%d hasKey=%v", n, hasKey())
	}

	// At 30m: notifies once and records key.
	be.setClock(be.clockNow().Add(10 * time.Minute))
	be.s.SweepCIHealth(be.ctx)
	if n := notifCount(); n != 1 || !hasKey() {
		t.Fatalf("at 30m: notifs=%d hasKey=%v", n, hasKey())
	}

	// 2h later (< 6h): deduped.
	be.setClock(be.clockNow().Add(2 * time.Hour))
	be.s.SweepCIHealth(be.ctx)
	if n := notifCount(); n != 1 {
		t.Fatalf("within 6h window: notifs=%d, want 1", n)
	}

	// Cancelling the job while chiron is STILL offline must hold the dedupe key so
	// a subsequent queued job within the 6h window doesn't re-spam.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, job.ID); err != nil {
		t.Fatal(err)
	}
	be.s.SweepCIHealth(be.ctx)
	if !hasKey() {
		t.Fatalf("dedupe key cleared while runner was still offline")
	}
	if _, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{Kind: JobAgent, Input: raw, Source: "manual"}); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(10 * time.Minute))
	be.s.SweepCIHealth(be.ctx)
	if n := notifCount(); n != 1 {
		t.Fatalf("requeued job while still offline within 6h: notifs=%d, want 1", n)
	}

	// Past 6h: notifies a 2nd time.
	be.setClock(be.clockNow().Add(ciNotifyEvery))
	be.s.SweepCIHealth(be.ctx)
	if n := notifCount(); n != 2 {
		t.Fatalf("after 6h window: notifs=%d, want 2", n)
	}

	// Runner returns online: auto-clears key immediately (even < 6h since last notice).
	be.setClock(be.clockNow().Add(5 * time.Minute))
	be.runner(be.admin, "chiron", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	be.s.SweepCIHealth(be.ctx)
	if hasKey() {
		t.Fatalf("dedupe key was not auto-cleared after runner returned online")
	}

	// New offline incident (>= 30m) notifies immediately without waiting out the prior 6h window.
	be.setClock(be.clockNow().Add(runnerOfflineAfter + time.Minute))
	be.s.SweepCIHealth(be.ctx)
	if n := notifCount(); n != 3 {
		t.Fatalf("new outage after recovery: notifs=%d, want 3", n)
	}

	// No issues filed (ADR70/ADR25/ADR82).
	var issuesAfter int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM issues`).Scan(&issuesAfter); err != nil {
		t.Fatal(err)
	}
	if issuesAfter != issuesBefore {
		t.Errorf("SweepCIHealth filed %d unexpected issues", issuesAfter-issuesBefore)
	}
}

// WP-2237: persistent main_red (>= 2 consecutive failing pushes or red >= 30m)
// notifies admins at most once per 6h, holds its key across pending pushes and
// unread forge snapshots, and auto-clears immediately when main turns green.
func TestMainRedPersistenceAndSweepNotifications(t *testing.T) {
	t.Run("persistence thresholds", func(t *testing.T) {
		now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		eval := func(runs []ActionRun, tasks []ActionTask) (CIMain, CIFinding) {
			t.Helper()
			h := &ciHistory{runs: map[int64]ActionRun{}, tasks: tasks}
			for _, r := range runs {
				r.PrettyRef, r.Event = "main", "push"
				h.runs[r.Index] = r
			}
			d := &CIDoctor{}
			snap := &ciSnapshot{repos: []*ciRepoData{{ref: ciRepoRef{forge: &Forge{ID: 1}, repo: "Jess/openllms"}, hist: h}}}
			doctorMains(d, snap, now, func(int64, string) (string, bool) { return "OL", true })
			doctorFindings(d, &CIBoard{}, now)
			if len(d.Mains) != 1 {
				t.Fatalf("mains=%+v", d.Mains)
			}
			var mr CIFinding
			for _, f := range d.Findings {
				if f.Kind == "main_red" {
					mr = f
				}
			}
			return d.Mains[0], mr
		}

		// 1 failing push 10m ago: shown in doctor, NOT persistent yet.
		m, f := eval([]ActionRun{
			{Index: 1, CommitSHA: "aaa", Status: "success", Created: now.Add(-2 * time.Hour), Stopped: now.Add(-110 * time.Minute)},
			{Index: 2, CommitSHA: "bbb", Status: "failure", Created: now.Add(-20 * time.Minute), Stopped: now.Add(-10 * time.Minute)},
		}, nil)
		if m.ConsecutiveRed != 1 || f.Kind != "main_red" || !f.skipNotify {
			t.Fatalf("1 recent fail: main=%+v finding=%+v", m, f)
		}

		// 1 failing push stopped >= 30m ago: persistent.
		m, f = eval([]ActionRun{
			{Index: 2, CommitSHA: "bbb", Status: "failure", Created: now.Add(-45 * time.Minute), Stopped: now.Add(-30 * time.Minute)},
		}, nil)
		if m.ConsecutiveRed != 1 || f.Kind != "main_red" || f.skipNotify {
			t.Fatalf("1 fail red >= 30m: main=%+v finding=%+v", m, f)
		}

		// 2 failing workflows on the SAME commit SHA 10m ago: counts as 1 push, NOT persistent.
		m, f = eval([]ActionRun{
			{Index: 2, CommitSHA: "bbb", WorkflowID: "ci.yml", Status: "failure", Created: now.Add(-15 * time.Minute), Stopped: now.Add(-10 * time.Minute)},
			{Index: 3, CommitSHA: "bbb", WorkflowID: "lint.yml", Status: "failure", Created: now.Add(-12 * time.Minute), Stopped: now.Add(-8 * time.Minute)},
		}, nil)
		if m.ConsecutiveRed != 1 || !f.skipNotify {
			t.Fatalf("2 workflows on same SHA: main=%+v finding=%+v", m, f)
		}

		// Failing -> green -> failing 10m ago: streak resets to 1, NOT persistent.
		m, f = eval([]ActionRun{
			{Index: 1, CommitSHA: "aaa", Status: "failure", Created: now.Add(-2 * time.Hour), Stopped: now.Add(-115 * time.Minute)},
			{Index: 2, CommitSHA: "bbb", Status: "success", Created: now.Add(-1 * time.Hour), Stopped: now.Add(-55 * time.Minute)},
			{Index: 3, CommitSHA: "ccc", Status: "failure", Created: now.Add(-15 * time.Minute), Stopped: now.Add(-10 * time.Minute)},
		}, nil)
		if m.ConsecutiveRed != 1 || !f.skipNotify {
			t.Fatalf("broken streak: main=%+v finding=%+v", m, f)
		}

		// 2 consecutive failing pushes (distinct SHAs) < 30m ago: persistent immediately.
		m, f = eval([]ActionRun{
			{Index: 2, CommitSHA: "bbb", Status: "failure", Created: now.Add(-15 * time.Minute), Stopped: now.Add(-10 * time.Minute)},
			{Index: 3, CommitSHA: "ccc", Status: "failure", Created: now.Add(-8 * time.Minute), Stopped: now.Add(-5 * time.Minute)},
		}, nil)
		if m.ConsecutiveRed != 2 || f.Kind != "main_red" || f.skipNotify ||
			f.key != mainRedFindingKey(1, "Jess/openllms", "main") || !strings.Contains(f.Detail, "2 consecutive main push runs") {
			t.Fatalf("2 consecutive fails: main=%+v finding=%+v", m, f)
		}

		// Advisories-only failure is NOT main_red.
		_, f = eval([]ActionRun{
			{Index: 2, CommitSHA: "bbb", Status: "failure", Created: now.Add(-2 * time.Hour), Stopped: now.Add(-90 * time.Minute)},
			{Index: 3, CommitSHA: "ccc", Status: "failure", Created: now.Add(-time.Hour), Stopped: now.Add(-45 * time.Minute)},
		}, []ActionTask{
			{Name: advisoriesJob, RunNumber: 2, Status: "failure"},
			{Name: advisoriesJob, RunNumber: 3, Status: "failure"},
		})
		if f.Kind != "" {
			t.Fatalf("advisories-only should not emit main_red: %+v", f)
		}
	})

	t.Run("sweep 6h dedupe, pending hold, forge unread, and auto-clear on green", func(t *testing.T) {
		restoreDoctorBudgets(t)
		be := newBabysitEnvOn(t, "forgejo")
		pr := be.open()
		if _, err := be.s.UpdateForge(be.ctx, be.admin, be.f.ID, ForgeInput{Token: ptr("tok")}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`, be.p.ID, be.f.ID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		rf := &runsForge{actionsForge: &actionsForge{shipForge: be.sg}}
		be.s.Forges = rf
		key := ciNotifiedKey + mainRedFindingKey(be.f.ID, pr.Repo, "main")

		notifCount := func() int {
			t.Helper()
			var n int
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM notifications WHERE kind = ? AND user_id = ?`, NotifyCI, be.admin.User.ID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		hasKey := func() bool {
			t.Helper()
			var n int
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM server_settings WHERE key = ?`, key).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 1
		}
		waitBoard := func() {
			be.s.ciBoard.mu.Lock()
			b := be.s.ciBoard.building
			be.s.ciBoard.mu.Unlock()
			if b != nil {
				<-b.done
			}
		}
		refreshBoard := func() {
			waitBoard()
			// Clear cached board snapshot and repo history so each sweep reads updated rf.runs.
			be.s.ciBoard.mu.Lock()
			be.s.ciBoard.at = time.Time{}
			be.s.ciBoard.snap = nil
			be.s.ciBoard.history = nil
			be.s.ciBoard.mu.Unlock()
		}
		var issuesBefore int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM issues`).Scan(&issuesBefore); err != nil {
			t.Fatal(err)
		}

		// 1 fresh failing push (< 30m): no notification.
		now := be.clockNow()
		rf.runs = []ActionRun{
			{ID: 1, Index: 1, WorkflowID: "ci.yml", PrettyRef: "main", Event: "push", Status: "failure", CommitSHA: "aaa1111", Created: now.Add(-15 * time.Minute), Stopped: now.Add(-10 * time.Minute)},
		}
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if n := notifCount(); n != 0 || hasKey() {
			t.Fatalf("single fresh fail: notifs=%d hasKey=%v", n, hasKey())
		}

		// 2nd consecutive failing push: notifies immediately (1).
		rf.runs = append(rf.runs, ActionRun{
			ID: 2, Index: 2, WorkflowID: "ci.yml", PrettyRef: "main", Event: "push", Status: "failure", CommitSHA: "bbb2222", Created: now.Add(-5 * time.Minute), Stopped: now.Add(-2 * time.Minute),
		})
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if n := notifCount(); n != 1 || !hasKey() {
			t.Fatalf("2 consecutive fails: notifs=%d hasKey=%v", n, hasKey())
		}

		// 1h later, 3rd failing push: deduped within 6h (still 1).
		be.setClock(be.clockNow().Add(time.Hour))
		now = be.clockNow()
		rf.runs = append(rf.runs, ActionRun{
			ID: 3, Index: 3, WorkflowID: "ci.yml", PrettyRef: "main", Event: "push", Status: "failure", CommitSHA: "ccc3333", Created: now.Add(-5 * time.Minute), Stopped: now.Add(-2 * time.Minute),
		})
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if n := notifCount(); n != 1 {
			t.Fatalf("3rd fail within 6h: notifs=%d, want 1", n)
		}

		// 4th push is currently running: key must be HELD (not cleared prematurely).
		rf.runs = append(rf.runs, ActionRun{
			ID: 4, Index: 4, WorkflowID: "ci.yml", PrettyRef: "main", Event: "push", Status: "running", CommitSHA: "ddd4444", Created: now.Add(-time.Minute),
		})
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if !hasKey() {
			t.Fatalf("main_red key was cleared while a new push was still running")
		}

		// 4th push fails: still deduped within 6h (still 1).
		rf.runs[len(rf.runs)-1].Status = "failure"
		rf.runs[len(rf.runs)-1].Stopped = now
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if n := notifCount(); n != 1 {
			t.Fatalf("4th fail within 6h after running: notifs=%d, want 1", n)
		}

		// Past 6h: re-notifies (2).
		be.setClock(be.clockNow().Add(ciNotifyEvery))
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if n := notifCount(); n != 2 {
			t.Fatalf("after 6h: notifs=%d, want 2", n)
		}

		// Forge unread (slow forge with stale snapshot): must keep key and not notify again.
		be.setClock(be.clockNow().Add(ciNotifyEvery + time.Hour))
		ciDoctorBudgets.Snapshot = 150 * time.Millisecond
		be.s.Forges = &slowRuns{actionsForge: &actionsForge{shipForge: be.sg}, delay: 500 * time.Millisecond}
		be.s.SweepCIHealth(be.ctx)
		if n := notifCount(); n != 2 || !hasKey() {
			t.Fatalf("unread forge: notifs=%d hasKey=%v, want 2 and true", n, hasKey())
		}
		waitBoard()
		be.s.Forges = rf
		ciDoctorBudgets.Snapshot = 20 * time.Second

		// Main turns green: key is auto-cleared immediately (even < 6h since last notice).
		now = be.clockNow()
		rf.runs = append(rf.runs, ActionRun{
			ID: 5, Index: 5, WorkflowID: "ci.yml", PrettyRef: "main", Event: "push", Status: "success", CommitSHA: "eee5555", Created: now.Add(-5 * time.Minute), Stopped: now.Add(-time.Minute),
		})
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if hasKey() {
			t.Fatalf("main_red key was not auto-cleared when main turned green")
		}

		// New persistent failure immediately notifies (3).
		be.setClock(be.clockNow().Add(40 * time.Minute))
		now = be.clockNow()
		rf.runs = append(rf.runs, ActionRun{
			ID: 6, Index: 6, WorkflowID: "ci.yml", PrettyRef: "main", Event: "push", Status: "failure", CommitSHA: "fff6666", Created: now.Add(-35 * time.Minute), Stopped: now.Add(-31 * time.Minute),
		})
		refreshBoard()
		be.s.SweepCIHealth(be.ctx)
		if n := notifCount(); n != 3 {
			t.Fatalf("new persistent red after recovery: notifs=%d, want 3", n)
		}

		var issuesAfter int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM issues`).Scan(&issuesAfter); err != nil {
			t.Fatal(err)
		}
		if issuesAfter != issuesBefore {
			t.Errorf("SweepCIHealth filed %d unexpected issues", issuesAfter-issuesBefore)
		}
	})
}
