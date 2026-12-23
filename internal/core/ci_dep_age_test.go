package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const sampleDepAgeLog = `dep-age: 54 new dependency version(s), each must be 7 days old: 53 old enough, 0 waived, 1 not
  TOO NEW  npm widget-view@1.44.0 (web/package-lock.json): published 2026-11-24 14:30 UTC, old enough from 2026-12-01 14:30 UTC
::error file=web/package-lock.json,title=Dependency age::npm widget-view@1.44.0 published 2026-11-24 14:30 UTC, old enough from 2026-12-01 14:30 UTC
exit status 1
⚙️ [runner]: exitcode '1': failure`

func TestFailingExcerptRecognisesDepAgeAndErrorAnnotations(t *testing.T) {
	ex := failingExcerpt(sampleDepAgeLog, 50)
	if !ex.Found {
		t.Fatalf("expected dep-age log to be recognised, got Found=false: %+v", ex)
	}
	for _, want := range []string{"TOO NEW", "widget-view@1.44.0", "::error file=web/package-lock.json"} {
		if !strings.Contains(ex.Text, want) {
			t.Errorf("excerpt missing %q:\n%s", want, ex.Text)
		}
	}
}

func TestWaitForDepAgeRestsWithoutLLMAndRerunsWhenGateOpens(t *testing.T) {
	be := newBabysitEnv(t)
	be.setClock(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC))
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	const head = "7777777aaaa"
	be.sg.logs["ci / test"] = sampleDepAgeLog
	be.ci(head, CheckFailed)
	b := be.babysit()
	if b.State != BabysitResting {
		t.Fatalf("expected BabysitResting on pure dep-age failure, got %s (%q)", b.State, b.Wait)
	}
	if len(be.jobs()) != 0 || b.Round != 0 {
		t.Fatalf("pure dep-age failure must not launch any LLM round: round=%d jobs=%d", b.Round, len(be.jobs()))
	}
	if !strings.Contains(b.Wait, "2026-12-01 14:31 UTC") || !strings.Contains(b.Wait, "widget-view@1.44.0") {
		t.Fatalf("unexpected dep-age rest wait text: %q", b.Wait)
	}

	// Periodic sweeps while resting on dep-age must NOT resync forge review
	// comments every 5 minutes (throttled to babysitRestResyncEvery).
	var syncedBefore int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT coalesce(synced_at, 0) FROM babysits WHERE id = ?`, b.ID).Scan(&syncedBefore); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(babysitResyncEvery + time.Minute))
	be.s.CheckBabysits(be.ctx)
	var syncedAfter int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT coalesce(synced_at, 0) FROM babysits WHERE id = ?`, b.ID).Scan(&syncedAfter); err != nil {
		t.Fatal(err)
	}
	if syncedAfter != syncedBefore {
		t.Errorf("resting PR resynced review comments after %v (before=%d after=%d), want throttled to %v",
			babysitResyncEvery+time.Minute, syncedBefore, syncedAfter, babysitRestResyncEvery)
	}

	// Once the gate time + 1m arrives, Waypoint automatically triggers RetryChecks once.
	retriesBefore := len(be.retries())
	be.setClock(time.Date(2026, 12, 1, 14, 31, 5, 0, time.UTC))
	be.step()
	if len(be.retries()) != retriesBefore+1 {
		t.Fatalf("expected automatic check rerun once dep-age gate opened, retries=%v", be.retries())
	}
	if len(be.jobs()) != 0 {
		t.Fatalf("expected 0 LLM jobs on dep-age rerun, got %d", len(be.jobs()))
	}

	// On the next sweep inside faultRerunSettle, waitForDepAge must keep resting
	// instead of falling through to rerunForFlake or launching an LLM round.
	be.setClock(be.clockNow().Add(time.Minute))
	be.step()
	if len(be.retries()) != retriesBefore+1 || len(be.jobs()) != 0 {
		t.Fatalf("during faultRerunSettle must not re-run again or start LLM round: retries=%v jobs=%d", be.retries(), len(be.jobs()))
	}

	// GitHub Actions and GitLab CI closing lines must not reject pure dep-age logs.
	ghaLog := sampleDepAgeLog + "\n##[error]Process completed with exit code 1."
	if _, _, _, ok := logDepAgeWait(ghaLog, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); !ok {
		t.Fatal("GitHub Actions closing line must not reject a pure dep-age log")
	}
	glLog := sampleDepAgeLog + "\nERROR: Job failed: exit code 1"
	if _, _, _, ok := logDepAgeWait(glLog, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); !ok {
		t.Fatal("GitLab CI closing line must not reject a pure dep-age log")
	}

	// If another non-dep-age failure exists alongside dep-age in the log,
	// waitForDepAge must NOT suppress the babysit round.
	mixedLog := "cmd/app/main.go:42:10: undefined: foo\n" + sampleDepAgeLog
	if _, _, _, ok := logDepAgeWait(mixedLog, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); ok {
		t.Fatal("mixed lint + dep-age log must not be treated as pure dep-age wait")
	}

	// Audit 2475.6: UNKNOWN or undated TOO NEW lines mixed with a dated TOO NEW
	// must NOT be treated as a pure timed dep-age wait.
	unknownMixed := sampleDepAgeLog + "\n  UNKNOWN  npm git-pkg@unverifiable:git (web/package-lock.json): it comes from git, not a registry, so it has no publish time"
	if _, _, _, ok := logDepAgeWait(unknownMixed, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); ok {
		t.Fatal("dep-age log with UNKNOWN entry must not rest on timer")
	}
	undatedGoMixed := sampleDepAgeLog + "\n  TOO NEW  go example.com/mod@v1.2.3 (go.sum): its commit is dated 2026-11-20, but Go's checksum database first recorded it after 2026-11-23 14:30 UTC (record 100, the first at or after the cutoff is 90)"
	if _, _, _, ok := logDepAgeWait(undatedGoMixed, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); ok {
		t.Fatal("dep-age log with undated Go checksum-db TOO NEW must not rest on timer")
	}
	undatedAnnot := "dep-age: 2 new dependency version(s), each must be 7 days old: 0 old enough, 0 waived, 2 not\n" +
		"  TOO NEW  npm widget-view@1.44.0 (web/package-lock.json): published 2026-11-24 14:30 UTC, old enough from 2026-12-01 14:30 UTC\n" +
		"::error file=web/package-lock.json,title=Dependency age::npm git-pkg@unverifiable:git it comes from git, not a registry"
	if _, _, _, ok := logDepAgeWait(undatedAnnot, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); ok {
		t.Fatal("dep-age log with undated Dependency age annotation must not rest on timer")
	}

	// Audit 2475.7: GitHub Actions renders ::error annotations as ##[error]<msg>.
	ghaRendered := "dep-age: 1 new dependency version(s), each must be 7 days old: 0 old enough, 0 waived, 1 not\n" +
		"  TOO NEW  npm widget-view@1.44.0 (web/package-lock.json): published 2026-11-24 14:30 UTC, old enough from 2026-12-01 14:30 UTC\n" +
		"##[error]npm widget-view@1.44.0 published 2026-11-24 14:30 UTC, old enough from 2026-12-01 14:30 UTC\n" +
		"##[error]Process completed with exit code 1."
	if _, _, _, ok := logDepAgeWait(ghaRendered, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); !ok {
		t.Fatal("GitHub Actions rendered ##[error] dep-age annotation should be recognized")
	}
	ghaUnknown := ghaRendered + "\n##[error]npm git-pkg@unverifiable:git it comes from git, not a registry"
	if _, _, _, ok := logDepAgeWait(ghaUnknown, time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)); ok {
		t.Fatal("GitHub Actions ##[error] for non-dated/unknown dep must not rest on timer")
	}
}

