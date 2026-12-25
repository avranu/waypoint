package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

func TestCIDoctorStrandedAudits(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }

	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`,
		be.p.ID, be.f.ID, "me/app"); err != nil {
		t.Fatal(err)
	}

	mkSession := func(cliID, state, branch string, seenAge time.Duration, ended bool) int64 {
		t.Helper()
		var endedAt any
		if ended {
			endedAt = ms(-seenAge)
		}
		var id int64
		if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, repo, branch, state, started_at, last_seen_at, ended_at)
			VALUES (?, 'dev', ?, 'antigravity', 'google/antigravity', 'me/app', ?, ?, ?, ?, ?) RETURNING id`,
			be.admin.User.ID, cliID, branch, state, ms(-3*time.Hour), ms(-seenAge), endedAt).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	type auditSpec struct {
		target     string
		ref        string
		prID       int64
		prNumber   int
		status     string
		purpose    string
		requestKey string
		sessionID  int64
		finished   time.Duration // negative age from now
		toSHA      string
	}
	mkAudit := func(sp auditSpec) int64 {
		t.Helper()
		var prID any
		if sp.prID != 0 {
			prID = sp.prID
		}
		var sessID any
		if sp.sessionID != 0 {
			sessID = sp.sessionID
		}
		created := ms(sp.finished - 5*time.Minute)
		finished := ms(sp.finished)
		var id int64
		if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, pr_id, pr_number, title, status, purpose, request_key, owner_id, session_id, to_sha, created_at, finished_at)
			VALUES (?, ?, 'me/app', ?, ?, 'main', ?, ?, 'audit', ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			be.p.ID, be.f.ID, sp.target, sp.ref, prID, sp.prNumber, sp.status, sp.purpose, sp.requestKey,
			be.admin.User.ID, sessID, sp.toSHA, created, finished).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	addFinding := func(auditID int64, ordinal int, severity, state string, issueID int64) {
		t.Helper()
		var iss any
		if issueID != 0 {
			iss = issueID
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, issue_id)
			VALUES (?, ?, 'finding', 'a.go', 10, ?, 'details', ?, ?)`,
			auditID, ordinal, severity, state, iss); err != nil {
			t.Fatal(err)
		}
	}

	mkPR := func(num int, branch, state, headSHA string, closedAge time.Duration, superseded bool) int64 {
		t.Helper()
		var mergedAt, closedAt, supAt any
		if state == "merged" {
			mergedAt = ms(-closedAge)
		}
		if state == "closed" {
			closedAt = ms(-closedAge)
		}
		if superseded {
			supAt = ms(-closedAge)
		}
		var id int64
		if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, head_sha, base_ref, created_at, updated_at, merged_at, closed_at, superseded_at)
			VALUES (?, 'me/app', ?, ?, ?, ?, ?, ?, 'main', ?, ?, ?, ?, ?) RETURNING id`,
			be.f.ID, num, fmt.Sprintf("PR #%d", num), fmt.Sprintf("https://git.example/me/app/pulls/%d", num),
			state, branch, headSHA, ms(-3*time.Hour), ms(-closedAge), mergedAt, closedAt, supAt).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	mkReviewRound := func(issueID, sessionID, auditID int64, state, reason string) int64 {
		t.Helper()
		var iss, sess, aud any
		if issueID != 0 {
			iss = issueID
		}
		if sessionID != 0 {
			sess = sessionID
		}
		if auditID != 0 {
			aud = auditID
		}
		var id int64
		if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, audit_id, reason, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', ?, ?, ?, ?, '{"repo":"me/app","branch":"feat"}', ?, ?) RETURNING id`,
			iss, be.p.ID, state, sess, aud, reason, ms(-2*time.Hour), ms(-time.Hour)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// --- INCLUSIONS ---

	// 1. Pre-PR review round audit whose owning CLI session exited 45m ago, 2 to_do findings -> MUST flag.
	sessExited := mkSession("cli-exited", SessionEnded, "feat-stranded-round", 45*time.Minute, true)
	roundIss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Stranded pre-PR task"})
	if err != nil {
		t.Fatal(err)
	}
	round1 := mkReviewRound(roundIss.ID, sessExited, 0, RoundRunning, "")
	wantRoundAudit := mkAudit(auditSpec{
		target: "branch", ref: "feat-stranded-round", status: AuditDone, purpose: AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, round1), finished: -45 * time.Minute,
	})
	addFinding(wantRoundAudit, 1, "high", "open", 0)
	addFinding(wantRoundAudit, 2, "medium", "confirmed", 0)
	addFinding(wantRoundAudit, 3, "low", "fixed", 0)
	// Same-round council sibling with higher ID and 0 findings must NOT supersede wantRoundAudit.
	_ = mkAudit(auditSpec{
		target: "branch", ref: "feat-stranded-round", status: AuditDone, purpose: AuditReview,
		requestKey: fmt.Sprintf(reviewerAuditKey, round1), finished: -40 * time.Minute,
	})

	// 2. Manual branch audit at exact 30m idle boundary with no owning session -> MUST flag.
	wantManualExact30m := mkAudit(auditSpec{
		target: "branch", ref: "feat-manual-30m", status: AuditDone, finished: -30 * time.Minute,
	})
	addFinding(wantManualExact30m, 1, "medium", "open", 0)
	// A newer failed audit on the same branch must NOT supersede wantManualExact30m.
	_ = mkAudit(auditSpec{
		target: "branch", ref: "feat-manual-30m", status: AuditFailed, finished: -20 * time.Minute,
	})

	// 3. Active stage_review audit (non-diff Plan stage in revising state) with exited session -> MUST flag.
	stageIss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Plan stage task"})
	if err != nil {
		t.Fatal(err)
	}
	sessStageExited := mkSession("cli-stage-exited", SessionEnded, "", 50*time.Minute, true)
	var stageRunID int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO structured_stage_runs(project_id, issue_id, repo, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (?, ?, 'me/app', 0, 'plan', '1. Plan', ?, ?, ?) RETURNING id`,
		be.p.ID, stageIss.ID, stages.StateRevising, sessStageExited, ms(-50*time.Minute)).Scan(&stageRunID); err != nil {
		t.Fatal(err)
	}
	wantStageAudit := mkAudit(auditSpec{
		target: "repo", status: AuditDone, purpose: AuditStageReview,
		requestKey: fmt.Sprintf("stage-review:%d:r1:a1:%d", stageRunID, ms(-50*time.Minute)),
		finished:   -45 * time.Minute,
	})
	addFinding(wantStageAudit, 1, "high", "open", 0)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE structured_stage_runs SET audit_id = ? WHERE id = ?`, wantStageAudit, stageRunID); err != nil {
		t.Fatal(err)
	}

	// 4. Reused branch name: older PR closed 2h ago, audit (no to_sha) created later -> MUST flag.
	_ = mkPR(808, "feat-reused", "closed", "9998888", 2*time.Hour, false)
	wantReused := mkAudit(auditSpec{
		target: "branch", ref: "feat-reused", status: AuditDone, finished: -50 * time.Minute,
	})
	addFinding(wantReused, 1, "high", "open", 0)

	// --- EXCLUSIONS ---

	// E0a. Audit handed over to an open PR (target stays 'branch', pr_id set) -> MUST NOT flag.
	handedPR := mkPR(809, "feat-handed", "open", "7776666", 60*time.Minute, false)
	exclHanded := mkAudit(auditSpec{
		target: "branch", ref: "feat-handed", prID: handedPR, prNumber: 809, status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclHanded, 1, "high", "open", 0)

	// E0b. Ended owner, but a different session on the branch (last_seen 45m) holds a ship wait -> MUST NOT flag.
	sessOwnerGone := mkSession("cli-owner-gone", SessionEnded, "feat-other-poll", 60*time.Minute, true)
	sessOtherPoll := mkSession("cli-other-poll", SessionWaiting, "feat-other-poll", 45*time.Minute, false)
	endOtherWait := be.s.openShipWait(sessOtherPoll, 998)
	t.Cleanup(endOtherWait)
	exclOtherPoll := mkAudit(auditSpec{
		target: "branch", ref: "feat-other-poll", status: AuditDone, sessionID: sessOwnerGone, finished: -60 * time.Minute,
	})
	addFinding(exclOtherPoll, 1, "high", "open", 0)

	// E1. Active owning session < 30m ago (10m) -> MUST NOT flag.
	sessActive := mkSession("cli-active", SessionWorking, "feat-active-sess", 10*time.Minute, false)
	exclActiveSess := mkAudit(auditSpec{
		target: "branch", ref: "feat-active-sess", status: AuditDone, sessionID: sessActive, finished: -45 * time.Minute,
	})
	addFinding(exclActiveSess, 1, "high", "open", 0)

	// E2. Owning session last_seen > 30m ago, but actively polling via shipWaits -> MUST NOT flag.
	sessPolling := mkSession("cli-polling", SessionWaiting, "feat-polling", 45*time.Minute, false)
	endWait := be.s.openShipWait(sessPolling, 999)
	t.Cleanup(endWait)
	exclPolling := mkAudit(auditSpec{
		target: "branch", ref: "feat-polling", status: AuditDone, sessionID: sessPolling, finished: -45 * time.Minute,
	})
	addFinding(exclPolling, 1, "high", "open", 0)

	// E3. Owning session last_seen > 30m ago, but received a poll delivery < 30m ago -> MUST NOT flag.
	sessDelivered := mkSession("cli-delivered", SessionWaiting, "feat-delivered", 45*time.Minute, false)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO session_messages(session_id, body, step_key, state, created_at, delivered_at)
		VALUES (?, 'findings', 'review:1', 'delivered', ?, ?)`,
		sessDelivered, ms(-40*time.Minute), ms(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	exclDelivered := mkAudit(auditSpec{
		target: "branch", ref: "feat-delivered", status: AuditDone, sessionID: sessDelivered, finished: -45 * time.Minute,
	})
	addFinding(exclDelivered, 1, "high", "open", 0)

	// E4. Audit finished < 30m ago (20m) even with exited session -> MUST NOT flag.
	exclRecentFinish := mkAudit(auditSpec{
		target: "branch", ref: "feat-recent-finish", status: AuditDone, sessionID: sessExited, finished: -20 * time.Minute,
	})
	addFinding(exclRecentFinish, 1, "high", "open", 0)

	// E5. 0 to_do findings: (a) zero findings, (b) all fixed/rejected, (c) medium confirmed+filed -> MUST NOT flag.
	_ = mkAudit(auditSpec{
		target: "branch", ref: "feat-zero-findings", status: AuditDone, finished: -60 * time.Minute,
	})
	exclAllDecided := mkAudit(auditSpec{
		target: "branch", ref: "feat-all-decided", status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclAllDecided, 1, "high", "fixed", 0)
	addFinding(exclAllDecided, 2, "medium", "rejected", 0)
	filedIss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Follow-up"})
	if err != nil {
		t.Fatal(err)
	}
	exclFiled := mkAudit(auditSpec{
		target: "branch", ref: "feat-filed-only", status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclFiled, 1, "medium", "confirmed", filedIss.ID)

	// E6. Merged PR (by pr_id AND by branch head_ref) -> MUST NOT flag.
	mergedPR1 := mkPR(201, "feat-merged-prid", "merged", "aaa1111", 20*time.Minute, false)
	exclMergedByID := mkAudit(auditSpec{
		target: "branch", ref: "feat-merged-prid", prID: mergedPR1, prNumber: 201, status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclMergedByID, 1, "high", "open", 0)

	_ = mkPR(202, "feat-merged-branch", "merged", "bbb2222", 20*time.Minute, false)
	exclMergedByBranch := mkAudit(auditSpec{
		target: "branch", ref: "feat-merged-branch", status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclMergedByBranch, 1, "high", "open", 0)

	// E7. Closed PR (by pr_id AND by branch head_ref) and superseded PR -> MUST NOT flag.
	closedPR := mkPR(203, "feat-closed-prid", "closed", "ccc3333", 20*time.Minute, false)
	exclClosedByID := mkAudit(auditSpec{
		target: "branch", ref: "feat-closed-prid", prID: closedPR, prNumber: 203, status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclClosedByID, 1, "high", "open", 0)

	_ = mkPR(204, "feat-closed-branch", "closed", "ddd4444", 20*time.Minute, false)
	exclClosedByBranch := mkAudit(auditSpec{
		target: "branch", ref: "feat-closed-branch", status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclClosedByBranch, 1, "high", "open", 0)

	supPR := mkPR(205, "feat-superseded-pr", "open", "eee5555", 20*time.Minute, true)
	exclSupPR := mkAudit(auditSpec{
		target: "branch", ref: "feat-superseded-pr", prID: supPR, prNumber: 205, status: AuditDone, finished: -60 * time.Minute,
	})
	addFinding(exclSupPR, 1, "high", "open", 0)

	// E8. Superseded by newer audit: (a) newer done branch audit, (b) newer running branch audit, (c) newer PR audit on same branch.
	exclSupByDone := mkAudit(auditSpec{
		target: "branch", ref: "feat-sup-done", status: AuditDone, finished: -90 * time.Minute,
	})
	addFinding(exclSupByDone, 1, "high", "open", 0)
	_ = mkAudit(auditSpec{
		target: "branch", ref: "feat-sup-done", status: AuditDone, finished: -40 * time.Minute,
	})

	exclSupByRunning := mkAudit(auditSpec{
		target: "branch", ref: "feat-sup-running", status: AuditDone, finished: -90 * time.Minute,
	})
	addFinding(exclSupByRunning, 1, "high", "open", 0)
	_ = mkAudit(auditSpec{
		target: "branch", ref: "feat-sup-running", status: AuditRunning, finished: -5 * time.Minute,
	})

	openPRForSup := mkPR(206, "feat-sup-praudit", "open", "fff6666", 10*time.Minute, false)
	exclSupByPRAudit := mkAudit(auditSpec{
		target: "branch", ref: "feat-sup-praudit", status: AuditDone, finished: -90 * time.Minute,
	})
	addFinding(exclSupByPRAudit, 1, "high", "open", 0)
	_ = mkAudit(auditSpec{
		target: "pr", prID: openPRForSup, prNumber: 206, status: AuditDone, finished: -40 * time.Minute,
	})

	// E9. Cancelled / failed / limited / queued / running audits -> MUST NOT flag.
	for _, st := range []string{AuditCancelled, AuditFailed, AuditLimited, AuditQueued, AuditRunning} {
		id := mkAudit(auditSpec{
			target: "branch", ref: "feat-status-" + st, status: st, finished: -60 * time.Minute,
		})
		addFinding(id, 1, "high", "open", 0)
	}

	// E10. Non-pre-PR / non-branch audits (regular PR audit, repo audit, footprint, objective) -> MUST NOT flag.
	openPRPlain := mkPR(207, "feat-pr-only", "open", "1117777", 60*time.Minute, false)
	for _, sp := range []auditSpec{
		{target: "pr", prID: openPRPlain, prNumber: 207, status: AuditDone, finished: -60 * time.Minute},
		{target: "repo", status: AuditDone, finished: -60 * time.Minute},
		{target: "branch", ref: "feat-footprint", status: AuditDone, purpose: AuditFootprint, finished: -60 * time.Minute},
		{target: "branch", ref: "feat-objective", status: AuditDone, purpose: AuditObjective, finished: -60 * time.Minute},
	} {
		id := mkAudit(sp)
		addFinding(id, 1, "high", "open", 0)
	}

	// E11. Completed structured stage (state='done') -> MUST NOT flag.
	var doneStageID int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO structured_stage_runs(project_id, issue_id, repo, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (?, ?, 'me/app', 1, 'implement', '2. Implement', ?, ?, ?) RETURNING id`,
		be.p.ID, stageIss.ID, stages.StateDone, sessStageExited, ms(-50*time.Minute)).Scan(&doneStageID); err != nil {
		t.Fatal(err)
	}
	exclDoneStage := mkAudit(auditSpec{
		target: "repo", status: AuditDone, purpose: AuditStageReview,
		requestKey: fmt.Sprintf("stage-review:%d:r1:a1:%d", doneStageID, ms(-50*time.Minute)),
		finished:   -45 * time.Minute,
	})
	addFinding(exclDoneStage, 1, "high", "open", 0)

	// E12. Skipped review round -> MUST NOT flag (and must not supersede wantRoundAudit on roundIss either).
	skippedRound := mkReviewRound(roundIss.ID, sessExited, 0, RoundSkipped, roundCancelledBy+"admin")
	exclSkippedRound := mkAudit(auditSpec{
		target: "branch", ref: "feat-skipped-round", status: AuditDone, purpose: AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, skippedRound), finished: -60 * time.Minute,
	})
	addFinding(exclSkippedRound, 1, "high", "open", 0)

	// E13. Newer non-skipped review round on same issue -> supersedes older round audit -> MUST NOT flag.
	supRoundIss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Superseded round task"})
	if err != nil {
		t.Fatal(err)
	}
	oldRound := mkReviewRound(supRoundIss.ID, sessExited, 0, RoundRunning, "")
	exclSupByNewerRound := mkAudit(auditSpec{
		target: "branch", ref: "feat-old-round", status: AuditDone, purpose: AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, oldRound), finished: -90 * time.Minute,
	})
	addFinding(exclSupByNewerRound, 1, "high", "open", 0)
	newRound := mkReviewRound(supRoundIss.ID, sessExited, 0, RoundRunning, "")
	// Newer round has 0 to_do findings, so neither old nor new should be flagged.
	_ = mkAudit(auditSpec{
		target: "branch", ref: "feat-new-round", status: AuditDone, purpose: AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, newRound), finished: -40 * time.Minute,
	})

	// E14. Another live session working on the same branch (< 30m) -> MUST NOT flag.
	_ = mkSession("cli-branch-live", SessionWorking, "feat-other-live-sess", 5*time.Minute, false)
	exclOtherLiveSess := mkAudit(auditSpec{
		target: "branch", ref: "feat-other-live-sess", status: AuditDone, sessionID: sessExited, finished: -50 * time.Minute,
	})
	addFinding(exclOtherLiveSess, 1, "high", "open", 0)

	// E15. Open PR with active moving babysit -> MUST NOT flag.
	openBabysatPR := mkPR(208, "feat-babysat-pr", "open", "2228888", 60*time.Minute, false)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, owner_id, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`, openBabysatPR, be.admin.User.ID, BabysitWatching, ms(-60*time.Minute), ms(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	exclBabysatPR := mkAudit(auditSpec{
		target: "branch", ref: "feat-babysat-pr", prID: openBabysatPR, prNumber: 208, status: AuditDone, finished: -50 * time.Minute,
	})
	addFinding(exclBabysatPR, 1, "high", "open", 0)

	// E16. Resolved issue on review round -> MUST NOT flag.
	resolvedIss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Resolved task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET resolved_at = ? WHERE id = ?`, ms(-20*time.Minute), resolvedIss.ID); err != nil {
		t.Fatal(err)
	}
	resolvedRound := mkReviewRound(resolvedIss.ID, sessExited, 0, RoundRunning, "")
	exclResolvedIss := mkAudit(auditSpec{
		target: "branch", ref: "feat-resolved-iss", status: AuditDone, purpose: AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, resolvedRound), finished: -50 * time.Minute,
	})
	addFinding(exclResolvedIss, 1, "high", "open", 0)

	// E17. Newer stage_review audit for the same stage -> supersedes older stage audit -> MUST NOT flag.
	supStageIss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Superseded stage task"})
	if err != nil {
		t.Fatal(err)
	}
	var supStageID int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO structured_stage_runs(project_id, issue_id, repo, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (?, ?, 'me/app', 0, 'plan', '1. Plan', ?, ?, ?) RETURNING id`,
		be.p.ID, supStageIss.ID, stages.StateRevising, sessStageExited, ms(-50*time.Minute)).Scan(&supStageID); err != nil {
		t.Fatal(err)
	}
	exclSupStage := mkAudit(auditSpec{
		target: "repo", status: AuditDone, purpose: AuditStageReview,
		requestKey: fmt.Sprintf("stage-review:%d:r1:a1:%d", supStageID, ms(-90*time.Minute)),
		finished:   -80 * time.Minute,
	})
	addFinding(exclSupStage, 1, "high", "open", 0)
	_ = mkAudit(auditSpec{
		target: "repo", status: AuditDone, purpose: AuditStageReview,
		requestKey: fmt.Sprintf("stage-review:%d:r2:a1:%d", supStageID, ms(-40*time.Minute)),
		finished:   -35 * time.Minute,
	})

	// Snapshot side-effect tables before calling CIDoctor to assert strictly read-only behavior.
	countRows := func(table string) int {
		t.Helper()
		var n int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	jobsBefore := countRows("runner_jobs")
	msgsBefore := countRows("session_messages")
	notifsBefore := countRows("notifications")
	auditsBefore := countRows("code_audits")

	doc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatalf("CIDoctor: %v", err)
	}

	// Hard guardrail: strictly read-only, no ciNotifyKinds entry, no verdict escalation.
	if ciNotifyKinds["stranded_audit"] {
		t.Errorf("stranded_audit must NOT be in ciNotifyKinds")
	}
	if doc.Verdict != "ok" {
		t.Errorf("verdict = %q, want ok (info-only stranded_audit must not escalate verdict)", doc.Verdict)
	}
	if got := countRows("runner_jobs"); got != jobsBefore {
		t.Errorf("runner_jobs changed from %d to %d; doctor must be strictly read-only", jobsBefore, got)
	}
	if got := countRows("session_messages"); got != msgsBefore {
		t.Errorf("session_messages changed from %d to %d; doctor must be strictly read-only", msgsBefore, got)
	}
	if got := countRows("notifications"); got != notifsBefore {
		t.Errorf("notifications changed from %d to %d; doctor must be strictly read-only", notifsBefore, got)
	}
	if got := countRows("code_audits"); got != auditsBefore {
		t.Errorf("code_audits changed from %d to %d; doctor must be strictly read-only", auditsBefore, got)
	}

	var got []CIFinding
	for _, f := range doc.Findings {
		if f.Kind == "stranded_audit" {
			got = append(got, f)
		}
	}
	wantIDs := []int64{wantRoundAudit, wantManualExact30m, wantStageAudit, wantReused}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d stranded_audit findings, want %d (%v):\n%+v", len(got), len(wantIDs), wantIDs, got)
	}
	for i, id := range wantIDs {
		f := got[i]
		if f.Level != "info" {
			t.Errorf("finding %d level = %q, want info", id, f.Level)
		}
		if f.Repo != "me/app" {
			t.Errorf("finding %d repo = %q, want me/app", id, f.Repo)
		}
		wantNext := fmt.Sprintf("wp audit show %d", id)
		if f.Next != wantNext {
			t.Errorf("finding %d next = %q, want %q", id, f.Next, wantNext)
		}
		if !strings.Contains(f.Title, fmt.Sprintf("audit #%d", id)) {
			t.Errorf("finding %d title = %q, want audit #%d", id, f.Title, id)
		}
	}
	if !strings.Contains(got[0].Detail, "2 of 3 findings still to do") {
		t.Errorf("round audit detail = %q, want 2 of 3 findings still to do", got[0].Detail)
	}
	if !strings.Contains(got[0].Detail, roundIss.Key) {
		t.Errorf("round audit detail = %q, want issue key %s", got[0].Detail, roundIss.Key)
	}

	// Visibility: a user without project membership must not see stranded_audit findings.
	outsider := be.user("outsider", false)
	outDoc, err := be.s.CIDoctor(be.ctx, outsider)
	if err != nil {
		t.Fatalf("CIDoctor outsider: %v", err)
	}
	if slices.ContainsFunc(outDoc.Findings, func(f CIFinding) bool { return f.Kind == "stranded_audit" }) {
		t.Errorf("outsider should not see project's stranded_audit findings: %+v", outDoc.Findings)
	}
}

func TestCIDoctorStrandedAuditsBudgetMiss(t *testing.T) {
	restoreDoctorBudgets(t)
	be := newBabysitEnvOn(t, "forgejo")
	ciDoctorBudgets.Audits = time.Nanosecond
	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(d.Missing, func(m string) bool { return strings.Contains(m, "the stranded pre-PR audits") }) {
		t.Fatalf("missing = %q, want 'the stranded pre-PR audits'", d.Missing)
	}
}

type captureWarnHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (h *captureWarnHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= slog.LevelWarn
}
func (h *captureWarnHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.msgs = append(h.msgs, r.Message)
	h.mu.Unlock()
	return nil
}
func (h *captureWarnHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureWarnHandler) WithGroup(string) slog.Handler      { return h }

// WP-2362: CIDoctor surfaces wedged gateway audits and backlog as read-only
// problem findings, and CheckAudits logs structured WARN problems and
// auto-recovers wedged gateway jobs (cancelling remote tasks and failing the
// runner jobs so settleAudit fails over or requeues cleanly) while leaving
// healthy running gateway audits untouched.
func TestCIDoctorGatewayAuditsAndAutoRecovery(t *testing.T) {
	if !ciNotifyKinds["gateway_audit_stalled"] {
		t.Fatal("gateway_audit_stalled must be in ciNotifyKinds")
	}

	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	capLog := &captureWarnHandler{}
	ae.s.log = slog.New(capLog)
	box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})

	now := ae.clockNow()
	// Create 4 gateway audits:
	//  1. wedged queued at gateway for 30m (recoverable)
	//  2. running, but no runner has polled it past the silent-poll bound (recoverable)
	//  3. running for 4h with no tokens yet but a fresh poll: the gateway
	//     reports tokens only as an attempt ends, so it is not wedged (must
	//     NOT be recovered)
	//  4. waiting in runner_jobs queue behind them
	for range 4 {
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
			t.Fatal(err)
		}
	}
	ae.work()
	c1 := ae.takeOn(box)
	c2 := ae.takeOn(box)
	c3 := ae.takeOn(box)
	// Leave audit 4's job queued in runner_jobs (backdated 25m).
	if _, err := ae.s.db.W.Exec(`UPDATE runner_jobs SET created_at = ? WHERE state = 'queued' AND cli = ?`, now.Add(-25*time.Minute).UnixMilli(), GatewayCLI); err != nil {
		t.Fatal(err)
	}
	v1 := ae.startTask(c1.ID) // status: queued
	v2 := ae.startTask(c2.ID)
	v3 := ae.startTask(c3.ID)
	// Set gateway_tasks timestamps/states directly to simulate ages.
	if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'queued', created_at = ?, polled_at = ? WHERE task_id = ?`,
		now.Add(-30*time.Minute).UnixMilli(), now.Add(-10*time.Second).UnixMilli(), v1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'running', created_at = ?, polled_at = ?, grew_at = 0 WHERE task_id = ?`,
		now.Add(-time.Hour).UnixMilli(), now.Add(-gatewayServerSilentPollRecover-time.Minute).UnixMilli(), v2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'running', created_at = ?, running_at = ?, polled_at = ?, grew_at = 0 WHERE task_id = ?`,
		now.Add(-15*time.Minute).UnixMilli(), now.Add(-15*time.Minute).UnixMilli(), now.Add(-10*time.Second).UnixMilli(), v3.ID); err != nil {
		t.Fatal(err)
	}

	// 1. Read-only doctor check must flag the 2 wedged jobs + waiting backlog as "problem" without mutating state.
	findings, err := ae.s.doctorGatewayAudits(ae.ctx, ae.admin, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Kind != "gateway_audit_stalled" || findings[0].Level != "problem" {
		t.Fatalf("doctorGatewayAudits = %+v, want 1 problem gateway_audit_stalled", findings)
	}
	if !strings.Contains(findings[0].Title, "2 wedged gateway audit jobs") || !strings.Contains(findings[0].Title, "1 waiting") {
		t.Errorf("unexpected doctor title: %q", findings[0].Title)
	}
	// Verify read-only: jobs 1 and 2 are still running before CheckAudits.
	for _, jid := range []int64{c1.ID, c2.ID} {
		var st string
		if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, jid).Scan(&st); err != nil || st != "running" {
			t.Fatalf("doctorGatewayAudits mutated job %d state = %q (%v)", jid, st, err)
		}
	}

	// 2. CheckAudits logs structured WARN problems and self-heals the 2 wedged jobs while keeping job 3 healthy.
	ae.s.CheckAudits(ae.ctx)
	ae.work()

	capLog.mu.Lock()
	warnMsgs := slices.Clone(capLog.msgs)
	capLog.mu.Unlock()
	if !slices.Contains(warnMsgs, "gateway audit queue stalled") {
		t.Errorf("expected WARN 'gateway audit queue stalled', got %v", warnMsgs)
	}
	if !slices.Contains(warnMsgs, "gateway audit: recovered wedged job") {
		t.Errorf("expected WARN 'gateway audit: recovered wedged job', got %v", warnMsgs)
	}

	// Remote CancelTask called for wedged tasks v1 and v2, NOT healthy task v3.
	gw.mu.Lock()
	cancels := slices.Clone(gw.cancels)
	gw.mu.Unlock()
	if !slices.Contains(cancels, v1.ID) || !slices.Contains(cancels, v2.ID) || slices.Contains(cancels, v3.ID) {
		t.Errorf("remote cancels = %v, want %s and %s (not %s)", cancels, v1.ID, v2.ID, v3.ID)
	}

	// Jobs 1 and 2 failed (and audit 1 requeued with backoff cleanly); job 3 still running!
	for _, jid := range []int64{c1.ID, c2.ID} {
		var st string
		if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, jid).Scan(&st); err != nil || st != "failed" {
			t.Errorf("wedged job %d state = %q, want failed (%v)", jid, st, err)
		}
	}
	var j3State string
	if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, c3.ID).Scan(&j3State); err != nil || j3State != "running" {
		t.Errorf("healthy job %d state = %q, want running (%v)", c3.ID, j3State, err)
	}
	// Audit of c1 (queued_too_long -> busy) should have been requeued cleanly by settleAudit.
	var c1AuditID int64
	if err := ae.s.db.R.QueryRow(`SELECT source_id FROM runner_jobs WHERE id = ?`, c1.ID).Scan(&c1AuditID); err != nil {
		t.Fatal(err)
	}
	if a1 := ae.audit(c1AuditID); a1.Status != AuditQueued || a1.RetryAt == nil {
		t.Errorf("recovered queued_too_long audit #%d (job #%d) = %s retry=%v, want queued with backoff", c1AuditID, c1.ID, a1.Status, a1.RetryAt)
	}
}

