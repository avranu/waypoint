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

func TestReviewCoverageReportEdgeCases(t *testing.T) {
	const (
		hourMS = int64(3600 * 1000)
		dayMS  = int64(24 * 3600 * 1000)
	)

	newEnv := func(t *testing.T) (*shipEnv, int64) {
		t.Helper()
		se := newShipEnv(t, "forgejo")
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET repo = 'acme/gated', review_gate = 1, gate_severity = 'high' WHERE project_id = ?`, se.p.ID); err != nil {
			t.Fatalf("update gated repo: %v", err)
		}
		return se, now
	}

	insertMergedPR := func(t *testing.T, se *shipEnv, num int, headRef, headSHA string, openedAt, mergedAt int64) int64 {
		t.Helper()
		res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pull_requests(
				forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha,
				state, opened_at, merged_at, created_at, updated_at)
			VALUES (?, 'acme/gated', ?, ?, 'robin', ?, 'main', ?, ?, 'merged', ?, ?, ?, ?)`,
			se.f.ID, num, "PR", "http://127.0.0.1:1/acme/gated/pulls/"+itoa64(int64(num)),
			headRef, headSHA, openedAt, mergedAt, openedAt, mergedAt)
		if err != nil {
			t.Fatalf("insert pull_requests #%d: %v", num, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("pr last insert id: %v", err)
		}
		return id
	}

	insertAudit := func(t *testing.T, se *shipEnv, prID int64, rk, ref, toSHA, weakest, model string, createdAt int64) int64 {
		t.Helper()
		var prArg any
		if prID != 0 {
			prArg = prID
		}
		res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, to_sha, pr_id, purpose, weakest, model, status, owner_id, request_key, created_at)
			VALUES (?, ?, 'acme/gated', 'pr', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			se.p.ID, se.f.ID, ref, toSHA, prArg, AuditReview, weakest, model, AuditDone, se.admin.User.ID, rk, createdAt)
		if err != nil {
			t.Fatalf("insert code_audits: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("audit last insert id: %v", err)
		}
		return id
	}

	findPR := func(t *testing.T, rep *ReviewCoverageReport, num int) ReviewCoveragePR {
		t.Helper()
		for _, pr := range rep.PRs {
			if pr.Number == num {
				return pr
			}
		}
		t.Fatalf("PR #%d not found in report (got %d rows)", num, len(rep.PRs))
		return ReviewCoveragePR{}
	}

	t.Run("4958.6 stale audit after fixes pushed is unreviewed while empty-ref audit inherits start SHA", func(t *testing.T) {
		se, now := newEnv(t)

		// PR #20: final head is sha_fix_b, but the done round only reviewed sha_old_a
		// and later recorded sha_fix_b in shipped_head_sha / heads.end.
		pr20 := insertMergedPR(t, se, 20, "feat-stale-fix", "sha_fix_b", now-2*hourMS, now-1000)
		aud20 := insertAudit(t, se, pr20, "review-round:2001", "sha_old_a", "", trustedAuditBar, "anthropic/claude-sonnet-5-5", now-hourMS)
		bp20, _ := json.Marshal(beforePR{
			Project:        se.p.Key,
			Repo:           "acme/gated",
			Branch:         "feat-stale-fix",
			PRID:           pr20,
			HeadSHA:        "sha_old_a",
			ShippedHeadSHA: "sha_fix_b",
		})
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, audit_id, before_pr, heads, created_at, updated_at)
			VALUES (?, 'review', ?, ?, ?, ?, ?, ?)`,
			se.p.ID, RoundDone, aud20, string(bp20), `{"acme/gated#20":{"start":"sha_old_a","end":"sha_fix_b"}}`, now-hourMS, now-30*60*1000); err != nil {
			t.Fatalf("insert work_log #20: %v", err)
		}

		// PR #21: done round with heads.start == sha_ok and audit with empty ref/to_sha DOES cover sha_ok.
		pr21 := insertMergedPR(t, se, 21, "feat-start-ok", "sha_ok", now-2*hourMS, now-1000)
		aud21 := insertAudit(t, se, pr21, "review-round:2002", "", "", trustedAuditBar, "anthropic/claude-sonnet-5-5", now-hourMS)
		bp21, _ := json.Marshal(beforePR{
			Project: se.p.Key,
			Repo:    "acme/gated",
			Branch:  "feat-start-ok",
			PRID:    pr21,
		})
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, audit_id, before_pr, heads, created_at, updated_at)
			VALUES (?, 'review', ?, ?, ?, ?, ?, ?)`,
			se.p.ID, RoundDone, aud21, string(bp21), `{"acme/gated#21":{"start":"sha_ok"}}`, now-hourMS, now-30*60*1000); err != nil {
			t.Fatalf("insert work_log #21: %v", err)
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, true)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}

		got20 := findPR(t, rep, 20)
		if got20.Status != covStatusUnreviewed {
			t.Errorf("PR #20 status = %q, want %q (stale audit on sha_old_a must not cover sha_fix_b)", got20.Status, covStatusUnreviewed)
		}
		got21 := findPR(t, rep, 21)
		if got21.Status != covStatusCovered {
			t.Errorf("PR #21 status = %q, want %q (empty-ref audit should match heads.start sha_ok)", got21.Status, covStatusCovered)
		}
	})

	t.Run("4958.7 reused branch isolation ignores old and other-PR rounds and triage", func(t *testing.T) {
		se, now := newEnv(t)
		prOpened := now - hourMS
		prMerged := now - 5*60*1000
		oldTS := prOpened - 30*dayMS

		// Old taskless round (30 days before PR opened) with high stakes and skipped state.
		bpOld, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-reused"})
		resOld, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, 'docs only', ?, ?, ?)`,
			se.p.ID, RoundSkipped, string(bpOld), oldTS, oldTS)
		if err != nil {
			t.Fatalf("insert old round: %v", err)
		}
		oldRoundID, _ := resOld.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'old branch', ?, 'rule', ?)`, oldRoundID, StakesRule, StakesHigh, trustedAuditBar, oldTS); err != nil {
			t.Fatalf("insert old review_stakes: %v", err)
		}

		// Old review_triage row (30 days old) with high-stakes features.
		highFeatures, _ := json.Marshal(TriageFeatures{
			Files:     1,
			Added:     10,
			Sensitive: []string{"internal/core/auth.go"},
		})
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
				round_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
			VALUES (?, ?, 'acme/gated', 'feat-reused', 'main', 'triage-v1', 0, 'review', 'auth path', 'v1', ?, ?)`,
			oldRoundID, se.p.ID, string(highFeatures), oldTS); err != nil {
			t.Fatalf("insert old review_triage: %v", err)
		}

		// Recent taskless round for a DIFFERENT PR (pr_id=9999) on the same branch name.
		bpOtherPR, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-reused", PRID: 9999})
		resOther, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, 'other pr skipped', ?, ?, ?)`,
			se.p.ID, RoundSkipped, string(bpOtherPR), now-2*hourMS, now-2*hourMS)
		if err != nil {
			t.Fatalf("insert other-PR round: %v", err)
		}
		otherRoundID, _ := resOther.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'other pr', ?, 'rule', ?)`, otherRoundID, StakesRule, StakesHigh, trustedAuditBar, now-2*hourMS); err != nil {
			t.Fatalf("insert other-PR review_stakes: %v", err)
		}

		// New merged PR on the reused branch name.
		insertMergedPR(t, se, 22, "feat-reused", "sha_new_reused", prOpened, prMerged)

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, true)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}

		got22 := findPR(t, rep, 22)
		if got22.StakesTier != StakesUnknown {
			t.Errorf("PR #22 StakesTier = %q, want %q (must not inherit old/other-PR branch stakes)", got22.StakesTier, StakesUnknown)
		}
		if got22.Status != covStatusUnreviewed {
			t.Errorf("PR #22 Status = %q, want %q (must not inherit old/other-PR skipped round)", got22.Status, covStatusUnreviewed)
		}
	})

	t.Run("4958.8 elevated stakes requires Haiku+ and rejects floor deepseek-v4.1-flash", func(t *testing.T) {
		se, now := newEnv(t)

		// PR #23: elevated stakes, reviewed only by deepseek-v4.1-flash-free at reviewFloorBar -> under_reviewed.
		pr23 := insertMergedPR(t, se, 23, "feat-elev-floor", "sha_elev_floor", now-2*hourMS, now-1000)
		aud23 := insertAudit(t, se, pr23, "review-round:2023", "sha_elev_floor", "", reviewFloorBar, "opencode/deepseek-v4.1-flash-free", now-hourMS)
		bp23, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-elev-floor", PRID: pr23, HeadSHA: "sha_elev_floor"})
		res23, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, audit_id, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, ?, ?, ?, ?)`,
			se.p.ID, RoundDone, aud23, string(bp23), now-hourMS, now-1000)
		if err != nil {
			t.Fatalf("insert round #23: %v", err)
		}
		r23, _ := res23.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'elevated test', ?, 'rule', ?)`, r23, StakesRule, StakesElevated, elevatedAuditBar, now-hourMS); err != nil {
			t.Fatalf("insert stakes #23: %v", err)
		}

		// PR #24: elevated stakes, reviewed by Haiku -> covered.
		pr24 := insertMergedPR(t, se, 24, "feat-elev-haiku", "sha_elev_haiku", now-2*hourMS, now-1000)
		aud24 := insertAudit(t, se, pr24, "review-round:2024", "sha_elev_haiku", "", reviewFloorBar, "anthropic/claude-haiku-5-5", now-hourMS)
		bp24, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-elev-haiku", PRID: pr24, HeadSHA: "sha_elev_haiku"})
		res24, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, audit_id, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, ?, ?, ?, ?)`,
			se.p.ID, RoundDone, aud24, string(bp24), now-hourMS, now-1000)
		if err != nil {
			t.Fatalf("insert round #24: %v", err)
		}
		r24, _ := res24.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'elevated test', ?, 'rule', ?)`, r24, StakesRule, StakesElevated, elevatedAuditBar, now-hourMS); err != nil {
			t.Fatalf("insert stakes #24: %v", err)
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, true)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}

		got23 := findPR(t, rep, 23)
		if got23.Status != covStatusUnderReviewed {
			t.Errorf("PR #23 status = %q, want %q (floor deepseek-v4.1-flash-free must not satisfy elevated stakes)", got23.Status, covStatusUnderReviewed)
		}
		got24 := findPR(t, rep, 24)
		if got24.Status != covStatusCovered {
			t.Errorf("PR #24 status = %q, want %q (haiku must satisfy elevated stakes)", got24.Status, covStatusCovered)
		}
	})

	t.Run("4958.9 multiple review_triage skip rows for same round_id are not double counted", func(t *testing.T) {
		se, now := newEnv(t)

		bp, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-dup-triage"})
		res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, 'docs only', ?, ?, ?)`,
			se.p.ID, RoundSkipped, string(bp), now-1500, now-1000)
		if err != nil {
			t.Fatalf("insert skipped round: %v", err)
		}
		roundID, _ := res.LastInsertId()
		for i := 0; i < 2; i++ {
			if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
					round_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
				VALUES (?, ?, 'acme/gated', 'feat-dup-triage', 'main', 'triage-v1', 1, 'skip', 'docs only', 'v1', '{}', ?)`,
				roundID, se.p.ID, now-1500+int64(i)); err != nil {
				t.Fatalf("insert review_triage #%d: %v", i, err)
			}
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, false)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}
		if rep.Summary.RoundsTotal != 1 || rep.Summary.RoundsSkipped != 1 {
			t.Fatalf("unexpected round summary: %+v, want total=1 skipped=1", rep.Summary)
		}
		if len(rep.RoundReasons) != 1 || rep.RoundReasons[0].State != RoundSkipped || rep.RoundReasons[0].Reason != "triage skipped" || rep.RoundReasons[0].Count != 1 {
			t.Fatalf("RoundReasons = %+v, want single [skipped|triage skipped count=1]", rep.RoundReasons)
		}
	})

	t.Run("latest review_triage row decides the triage-skip reason, matching per-PR coverage", func(t *testing.T) {
		se, now := newEnv(t)

		bp, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-skip-then-run"})
		res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, 'run ended before it started', ?, ?, ?)`,
			se.p.ID, RoundSkipped, string(bp), now-1500, now-1000)
		if err != nil {
			t.Fatalf("insert skipped round: %v", err)
		}
		roundID, _ := res.LastInsertId()
		for i, action := range []string{"skip", "review"} {
			if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
					round_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
				VALUES (?, ?, 'acme/gated', 'feat-skip-then-run', 'main', 'triage-v1', 0, ?, 'x', 'v1', '{}', ?)`,
				roundID, se.p.ID, action, now-1500+int64(i)); err != nil {
				t.Fatalf("insert review_triage %s: %v", action, err)
			}
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, false)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}
		for _, rr := range rep.RoundReasons {
			if rr.Reason == "triage skipped" {
				t.Fatalf("an earlier skip triage row overrode the latest one: %+v", rep.RoundReasons)
			}
		}
	})

	t.Run("5043.3 carried and uncarried Haiku check audits never count as final-head coverage", func(t *testing.T) {
		se, now := newEnv(t)

		// PR #25: elevated stakes, stale full review on sha_old_a, plus carried Haiku AuditCheck
		// (purpose='', request_key='review-round:2501:check', to_sha='sha_fix_b'), a commit-keyed
		// carried check, an uncarried AuditCheck, and a check with checkInstructions on sha_fix_b.
		pr25 := insertMergedPR(t, se, 25, "feat-carried-check", "sha_fix_b", now-2*hourMS, now-1000)
		aud25 := insertAudit(t, se, pr25, "review-round:2501", "sha_old_a", "sha_old_a", elevatedAuditBar, "anthropic/claude-sonnet-5-5", now-hourMS)
		bp25, _ := json.Marshal(beforePR{
			Project:        se.p.Key,
			Repo:           "acme/gated",
			Branch:         "feat-carried-check",
			PRID:           pr25,
			HeadSHA:        "sha_old_a",
			ShippedHeadSHA: "sha_fix_b",
		})
		res25, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, audit_id, before_pr, heads, created_at, updated_at)
			VALUES (?, 'review', ?, ?, ?, ?, ?, ?)`,
			se.p.ID, RoundDone, aud25, string(bp25), `{"acme/gated#25":{"start":"sha_old_a","end":"sha_fix_b"}}`, now-hourMS, now-30*60*1000)
		if err != nil {
			t.Fatalf("insert round #25: %v", err)
		}
		r25, _ := res25.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'elevated', ?, 'rule', ?)`, r25, StakesRule, StakesElevated, elevatedAuditBar, now-hourMS); err != nil {
			t.Fatalf("insert stakes #25: %v", err)
		}

		// Insert carried check audits (as review_held.go carry does: purpose='', pr_id set, to_sha=merged head)
		// and an uncarried AuditCheck row.
		for _, tc := range []struct {
			rk, purpose, instructions string
		}{
			{"review-round:" + itoa64(r25) + ":check", "", ""},
			{"review-round:" + itoa64(r25) + ":check:abc1234", "", ""},
			{"review-round:" + itoa64(r25) + ":check:deadbeef", AuditCheck, checkInstructions},
			{"", "", checkInstructions},
		} {
			if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO code_audits(
					project_id, forge_id, repo, target, ref, to_sha, pr_id, purpose, instructions, weakest, model, status, owner_id, request_key, created_at)
				VALUES (?, ?, 'acme/gated', 'branch', 'feat-carried-check', 'sha_fix_b', ?, ?, ?, ?, 'anthropic/claude-haiku-5-5', ?, ?, ?, ?)`,
				se.p.ID, se.f.ID, pr25, tc.purpose, tc.instructions, elevatedAuditBar, AuditDone, se.admin.User.ID, tc.rk, now-20*60*1000); err != nil {
				t.Fatalf("insert check audit (%q, %q): %v", tc.rk, tc.purpose, err)
			}
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, true)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}
		got25 := findPR(t, rep, 25)
		if got25.Status != covStatusUnreviewed {
			t.Errorf("PR #25 status = %q, want %q (carried/uncarried Haiku check audits must not count as final-head coverage)", got25.Status, covStatusUnreviewed)
		}
	})

	t.Run("5043.4 linked-issue rounds and triage do not bleed across PRs or reused branches within 7 days", func(t *testing.T) {
		se, now := newEnv(t)

		// Part A: One issue linked to two sequential merged PRs (#26 then #27).
		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Multi-PR task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		pr26 := insertMergedPR(t, se, 26, "feat-part-1", "sha_part_1", now-4*hourMS, now-3*hourMS)
		pr27 := insertMergedPR(t, se, 27, "feat-part-2", "sha_part_2", now-2*hourMS, now-hourMS)
		for _, p := range []struct {
			num int
		}{{26}, {27}} {
			if _, err := se.s.db.W.ExecContext(se.ctx,
				`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
				 VALUES (?, 'forgejo', 'pull', ?, 'acme/gated', ?, 'PR', 'merged', ?)`,
				iss.ID, "http://127.0.0.1:1/acme/gated/pulls/"+itoa64(int64(p.num)), p.num, now-4*hourMS); err != nil {
				t.Fatalf("insert external_links #%d: %v", p.num, err)
			}
		}
		_ = pr26
		_ = pr27

		// Task round with empty before_pr created during PR #26, with high stakes and skipped state.
		resR26, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				issue_id, project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', ?, 'docs only', '', ?, ?)`,
			iss.ID, se.p.ID, RoundSkipped, now-3*hourMS-30*60*1000, now-3*hourMS-20*60*1000)
		if err != nil {
			t.Fatalf("insert round for PR #26: %v", err)
		}
		r26, _ := resR26.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'pr26 high', ?, 'rule', ?)`, r26, StakesRule, StakesHigh, trustedAuditBar, now-3*hourMS-30*60*1000); err != nil {
			t.Fatalf("insert stakes for PR #26: %v", err)
		}
		highFeatures, _ := json.Marshal(TriageFeatures{Files: 1, Added: 10, Sensitive: []string{"internal/core/auth.go"}})
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
				round_id, issue_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
			VALUES (?, ?, ?, 'acme/gated', 'feat-part-1', 'main', 'triage-v1', 0, 'review', 'auth path', 'v1', ?, ?)`,
			r26, iss.ID, se.p.ID, string(highFeatures), now-3*hourMS-30*60*1000); err != nil {
			t.Fatalf("insert triage for PR #26: %v", err)
		}

		// Part B: Reused branch within 7 days with taskless round whose before_pr has pr_id = 0.
		insertMergedPR(t, se, 28, "feat-reused-recent", "sha_reused_1", now-2*dayMS, now-dayMS)
		insertMergedPR(t, se, 29, "feat-reused-recent", "sha_reused_2", now-2*hourMS, now-hourMS)
		bpReused, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-reused-recent"})
		resR28, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, 'docs only', ?, ?, ?)`,
			se.p.ID, RoundSkipped, string(bpReused), now-36*hourMS, now-35*hourMS)
		if err != nil {
			t.Fatalf("insert taskless round for PR #28: %v", err)
		}
		r28, _ := resR28.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'pr28 high', ?, 'rule', ?)`, r28, StakesRule, StakesHigh, trustedAuditBar, now-36*hourMS); err != nil {
			t.Fatalf("insert stakes for PR #28: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
				round_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
			VALUES (?, ?, 'acme/gated', 'feat-reused-recent', 'main', 'triage-v1', 0, 'review', 'auth path', 'v1', ?, ?)`,
			r28, se.p.ID, string(highFeatures), now-36*hourMS); err != nil {
			t.Fatalf("insert triage for PR #28: %v", err)
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, true)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}

		got26 := findPR(t, rep, 26)
		if got26.StakesTier != StakesHigh || got26.Status != covStatusSkipped {
			t.Errorf("PR #26 = (%q, %q), want (%q, %q)", got26.StakesTier, got26.Status, StakesHigh, covStatusSkipped)
		}
		got27 := findPR(t, rep, 27)
		if got27.StakesTier != StakesUnknown || got27.Status != covStatusUnreviewed {
			t.Errorf("PR #27 = (%q, %q), want (%q, %q) (must not inherit PR #26's linked-issue round/triage)", got27.StakesTier, got27.Status, StakesUnknown, covStatusUnreviewed)
		}
		got28 := findPR(t, rep, 28)
		if got28.StakesTier != StakesHigh || got28.Status != covStatusSkipped {
			t.Errorf("PR #28 = (%q, %q), want (%q, %q)", got28.StakesTier, got28.Status, StakesHigh, covStatusSkipped)
		}
		got29 := findPR(t, rep, 29)
		if got29.StakesTier != StakesUnknown || got29.Status != covStatusUnreviewed {
			t.Errorf("PR #29 = (%q, %q), want (%q, %q) (must not inherit PR #28's taskless reused-branch round/triage)", got29.StakesTier, got29.Status, StakesUnknown, covStatusUnreviewed)
		}
	})

	t.Run("5043.5 pending and running rounds do not inflate rounds_total beyond the four outcome counts", func(t *testing.T) {
		se, now := newEnv(t)

		for _, st := range []string{RoundDone, RoundSkipped, RoundPending, RoundRunning} {
			if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
					project_id, kind, state, reason, created_at, updated_at)
				VALUES (?, 'review', ?, '', ?, ?)`,
				se.p.ID, st, now-1500, now-1000); err != nil {
				t.Fatalf("insert round %s: %v", st, err)
			}
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, false)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}
		sumOutcomes := rep.Summary.RoundsDone + rep.Summary.RoundsSkipped + rep.Summary.RoundsInterrupt + rep.Summary.RoundsFailed
		if rep.Summary.RoundsTotal != sumOutcomes || rep.Summary.RoundsTotal != 2 {
			t.Fatalf("RoundsTotal = %d, outcome sum = %d (summary=%+v), want both 2", rep.Summary.RoundsTotal, sumOutcomes, rep.Summary)
		}
		if rep.Summary.RoundsInFlight != 2 {
			t.Fatalf("RoundsInFlight = %d, want 2", rep.Summary.RoundsInFlight)
		}
	})

	t.Run("5081.2 overlapping, still-open, and nested sibling PRs do not inherit unbound rounds or triage", func(t *testing.T) {
		se, now := newEnv(t)
		highFeatures, _ := json.Marshal(TriageFeatures{Files: 1, Added: 10, Sensitive: []string{"internal/core/auth.go"}})
		elevFeatures, _ := json.Marshal(TriageFeatures{Files: 1, Added: 10, Sensitive: []string{"internal/core/merge.go"}})

		linkPR := func(issueID int64, num int, state string, createdAt int64) {
			t.Helper()
			if _, err := se.s.db.W.ExecContext(se.ctx,
				`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
				 VALUES (?, 'forgejo', 'pull', ?, 'acme/gated', ?, 'PR', ?, ?)`,
				issueID, "http://127.0.0.1:1/acme/gated/pulls/"+itoa64(int64(num)), num, state, createdAt); err != nil {
				t.Fatalf("insert external_links #%d: %v", num, err)
			}
		}

		// Case A: Overlapping linked PRs (exact 5081.2 scenario).
		// PR #30 opens t-6h, merges t-3h; PR #31 opens t-4h (before #30 merges), merges t-1h.
		// Unbound round + triage at t-5h belongs only to #30; unbound round during overlap [t-4h, t-3h] belongs to neither.
		issOverlap, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Overlapping linked PRs"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		insertMergedPR(t, se, 30, "feat-overlap-a", "sha_ov_a", now-6*hourMS, now-3*hourMS)
		insertMergedPR(t, se, 31, "feat-overlap-b", "sha_ov_b", now-4*hourMS, now-1*hourMS)
		linkPR(issOverlap.ID, 30, "merged", now-6*hourMS)
		linkPR(issOverlap.ID, 31, "merged", now-4*hourMS)

		resR30, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				issue_id, project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', ?, 'docs only', '', ?, ?)`,
			issOverlap.ID, se.p.ID, RoundSkipped, now-5*hourMS, now-5*hourMS+1000)
		if err != nil {
			t.Fatalf("insert round during PR #30: %v", err)
		}
		r30, _ := resR30.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'pr30 high', ?, 'rule', ?)`, r30, StakesRule, StakesHigh, trustedAuditBar, now-5*hourMS); err != nil {
			t.Fatalf("insert stakes for PR #30: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
				round_id, issue_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
			VALUES (?, ?, ?, 'acme/gated', '', 'main', 'triage-v1', 0, 'review', 'auth path', 'v1', ?, ?)`,
			r30, issOverlap.ID, se.p.ID, string(highFeatures), now-5*hourMS); err != nil {
			t.Fatalf("insert unbound triage for PR #30: %v", err)
		}
		// Unbound round created during overlap [t-4h, t-3h] must not be attributed to either PR #30 or PR #31.
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				issue_id, project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', ?, 'overlap skip', '', ?, ?)`,
			issOverlap.ID, se.p.ID, RoundSkipped, now-3*hourMS-30*60*1000, now-3*hourMS-20*60*1000); err != nil {
			t.Fatalf("insert overlap round: %v", err)
		}

		// Case B: Overlapping PRs on the same branch (prBranchLifecycleWindow).
		insertMergedPR(t, se, 32, "feat-overlap-branch", "sha_ov_br_a", now-6*hourMS, now-3*hourMS)
		insertMergedPR(t, se, 33, "feat-overlap-branch", "sha_ov_br_b", now-4*hourMS, now-1*hourMS)
		bpOvBr, _ := json.Marshal(beforePR{Project: se.p.Key, Repo: "acme/gated", Branch: "feat-overlap-branch"})
		resR32, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, 'review', ?, 'docs only', ?, ?, ?)`,
			se.p.ID, RoundSkipped, string(bpOvBr), now-5*hourMS, now-5*hourMS+1000)
		if err != nil {
			t.Fatalf("insert taskless round for PR #32: %v", err)
		}
		r32, _ := resR32.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'pr32 high', ?, 'rule', ?)`, r32, StakesRule, StakesHigh, trustedAuditBar, now-5*hourMS); err != nil {
			t.Fatalf("insert stakes for PR #32: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
				round_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
			VALUES (?, ?, 'acme/gated', 'feat-overlap-branch', 'main', 'triage-v1', 0, 'review', 'auth path', 'v1', ?, ?)`,
			r32, se.p.ID, string(highFeatures), now-5*hourMS); err != nil {
			t.Fatalf("insert triage for PR #32: %v", err)
		}

		// Case C: Still-open sibling PR A linked to the same issue while PR B opens and merges.
		issOpenSib, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Still-open sibling PR"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pull_requests(
				forge_id, repo, number, title, url, head_ref, base_ref, head_sha, state, opened_at, created_at, updated_at)
			VALUES (?, 'acme/gated', 34, 'Open PR #34', 'http://127.0.0.1:1/acme/gated/pulls/34', 'feat-open-34', 'main', 'sha_open_34', 'open', ?, ?, ?)`,
			se.f.ID, now-6*hourMS, now-6*hourMS, now-1000); err != nil {
			t.Fatalf("insert open PR #34: %v", err)
		}
		insertMergedPR(t, se, 35, "feat-merged-35", "sha_merged_35", now-4*hourMS, now-1*hourMS)
		linkPR(issOpenSib.ID, 34, "open", now-6*hourMS)
		linkPR(issOpenSib.ID, 35, "merged", now-4*hourMS)
		resR34, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				issue_id, project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', ?, 'docs only', '', ?, ?)`,
			issOpenSib.ID, se.p.ID, RoundSkipped, now-5*hourMS, now-5*hourMS+1000)
		if err != nil {
			t.Fatalf("insert round during open PR #34: %v", err)
		}
		r34, _ := resR34.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'pr34 high', ?, 'rule', ?)`, r34, StakesRule, StakesHigh, trustedAuditBar, now-5*hourMS); err != nil {
			t.Fatalf("insert stakes for PR #34: %v", err)
		}

		// Case D: Nested sibling PR #37 [t-4h, t-3h] inside PR #36 [t-6h, t-1h].
		// Unbound round + triage at t-3.5h (during #37) must not bleed into #36 or #37.
		issNested, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Nested sibling PRs"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		insertMergedPR(t, se, 36, "feat-outer-36", "sha_outer_36", now-6*hourMS, now-1*hourMS)
		insertMergedPR(t, se, 37, "feat-inner-37", "sha_inner_37", now-4*hourMS, now-3*hourMS)
		linkPR(issNested.ID, 36, "merged", now-6*hourMS)
		linkPR(issNested.ID, 37, "merged", now-4*hourMS)
		resRNest, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO work_log(
				issue_id, project_id, kind, state, reason, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', ?, 'nested skip', '', ?, ?)`,
			issNested.ID, se.p.ID, RoundSkipped, now-3*hourMS-30*60*1000, now-3*hourMS-20*60*1000)
		if err != nil {
			t.Fatalf("insert nested round: %v", err)
		}
		rNest, _ := resRNest.LastInsertId()
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_stakes(round_id, rule, tier, why, bar, source, created_at)
			VALUES (?, ?, ?, 'nested high', ?, 'rule', ?)`, rNest, StakesRule, StakesHigh, trustedAuditBar, now-3*hourMS-30*60*1000); err != nil {
			t.Fatalf("insert nested stakes: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
				round_id, issue_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
			VALUES (?, ?, ?, 'acme/gated', '', 'main', 'triage-v1', 0, 'review', 'nested triage', 'v1', ?, ?)`,
			rNest, issNested.ID, se.p.ID, string(elevFeatures), now-3*hourMS-30*60*1000); err != nil {
			t.Fatalf("insert nested triage: %v", err)
		}

		rep, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, true)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport: %v", err)
		}

		got30 := findPR(t, rep, 30)
		if got30.StakesTier != StakesHigh || got30.Status != covStatusSkipped {
			t.Errorf("PR #30 = (%q, %q), want (%q, %q)", got30.StakesTier, got30.Status, StakesHigh, covStatusSkipped)
		}
		got31 := findPR(t, rep, 31)
		if got31.StakesTier != StakesUnknown || got31.Status != covStatusUnreviewed {
			t.Errorf("PR #31 = (%q, %q), want (%q, %q) (must not inherit overlapping PR #30's unbound round/triage)", got31.StakesTier, got31.Status, StakesUnknown, covStatusUnreviewed)
		}
		got32 := findPR(t, rep, 32)
		if got32.StakesTier != StakesHigh || got32.Status != covStatusSkipped {
			t.Errorf("PR #32 = (%q, %q), want (%q, %q)", got32.StakesTier, got32.Status, StakesHigh, covStatusSkipped)
		}
		got33 := findPR(t, rep, 33)
		if got33.StakesTier != StakesUnknown || got33.Status != covStatusUnreviewed {
			t.Errorf("PR #33 = (%q, %q), want (%q, %q) (must not inherit overlapping branch PR #32's taskless round/triage)", got33.StakesTier, got33.Status, StakesUnknown, covStatusUnreviewed)
		}
		got35 := findPR(t, rep, 35)
		if got35.StakesTier != StakesUnknown || got35.Status != covStatusUnreviewed {
			t.Errorf("PR #35 = (%q, %q), want (%q, %q) (must not inherit still-open sibling PR #34's unbound round)", got35.StakesTier, got35.Status, StakesUnknown, covStatusUnreviewed)
		}
		got36 := findPR(t, rep, 36)
		if got36.StakesTier != StakesUnknown || got36.Status != covStatusUnreviewed {
			t.Errorf("PR #36 = (%q, %q), want (%q, %q) (must not inherit unbound round during nested sibling PR #37)", got36.StakesTier, got36.Status, StakesUnknown, covStatusUnreviewed)
		}
		got37 := findPR(t, rep, 37)
		if got37.StakesTier != StakesUnknown || got37.Status != covStatusUnreviewed {
			t.Errorf("PR #37 = (%q, %q), want (%q, %q) (nested PR #37 must not claim ambiguous overlap round)", got37.StakesTier, got37.Status, StakesUnknown, covStatusUnreviewed)
		}

		// Case E: Overlapping sibling PRs #38 and #39 on distinct branches share an issue
		// so PR #39's issueWin is empty, while its branchWin is exclusive; a triage row
		// bound to #39's branch with repo='' and issue_id=issBranchTriage must still resolve #39's stakes.
		issBranchTriage, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Overlapping distinct-branch triage"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		insertMergedPR(t, se, 38, "feat-branch-38", "sha_branch_38", now-6*hourMS, now-1*hourMS)
		insertMergedPR(t, se, 39, "feat-branch-39", "sha_branch_39", now-4*hourMS, now-2*hourMS)
		linkPR(issBranchTriage.ID, 38, "merged", now-6*hourMS)
		linkPR(issBranchTriage.ID, 39, "merged", now-4*hourMS)
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO review_triage(
				round_id, issue_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
			VALUES (NULL, ?, ?, '', 'feat-branch-39', 'main', 'triage-v1', 0, 'review', 'branch39 triage', 'v1', ?, ?)`,
			issBranchTriage.ID, se.p.ID, string(elevFeatures), now-3*hourMS); err != nil {
			t.Fatalf("insert branch-39 triage: %v", err)
		}
		rep2, err := se.s.GetReviewCoverageReport(se.ctx, se.admin, se.p.Key, 30, true)
		if err != nil {
			t.Fatalf("GetReviewCoverageReport (Case E): %v", err)
		}
		got38 := findPR(t, rep2, 38)
		if got38.StakesTier != StakesUnknown {
			t.Errorf("PR #38 stakes = %q, want %q (must not inherit PR #39's branch triage)", got38.StakesTier, StakesUnknown)
		}
		got39 := findPR(t, rep2, 39)
		if got39.StakesTier != StakesElevated {
			t.Errorf("PR #39 stakes = %q, want %q (branch-matched triage with empty repo must resolve via branchWin)", got39.StakesTier, StakesElevated)
		}
	})
}