func TestBabysitHasItDistinguishesDepAgeRestFromPersonHandoff(t *testing.T) {
	be := newBabysitEnv(t)
	be.setClock(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC))
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	const head = "7777777aaaa"
	be.sg.logs["ci / test"] = sampleDepAgeLog
	be.ci(head, CheckFailed)
	msg := be.s.babysitHasIt(be.ctx, pr.ID, head)
	if strings.Contains(msg, "handed it to a person") {
		t.Fatalf("dep-age rest must not say 'handed it to a person': %q", msg)
	}
	if strings.Contains(msg, "downgrade") {
		t.Fatalf("dep-age rest must not contradict dependencyAgeRule by telling agent to downgrade: %q", msg)
	}
	if !strings.Contains(msg, "dependency age gate") || !strings.Contains(msg, "leave dependency versions alone") {
		t.Fatalf("expected dep-age wait message consistent with dependencyAgeRule, got: %q", msg)
	}
}

func TestParkBabysitKeepsParkedChecksWhenRoundSettledItsComments(t *testing.T) {
	be := newBabysitEnv(t)
	now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	b := be.babysit()
	// Seed a settled review comment that was part of the round's input, and
	// park the round with a dated Waiting line (reproducing the Round 23 -> 24
	// bug where len(comments) > 0 zeroed ParkedChecks and defeated waitingUntil).
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, note, created_at, updated_at, seen_at)
		 VALUES (?, 'inline', 'ext-1', 'bot', 'nit', 'rejected', 'not a bug', ?, ?, ?)`,
		pr.ID, now.UnixMilli(), now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var cid int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM review_comments WHERE pr_id = ?`, pr.ID).Scan(&cid); err != nil {
		t.Fatal(err)
	}
	ref := "c" + itoa64(cid)
	r := lastRound(b)
	r.Waiting = "`ci / test` passes once widget-view 1.44.0 is 7 days old, at 2026-12-01 14:30 UTC."
	be.s.parkBabysit(be.ctx, b, be.pr(7), "waits on dep-age", "", []string{"ci / test"}, false, []string{ref}, nil)
	b = be.babysit()
	r = lastRound(b)
	if len(r.ParkedChecks) != 1 || r.ParkedChecks[0] != "ci / test" {
		t.Fatalf("settled comment should not strip ParkedChecks, got %+v", r.ParkedChecks)
	}
	wantUntil := time.Date(2026, 12, 1, 14, 31, 0, 0, time.UTC)
	if !r.RestUntil.Equal(wantUntil) {
		t.Fatalf("RestUntil = %v, want %v", r.RestUntil, wantUntil)
	}

	// Audit 2475.2: settled audit findings (both state='fixed' and filed
	// state='confirmed' medium findings) must also be filtered out by
	// unsettledParkWork so ParkedChecks and RestUntil are preserved.
	issue, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Follow-up task"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, ref, status, owner_id, created_at)
		 VALUES (?, ?, ?, 'pr', ?, ?, '7777777aaaa', 'done', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.ID, pr.Number, be.admin.ID(), now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	aid, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, severity, title, state, issue_id)
		 VALUES (?, 1, 'high', 'fixed bug', 'fixed', NULL),
		        (?, 2, 'medium', 'filed follow-up', 'confirmed', ?)`,
		aid, aid, issue.ID); err != nil {
		t.Fatal(err)
	}
	f1 := itoa64(aid) + ".1"
	f2 := itoa64(aid) + ".2"
	r = lastRound(b)
	r.ParkedChecks = nil
	r.RestUntil = time.Time{}
	r.Waiting = "`ci / test` passes once widget-view 1.44.0 is 7 days old, at 2026-12-01 14:30 UTC."
	be.s.parkBabysit(be.ctx, b, be.pr(7), "waits on dep-age", "", []string{"ci / test"}, false, []string{ref}, []string{f1, f2})
	b = be.babysit()
	r = lastRound(b)
	if len(r.ParkedChecks) != 1 || r.ParkedChecks[0] != "ci / test" {
		t.Fatalf("settled & filed audit findings should not strip ParkedChecks, got %+v", r.ParkedChecks)
	}
	if !r.RestUntil.Equal(wantUntil) {
		t.Fatalf("RestUntil after settled/filed findings = %v, want %v", r.RestUntil, wantUntil)
	}
}

func TestAuditOwedSkipsConflictedAndCheckingPRAndAuditsWhenCleared(t *testing.T) {
	be := newBabysitEnv(t)
	now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.auditBox()
	pr := be.openMine()
	be.auditOn()
	// Audit 2475.4: freshly pushed/opened PR with mergeable=false is in
	// checking=true state (within 90s); auditOwed and requestPRAudit must defer it.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET mergeable = 0, head_at = ?, mergeable_since = ?, mergeable_read_at = ? WHERE id = ?`,
		now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), pr.ID); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(pr.Number)
	if be.owes(pr) {
		t.Fatal("checking (mergeable=false) PR must not owe a head audit until mergeability is confirmed true")
	}
	// Trigger ready while mergeable=false -> audit is deferred, not started.
	be.ready(pr)
	if got := be.audits(); len(got) != 0 {
		t.Fatalf("checking PR marked ready with mergeable=false must not start audit immediately, got %v", got)
	}
	// Confirmed conflict (past mergeConfirmAfter).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET mergeable = 0, head_at = NULL, mergeable_since = NULL WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(pr.Number)
	if be.owes(pr) {
		t.Fatal("conflicted PR must not owe a head audit until conflicts are resolved")
	}
	// Audit 2475.3: when an unarmed PR whose ready/open audit was deferred clears
	// its conflict via refreshPR, Waypoint must request its head audit automatically.
	fp := ForgePR{
		Number:    pr.Number,
		Title:     pr.Title,
		State:     "open",
		Author:    pr.Author,
		HeadSHA:   pr.HeadSHA,
		HeadRef:   pr.HeadRef,
		BaseRef:   pr.BaseRef,
		Mergeable: ptr(true),
	}
	if err := be.s.refreshPR(be.ctx, be.f, pr.Repo, &fp); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := be.audits(); len(got) != 1 {
		t.Fatalf("expected 1 head audit requested after deferred unarmed PR conflict cleared, got %v", got)
	}
}

