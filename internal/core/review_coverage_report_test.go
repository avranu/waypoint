package core

import (
	"encoding/json"
	"testing"
)

func TestReviewCoverageReport(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	ctx, s, admin, p, f := se.ctx, se.s, se.admin, se.p, se.f
	guest := se.user("guest", false)
	sharedTask, err := s.CreateIssue(ctx, admin, IssueInput{Project: p.Key, Title: "Shared task"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if err := s.ShareIssue(ctx, admin, sharedTask.Key, guest.User.Username, "viewer"); err != nil {
		t.Fatalf("ShareIssue guest: %v", err)
	}

	now := s.nowMS()
	if _, err := s.db.W.ExecContext(ctx, `UPDATE project_repos SET repo = 'acme/gated', review_gate = 1, gate_severity = 'high' WHERE project_id = ?`, p.ID); err != nil {
		t.Fatalf("update gated repo: %v", err)
	}
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO project_repos(project_id, forge_id, repo, review_gate, gate_severity, created_at) VALUES (?, ?, 'acme/ungated', 0, 'medium', ?)`, p.ID, f.ID, now-10000); err != nil {
		t.Fatalf("insert ungated repo: %v", err)
	}

	insertMergedPR := func(repo string, num int, headRef, headSHA string) int64 {
		t.Helper()
		res, err := s.db.W.ExecContext(ctx, `INSERT INTO pull_requests(
				forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha,
				state, merged_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'robin', ?, 'main', ?, ?, 'merged', ?, ?, ?)`,
			f.ID, repo, num, "PR", "http://127.0.0.1:1/"+repo+"/pulls/"+itoa64(int64(num)),
			headRef, headSHA, now-1000, now-2000, now-1000)
		if err != nil {
			t.Fatalf("insert pull_requests #%d: %v", num, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("pr last insert id: %v", err)
		}
		return id
	}
	insertAudit := func(prID int64, rk, purpose, status, ref, weakest, model string) int64 {
		t.Helper()
		var prArg any
		if prID != 0 {
			prArg = prID
		}
		res, err := s.db.W.ExecContext(ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, purpose, weakest, model, status, owner_id, request_key, created_at)
			VALUES (?, ?, 'acme/gated', 'pr', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, f.ID, ref, prArg, purpose, weakest, model, status, admin.User.ID, rk, now-1500)
		if err != nil {
			t.Fatalf("insert code_audits: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("audit last insert id: %v", err)
		}
		return id
	}
	insertRound := func(prID int64, branch, headSHA, state, reason, auditNote string, auditID int64, tier string) int64 {
		t.Helper()
		bpRaw, _ := json.Marshal(beforePR{Project: p.Key, Repo: "acme/gated", Branch: branch, PRID: prID, HeadSHA: headSHA})
		var audArg any
		if auditID != 0 {
			audArg = auditID
		}
		res, err := s.db.W.ExecContext(ctx, `INSERT INTO work_log(
				project_id, kind, state, reason, audit_id, audit_note, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, state, reason, audArg, auditNote, string(bpRaw), now-1500, now-1000)
		if err != nil {
			t.Fatalf("insert work_log: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("round last insert id: %v", err)
		}
		if tier != "" {
			if _, err := s.db.W.ExecContext(ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
				VALUES (?, ?, ?, 'test', ?, 'rule', ?)`, id, StakesRule, tier, tierBar(tier), now-1500); err != nil {
				t.Fatalf("insert review_stakes: %v", err)
			}
		}
		return id
	}

	// PR 1: High stakes, done review on final head by Sonnet/trustedAuditBar -> covered.
	pr1 := insertMergedPR("acme/gated", 1, "feat-high-ok", "sha0001aaaa")
	aud1 := insertAudit(pr1, "review-round:101", AuditReview, AuditDone, "sha0001aaaa", trustedAuditBar, "anthropic/claude-sonnet-5-5")
	insertRound(pr1, "feat-high-ok", "sha0001aaaa", RoundDone, "", "", aud1, StakesHigh)

	// PR 2: High stakes, done review on final head ONLY by Haiku -> under_reviewed.
	pr2 := insertMergedPR("acme/gated", 2, "feat-high-haiku", "sha0002bbbb")
	aud2 := insertAudit(pr2, "review-round:102", AuditReview, AuditDone, "sha0002bbbb", elevatedAuditBar, "anthropic/claude-haiku-5-5")
	insertRound(pr2, "feat-high-haiku", "sha0002bbbb", RoundDone, "", "", aud2, StakesHigh)

	// PR 3: Elevated stakes, bot_run done with diff_cut=1 on final head -> diff_cut (not covered).
	pr3 := insertMergedPR("acme/gated", 3, "feat-elev-cut", "sha0003cccc")
	insertRound(pr3, "feat-elev-cut", "sha0003cccc", RoundInterrupted, roundRestarted, "", 0, StakesElevated)
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO bot_runs(
			project_id, pr_id, kind, head_sha, status, summary, dropped_files, diff_cut, reviewer_models, created_at)
		VALUES (?, ?, 'review', 'sha0003cccc', 'done', 'ok', 0, 1, '["anthropic/claude-sonnet-5-5"]', ?)`,
		p.ID, pr3, now-1200); err != nil {
		t.Fatalf("insert diff_cut bot_run: %v", err)
	}

	// PR 4: Normal stakes, triage-skipped round on final head -> skipped.
	pr4 := insertMergedPR("acme/ungated", 4, "feat-norm-skip", "sha0004dddd")
	r4 := insertRound(pr4, "feat-norm-skip", "sha0004dddd", RoundSkipped, "12 lines in docs/readme.md", "", 0, StakesNormal)
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO review_triage(
			round_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
		VALUES (?, ?, 'acme/ungated', 'feat-norm-skip', 'main', 'triage-v1', 1, 'skip', 'docs only', 'v1', '{}', ?)`,
		r4, p.ID, now-1500); err != nil {
		t.Fatalf("insert review_triage: %v", err)
	}

	// PR 5: Elevated stakes, done review was only on a STALE SHA -> unreviewed.
	pr5 := insertMergedPR("acme/ungated", 5, "feat-stale", "sha0005eeee")
	aud5 := insertAudit(pr5, "review-round:105", AuditReview, AuditDone, "sha0005old0", elevatedAuditBar, "anthropic/claude-haiku-5-5")
	insertRound(pr5, "feat-stale", "sha0005old0", RoundDone, "", "", aud5, StakesElevated)

	// PR 6: Normal stakes, post-PR low-quota skip (state='done', audit_note starts with quotaSkippedNote) -> skipped, NOT covered!
	pr6 := insertMergedPR("acme/ungated", 6, "feat-quota", "sha0006ffff")
	insertRound(pr6, "feat-quota", "sha0006ffff", RoundDone, "", quotaSkippedNote+": 5h at 95%", 0, StakesNormal)

	// Extra failed round to verify failed reason grouping.
	insertRound(0, "feat-fail", "sha99990000", RoundFailed, "no report came back: the session went idle without one", "", 0, StakesNormal)

	// Days > 365 rejected.
	if _, err := s.GetReviewCoverageReport(ctx, admin, p.Key, 400, false); !IsInvalid(err) {
		t.Fatalf("days=400 err = %v, want invalid", err)
	}

	// Guest sees empty report (excluded from review telemetry).
	guestRep, err := s.GetReviewCoverageReport(ctx, guest, p.Key, 30, true)
	if err != nil {
		t.Fatalf("guest GetReviewCoverageReport: %v", err)
	}
	if guestRep.Summary.MergedPRs != 0 || len(guestRep.Repos) != 0 || len(guestRep.RoundReasons) != 0 {
		t.Fatalf("guest should receive empty report, got %+v", guestRep)
	}

	rep, err := s.GetReviewCoverageReport(ctx, admin, p.Key, 30, true)
	if err != nil {
		t.Fatalf("GetReviewCoverageReport: %v", err)
	}

	// Verify top-level PR summary: 6 merged PRs, 1 covered (PR 1), 1 under_reviewed (PR 2), 1 diff_cut (PR 3), 2 skipped (PR 4 & PR 6), 1 unreviewed (PR 5).
	if rep.Summary.MergedPRs != 6 || rep.Summary.CoveredPRs != 1 || rep.Summary.UnderReviewed != 1 ||
		rep.Summary.DiffCut != 1 || rep.Summary.Skipped != 2 || rep.Summary.Unreviewed != 1 {
		t.Fatalf("unexpected PR summary: %+v", rep.Summary)
	}
	if rep.Summary.CoveredPct != 16.7 {
		t.Fatalf("CoveredPct = %v, want 16.7", rep.Summary.CoveredPct)
	}

	// Verify per-PR statuses in withRows output.
	statusByNum := map[int]string{}
	for _, row := range rep.PRs {
		statusByNum[row.Number] = row.Status
	}
	wantStatuses := map[int]string{
		1: covStatusCovered,
		2: covStatusUnderReviewed,
		3: covStatusDiffCut,
		4: covStatusSkipped,
		5: covStatusUnreviewed,
		6: covStatusSkipped,
	}
	for num, want := range wantStatuses {
		if got := statusByNum[num]; got != want {
			t.Errorf("PR #%d status = %q, want %q", num, got, want)
		}
	}

	// Verify round summary & grouped reasons (7 rounds total: 3 done, 2 skipped [triage + post-PR quota], 1 interrupted, 1 failed).
	if rep.Summary.RoundsTotal != 7 || rep.Summary.RoundsDone != 3 || rep.Summary.RoundsSkipped != 2 ||
		rep.Summary.RoundsInterrupt != 1 || rep.Summary.RoundsFailed != 1 {
		t.Fatalf("unexpected round summary: %+v", rep.Summary)
	}
	wantReasons := map[string]int{
		"skipped|triage skipped":                  1,
		"skipped|low Claude quota (post-PR)":      1,
		"interrupted|superseded by new commit":    1,
		"failed|session went idle without report": 1,
	}
	if len(rep.RoundReasons) != len(wantReasons) {
		t.Fatalf("RoundReasons = %+v, want %d groups", rep.RoundReasons, len(wantReasons))
	}
	for _, rr := range rep.RoundReasons {
		key := rr.State + "|" + rr.Reason
		if wantReasons[key] != rr.Count {
			t.Errorf("RoundReason %q count = %d, want %d", key, rr.Count, wantReasons[key])
		}
	}

	// Verify repo review_gate config.
	if rep.Summary.ReposTotal != 2 || rep.Summary.ReposGateOn != 1 || len(rep.Repos) != 2 {
		t.Fatalf("unexpected repo gate summary: %+v repos=%+v", rep.Summary, rep.Repos)
	}
	if rep.Repos[0].Repo != "acme/gated" || !rep.Repos[0].ReviewGate || rep.Repos[0].GateSeverity != "high" ||
		rep.Repos[0].MergedPRs != 3 || rep.Repos[0].CoveredPRs != 1 {
		t.Errorf("unexpected gated repo row: %+v", rep.Repos[0])
	}
	if rep.Repos[1].Repo != "acme/ungated" || rep.Repos[1].ReviewGate || rep.Repos[1].GateSeverity != "medium" ||
		rep.Repos[1].MergedPRs != 3 || rep.Repos[1].CoveredPRs != 0 {
		t.Errorf("unexpected ungated repo row: %+v", rep.Repos[1])
	}

	// Verify withRows=false omits PRs.
	noRows, err := s.GetReviewCoverageReport(ctx, admin, p.Key, 30, false)
	if err != nil {
		t.Fatalf("withRows=false: %v", err)
	}
	if len(noRows.PRs) != 0 {
		t.Errorf("expected no PR rows when withRows=false, got %d", len(noRows.PRs))
	}
}
