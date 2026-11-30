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
}

func TestAuditOwedSkipsConflictedPR(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	pr := be.openMine()
	be.auditOn()
	if !be.owes(pr) {
		t.Fatal("clean unaudited PR should owe an audit")
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET mergeable = 0, head_at = NULL, mergeable_since = NULL WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(pr.Number)
	if be.owes(pr) {
		t.Fatal("conflicted PR must not owe a head audit until conflicts are resolved")
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET mergeable = 1 WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(pr.Number)
	if !be.owes(pr) {
		t.Fatal("PR should owe an audit once conflicts are cleared")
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
	}
	for _, c := range keep {
		if isNonDefectClaim(c) {
			t.Errorf("real defect claim must NOT be dropped: %q", c)
		}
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
