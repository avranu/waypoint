package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCIDoctorVerifyAuditHolds(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }

	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`,
		be.p.ID, be.f.ID, "me/app"); err != nil {
		t.Fatal(err)
	}

	// Create a second project + repo that a non-admin viewer cannot see.
	secKey, secName := "SECRET", "Secret"
	hiddenProj, err := be.s.CreateProject(be.ctx, be.admin, ProjectInput{Key: &secKey, Name: &secName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`,
		hiddenProj.ID, be.f.ID, "me/secret"); err != nil {
		t.Fatal(err)
	}
	viewer := be.user("viewer", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "viewer", "viewer"); err != nil {
		t.Fatal(err)
	}

	mkPR := func(repo string, num int, headRef, baseRef, headSHA string, armed bool) int64 {
		t.Helper()
		var armedAt any
		if armed {
			armedAt = ms(-4 * time.Hour)
		}
		var id int64
		if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, head_sha, base_ref, armed_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, 'open', ?, ?, ?, ?, ?, ?) RETURNING id`,
			be.f.ID, repo, num, fmt.Sprintf("PR #%d", num), fmt.Sprintf("https://git.example/%s/pulls/%d", repo, num),
			headRef, headSHA, baseRef, armedAt, ms(-5*time.Hour), ms(-10*time.Minute)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	mkAudit := func(projectID int64, repo string, prID int64, prNum int, ref, toSHA, status, purpose, reqKey string, createdAge time.Duration, finishedAge *time.Duration) int64 {
		t.Helper()
		var finishedAt any
		if finishedAge != nil {
			finishedAt = ms(*finishedAge)
		}
		var id int64
		if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, pr_id, pr_number, title, status, purpose, request_key, owner_id, to_sha, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, 'audit', ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			projectID, be.f.ID, repo, ref, prID, prNum, status, purpose, reqKey, be.admin.User.ID, toSHA, ms(createdAge), finishedAt).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Case A: Armed PR #775 with an unverified agent-marked fix from an earlier
	// head and exhausted verifying audit retries on its current head, blocking
	// stacked PR #776.
	shaOld := "1111111111111111111111111111111111111111"
	shaNew := "2222222222222222222222222222222222222222"
	pr775 := mkPR("me/app", 775, "feat/base-775", "main", shaNew, true)
	mkPR("me/app", 776, "feat/stack-776", "feat/base-775", "3333333333333333333333333333333333333333", true)

	doneAge := -3 * time.Hour
	oldAuditID := mkAudit(be.p.ID, "me/app", pr775, 775, shaOld, shaOld, AuditDone, "", fmt.Sprintf(prAuditKey, pr775, shaOld), -4*time.Hour, &doneAge)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_at, decided_agent)
		VALUES (?, 1, 'Nil deref', 'a.go', 42, 'high', 'may panic', 'fixed', ?, 'claude')`,
		oldAuditID, ms(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	baseKey775 := fmt.Sprintf(prAuditKey, pr775, shaNew)
	failAge := -90 * time.Minute
	failedAuditID := mkAudit(be.p.ID, "me/app", pr775, 775, shaNew, shaNew, AuditFailed, "", baseKey775, -2*time.Hour, &failAge)
	for n := 1; n <= verifyAuditMaxRetries; n++ {
		retryFailAge := -time.Duration(60-n*15) * time.Minute
		mkAudit(be.p.ID, "me/app", pr775, 775, shaNew, shaNew, AuditFailed, "", fmt.Sprintf("%s:verify-retry:%d", baseKey775, n), -time.Duration(70-n*15)*time.Minute, &retryFailAge)
	}

	// Case B: Armed PR #81 waiting >90m on a running AuditFootprint audit.
	sha81 := "4444444444444444444444444444444444444444"
	pr81 := mkPR("me/app", 81, "feat/footprint-81", "main", sha81, true)
	slowFootprintID := mkAudit(be.p.ID, "me/app", pr81, 81, sha81, "", AuditRunning, AuditFootprint, fmt.Sprintf("pr-footprint:%d:%s", pr81, sha81), -2*time.Hour, nil)

	// Case B2: Armed PR #84 whose PR audit, 2h old, waits out a scheduled
	// retry: still a slow hold, and the detail says it is a retry's backoff.
	sha84 := "8888888888888888888888888888888888888888"
	pr84 := mkPR("me/app", 84, "feat/retry-84", "main", sha84, true)
	retryingID := mkAudit(be.p.ID, "me/app", pr84, 84, sha84, sha84, AuditQueued, "", fmt.Sprintf(prAuditKey, pr84, sha84), -2*time.Hour, nil)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audits SET retries = 2, retry_at = ? WHERE id = ?`, ms(20*time.Minute), retryingID); err != nil {
		t.Fatal(err)
	}

	// Case B3: Armed PR #85 whose PR audit, 2h old, finished one pass
	// without an answer and is queued for its second with the retry already
	// due (waiting on a runner): it is on pass 2, not past it (audit 4578.2).
	sha85 := "9999999999999999999999999999999999999999"
	pr85 := mkPR("me/app", 85, "feat/pass-85", "main", sha85, true)
	secondPassID := mkAudit(be.p.ID, "me/app", pr85, 85, sha85, sha85, AuditQueued, "", fmt.Sprintf(prAuditKey, pr85, sha85), -2*time.Hour, nil)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audits SET retries = 1, retry_at = ? WHERE id = ?`, ms(-5*time.Minute), secondPassID); err != nil {
		t.Fatal(err)
	}

	// Case C1: Fresh (<90m) active footprint audit on armed PR #82 -> no finding.
	sha82 := "5555555555555555555555555555555555555555"
	pr82 := mkPR("me/app", 82, "feat/fresh-82", "main", sha82, true)
	mkAudit(be.p.ID, "me/app", pr82, 82, sha82, "", AuditRunning, AuditFootprint, fmt.Sprintf("pr-footprint:%d:%s", pr82, sha82), -30*time.Minute, nil)

	// Case C2: Unarmed PR #83 with >90m running audit -> no finding.
	sha83 := "6666666666666666666666666666666666666666"
	pr83 := mkPR("me/app", 83, "feat/unarmed-83", "main", sha83, false)
	mkAudit(be.p.ID, "me/app", pr83, 83, sha83, "", AuditRunning, AuditFootprint, fmt.Sprintf("pr-footprint:%d:%s", pr83, sha83), -3*time.Hour, nil)

	// Case C3: Armed PR #99 in hidden repo me/secret with >90m running audit ->
	// hidden from viewer, visible to admin.
	sha99 := "7777777777777777777777777777777777777777"
	pr99 := mkPR("me/secret", 99, "feat/secret-99", "main", sha99, true)
	mkAudit(hiddenProj.ID, "me/secret", pr99, 99, sha99, "", AuditRunning, AuditFootprint, fmt.Sprintf("pr-footprint:%d:%s", pr99, sha99), -3*time.Hour, nil)

	// The step only reads (audit 4475.18): no job, audit, message or
	// notification is written by asking the doctor.
	countRows := func() map[string]int {
		out := map[string]int{}
		for _, table := range []string{"runner_jobs", "code_audits", "session_messages", "notifications"} {
			var n int
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			out[table] = n
		}
		return out
	}
	before := countRows()
	defer func() {
		if after := countRows(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("the doctor wrote rows: before %v, after %v", before, after)
		}
	}()

	// Run CIDoctor as viewer (can see me/app, cannot see me/secret).
	doc, err := be.s.CIDoctor(be.ctx, viewer)
	if err != nil {
		t.Fatalf("CIDoctor(viewer): %v", err)
	}

	var exhausted, slow []CIFinding
	for _, f := range doc.Findings {
		switch f.Kind {
		case "verify_audit_exhausted":
			exhausted = append(exhausted, f)
		case "audit_hold_slow":
			slow = append(slow, f)
		}
	}

	if len(exhausted) != 1 {
		t.Fatalf("verify_audit_exhausted findings = %d (%+v), want 1", len(exhausted), exhausted)
	}
	fe := exhausted[0]
	if fe.Level != "problem" || fe.Repo != "me/app" || fe.PR != 775 {
		t.Errorf("exhausted finding = %+v, want problem me/app #775", fe)
	}
	if !strings.Contains(fe.Title, "#775") {
		t.Errorf("exhausted title %q should name #775", fe.Title)
	}
	if !strings.Contains(fe.Detail, fmt.Sprintf("#%d", failedAuditID)) || !strings.Contains(fe.Detail, "#776") {
		t.Errorf("exhausted detail %q should name failed audit #%d and stacked PR #776", fe.Detail, failedAuditID)
	}
	if !strings.Contains(fe.Next, fmt.Sprintf("wp audit show %d", failedAuditID)) {
		t.Errorf("exhausted next %q should include audit #%d", fe.Next, failedAuditID)
	}

	if len(slow) != 3 {
		t.Fatalf("audit_hold_slow findings = %d (%+v), want 3 (#81, #84, #85)", len(slow), slow)
	}
	fs, fr, fp := slow[0], slow[1], slow[2]
	if fp.PR != 85 || !strings.Contains(fp.Detail, "pass 2") || !strings.Contains(fp.Detail, "1 ended") || strings.Contains(fp.Detail, "waiting on retry") {
		t.Errorf("second-pass slow finding = %+v, want #85 audit #%d on pass 2 with 1 ended", fp, secondPassID)
	}
	if fr.PR != 84 || !strings.Contains(fr.Detail, "retry 2") || !strings.Contains(fr.Detail, "20m") || !strings.Contains(fr.Title, fmt.Sprintf("#%d", retryingID)) {
		t.Errorf("retrying slow finding = %+v, want #84 audit #%d noting retry 2 in 20m", fr, retryingID)
	}
	if fs.Level != "warn" || fs.Repo != "me/app" || fs.PR != 81 {
		t.Errorf("slow finding = %+v, want warn me/app #81", fs)
	}
	if !strings.Contains(fs.Title, "#81") || !strings.Contains(fs.Title, "footprint") || !strings.Contains(fs.Title, fmt.Sprintf("#%d", slowFootprintID)) {
		t.Errorf("slow title %q should name #81, footprint, and audit #%d", fs.Title, slowFootprintID)
	}
	if !strings.Contains(fs.Detail, "running") {
		t.Errorf("slow detail %q should include audit status", fs.Detail)
	}
	if fs.Next != fmt.Sprintf("wp audit show %d", slowFootprintID) {
		t.Errorf("slow next = %q, want wp audit show %d", fs.Next, slowFootprintID)
	}

	// Admin should also see the secret repo finding (confirming repo visibility
	// filtering rather than a broken secret-repo fixture).
	adminDoc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatalf("CIDoctor(admin): %v", err)
	}
	foundSecret := false
	for _, f := range adminDoc.Findings {
		if f.Kind == "audit_hold_slow" && f.Repo == "me/secret" && f.PR == 99 {
			foundSecret = true
		}
		if f.PR == 82 || f.PR == 83 {
			t.Errorf("unexpected finding for fresh/unarmed PR #%d: %+v", f.PR, f)
		}
	}
	if !foundSecret {
		t.Errorf("expected admin CIDoctor to see me/secret #99 slow audit finding, got %+v", adminDoc.Findings)
	}
}