// Audit 2499.1: an ordinary push to an unarmed PR whose forge transiently
// reports mergeable=false (checking) and then mergeable=true must NOT start a
// PR head audit (only open, ready, or the merge line ask for one).
func TestPushMergeableFalseThenTrueDoesNotStartPRAudit(t *testing.T) {
	be := newBabysitEnv(t)
	now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.auditBox()
	be.auditOn()
	pr := be.openMine()
	if got := be.audits(); len(got) != 1 {
		t.Fatalf("audits after open: %v", got)
	}
	p := bsPR
	p.Author = be.admin.User.Username
	p.HeadSHA = "8888888bbbb"
	p.Mergeable = ptr(false)
	if _, err := be.s.recordPR(be.ctx, be.f, pr.Repo, &p, true); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.drain()
	be.s.Wait()
	// Forge finishes checking and reports mergeable=true on the same pushed head.
	p.Mergeable = ptr(true)
	if _, err := be.s.recordPR(be.ctx, be.f, pr.Repo, &p, false); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := be.audits(); len(got) != 1 {
		t.Fatalf("ordinary push with mergeable false->true via recordPR must not start an audit, got %v", got)
	}
	// Repeat via refreshPR on another push.
	p.HeadSHA = "9999999cccc"
	p.Mergeable = ptr(false)
	if _, err := be.s.recordPR(be.ctx, be.f, pr.Repo, &p, true); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.drain()
	be.s.Wait()
	p.Mergeable = ptr(true)
	if err := be.s.refreshPR(be.ctx, be.f, pr.Repo, &p); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := be.audits(); len(got) != 1 {
		t.Fatalf("ordinary push with mergeable false->true via refreshPR must not start an audit, got %v", got)
	}
}