// c10169: a job the recovery sweep found wedged may end before the sweep's
// write (its runner reports, or a person cancels it). The sweep then neither
// counts a recovery nor cancels the job's gateway task.
func TestGatewayRecoverySweepSkipsAJobThatAlreadyEnded(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	capLog := &captureWarnHandler{}
	ae.s.log = slog.New(capLog)
	box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
		t.Fatal(err)
	}
	ae.work()
	c := ae.takeOn(box)
	v := ae.startTask(c.ID)
	now := ae.clockNow()
	if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'queued', created_at = ?, polled_at = ? WHERE task_id = ?`,
		now.Add(-gatewayServerQueuedRecover-time.Minute).UnixMilli(), now.UnixMilli(), v.ID); err != nil {
		t.Fatal(err)
	}
	rep, err := ae.s.inspectGatewayAudits(ae.ctx, 0, now)
	if err != nil || len(rep.recoverable) != 1 {
		t.Fatalf("inspect = %+v, %v; want the queued job recoverable", rep, err)
	}
	// The job ends on its own after the inspection; ending it again changes
	// nothing.
	var first, again bool
	if err := ae.s.write(ae.ctx, SystemActor(), func(t *tx) (err error) {
		if first, err = t.endRunnerJob(ae.ctx, c.ID, "done", nil, nil, ""); err != nil {
			return err
		}
		again, err = t.endRunnerJob(ae.ctx, c.ID, "failed", nil, nil, "late")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !first || again {
		t.Fatalf("endRunnerJob = %v then %v, want true then false", first, again)
	}
	if n := ae.s.recoverWedgedGatewayJobs(ae.ctx, rep.recoverable); n != 0 {
		t.Errorf("recovered %d, want 0: the job had already ended", n)
	}
	ae.s.Wait()
	capLog.mu.Lock()
	msgs := slices.Clone(capLog.msgs)
	capLog.mu.Unlock()
	if slices.Contains(msgs, "gateway audit: recovered wedged job") {
		t.Errorf("sweep logged a recovery of a job that had already ended: %v", msgs)
	}
	gw.mu.Lock()
	cancels := slices.Clone(gw.cancels)
	gw.mu.Unlock()
	if len(cancels) != 0 {
		t.Errorf("sweep cancelled %v for a job that had already ended", cancels)
	}
	var state, why string
	if err := ae.s.db.R.QueryRow(`SELECT state, coalesce(error, '') FROM runner_jobs WHERE id = ?`, c.ID).Scan(&state, &why); err != nil || state != "done" || why != "" {
		t.Errorf("job = %s %q (%v), want done with no error", state, why, err)
	}
}

// Audit 4380.12 / 4380.17: boundary coverage for unreachable, silent-poll,
// no-task recovery branches, warn-vs-problem doctor levels, and sustainedErrs.
func TestCIDoctorGatewayAuditsBoundaryAndRecoveryBranches(t *testing.T) {
	t.Run("warn level without waiting backlog and exact recovery boundaries", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		now := ae.clockNow()
		// 3 running jobs just BELOW recovery thresholds:
		//  1. queued 24m (flagged >=20m, NOT recoverable <25m)
		//  2. silent poll 14m (flagged >=5m, NOT recoverable <15m)
		//  3. no task 44m (NOT flagged/recoverable <45m)
		for range 3 {
			if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
				t.Fatal(err)
			}
		}
		ae.work()
		c1, c2, c3 := ae.takeOn(box), ae.takeOn(box), ae.takeOn(box)
		v1, v2 := ae.startTask(c1.ID), ae.startTask(c2.ID)
		if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'queued', created_at = ?, polled_at = ? WHERE task_id = ?`,
			now.Add(-24*time.Minute).UnixMilli(), now.Add(-10*time.Second).UnixMilli(), v1.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'running', created_at = ?, polled_at = ? WHERE task_id = ?`,
			now.Add(-20*time.Minute).UnixMilli(), now.Add(-14*time.Minute).UnixMilli(), v2.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.Exec(`UPDATE runner_jobs SET started_at = ? WHERE id = ?`, now.Add(-44*time.Minute).UnixMilli(), c3.ID); err != nil {
			t.Fatal(err)
		}
		// With 0 waiting backlog, doctor reports Level == "warn" (not "problem"), and CheckAudits recovers 0 jobs.
		findings, err := ae.s.doctorGatewayAudits(ae.ctx, ae.admin, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 1 || findings[0].Level != "warn" {
			t.Fatalf("below recovery with no waiting: findings = %+v, want 1 warn", findings)
		}
		if d := findings[0].Detail; !strings.Contains(d, "if it lasts past the recovery threshold") || strings.Contains(d, "stopped it") || strings.Contains(d, "recovered") {
			t.Fatalf("doctor below the threshold must say the server will act, not that it did: %q", d)
		}
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		for _, jid := range []int64{c1.ID, c2.ID, c3.ID} {
			var st string
			if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, jid).Scan(&st); err != nil || st != "running" {
				t.Fatalf("job %d prematurely recovered below boundary: state=%q (%v)", jid, st, err)
			}
		}
		// Advance clock 2 minutes -> all 3 cross their recovery boundaries (26m queued, 16m silent poll, 46m no-task)!
		ae.setClock(now.Add(2 * time.Minute))
		// The read-only doctor has stopped nothing: past the threshold it says
		// the sweep stops the job, never that the server already did (c10131).
		findings, err = ae.s.doctorGatewayAudits(ae.ctx, ae.admin, ae.clockNow())
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 1 || !strings.Contains(findings[0].Detail, "the next recovery sweep stops it") || strings.Contains(findings[0].Detail, "stopped it") || strings.Contains(findings[0].Detail, "recovered") {
			t.Fatalf("doctor past the threshold, before the sweep: findings = %+v", findings)
		}
		for _, jid := range []int64{c1.ID, c2.ID, c3.ID} {
			var st string
			if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, jid).Scan(&st); err != nil || st != "running" {
				t.Fatalf("the read-only doctor changed job %d: state=%q (%v)", jid, st, err)
			}
		}
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		for _, jid := range []int64{c1.ID, c2.ID, c3.ID} {
			var st, msg string
			if err := ae.s.db.R.QueryRow(`SELECT state, coalesce(error, '') FROM runner_jobs WHERE id = ?`, jid).Scan(&st, &msg); err != nil || st != "failed" {
				t.Fatalf("job %d not recovered past boundary: state=%q (%v)", jid, st, err)
			}
			if !strings.HasSuffix(msg, "The server stopped it.") || strings.Contains(msg, "recovery sweep") {
				t.Errorf("job %d recovered by the sweep: error = %q, want the sweep's own account", jid, msg)
			}
		}
	})

	t.Run("unreachable recovery and sustainedErrs problem path", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		capLog := &captureWarnHandler{}
		ae.s.log = slog.New(capLog)
		box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		c1 := ae.takeOn(box)
		v1 := ae.startTask(c1.ID)
		t0 := ae.clockNow()
		// Record 5 unreachable polls starting at t0 -> triggers sustainedErrs.
		for i := range gatewayWarnErrThreshold {
			ae.s.gwHealth.notePollUnreachable(t0.Add(time.Duration(i)*time.Minute), c1.ID, v1.ID, "502 Bad Gateway")
		}
		// At t0+9m (< 10m unreachable recovery), doctor reports "problem" via sustainedErrs, job NOT yet recovered.
		ae.setClock(t0.Add(9 * time.Minute))
		findings, err := ae.s.doctorGatewayAudits(ae.ctx, ae.admin, ae.clockNow())
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 1 || findings[0].Level != "problem" || !strings.Contains(findings[0].Detail, "Gateway reachability:") {
			t.Fatalf("sustainedErrs doctor findings = %+v", findings)
		}
		ae.s.CheckAudits(ae.ctx)
		var st string
		if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, c1.ID).Scan(&st); err != nil || st != "running" {
			t.Fatalf("job prematurely recovered at 9m unreachable: %q", st)
		}
		// At t0+11m (>= 10m unreachable recovery), CheckAudits recovers job and logs sustained errors WARN.
		ae.setClock(t0.Add(11 * time.Minute))
		ae.s.gwHealth.notePollUnreachable(ae.clockNow(), c1.ID, v1.ID, "502 Bad Gateway")
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, c1.ID).Scan(&st); err != nil || st != "failed" {
			t.Fatalf("job not recovered at 11m unreachable: %q", st)
		}
		capLog.mu.Lock()
		msgs := slices.Clone(capLog.msgs)
		capLog.mu.Unlock()
		if !slices.Contains(msgs, "gateway audit: sustained gateway errors") {
			t.Errorf("expected WARN 'gateway audit: sustained gateway errors', got %v", msgs)
		}
	})
}

// WP-2743: server-side doctor flags and CheckAudits auto-recovers running
// gateway tasks past their per-job GatewayRunMax + grace, cancels the remote
// gateway task once without leaking orphans, advances to the next model slot,
// and measures running age from running_at rather than created_at.
func TestCIDoctorRecoversStalledRunningGatewayAuditAndFailsOver(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	cursorBox := ae.runner(ae.admin, "cursorbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit, FeatureConfine}
	})

	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project: ae.p.Key,
		Models:  []string{"gateway/free", "cursor/grok-4.7-medium"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.takeOn(gwBox)
	if in := agentJobOf(t, claim); in.GatewayRunMax != int64(GatewayFreeRunMax/time.Second) {
		t.Fatalf("gateway/free GatewayRunMax = %d, want %d", in.GatewayRunMax, int64(GatewayFreeRunMax/time.Second))
	}
	v := ae.startTask(claim.ID)
	t0 := ae.clockNow()
	// Task waited 18m in queued, then entered running at t0+18m.
	gw.mu.Lock()
	gw.tasks[v.ID].Status = "running"
	gw.mu.Unlock()
	ae.setClock(t0.Add(18 * time.Minute))
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
		t.Fatal(err)
	}

	// At t0+18m+15m (created 33m ago, running only 15m < 25m GatewayFreeRunMax):
	// must NOT be flagged or recovered (queue wait does not count against run cap).
	ae.setClock(t0.Add(33 * time.Minute))
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
		t.Fatal(err)
	}
	if findings, err := ae.s.doctorGatewayAudits(ae.ctx, ae.admin, ae.clockNow()); err != nil || len(findings) != 0 {
		t.Fatalf("running 15m (queued 18m before) must not be flagged: findings=%+v err=%v", findings, err)
	}

	// At running 26m (>= 25m GatewayFreeRunMax, < 30m recovery): flagged as warn, NOT recovered.
	ae.setClock(t0.Add(18*time.Minute + GatewayFreeRunMax + time.Minute))
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
		t.Fatal(err)
	}
	findings, err := ae.s.doctorGatewayAudits(ae.ctx, ae.admin, ae.clockNow())
	if err != nil || len(findings) != 1 || findings[0].Level != "warn" || !strings.Contains(findings[0].Detail, "stayed running") {
		t.Fatalf("doctor at GatewayFreeRunMax+1m = %+v (%v)", findings, err)
	}
	ae.s.CheckAudits(ae.ctx)
	ae.work()
	if got := ae.audit(a.ID); got.Status != AuditRunning || got.Slot != 0 {
		t.Fatalf("premature recovery before grace: audit=%s slot=%d", got.Status, got.Slot)
	}

	// At running 31m (>= 25m + 5m grace): CheckAudits cancels remote task once
	// and settles the audit onto slot 1 (cursor/grok-4.7-medium).
	ae.setClock(t0.Add(18*time.Minute + GatewayFreeRunMax + gatewayServerRunRecoverGrace + time.Minute))
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
		t.Fatal(err)
	}
	ae.s.CheckAudits(ae.ctx)
	ae.work()

	gw.mu.Lock()
	cancels := slices.Clone(gw.cancels)
	gw.mu.Unlock()
	if len(cancels) != 1 || cancels[0] != v.ID {
		t.Fatalf("remote cancels = %v, want single cancel of %s", cancels, v.ID)
	}
	nextClaim := ae.takeOn(cursorBox)
	if in := agentJobOf(t, nextClaim); in.CLI != "cursor" || in.Model != "grok-4.7-medium" {
		t.Fatalf("expected failover to cursor/grok-4.7-medium, got %+v", in)
	}
	got := ae.audit(a.ID)
	if len(got.Attempts) != 1 || got.Attempts[0].Outcome != "timeout" || got.Attempts[0].GatewayError != GatewayStalled || !got.Attempts[0].Outage {
		t.Fatalf("stalled attempt = %+v, want timeout/gateway_stalled with Outage=true", got.Attempts)
	}
}

// Audit #5851.1 / c11875: a pre-migration running gateway task (running_at=0)
// must never charge unknown prior queue wait as running time; silent
// non-polling pre-migration tasks are still recovered via gwJobSilentPoll, and
// actively polled ones stamp running_at=now on their next poll and recover
// cleanly once GatewayRunMax + grace elapses from that observed start.
func TestCIDoctorLegacyRunningAtZeroDoesNotChargeQueueWait(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	for range 2 {
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	ae.work()
	cHealthy, cSilent := ae.takeOn(box), ae.takeOn(box)
	vHealthy, vSilent := ae.startTask(cHealthy.ID), ae.startTask(cSilent.ID)
	now := ae.clockNow()

	// Pre-migration actively polled task: created 30m ago, running_at=0, freshly polled.
	if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'running', created_at = ?, running_at = 0, polled_at = ? WHERE task_id = ?`,
		now.Add(-30*time.Minute).UnixMilli(), now.Add(-10*time.Second).UnixMilli(), vHealthy.ID); err != nil {
		t.Fatal(err)
	}
	// Pre-migration silent/abandoned task: running_at=0, no poll for >15m.
	if _, err := ae.s.db.W.Exec(`UPDATE gateway_tasks SET status = 'running', created_at = ?, running_at = 0, polled_at = ? WHERE task_id = ?`,
		now.Add(-60*time.Minute).UnixMilli(), now.Add(-gatewayServerSilentPollRecover-time.Minute).UnixMilli(), vSilent.ID); err != nil {
		t.Fatal(err)
	}

	// Read-only doctor must flag ONLY the silent task, never the freshly-polled task.
	findings, err := ae.s.doctorGatewayAudits(ae.ctx, ae.admin, now)
	if err != nil || len(findings) != 1 || !strings.Contains(findings[0].Detail, vSilent.ID) || strings.Contains(findings[0].Detail, vHealthy.ID) {
		t.Fatalf("doctorGatewayAudits = %+v (%v), want only %s flagged (not %s)", findings, err, vSilent.ID, vHealthy.ID)
	}

	// CheckAudits recovers the silent task and leaves the actively-polled task running.
	ae.s.CheckAudits(ae.ctx)
	ae.work()
	var stHealthy, stSilent string
	if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, cHealthy.ID).Scan(&stHealthy); err != nil || stHealthy != "running" {
		t.Fatalf("healthy pre-migration job state = %q (%v), want running", stHealthy, err)
	}
	if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, cSilent.ID).Scan(&stSilent); err != nil || stSilent != "failed" {
		t.Fatalf("silent pre-migration job state = %q (%v), want failed", stSilent, err)
	}

	// Next poll stamps running_at honestly at now (never backdating to created_at + GatewayQueueMax).
	gw.mu.Lock()
	gw.tasks[vHealthy.ID].Status = "running"
	gw.mu.Unlock()
	view, err := ae.s.GatewayTask(ae.ctx, ae.admin, cHealthy.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantRunningAt := now.UnixMilli()
	var gotRunningAt int64
	if err := ae.s.db.R.QueryRow(`SELECT running_at FROM gateway_tasks WHERE task_id = ?`, vHealthy.ID).Scan(&gotRunningAt); err != nil {
		t.Fatal(err)
	}
	if gotRunningAt != wantRunningAt {
		t.Fatalf("running_at after poll = %d, want honest now %d", gotRunningAt, wantRunningAt)
	}
	if view.RunningAt != wantRunningAt {
		t.Fatalf("GatewayTaskView.RunningAt = %d, want %d", view.RunningAt, wantRunningAt)
	}

	// Once GatewayFreeRunMax + grace elapses from that stamped running_at, CheckAudits recovers it.
	ae.setClock(now.Add(GatewayFreeRunMax + gatewayServerRunRecoverGrace + time.Minute))
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, cHealthy.ID); err != nil {
		t.Fatal(err)
	}
	ae.s.CheckAudits(ae.ctx)
	ae.work()
	if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, cHealthy.ID).Scan(&stHealthy); err != nil || stHealthy != "failed" {
		t.Fatalf("pre-migration job past runMax+grace state = %q (%v), want failed", stHealthy, err)
	}
}