func TestIsNonDefectClaimFiltersSelfNegatingRemarksOnly(t *testing.T) {
	drop := []string{
		"Permission consistency is fine, so this is consistent with existing practice rather than a defect in itself.",
		"The new guard is present; this line is fine, so no defect here. (Not a finding.)",
		"The mapping loses nothing. No defect shown.",
		"Looks consistent with callers; not a finding.",
		"Checked the caller and this is not a defect in itself.",
	}
	for _, c := range drop {
		if !isNonDefectClaim(c) {
			t.Errorf("expected non-defect claim to be dropped: %q", c)
		}
	}
	keep := []string{
		"The test does not catch a defect when the slice is empty.",
		"Missing nil check causes a panic when the handler receives an empty payload.",
		"This is a real defect: the error return is discarded before calling Close.",
		"The check skips deleted code files and wrongly classifies the change as tests_only.",
		"When the file read fails, the verifier returns 'no defects found' and passes the PR.",
		"Checksum mismatches are logged as a warning rather than a real issue, silently accepting corrupt files.",
		"The missing lock is not a bug in itself on single-threaded reads, but combined with the concurrent writer on line 42 it races.",
		// Audit 2475.5 counterexamples: real findings ending in these phrases must NOT be dropped.
		"When the parser hits an invalid header it skips validation and reports no defects found.",
		"This treats a corrupt checksum as a warning rather than a bug.",
		"The missing lock causes a race on line 42; the missing log is not a bug in itself.",
		"This leaks the file descriptor on error. This is not a bug in itself.",
	}
	for _, c := range keep {
		if isNonDefectClaim(c) {
			t.Errorf("real defect claim must NOT be dropped: %q", c)
		}
	}
	// Audit 2475.5: signOff must return false when non-defect remarks were
	// omitted, and reviewBody must note the omission.
	o := reviewOutcome{models: []string{"m"}, nonDefect: 1}
	if signOff(o) {
		t.Fatal("signOff must be false when nonDefect > 0")
	}
	if body := reviewBody("abc1234", o); !strings.Contains(body, "non-defect") {
		t.Fatalf("reviewBody should note omitted non-defect remark:\n%s", body)
	}
}