// Audit #5892.2: a gateway task in an unrecognized non-terminal status such as
// "paused" (mapped to GatewayTaskUnknown for the runner while stored raw in
// gateway_tasks.status) must still be caught by classifyGatewayJob /
// inspectGatewayAudits past GatewayRunMax, recovered by CheckAudits after
// grace, and remotely cancelled via cancelGatewayTaskForJob.
func TestCIDoctorRecoversPausedGatewayTaskPastRunMax(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	cursorBox := ae.runner(ae.admin, "cursorbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit, FeatureConfine}
	})
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project: ae.p.Key,
		Models:  []string{"gateway/free", "cursor/grok-4.7-medium"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.takeOn(gwBox)
	v := ae.startTask(claim.ID)
	t0 := ae.clockNow()

	// Gateway switches task to non-terminal status "paused" (mapped to unknown
	// for the runner, persisted as status='paused' by noteGatewayProgress).
	gw.mu.Lock()
	gw.tasks[v.ID].Status = "paused"
	gw.mu.Unlock()
	if polled, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil || polled.Status != GatewayTaskUnknown {
		t.Fatalf("paused poll = %+v (%v), want unknown", polled, err)
	}

	// Past GatewayFreeRunMax (< grace): flagged as gwJobRunningStalled, not yet recovered.
	ae.setClock(t0.Add(GatewayFreeRunMax + time.Minute))
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
		t.Fatal(err)
	}
	rep, err := ae.s.inspectGatewayAudits(ae.ctx, 0, ae.clockNow())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.flagged) != 1 || rep.flagged[0].errKind != GatewayStalled || rep.flagged[0].recoverable {
		t.Fatalf("inspectGatewayAudits paused at runMax+1m = %+v, want 1 non-recoverable GatewayStalled", rep)
	}

	// Past GatewayFreeRunMax + grace: CheckAudits recovers, cancels remote task,
	// and fails over to cursor/grok-4.7-medium.
	ae.setClock(t0.Add(GatewayFreeRunMax + gatewayServerRunRecoverGrace + time.Minute))
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
		t.Fatal(err)
	}
	ae.s.CheckAudits(ae.ctx)
	ae.work()

	gw.mu.Lock()
	cancels := slices.Clone(gw.cancels)
	gw.mu.Unlock()
	if len(cancels) != 1 || cancels[0] != v.ID {
		t.Fatalf("remote cancels for paused task = %v, want single cancel of %s", cancels, v.ID)
	}
	nextClaim := ae.takeOn(cursorBox)
	if in := agentJobOf(t, nextClaim); in.CLI != "cursor" || in.Model != "grok-4.7-medium" {
		t.Fatalf("expected failover to cursor/grok-4.7-medium, got %+v", in)
	}
	got := ae.audit(a.ID)
	if len(got.Attempts) != 1 || got.Attempts[0].GatewayError != GatewayStalled {
		t.Fatalf("paused stall attempt = %+v, want gateway_stalled", got.Attempts)
	}
}

// c11702: if a runner calls CancelGatewayTask (writing status='cancelled' to
// gateway_tasks) and then crashes or loses network before reporting the job's
// finish, the running job must still be classified as silent-poll after
// gatewayPollStaleAfter (freeing its active slot) and auto-recovered after
// gatewayServerSilentPollRecover so the audit fails over instead of stalling
// for the full 4h15m outer job deadline.
func TestCIDoctorRecoversCancelledTaskStrandedRunningJob(t *testing.T) {
	ae := newAgentEnv(t)
	_ = taskGateway(t, ae.s)
	gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	cursorBox := ae.runner(ae.admin, "cursorbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit, FeatureConfine}
	})
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project: ae.p.Key,
		Models:  []string{"gateway/free", "cursor/grok-4.7-medium"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.takeOn(gwBox)
	v := ae.startTask(claim.ID)

	// Runner cancels the remote task, then disappears before calling FinishRunnerJob.
	if err := ae.s.CancelGatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
		t.Fatal(err)
	}
	var st string
	if err := ae.s.db.R.QueryRow(`SELECT status FROM gateway_tasks WHERE task_id = ?`, v.ID).Scan(&st); err != nil || st != GatewayTaskCancelled {
		t.Fatalf("gateway_tasks.status after CancelGatewayTask = %q (%v), want %q", st, err, GatewayTaskCancelled)
	}
	cancelAt := ae.clockNow()

	// Immediately after cancel (< gatewayPollStaleAfter): remote gateway slot
	// is freed immediately (active=0) while job is healthy (unreachable=0).
	if slots, err := ae.s.gatewaySlotState(ae.ctx); err != nil || slots.active != 0 || slots.unreachable != 0 {
		t.Fatalf("slots right after cancel = %+v (%v), want active=0 unreachable=0", slots, err)
	}

	// Past gatewayPollStaleAfter (5m): classified as silent poll, releasing the active slot.
	ae.setClock(cancelAt.Add(gatewayPollStaleAfter + time.Minute))
	if slots, err := ae.s.gatewaySlotState(ae.ctx); err != nil || slots.active != 0 || slots.unreachable != 1 {
		t.Fatalf("slots after stale cancelled task = %+v (%v), want active=0 unreachable=1", slots, err)
	}

	// Past gatewayServerSilentPollRecover (15m): CheckAudits recovers the stranded job
	// and fails the audit over to cursor/grok-4.7-medium.
	ae.setClock(cancelAt.Add(gatewayServerSilentPollRecover + time.Minute))
	ae.s.CheckAudits(ae.ctx)
	ae.work()

	nextClaim := ae.takeOn(cursorBox)
	if in := agentJobOf(t, nextClaim); in.CLI != "cursor" || in.Model != "grok-4.7-medium" {
		t.Fatalf("expected failover to cursor/grok-4.7-medium after cancelled-task recovery, got %+v", in)
	}
	got := ae.audit(a.ID)
	if len(got.Attempts) != 1 || got.Attempts[0].GatewayError != "unreachable" {
		t.Fatalf("recovered stranded cancel attempt = %+v, want unreachable", got.Attempts)
	}
}