func TestReviewNonDefectFilterKeepsHighSeverityAndBlocksSignOff(t *testing.T) {
	pe := newPREnv(t, "github")
	const muse = "opencode/muse-spark-1.3-contributor-free"
	list, err := pe.s.ListAutomations(pe.ctx, pe.admin, pe.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Rule.Trigger.Event == "pr_updated" && len(a.Rule.Actions) == 1 && a.Rule.Actions[0].Type == "review" && a.Rule.Actions[0].Focus == "" && len(a.Rule.Actions[0].Extra) == 0 {
			r := a.Rule
			r.Actions[0].Extra = map[string]any{"no_verify": true}
			if _, err := pe.s.UpdateAutomation(pe.ctx, pe.admin, a.ID, AutomationInput{Rule: &r}); err != nil {
				t.Fatal(err)
			}
		}
	}
	pe.fg.mu.Lock()
	pe.fg.files["app/login.go"] = "package app\n\nfunc Login() error {\n\tuser := find()\n\tif user != nil {\n\t\treturn errNoUser\n\t}\n\treturn nil\n}\n"
	pe.fg.mu.Unlock()
	// A high-severity finding whose text ends with a non-defect phrase must
	// NOT be dropped by the regex filter, while a medium-severity self-negating
	// remark IS dropped.
	pe.llm.answers[muse] = `{"findings":[` +
		`{"file":"app/login.go","line":10,"severity":"high","claim":"Auth check inverted; no defect shown.","suggestion":""},` +
		`{"file":"app/login.go","line":11,"severity":"medium","claim":"The mapping loses nothing. No defect shown.","suggestion":""}` +
		`]}`
	pe.pullHook("opened", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"})
	done := pe.drain()
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("runs = %+v", done)
	}
	if len(pe.fg.lines) != 1 || len(pe.fg.lines[0]) != 1 {
		t.Fatalf("expected exactly 1 inline comment (high kept, medium non-defect dropped), got %+v", pe.fg.lines)
	}
	if !strings.Contains(pe.fg.lines[0][0].Body, "Auth check inverted") {
		t.Fatalf("high-severity finding was wrongly dropped: %+v", pe.fg.lines[0])
	}
}

func TestDrainingRunnerReportedInQueuedWhy(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "runner1", func(reg *RunnerRegistration) {
		reg.Features = []string{FeatureAudit, FeatureLightLane}
		reg.CLIs = []RunnerCLI{{Name: "claude", SignedIn: ptr(true)}}
	})
	e.poll(e.admin, r, RunnerPoll{
		Lanes: []string{},
		Capacity: &RunnerCapacity{
			DrainingFor: "v0.99.0",
		},
	})
	raw, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "audit", ReadOnly: true, Permission: AgentRead})
	j := &RunnerJobInfo{
		OwnerID: e.admin.ID(),
		Kind:    JobAudit,
		Input:   raw,
		needs:   jobNeeds{kind: JobAudit, source: auditSource, cli: "claude"},
	}
	got := e.s.queuedWhy(e.ctx, j)
	if !strings.Contains(got, "draining to restart on wp v0.99.0") {
		t.Fatalf("queuedWhy = %q, want draining message", got)
	}
	if strings.Contains(got, "within seconds") {
		t.Fatalf("draining runner must not claim 'within seconds': %q", got)
	}
	// After a governorless runner restarts and polls with Capacity == nil,
	// stale DrainingFor must clear immediately.
	e.poll(e.admin, r, RunnerPoll{Lanes: []string{LaneLight}})
	gotAfter := e.s.queuedWhy(e.ctx, j)
	if strings.Contains(gotAfter, "draining") {
		t.Fatalf("stale draining status survived nil-capacity poll: %q", gotAfter)
	}
}