// c11719: a gateway audit job whose runner cancelled its gateway task (on
// gateway_stalled, queued_too_long, or unreachable) and is still finishing its
// local helper panel (hx.finish() waiting on <-pj.done) must NOT be flagged as
// silent-poll at 5m, cancelled as an unreachable sibling, or killed by
// CheckAudits at 15m — both when remote cancel succeeded ('cancelled') and when
// remote cancel failed ('cancelling'). Meanwhile, its remote gateway slot is
// freed immediately, and a truly stranded job is still recovered once the
// helper panel grace expires.
func TestCIDoctorPreservesHelperPanelAfterGatewayCancel(t *testing.T) {
	t.Run("cancelled gateway task with helper panel is preserved while hx.finish runs", func(t *testing.T) {
		ae := newAgentEnv(t)
		_ = taskGateway(t, ae.s)
		gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		cursorBox := ae.runner(ae.admin, "cursorbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit, FeatureConfine}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free", "cursor/grok-4.7-medium"},
			helpers: &AuditHelpers{CLI: claudeCLI, Model: "haiku", Panel: []PanelCheck{{Name: "security", Ask: "check"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		claim := ae.takeOn(gwBox)
		_ = ae.startTask(claim.ID)

		// Runner cancels stalled/queued task at the gateway and now waits in hx.finish().
		if err := ae.s.CancelGatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
			t.Fatal(err)
		}
		cancelAt := ae.clockNow()

		// Right after cancel: remote gateway slot is already free (active=0) and job is healthy (unreachable=0).
		if slots, err := ae.s.gatewaySlotState(ae.ctx); err != nil || slots.active != 0 || slots.unreachable != 0 {
			t.Fatalf("slots right after cancel = %+v (%v), want active=0 unreachable=0", slots, err)
		}

		// At +6m (> gatewayPollStaleAfter) and +20m (> gatewayServerSilentPollRecover):
		// job must stay healthy, unflagged, uncancelled by siblings, and untouched by CheckAudits.
		for _, dt := range []time.Duration{gatewayPollStaleAfter + time.Minute, gatewayServerSilentPollRecover + 5*time.Minute} {
			ae.setClock(cancelAt.Add(dt))
			if slots, err := ae.s.gatewaySlotState(ae.ctx); err != nil || slots.active != 0 || slots.unreachable != 0 {
				t.Fatalf("at +%s: slots = %+v (%v), want active=0 unreachable=0", dt, slots, err)
			}
			rep, err := ae.s.inspectGatewayAudits(ae.ctx, 0, ae.clockNow())
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.flagged) != 0 || len(rep.recoverable) != 0 {
				t.Fatalf("at +%s: helper-finishing job falsely flagged: %+v", dt, rep)
			}
			if ae.s.isQueuedOrUnreachableGatewayAudit(ae.ctx, ae.audit(a.ID)) {
				t.Fatalf("at +%s: helper-finishing job must not look queued/unreachable to siblings", dt)
			}
			ae.s.CheckAudits(ae.ctx)
			ae.work()
			if got := ae.audit(a.ID); got.Status != AuditRunning {
				t.Fatalf("at +%s: CheckAudits killed healthy helper-panel job: status=%s attempts=%+v", dt, got.Status, got.Attempts)
			}
		}

		// Once the helper panel finishes at +20m, runner reports gateway_stalled and fails over cleanly.
		ae.finish(claim.ID, "failed", map[string]any{"cli": GatewayCLI, "gateway_error": GatewayStalled}, "stalled")
		ae.work()
		nextClaim := ae.takeOn(cursorBox)
		if in := agentJobOf(t, nextClaim); in.CLI != "cursor" || in.Model != "grok-4.7-medium" {
			t.Fatalf("expected failover to cursor/grok-4.7-medium, got %+v", in)
		}
		got := ae.audit(a.ID)
		if len(got.Attempts) != 1 || got.Attempts[0].GatewayError != GatewayStalled {
			t.Fatalf("attempt = %+v, want gateway_stalled preserved (not clobbered by unreachable)", got.Attempts)
		}
	})

	t.Run("unreachable cancel error still protects helper panel and retries remote cancel on finish", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free"},
			helpers: &AuditHelpers{CLI: claudeCLI, Model: "haiku", Panel: []PanelCheck{{Name: "security", Ask: "check"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		claim := ae.takeOn(gwBox)
		v := ae.startTask(claim.ID)

		// Sustained gateway outage triggers unreachable fail-fast on runner.
		t0 := ae.clockNow()
		ae.s.gwHealth.notePollUnreachable(t0, claim.ID, v.ID, "503 Service Unavailable")
		ae.setClock(t0.Add(gatewayPollStaleAfter + time.Minute))
		ae.s.gwHealth.notePollUnreachable(ae.clockNow(), claim.ID, v.ID, "503 Service Unavailable")

		// Runner calls CancelGatewayTask while gateway is still down: remote CancelTask fails.
		gw.mu.Lock()
		gw.cancelErr = errors.New("503 Service Unavailable")
		gw.mu.Unlock()
		if err := ae.s.CancelGatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
			t.Fatal(err)
		}
		cancelAt := ae.clockNow()

		// 20m later while hx.finish() runs: neither gwJobUnreachable nor gwJobSilentPoll may kill it.
		ae.setClock(cancelAt.Add(gatewayServerSilentPollRecover + 5*time.Minute))
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		if got := ae.audit(a.ID); got.Status != AuditRunning {
			t.Fatalf("CheckAudits killed helper-panel job after failed remote cancel: status=%s attempts=%+v", got.Status, got.Attempts)
		}

		// Gateway recovers; runner finishes hx.finish() and reports unreachable; server retries CancelTask.
		gw.mu.Lock()
		gw.cancelErr = nil
		gw.mu.Unlock()
		ae.finish(claim.ID, "failed", map[string]any{"cli": GatewayCLI, "gateway_error": "unreachable"}, "unreachable")
		ae.work()
		gw.mu.Lock()
		cancels := slices.Clone(gw.cancels)
		gw.mu.Unlock()
		if !slices.Contains(cancels, v.ID) {
			t.Fatalf("expected settleAuditMode to retry remote CancelTask for %s after failed runner cancel, got %v", v.ID, cancels)
		}
	})

	t.Run("stranded helper-panel job is still recovered past panel grace", func(t *testing.T) {
		ae := newAgentEnv(t)
		_ = taskGateway(t, ae.s)
		gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		cursorBox := ae.runner(ae.admin, "cursorbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit, FeatureConfine}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free", "cursor/grok-4.7-medium"},
			helpers: &AuditHelpers{CLI: claudeCLI, Model: "haiku", Panel: []PanelCheck{{Name: "security", Ask: "check"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		claim := ae.takeOn(gwBox)
		_ = ae.startTask(claim.ID)
		if err := ae.s.CancelGatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
			t.Fatal(err)
		}
		cancelAt := ae.clockNow()

		// Past gatewayTerminalPanelGrace (45m) + recovery margin (10m) = 55m: recovered cleanly.
		ae.setClock(cancelAt.Add(gatewayTerminalPanelGrace + gatewayServerSilentPollRecover - gatewayPollStaleAfter + time.Minute))
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		nextClaim := ae.takeOn(cursorBox)
		if in := agentJobOf(t, nextClaim); in.CLI != "cursor" || in.Model != "grok-4.7-medium" {
			t.Fatalf("expected failover after stranded helper-panel cancel, got %+v", in)
		}
		if got := ae.audit(a.ID); len(got.Attempts) != 1 || got.Attempts[0].GatewayError != "unreachable" {
			t.Fatalf("recovered stranded helper-panel attempt = %+v, want unreachable", got.Attempts)
		}
	})

	t.Run("terminal succeeded and failed tasks respect helper and resend budgets", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		// Claim each audit's job before requesting the next so background
		// audit start goroutines cannot enqueue jobs out of request order (WP-2825).
		claimFor := func(a *CodeAudit) *RunnerClaim {
			t.Helper()
			c := ae.takeOn(gwBox)
			var srcID int64
			if err := ae.s.db.R.QueryRow(`SELECT source_id FROM runner_jobs WHERE id = ?`, c.ID).Scan(&srcID); err != nil {
				t.Fatal(err)
			}
			if srcID != a.ID {
				t.Fatalf("claimed job %d for audit %d, want audit %d", c.ID, srcID, a.ID)
			}
			return c
		}
		// Job 1: succeeded WITH Verify helper (hx.join() running) -> protected at +20m.
		aVerify, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free"},
			helpers: &AuditHelpers{CLI: claudeCLI, Model: "haiku", Verify: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		cVerify := claimFor(aVerify)
		// Job 2: succeeded WITHOUT helpers (footprint check has nil helpers), runner crashes -> recovered at +16m.
		aPlain, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			purpose: AuditFootprint,
			Models:  []string{"gateway/free"},
		})
		if err != nil {
			t.Fatal(err)
		}
		cPlain := claimFor(aPlain)
		// Job 3: failed (interrupted resend possible up to 22m) WITHOUT helpers -> protected at +20m.
		aFailed, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free"},
		})
		if err != nil {
			t.Fatal(err)
		}
		cFailed := claimFor(aFailed)
		vVerify := ae.startTask(cVerify.ID)
		vPlain := ae.startTask(cPlain.ID)
		vFailed := ae.startTask(cFailed.ID)

		gw.ends(vVerify.ID, GatewayTaskSucceeded, "vendor/m1", "", map[string]any{"summary": "ok", "findings": []any{}})
		gw.ends(vPlain.ID, GatewayTaskSucceeded, "vendor/m1", "", map[string]any{"summary": "ok", "findings": []any{}})
		gw.ends(vFailed.ID, GatewayTaskFailed, "vendor/m1", "interrupted", nil)
		_ = ae.task(cVerify.ID)
		_ = ae.task(cPlain.ID)
		_ = ae.task(cFailed.ID)
		doneAt := ae.clockNow()

		// At +16m: plain succeeded (no helpers) is recovered, while verify-helper succeeded
		// and interrupted-resend failed remain running.
		ae.setClock(doneAt.Add(gatewayServerSilentPollRecover + time.Minute))
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		if got := ae.audit(aPlain.ID); got.Status == AuditRunning {
			t.Fatalf("stranded succeeded job without helpers should have been recovered at +16m: %+v", got)
		}
		if got := ae.audit(aVerify.ID); got.Status != AuditRunning {
			t.Fatalf("succeeded job running hx.join(verify) was falsely killed at +16m: %+v", got)
		}
		if got := ae.audit(aFailed.ID); got.Status != AuditRunning {
			t.Fatalf("failed job possibly resending interrupted task was falsely killed at +16m: %+v", got)
		}

		// At +41m (> gatewayTerminalFailedGrace 30m + 10m margin): failed job is recovered,
		// while verify-helper succeeded job is still protected (60m grace).
		ae.setClock(doneAt.Add(gatewayTerminalFailedGrace + gatewayServerSilentPollRecover - gatewayPollStaleAfter + time.Minute))
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		if got := ae.audit(aFailed.ID); got.Status == AuditRunning {
			t.Fatalf("stranded failed job should have been recovered past failed grace: %+v", got)
		}
		if got := ae.audit(aVerify.ID); got.Status != AuditRunning {
			t.Fatalf("succeeded job running hx.join(verify) was falsely killed at +41m: %+v", got)
		}

		// At +71m (> gatewayTerminalJoinGrace 60m + 10m margin): stranded verify-helper job is recovered.
		ae.setClock(doneAt.Add(gatewayTerminalJoinGrace + gatewayServerSilentPollRecover - gatewayPollStaleAfter + time.Minute))
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		if got := ae.audit(aVerify.ID); got.Status == AuditRunning {
			t.Fatalf("stranded verify-helper job should have been recovered past join grace: %+v", got)
		}
	})

	// c11757 (1): GatewayTask returning failed on 4xx or no_gateway must
	// persist status='failed' and polled_at=now (and clear gwHealth) so a
	// runner waiting in hx.finish() for its helper panel gets Phase 2 panel
	// grace instead of being killed at 15m as gwJobSilentPoll.
	t.Run("4xx and no_gateway poll failures enter finishing phase and preserve helper panel", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			fail func(ae *agentEnv, gw *taskLLM, taskID string)
		}{
			{
				name: "gateway 404 not_found",
				fail: func(ae *agentEnv, gw *taskLLM, taskID string) {
					gw.mu.Lock()
					delete(gw.tasks, taskID)
					gw.mu.Unlock()
				},
			},
			{
				name: "no_gateway configured mid-poll after unreachable streak",
				fail: func(ae *agentEnv, gw *taskLLM, taskID string) {
					ae.s.LLM = nil
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ae := newAgentEnv(t)
				gw := taskGateway(t, ae.s)
				gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
					r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
				})
				a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
					Project: ae.p.Key,
					Models:  []string{"gateway/free"},
					helpers: &AuditHelpers{CLI: claudeCLI, Model: "haiku", Panel: []PanelCheck{{Name: "security", Ask: "check"}}},
				})
				if err != nil {
					t.Fatal(err)
				}
				ae.work()
				claim := ae.takeOn(gwBox)
				v := ae.startTask(claim.ID)
				gw.mu.Lock()
				gw.tasks[v.ID].Status = "running"
				gw.mu.Unlock()
				if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
					t.Fatal(err)
				}
				// Seed an unreachable streak before the terminal failure.
				ae.s.gwHealth.notePollUnreachable(ae.clockNow().Add(-gatewayPollStaleAfter-time.Minute), claim.ID, v.ID, "502")

				tc.fail(ae, gw, v.ID)
				failView, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID)
				if err != nil || failView.Status != GatewayTaskFailed {
					t.Fatalf("GatewayTask on %s = %+v (%v), want failed", tc.name, failView, err)
				}
				failAt := ae.clockNow()

				var dbStatus string
				if err := ae.s.db.R.QueryRow(`SELECT status FROM gateway_tasks WHERE task_id = ?`, v.ID).Scan(&dbStatus); err != nil || dbStatus != GatewayTaskFailed {
					t.Fatalf("gateway_tasks.status = %q (%v), want %q", dbStatus, err, GatewayTaskFailed)
				}

				// Runner now blocks in hx.finish() for 20m (> 15m silent-poll recover, < 45m panel grace).
				ae.setClock(failAt.Add(gatewayServerSilentPollRecover + 5*time.Minute))
				ae.s.CheckAudits(ae.ctx)
				ae.work()
				if got := ae.audit(a.ID); got.Status != AuditRunning {
					t.Fatalf("helper-panel job after %s was falsely killed at +20m: %+v", tc.name, got)
				}
			})
		}
	})

	// c11757 (2): a running task that briefly flaps back to status='queued'
	// (e.g. OpenLLMs model retry/re-queue) after running past 25m must stay
	// in the running lifecycle (bounded by running_at + runMax), NOT be
	// killed early as queued_too_long against created_at.
	t.Run("running to queued flap past gatewayServerQueuedRecover is not killed as queued_too_long", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		gwBox := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/audit"}, // GatewayRunMax = 30m
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		claim := ae.takeOn(gwBox)
		v := ae.startTask(claim.ID)
		t0 := ae.clockNow()

		// Enters running at t0+1m.
		runStart := t0.Add(time.Minute)
		ae.setClock(runStart)
		gw.mu.Lock()
		gw.tasks[v.ID].Status = "running"
		gw.mu.Unlock()
		if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
			t.Fatal(err)
		}

		// At t0+26m (> 25m gatewayServerQueuedRecover, < 31m running_at+30m):
		// OpenLLMs briefly re-queues the task during retry.
		ae.setClock(t0.Add(26 * time.Minute))
		gw.mu.Lock()
		gw.tasks[v.ID].Status = "queued"
		gw.mu.Unlock()
		if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
			t.Fatal(err)
		}

		// Must NOT be flagged/recovered as queued_too_long and must NOT be
		// cancellable by a sibling reviewer.
		if ae.s.isQueuedOrUnreachableGatewayAudit(ae.ctx, ae.audit(a.ID)) {
			t.Fatal("running->queued flap within GatewayRunMax must not be treated as never-started queued")
		}
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		if got := ae.audit(a.ID); got.Status != AuditRunning {
			t.Fatalf("healthy running->queued flap at +26m was falsely killed: %+v", got)
		}

		// Once past running_at + GatewayRunMax (30m) + grace (5m) = t0+37m,
		// CheckAudits still recovers it as GatewayStalled.
		ae.setClock(runStart.Add(GatewayRunMax + gatewayServerRunRecoverGrace + time.Minute))
		if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
			t.Fatal(err)
		}
		ae.s.CheckAudits(ae.ctx)
		ae.work()
		if got := ae.audit(a.ID); len(got.Attempts) != 1 || got.Attempts[0].GatewayError != GatewayStalled {
			t.Fatalf("stalled running->queued flap past runMax+grace = %+v, want gateway_stalled", got.Attempts)
		}
	})
}
