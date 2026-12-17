package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Reproduces the production outage where interactive Antigravity sessions
// (autopilot OFF, Antigravity Gemini weekly quota at 98% vs 90% autopilot
// week_max, Claude Code healthy at 63%) froze after wp ship with zero
// pre-PR adversarial reviews starting or delivering findings.
func TestInteractiveAntigravityReviewRunsPastWeekMax(t *testing.T) {
	t.Run("delivers findings via AwaitShipNews", func(t *testing.T) {
		a, _, g := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true)},
		}); err != nil {
			t.Fatal(err)
		}
		// Antigravity Gemini pool at 98% (over 90% week_max, resets in 3 days);
		// Claude Code pool healthy at 63%.
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "laptop")
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 63.0, now.Add(3*24*time.Hour).UnixMilli(), "laptop")

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr_98", "laptop", "antigravity", "/work/app")
		ag.Session = sid
		a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Interactive ship under week_max", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}

		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-ag-weekmax", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Held == "" || res.Pull != nil {
			t.Fatalf("expected held pre-PR review, got res=%+v", res)
		}

		// Advancing autopilot must immediately queue the off-quota audit, never
		// pause the step in week_max.
		a.tick(time.Second)
		var auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
			t.Fatalf("off-quota review audit was NOT queued under week_max: %v", err)
		}

		// Finish the audit with 1 finding; interactive session (< 100%) must
		// receive findings via AwaitShipNews immediately.
		a.exec2(`UPDATE code_audits SET status = 'done', model = 'claude/sonnet', summary = 'Found 1 bug', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID)
		a.exec2(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Nil deref on empty config', 'internal/core/cfg.go', 42, 'high', 'Panics when nil.')`, auditID)

		a.tick(reviewAuditRecheck + time.Second)
		news, err := a.s.AwaitShipNews(a.ctx, ag, "antigravity-thr_98", "laptop", task.Key, 50*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if news.Outcome != ShipNewsFindings || !strings.Contains(news.Text, "Nil deref on empty config") {
			t.Fatalf("AwaitShipNews = %+v, want findings delivered to interactive session under 98%% week_max", news)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("PR opened before findings addressed: %+v", created)
		}
	})

	t.Run("zero findings opens PR immediately under week_max", func(t *testing.T) {
		a, _, g := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		now := a.clockNow()
		// Even with autopilot ON and week_max at 99%, an audit with 0 findings
		// spends zero session tokens and must open the PR immediately.
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 99.0, now.Add(3*24*time.Hour).UnixMilli(), "laptop")

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr_clean", "laptop", "antigravity", "/work/app")
		ag.Session = sid
		a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Clean ship under week_max", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-ag-clean", Title: task.Title, Body: "Clean.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" {
			t.Fatalf("OpenPullRequest = %+v, %v", res, err)
		}

		a.tick(time.Second)
		var auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
			t.Fatalf("audit not queued: %v", err)
		}
		a.exec2(`UPDATE code_audits SET status = 'done', model = 'claude/sonnet', summary = 'Clean', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID)

		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()
		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("PR did not open after 0-finding audit under week_max: created=%d", len(created))
		}
	})
}

// Autopilot-owned session whose quota pool is past week_max with >30m until
// clear: off-quota audit still runs, and when findings arrive (needing a
// session prompt that is blocked >30m), Waypoint defers cleanly instead of
// opening an unreviewed unarmed PR: no PR is opened, the branch stays pushed,
// and an idempotent follow-up task referencing the completed audit is filed
// held until quota resets (WP-2393).
func TestAutopilotOwnedSessionLongQuotaPauseReleasesAndCarriesFindings(t *testing.T) {
	a, box, g := firstEnv(t)
	now := a.clockNow()
	// Mark session as autopilot-owned (so week_max applies to prompting it)
	// and put Claude weekly quota at 98% with reset 3 days away (>30m wait).
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Autopilot task under week_max", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-auto-weekmax"; in.Title = task.Title })
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, %v", res, err)
	}
	a.stopWith("Waiting for review.")
	roundID := a.step().reviewID.Int64

	// Off-quota audit must start immediately despite week_max.
	a.tick(61 * time.Second)
	ra, au := a.roundAuditRow(roundID)
	if ra.id == 0 || au == nil {
		t.Fatalf("off-quota audit did not start under week_max: ra=%+v au=%+v step=%+v", ra, au, a.step())
	}

	// Finish the off-quota audit with 1 finding.
	a.endAudit(box, "done", "Missing bounds check")
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()

	// Must NOT freeze for 26h, type into the quota-paused session, or open an
	// unreviewed unarmed PR: defer cleanly with a follow-up task held until reset.
	if len(a.jobs) != 0 {
		t.Fatalf("prompted quota-paused autopilot session: jobs=%+v", a.jobs)
	}
	var roundState, followupKey string
	if err := a.s.db.R.QueryRow(`SELECT state, coalesce(json_extract(before_pr, '$.quota_followup'), '') FROM work_log WHERE id = ?`, roundID).Scan(&roundState, &followupKey); err != nil {
		t.Fatal(err)
	}
	if roundState != RoundSkipped || followupKey == "" {
		t.Fatalf("round = (%q, followup=%q), want RoundSkipped with follow-up task", roundState, followupKey)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d pull requests for unfixed/unreviewed code under long quota pause, want 0", len(created))
	}
	fu, err := a.s.GetIssue(a.ctx, a.admin, followupKey)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fu.Description, "wp-auto-weekmax") || !strings.Contains(fu.Description, "Head commit: `"+short(shippedHead)+"`") || !strings.Contains(fu.Description, fmt.Sprintf("#%d", ra.id)) {
		t.Fatalf("follow-up task description missing pushed branch or completed audit #%d: %q", ra.id, fu.Description)
	}
	// Held until the weekly limit clears (its ramp crossing, at most the
	// reset 3 days out), not briefly (review c10346).
	if fu.Hold == nil || fu.Hold.Until == nil || fu.Hold.Until.Before(now.Add(24*time.Hour)) || fu.Hold.Until.After(now.Add(3*24*time.Hour)) {
		t.Fatalf("follow-up task %s hold = %+v, want held until the weekly limit clears (between %v and %v)", followupKey, fu.Hold, now.Add(24*time.Hour), now.Add(3*24*time.Hour))
	}
}

// A deferral on a long quota pause that can't be written leaves the round
// pending, and nothing ships around it: the step waits and tries again, and
// defers cleanly with a follow-up task (and no PR) once the write goes through.
func TestQuotaReleaseThatFailsToWriteDoesNotShip(t *testing.T) {
	a, box, g := firstEnv(t)
	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Release write fails", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-release-fails"; in.Title = task.Title }); err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, %v", res, err)
	}
	a.stopWith("Waiting for review.")
	roundID := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	a.exec2(`CREATE TRIGGER no_release BEFORE UPDATE OF state ON work_log WHEN NEW.state IN ('failed', 'skipped') BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	a.endAudit(box, "done", "Missing bounds check")
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundPending {
		t.Fatalf("round state = %q after a failed deferral, want it still pending", state)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("a pull request opened around a round still pending: created=%d", len(created))
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp != nil && bp.FixJobID != 0 {
		t.Fatalf("fixer dispatched before release write succeeded: before_pr=%+v", bp)
	}
	if st := a.step(); st.state != StepWaiting {
		t.Fatalf("step = %+v after a failed deferral, want it waiting to try again", st)
	}

	a.exec2(`DROP TRIGGER no_release`)
	a.tick(autopilotRetry + time.Second)
	a.s.Wait()
	var followupKey string
	if err := a.s.db.R.QueryRow(`SELECT state, coalesce(json_extract(before_pr, '$.quota_followup'), '') FROM work_log WHERE id = ?`, roundID).Scan(&state, &followupKey); err != nil {
		t.Fatal(err)
	}
	if state != RoundSkipped || followupKey == "" {
		t.Fatalf("round = (%q, followup=%q) once the write goes through, want skipped with follow-up task", state, followupKey)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened on quota deferral: created=%d, want 0", len(created))
	}
}

// sameRepoForge says a pull request it opens comes from its own repository,
// which Merge automatically needs to know before it arms one.
type sameRepoForge struct{ *shipForge }

func (g sameRepoForge) CreatePR(ctx context.Context, f *Forge, repo string, in NewPR) (*ForgePR, error) {
	fp, err := g.shipForge.CreatePR(ctx, f, repo, in)
	if fp != nil {
		fp.HeadRepo = repo
	}
	return fp, err
}

// A held round deferred for a long quota pause never opens an unreviewed PR
// (even with Merge automatically enabled on the repo), and files a held
// follow-up task instead (WP-2393).
func TestQuotaReleasedPullRequestIsNeverArmedByMergeAutomatically(t *testing.T) {
	a, box, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.heads["wp-released-automerge"] = shippedHead
	a.s.Forges = sameRepoForge{g}
	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Released with Merge automatically", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-released-automerge"; in.Title = task.Title }); err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, %v", res, err)
	}
	a.stopWith("Waiting for review.")
	a.tick(61 * time.Second)
	a.endAudit(box, "done", "Missing bounds check")
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d pull requests on quota-deferred round, want 0", len(created))
	}
	var arms int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'pr.arm'`).Scan(&arms); err != nil {
		t.Fatal(err)
	}
	if arms != 0 {
		t.Fatalf("an unreviewed deferral was armed %d times", arms)
	}
	var followupKey string
	if err := a.s.db.R.QueryRow(`SELECT coalesce(json_extract(before_pr, '$.quota_followup'), '') FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&followupKey); err != nil || followupKey == "" {
		t.Fatalf("expected follow-up task key recorded on deferred round, got %q err=%v", followupKey, err)
	}
}

// A retry of an unreviewed release finds its pull request already recorded,
// without the decline the first open meant to give it (it failed, or the
// process stopped): the retry declines it, so Merge automatically can't arm
// it later (c9796, WP-1908).
func TestUnreviewedReleaseRetryOntoARecordedPullRequestIsDeclined(t *testing.T) {
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.heads["wp-retry-unarmed"] = shippedHead
	a.s.Forges = sameRepoForge{g}
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Retried release", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipSkip, func(in *OpenPRInput) { in.Head = "wp-retry-unarmed"; in.Title = task.Title; in.Reason = "first open" })
	if err != nil || res.Pull == nil {
		t.Fatalf("OpenPullRequest = %+v, %v", res, err)
	}
	// As if the first open recorded the pull request and stopped there.
	a.exec2(`UPDATE pull_requests SET armed_at = NULL, armed_by = NULL, armed_agent = '', arm_declined = 0 WHERE id = ?`, res.Pull.ID)
	again, err := a.s.OpenPullRequest(a.ctx, a.admin, OpenPRInput{Project: a.p.Key, Head: "wp-retry-unarmed", Title: task.Title,
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "a usage limit held the session", noSweep: true, byWaypoint: true})
	if err != nil || again.Pull == nil || again.Pull.ID != res.Pull.ID {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	var declined int
	if err := a.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&declined); err != nil {
		t.Fatal(err)
	}
	if declined != 1 || a.s.autoArm(a.ctx, res.Pull.ID) {
		t.Fatalf("arm_declined = %d after the retry; Merge automatically may arm the unreviewed release", declined)
	}
}

// A person's own session out of five-hour quota for a few minutes is not
// released just because a week reserve ceiling, which never blocks it, lasts
// longer.
func TestBriefExhaustionUnderALongerReserveCeilingIsNotReleased(t *testing.T) {
	a, _, g := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Enabled: ptrOf(false),
		Merge:   true,
		Limits:  AutopilotLimits{Review: ptrOf(true), ReviewModel: ptrOf(ReviewModelSession)},
	}); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow()
	for _, q := range []struct {
		span  string
		pct   float64
		reset time.Duration
	}{{"five_hour", 100, 10 * time.Minute}, {"seven_day", 92, 3 * 24 * time.Hour}} {
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, q.span, q.pct, now.Add(q.reset).UnixMilli(), "box")
	}
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Brief exhaustion", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-brief"; in.Title = task.Title })
	if err != nil {
		t.Fatal(err)
	}
	if created, _, _, _ := g.snapshot(); res.Held == "" || len(created) != 0 {
		t.Fatalf("a 10 minute exhaustion skipped the review: res=%+v created=%d", res, len(created))
	}
}

// Interactive session whose quota is literally 100% exhausted (reset >30m away)
// still gets an off-quota audit, and if findings exist, opens the PR carrying
// findings instead of stalling wp ship for 90 minutes.
func TestExhaustedInteractiveSessionReleasesOnLongQuotaPause(t *testing.T) {
	a, _, g := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Enabled: ptrOf(false),
		Merge:   true,
		Limits:  AutopilotLimits{Review: ptrOf(true)},
	}); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 100.0, now.Add(3*24*time.Hour).UnixMilli(), "laptop")

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr_100", "laptop", "antigravity", "/work/app")
	ag.Session = sid
	a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Exhausted interactive ship", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-ag-100", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, %v", res, err)
	}

	a.tick(time.Second)
	var auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
		t.Fatalf("off-quota audit not queued at 100%%: %v", err)
	}
	a.exec2(`UPDATE code_audits SET status = 'done', model = 'claude/sonnet', summary = 'Found 1 bug', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID)
	a.exec2(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Leaked descriptor', 'internal/core/io.go', 12, 'high', 'Never closed.')`, auditID)

	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("expected 0 PRs opened when 100%% exhausted session has unfixed findings: created=%d", len(created))
	}
	news, err := a.s.AwaitShipNews(a.ctx, ag, "antigravity-thr_100", "laptop", task.Key, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if news.Outcome != ShipNewsEnded || news.Pull != nil || !strings.Contains(news.Text, "wp-ag-100") {
		t.Fatalf("AwaitShipNews = %+v, want ShipNewsEnded with no PR and pushed branch named", news)
	}
}

// When review_model=session and a quota limit blocks the session for >30m,
// wp ship NEVER opens an unreviewed unarmed PR (WP-2393): if a competent
// non-Claude model is available it holds and routes the review there first;
// otherwise it keeps the branch pushed and files an idempotent follow-up task
// held until quota resets.
func TestSessionOnlyReviewSkipsImmediatelyOnLongQuotaPause(t *testing.T) {
	a, _, g := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Enabled: ptrOf(true),
		Merge:   true,
		Limits:  AutopilotLimits{Review: ptrOf(true), ReviewModel: ptrOf(ReviewModelSession)},
	}); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Session-only under week_max", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-session-only"; in.Title = task.Title })
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("expected held review routing to competent non-Claude model (no unreviewed PR), got res=%+v", res)
	}
	if !strings.Contains(res.Notice, "competent non-Claude model") {
		t.Fatalf("notice = %q, want off-Claude routing notice", res.Notice)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d unreviewed pull requests, want 0", len(created))
	}
	// The held round's review actually goes to an off-Claude model: the step
	// starts an audit for it with no Claude model, rather than waiting on the
	// blocked session (review c10344).
	a.stopWith("Waiting for review.")
	roundID := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	if ra, au := a.roundAuditRow(roundID); ra.id == 0 || au == nil {
		t.Fatalf("no off-Claude audit started for session-only round %d under a long quota pause: ra=%+v step=%+v", roundID, ra, a.step())
	} else if slices.ContainsFunc(au.Models, onClaude) {
		t.Fatalf("session-only round %d audit models = %v, want no Claude model", roundID, au.Models)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d unreviewed pull requests after routing, want 0", len(created))
	}

	// Once quota drops back under the limit, a subsequent ship on a new branch
	// for the task is still held for review normally.
	a.setClock(now.Add(2 * time.Hour))
	a.exec2(`UPDATE runners SET last_seen_at = ?`, a.clockNow().UnixMilli())
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolClaude,
		Session:  "s-recover",
		SevenDay: &QuotaWindow{Percent: 20, ResetsAt: now.Add(7 * 24 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	task2 := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Session-only after recovery", Agent: "claude"})
	a.take(task2.Key, SessionHint{})
	res2, err := a.ship(task2.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-session-only-2"; in.Title = task2.Title })
	if err != nil {
		t.Fatal(err)
	}
	if res2.Held == "" || res2.Pull != nil {
		t.Fatalf("after quota cleared, expected ship to hold for review, got res=%+v", res2)
	}
}

// quotaPaused computes the exact time a limit clears (ramp crossing, reset, or
// even-pace catch-up) instead of polling every 15 minutes, and RecordQuota
// wakes paused steps immediately when a lower reading arrives.
func TestQuotaPausedExactClearTimeAndRecordQuotaWake(t *testing.T) {
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	lim := waypointAutopilotDefaults() // week_max=90, five_hour_max=90, week_ahead=15, week_end_hours=12

	// week_max at 95% with reset 72h away: ramp starts at +60h (12h before
	// reset), reaches 95% halfway through the 12h ramp (+66h) + 1m margin.
	reset := now.Add(72 * time.Hour)
	m := &AutopilotMeter{
		WeekPercent:  ptrOf(95.0),
		WeekEven:     ptrOf(57.0),
		WeekResetsAt: ptrOf(reset),
	}
	why, recheck := quotaPaused(m, lim, now)
	if pauseReason(why) != PauseWeekMax {
		t.Fatalf("why = %q, want week_max", why)
	}
	want := now.Add(66*time.Hour + time.Minute)
	if recheck.Sub(want).Abs() > time.Second {
		t.Fatalf("week_max recheck = %v, want %v (exact ramp crossing, not 15m poll)", recheck, want)
	}

	// week_max at 100% cannot be cleared by ramp: schedules for reset + 1m.
	m.WeekPercent = ptrOf(100.0)
	_, recheck100 := quotaPaused(m, lim, now)
	if recheck100 != reset.Add(time.Minute) {
		t.Fatalf("100%% week_max recheck = %v, want %v", recheck100, reset.Add(time.Minute))
	}

	// five_hour at 95% with 5h reset in 2h: schedules for 5h reset + 1m (not 15m).
	fiveReset := now.Add(2 * time.Hour)
	m5 := &AutopilotMeter{
		FiveHour:     ptrOf(95.0),
		FiveResetsAt: ptrOf(fiveReset),
		WeekResetsAt: ptrOf(reset),
	}
	why5, recheck5 := quotaPaused(m5, lim, now)
	if pauseReason(why5) != PauseFiveHour || recheck5 != fiveReset.Add(time.Minute) {
		t.Fatalf("five_hour = (%q, %v), want (%s, %v)", why5, recheck5, PauseFiveHour, fiveReset.Add(time.Minute))
	}

	// RecordQuota wakes a step waiting on week_max when a fresh lower reading arrives.
	a := reviewAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Wake test", Agent: "claude"})
	a.linkPR(first.ID, 7, "aaa")
	a.finish(first.Key)
	cur := a.clockNow()
	farReset := cur.Add(72 * time.Hour)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, cur.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, farReset.UnixMilli(), "box")
	a.stopWith("Done.")
	// Put a waiting step paused on week_max with due_at days away.
	farDue := cur.Add(50 * time.Hour).UnixMilli()
	a.exec2(`UPDATE autopilot_steps SET state = ?, reason = ?, detail = 'paused: week_max', due_at = ? WHERE id = ?`,
		StepWaiting, PauseWeekMax, farDue, a.step().id)

	// Fresh quota reading drops to 10% (early reset): RecordQuota must pull due_at to now.
	a.setClock(cur.Add(2 * time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolClaude,
		Session:  "s-wake",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: cur.Add(7 * 24 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	if st := a.step(); st.dueAt > a.clockNow().UnixMilli() {
		t.Fatalf("RecordQuota did not wake week_max step: due_at=%d now=%d", st.dueAt, a.clockNow().UnixMilli())
	}
}

// Reproduces the production bug where reviewerFault passed an actively running
// Claude reviewer job (queued 55m, running 10m) into auditQueueFault and killed
// it at 1 hour as "still between attempts 1 hour after the last one".
func TestReviewerFaultDoesNotKillActivelyRunningClaudeAudit(t *testing.T) {
	a, _, _ := firstEnv(t)
	now := a.clockNow()
	created := now.Add(-65 * time.Minute)
	started := now.Add(-10 * time.Minute)

	var forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM forges ORDER BY id LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	jobRes, err := a.s.db.W.Exec(`INSERT INTO runner_jobs(kind, owner_id, state, input, timeout, created_at, started_at)
		VALUES (?, ?, 'running', '{}', 2700, ?, ?)`, JobAudit, a.admin.User.ID, created.UnixMilli(), started.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jobRes.LastInsertId()
	audRes, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, models, job_id, purpose, owner_id, created_at)
		VALUES (?, ?, 'acme/app', 'branch', 'feat', ?, '[{"cli":"claude","model":"sonnet"}]', ?, ?, ?, ?)`,
		a.p.ID, forgeID, AuditRunning, jobID, AuditReview, a.admin.User.ID, created.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	auditID, _ := audRes.LastInsertId()

	rv, err := a.s.auditRow(a.ctx, auditID)
	if err != nil {
		t.Fatal(err)
	}
	fault, err := a.s.reviewerFault(a.ctx, rv, created.UnixMilli(), now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if fault != "" {
		t.Fatalf("reviewerFault killed an actively running Claude review (running only 10m): %q", fault)
	}

	// Once running longer than reviewAuditWait, reviewerFault must time it out.
	tooLong := started.Add(reviewAuditWait + time.Minute)
	fault, err = a.s.reviewerFault(a.ctx, rv, created.UnixMilli(), tooLong.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fault, "took longer than") {
		t.Fatalf("reviewerFault after reviewAuditWait = %q, want timeout", fault)
	}
}

// High-stakes review round when Claude Code's quota pool is paused on week_max:
// when the high-stakes audit fails, Waypoint falls back to an off-Claude
// OpenLLMs audit at reviewFloorBar instead of spawning a Claude Sonnet review.
func TestClaudeReviewerQuotaFallbackToOffClaudeFloorBar(t *testing.T) {
	a, box := auditAPEnv(t)
	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High stakes auth change", Agent: "claude", Priority: "urgent"})
	a.finish(task.Key)
	a.grokPR(task.ID, 7, "aaa")
	a.stopWith("Shipped as #7.")
	roundID := a.step().reviewID.Int64
	a.exec2(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, a.session)
	a.exec2(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
		VALUES (?, ?, ?, 'acme/app', 'aaa', 'floor:sensitive_path', 'review', '{"files":1,"added":40,"sensitive":["internal/auth/login.go"]}', 0)`,
		roundID, task.ID, a.p.ID)

	a.tick(61 * time.Second)
	ra, au := a.roundAuditRow(roundID)
	if ra.id == 0 || au == nil || au.Weakest != trustedAuditBar {
		t.Fatalf("primary high-stakes audit = %+v (ra=%+v), want weakest=%q", au, ra, trustedAuditBar)
	}
	// Fail the primary audit at trustedAuditBar.
	a.endAudit(box, "failed")
	a.tick(time.Second)

	// Must NOT have started a Claude Code reviewer (:sonnet), and MUST have
	// started the off-Claude fallback (:other) at reviewFloorBar.
	var sonnetCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":sonnet").Scan(&sonnetCount); err != nil {
		t.Fatal(err)
	}
	if sonnetCount != 0 {
		t.Fatalf("spawned %d Claude reviewer audits while Claude quota was paused on week_max", sonnetCount)
	}
	var otherWeakest string
	if err := a.s.db.R.QueryRow(`SELECT weakest FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":other").Scan(&otherWeakest); err != nil {
		t.Fatalf("expected off-Claude :other audit at floor bar: %v", err)
	}
	if otherWeakest != reviewFloorBar {
		t.Fatalf(":other audit weakest = %q, want %q", otherWeakest, reviewFloorBar)
	}
}

// A round already in RoundRunning (findings already delivered) must NEVER be
// overwritten into StepWaiting(week_max) when quota crosses week_max.
func TestRunningRoundNeverPausedByWeekMax(t *testing.T) {
	a, _, _, _, _, roundID, _ := cliPolledRunningEnv(t, "wp-running-weekmax", true)
	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "laptop")
	a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = (SELECT session_id FROM work_log WHERE id = ?)`, roundID)

	a.tick(reviewAuditRecheck + time.Second)
	var state, reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM autopilot_steps WHERE review_id = ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if reason == PauseWeekMax {
		t.Fatalf("RoundRunning step was overwritten to week_max: state=%q reason=%q", state, reason)
	}
}

// reviewStage reports quota-paused steps as "paused" (not "waiting" with a
// ticking blue progress clock).
func TestReviewStagePaused(t *testing.T) {
	for _, reason := range []string{PauseWeekMax, PauseFiveHour, PauseHourly, PauseGuard, PauseWeek} {
		stage, label, detail := reviewStage(RoundPending, "", StepWaiting, reason, "paused: quota", "", "")
		if stage != "paused" || label != "Review paused" || detail != "paused: quota" {
			t.Errorf("reason=%s: got (%q, %q, %q), want (paused, Review paused, paused: quota)", reason, stage, label, detail)
		}
	}
}

// Regression tests for adversarial review findings:
//  1. Slow high-stakes audit past 1h patience while Claude quota is paused starts
//     the off-Claude :other floor-bar audit and WAITS on it (never abandons at 0ms).
//  2. Post-PR rounds under long quota pauses stay paused rather than being failed.
//  3. Five-hour 92% + weekly 100% still surfaces 100% exhaustion for interactive sessions.
//  4. Named claude/* audit model is not launched while Claude quota is paused >30m.
//  5. pauseStep sleeps until the window reset / ramp crossing without expiring
//     active-window readings into fail-open at quota.Fresh.
//  6. SessionWorking Claude session releases held PR on >30m quota block once audit finishes.
//  7. wakeQuotaPausedSteps handles NULL session_id and wakes interactive 100%->95% drops.
func TestQuotaGracefulAdversarialRegressions(t *testing.T) {
	t.Run("slow high-stakes past patience waits on off-Claude floor audit", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Slow high stakes", Agent: "claude", Priority: "urgent"})
		a.finish(task.Key)
		a.grokPR(task.ID, 7, "aaa")
		a.stopWith("Shipped as #7.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, a.session)
		a.exec2(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
			VALUES (?, ?, ?, 'acme/app', 'aaa', 'floor:sensitive_path', 'review', '{"files":1,"added":40,"sensitive":["internal/auth/login.go"]}', 0)`,
			roundID, task.ID, a.p.ID)

		a.tick(61 * time.Second)
		firstRA, _ := a.roundAuditRow(roundID)
		if firstRA.id == 0 {
			t.Fatal("primary audit did not start")
		}
		// Advance past 1h patience while primary audit is still running (keep quota sample fresh).
		a.setClock(a.clockNow().Add(reviewAuditPatience + time.Minute))
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, a.clockNow().UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
		a.tick(time.Second)

		secondRA, au := a.roundAuditRow(roundID)
		if secondRA.id == firstRA.id || au == nil || au.Weakest != reviewFloorBar {
			t.Fatalf("expected off-Claude :other audit at floor bar, got ra=%+v au=%+v", secondRA, au)
		}
		if secondRA.note != "" {
			t.Fatalf("newly created :other audit was abandoned immediately with audit_note=%q", secondRA.note)
		}
		if st := a.step(); st.state != StepWaiting || st.reason != WaitAudit {
			t.Fatalf("step = %+v, want StepWaiting(WaitAudit) waiting for :other audit", st)
		}
		// With no route off Claude left, the :other audit keeps its full
		// patience, so the wait promises nothing sooner (c9658).
		if d := a.step().detail; strings.Contains(d, "or sooner") {
			t.Fatalf("step detail = %q, promises a fallback before patience that can't come", d)
		}
	})

	t.Run("an off-Claude audit that can't be asked for leaves the running audit, not the reviewer", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Slow high stakes, nothing to swap in", Agent: "claude", Priority: "urgent"})
		a.finish(task.Key)
		a.grokPR(task.ID, 7, "aaa")
		a.stopWith("Shipped as #7.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, a.session)
		a.exec2(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
			VALUES (?, ?, ?, 'acme/app', 'aaa', 'floor:sensitive_path', 'review', '{"files":1,"added":40,"sensitive":["internal/auth/login.go"]}', 0)`,
			roundID, task.ID, a.p.ID)
		a.tick(61 * time.Second)
		firstRA, _ := a.roundAuditRow(roundID)
		if firstRA.id == 0 {
			t.Fatal("primary audit did not start")
		}
		// Recent audits like it all failed, so it likely won't land in time,
		// well before its patience; and the :other audit can't be asked for,
		// the round having no open pull request left to audit.
		for i := 0; i < reviewerMinRuns+2; i++ {
			at := a.clockNow().Add(-time.Duration(i+2) * time.Hour)
			a.exec2(`INSERT INTO runner_jobs(kind, owner_id, state, input, timeout, cli, created_at, started_at, finished_at)
				VALUES (?, ?, 'failed', '{}', 2700, ?, ?, ?, ?)`, JobAudit, a.admin.User.ID, GatewayCLI, at.UnixMilli(), at.UnixMilli(), at.Add(time.Minute).UnixMilli())
		}
		a.exec2(`UPDATE pull_requests SET state = 'closed' WHERE number = 7`)
		a.tick(5 * time.Minute)

		ra, _ := a.roundAuditRow(roundID)
		if ra.id != firstRA.id || ra.note != "" || ra.alt != "" {
			t.Fatalf("round = %+v, want it still on its running audit #%d with no note", ra, firstRA.id)
		}
		var reviewers int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":sonnet").Scan(&reviewers); err != nil {
			t.Fatal(err)
		}
		if reviewers != 0 {
			t.Fatalf("a Claude reviewer started beside the running audit under the pause (%d)", reviewers)
		}
	})

	t.Run("post-PR round stays paused under long week_max instead of failing", func(t *testing.T) {
		a, box := auditAPEnv(t)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Post-PR review", Agent: "claude"})
		a.finish(task.Key)
		a.grokPR(task.ID, 7, "aaa")
		a.stopWith("Shipped as #7.")
		roundID := a.step().reviewID.Int64

		a.tick(61 * time.Second)
		a.endAudit(box, "done", "Missing check")
		a.tick(reviewAuditRecheck + time.Second)

		if r := a.round(roundID); r.state != RoundPending {
			t.Fatalf("post-PR round state = %q, want RoundPending (must not discard post-PR review)", r.state)
		}
		st := a.step()
		if st.state != StepWaiting || st.reason != PauseWeekMax {
			t.Fatalf("step = %+v, want StepWaiting(week_max)", st)
		}
		// Active-window readings do not expire into fail-open at 6h: due_at
		// schedules for the ramp crossing (not 6h staleness), and RecordQuota
		// wakes it immediately if a fresh lower reading arrives.
		minWake := now.Add(6 * time.Hour).UnixMilli()
		if st.dueAt <= minWake {
			t.Fatalf("pauseStep due_at=%d prematurely capped at 6h staleness %d", st.dueAt, minWake)
		}
	})

	t.Run("five-hour 92% does not mask 100% weekly exhaustion", func(t *testing.T) {
		now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
		lim := waypointAutopilotDefaults()
		m := &AutopilotMeter{
			FiveHour:     ptrOf(92.0),
			FiveResetsAt: ptrOf(now.Add(20 * time.Minute)),
			WeekPercent:  ptrOf(100.0),
			WeekEven:     ptrOf(57.0),
			WeekResetsAt: ptrOf(now.Add(72 * time.Hour)),
		}
		why, recheck := quotaPaused(m, lim, now)
		if pauseReason(why) != PauseWeekMax {
			t.Fatalf("why = %q, want PauseWeekMax for 100%% week", why)
		}
		if recheck.Sub(now) <= maxReviewQuotaWait {
			t.Fatalf("recheck = %v, want >30m (weekly reset), not 20m five-hour reset", recheck)
		}
		if !quotaExhausted(m, why) {
			t.Fatalf("quotaExhausted = false for 100%% week")
		}
	})

	t.Run("named claude model is blocked when Claude quota is paused >30m", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Merge:  true,
			Limits: AutopilotLimits{Review: ptrOf(true), ReviewModel: ptrOf("claude/opus")},
		}); err != nil {
			t.Fatal(err)
		}
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 100.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Named claude audit", Agent: "claude"})
		a.finish(task.Key)
		a.grokPR(task.ID, 7, "aaa")
		a.stopWith("Shipped as #7.")
		a.tick(61 * time.Second)
		var claudeAudits int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE models LIKE '%claude%'`).Scan(&claudeAudits); err != nil {
			t.Fatal(err)
		}
		if claudeAudits != 0 {
			t.Fatalf("started %d claude/* audits while Claude quota was 100%% exhausted", claudeAudits)
		}
		// The named reviewer can't run, so the round's audit is the audits'
		// own models off Claude, not the session reviewing its own work.
		var models string
		if err := a.s.db.R.QueryRow(`SELECT coalesce(a.models, '') FROM work_log w JOIN code_audits a ON a.id = w.audit_id WHERE w.id = ?`,
			a.step().reviewID.Int64).Scan(&models); err != nil {
			t.Fatalf("the round has no audit off Claude: %v", err)
		}
		if models == "" || strings.Contains(models, "claude") {
			t.Fatalf("round audit models = %q, want the audits' own models off Claude", models)
		}
	})

	t.Run("SessionWorking Claude session waiting in wp ship defers on >30m quota block without opening PR", func(t *testing.T) {
		a, box, g := firstEnv(t)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Claude working wp ship", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-claude-working"; in.Title = task.Title })
		if err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		// Keep session SessionWorking (no Stop hook yet — simulating blocking wp ship).
		a.exec2(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, a.session)
		a.tick(time.Second)
		a.endAudit(box, "done", "Null check missing")
		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d unreviewed PRs while Claude session was SessionWorking in wp ship, want 0", len(created))
		}
		var followupKey string
		if err := a.s.db.R.QueryRow(`SELECT coalesce(json_extract(before_pr, '$.quota_followup'), '') FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&followupKey); err != nil || followupKey == "" {
			t.Fatalf("expected follow-up task filed on quota deferral, got %q err=%v", followupKey, err)
		}
	})

	t.Run("wakeQuotaPausedSteps handles NULL session_id and 100%->95% interactive drop", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		// The own-start step's pool is the project's autopilot model's: Claude,
		// the pool the reading below is for.
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true), Model: ptrOf("claude")},
		}); err != nil {
			t.Fatal(err)
		}
		cur := a.clockNow()
		farDue := cur.Add(5 * time.Hour).UnixMilli()
		// An own-start waiting step with NULL session_id, due after the week
		// resets: the fresh reading still holds it (95% over the 90% ceiling),
		// and reschedules it to when that reading goes stale, well before.
		// A row the wake fails to scan keeps its due_at (c9659).
		ownDue := cur.Add(7 * 24 * time.Hour).UnixMilli()
		ownStep := a.exec2(`INSERT INTO autopilot_steps(user_id, project_id, session_id, stop_at, state, reason, detail, due_at, created_at, updated_at)
			VALUES (?, ?, NULL, ?, ?, ?, 'paused: week_max', ?, ?, ?)`,
			a.admin.User.ID, a.p.ID, cur.UnixMilli(), StepWaiting, PauseWeekMax, ownDue, cur.UnixMilli(), cur.UnixMilli())
		// Also create an interactive held-review step paused at 100% week_max.
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Drop 100 to 95", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-drop95"; in.Title = task.Title })
		if err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		reviewStepID := a.step().id
		a.exec2(`UPDATE autopilot_steps SET state = ?, reason = ?, detail = 'paused: 100%', due_at = ? WHERE id = ?`,
			StepWaiting, PauseWeekMax, farDue, reviewStepID)

		// Fresh reading drops from 100% to 95% (still > 90% week_max, but < 100% so interactive review is now unblocked).
		a.setClock(cur.Add(2 * time.Minute))
		if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
			Machine:  "box",
			Pool:     QuotaPoolClaude,
			Session:  "s-drop95",
			SevenDay: &QuotaWindow{Percent: 95, ResetsAt: cur.Add(3 * 24 * time.Hour).UnixMilli()},
		}); err != nil {
			t.Fatal(err)
		}
		var due int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE id = ?`, reviewStepID).Scan(&due); err != nil {
			t.Fatal(err)
		}
		if due > a.clockNow().UnixMilli() {
			t.Fatalf("interactive review step did not wake on 100%%->95%% drop: due_at=%d now=%d", due, a.clockNow().UnixMilli())
		}
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE id = ?`, ownStep).Scan(&due); err != nil {
			t.Fatal(err)
		}
		if due >= ownDue || due <= a.clockNow().UnixMilli() {
			t.Fatalf("NULL-session step due_at = %d, want rescheduled before %d and after now %d", due, ownDue, a.clockNow().UnixMilli())
		}
	})

	t.Run("wake times a still-blocked person's review by its exhaustion, not a longer reserve ceiling", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true), Model: ptrOf("claude")},
		}); err != nil {
			t.Fatal(err)
		}
		cur := a.clockNow()
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Wake on the five hours", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-wake-five"; in.Title = task.Title }); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		stepID := a.step().id
		farDue := cur.Add(3 * 24 * time.Hour).UnixMilli()
		a.exec2(`UPDATE autopilot_steps SET state = ?, reason = ?, detail = 'paused: 100%', due_at = ? WHERE id = ?`,
			StepWaiting, PauseWeek, farDue, stepID)

		// The week is under exhaustion but over its 90% ceiling for days; the
		// five hours are exhausted for ten minutes, and only that blocks a
		// person's own session.
		a.setClock(cur.Add(time.Minute))
		if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
			Machine:  "box",
			Pool:     QuotaPoolClaude,
			Session:  "s-wake-five",
			FiveHour: &QuotaWindow{Percent: 100, ResetsAt: cur.Add(10 * time.Minute).UnixMilli()},
			SevenDay: &QuotaWindow{Percent: 92, ResetsAt: cur.Add(3 * 24 * time.Hour).UnixMilli()},
		}); err != nil {
			t.Fatal(err)
		}
		var due int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE id = ?`, stepID).Scan(&due); err != nil {
			t.Fatal(err)
		}
		if want := cur.Add(11 * time.Minute).UnixMilli(); due != want {
			t.Fatalf("due_at = %v, want %v (the five hours' reset and a minute)", time.UnixMilli(due).Sub(cur), time.UnixMilli(want).Sub(cur))
		}
	})

	// Under WP-2393, a session-only ship under a usage limit never opens an
	// unreviewed unarmed PR: when no competent non-Claude model can run, it
	// keeps the branch pushed and files an idempotent follow-up task held until
	// quota resets.
	t.Run("a session-only ship on a usage limit without off-Claude models defers with a follow-up task and no PR", func(t *testing.T) {
		a, _, g := firstEnv(t)
		// Keep autopilot review runner features so review_model=session is
		// eligible, while removing gateway/audit providers so no competent
		// non-Claude model is available.
		a.exec2(`DELETE FROM ai_providers`)
		a.exec2(`UPDATE runners SET features = '["autopilot","autopilot_review"]'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Merge:  true,
			Limits: AutopilotLimits{Review: ptrOf(true), ReviewModel: ptrOf(ReviewModelSession)},
		}); err != nil {
			t.Fatal(err)
		}
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 96.0, now.Add(2*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Ship past the limit", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-quota-skip"; in.Title = task.Title })
		if err != nil || res.Pull != nil || res.Held == "" || !strings.Contains(res.Held, "wp-quota-skip") {
			t.Fatalf("ship = %+v, %v (want held with no PR and pushed branch named)", res, err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d pull requests on quota-deferred ship, want 0", len(created))
		}
		var followupKey, shipStop string
		if err := a.s.db.R.QueryRow(`SELECT coalesce(json_extract(before_pr, '$.quota_followup'), ''), coalesce(json_extract(before_pr, '$.ship_stop'), '') FROM work_log
			WHERE kind = 'review' AND json_extract(before_pr, '$.branch') = 'wp-quota-skip' ORDER BY id DESC LIMIT 1`).Scan(&followupKey, &shipStop); err != nil {
			t.Fatal(err)
		}
		if followupKey == "" || !strings.Contains(shipStop, followupKey) {
			t.Fatalf("round recorded followup=%q ship_stop=%q, want follow-up task key", followupKey, shipStop)
		}
	})

	t.Run("newer quota_unreviewed round never hides an older standing AgainCap block", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		now := a.clockNow().UnixMilli()
		repo := "owner/repo"
		branch := "wp-cap-vs-quota"
		// Insert an older round decided AgainCap with 2 standing critical/high defects.
		r1, err := a.s.db.W.Exec(`INSERT INTO work_log(kind, state, before_pr, created_at, updated_at)
			VALUES ('review', 'done', ?, ?, ?)`,
			`{"repo":"owner/repo","branch":"wp-cap-vs-quota","cap_blocking":2}`, now, now)
		if err != nil {
			t.Fatal(err)
		}
		capRoundID, _ := r1.LastInsertId()
		a.exec2(`INSERT INTO review_again_decisions(round_id, arm, created_at) VALUES (?, ?, ?)`,
			capRoundID, AgainCap, now)

		// Insert a newer quota_unreviewed round on the same (repo, branch).
		a.exec2(`INSERT INTO work_log(kind, state, before_pr, created_at, updated_at)
			VALUES ('review', 'skipped', ?, ?, ?)`,
			`{"repo":"owner/repo","branch":"wp-cap-vs-quota","quota_unreviewed":"five_hour paused"}`, now+1000, now+1000)

		gotID, blk, why, err := a.s.branchUnarmedBlock(a.ctx, repo, branch, 0)
		if err != nil {
			t.Fatal(err)
		}
		if gotID != capRoundID || blk != 2 || !strings.Contains(why, "failsafe cap") {
			t.Fatalf("branchUnarmedBlock = (%d, %d, %q), want cap round %d with blocking=2", gotID, blk, why, capRoundID)
		}
	})

	// A verifying audit of the PR answers only an unchecked post-fix commit
	// (WP-2274), so a quota_unreviewed round, which holds nothing, queues none.
	t.Run("quota_unreviewed holds nothing and asks for no verifying post-fix audit", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		now := a.clockNow().UnixMilli()
		a.exec2(`INSERT INTO work_log(kind, state, before_pr, created_at, updated_at) VALUES ('review', 'failed', ?, ?, ?)`,
			`{"repo":"owner/repo","branch":"b","quota_unreviewed":"week paused"}`, now, now)
		pr := &PullRequest{Repo: "owner/repo", HeadRef: "b", HeadSHA: "abc1234"}
		if got, _, why, err := a.s.branchUnarmedBlock(a.ctx, pr.Repo, pr.HeadRef, pr.ID); err != nil || got != 0 || why != "" {
			t.Fatalf("branchUnarmedBlock = (%d, %q, %v), want nothing holding the branch", got, why, err)
		}
		if needed, _, err := a.s.uncheckedPostCheckNeedsAudit(a.ctx, pr); err != nil || needed {
			t.Fatalf("uncheckedPostCheckNeedsAudit = (%v, %v), want false", needed, err)
		}
	})

	t.Run("a five-hour window at 100% does not hide a longer week ceiling", func(t *testing.T) {
		now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
		m := &AutopilotMeter{
			FiveHour:     ptrOf(100.0),
			FiveResetsAt: ptrOf(now.Add(10 * time.Minute)),
			WeekPercent:  ptrOf(95.0),
			WeekEven:     ptrOf(57.0),
			WeekResetsAt: ptrOf(now.Add(72 * time.Hour)),
		}
		why, recheck := quotaPaused(m, waypointAutopilotDefaults(), now)
		if pauseReason(why) != PauseWeekMax || recheck.Sub(now) <= maxReviewQuotaWait {
			t.Fatalf("quotaPaused = (%q, %v), want the week ceiling", why, recheck)
		}
		if !quotaExhausted(m, why) {
			t.Fatal("quotaExhausted = false with the five-hour window at 100%")
		}
	})

	// Active-window readings do not expire into fail-open at quota.Fresh, so
	// pauseStep waits until the window reset / ramp crossing (or a fresh
	// RecordQuota wake) rather than capping sleep at 6h.
	t.Run("active-window pauses wait past quota.Fresh until reset", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		now := a.clockNow()
		weekReset := now.Add(48 * time.Hour)
		m := &AutopilotMeter{
			WeekPercent:  ptrOf(95.0),
			WeekEven:     ptrOf(50.0),
			WeekResetsAt: ptrOf(weekReset),
			QuotaSampled: ptrOf(now.Add(-5*time.Hour - 30*time.Minute)),
		}
		lim := waypointAutopilotDefaults()
		why, recheck := autopilotPaused(m, lim, now)
		if why == "" {
			t.Fatal("expected quota pause")
		}
		st := &stepRow{id: 1, userID: a.admin.User.ID, projectID: a.p.ID, createdAt: now.UnixMilli()}
		stepID := a.exec2(`INSERT INTO autopilot_steps(user_id, project_id, stop_at, state, due_at, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, a.p.ID, now.UnixMilli(), StepDue, now.UnixMilli(), now.UnixMilli(), now.UnixMilli())
		st.id = stepID
		if err := a.s.pauseStep(a.ctx, st, m, why, recheck); err != nil {
			t.Fatal(err)
		}
		var dueAt int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE id = ?`, stepID).Scan(&dueAt); err != nil {
			t.Fatal(err)
		}
		if dueAt <= now.Add(time.Hour).UnixMilli() {
			t.Fatalf("pauseStep capped due_at at stale sample expiry (%v), want wait past quota.Fresh toward ramp/reset", msTime(dueAt))
		}
	})

	t.Run("a five-hour ceiling does not hide a longer week ceiling", func(t *testing.T) {
		now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
		m := &AutopilotMeter{
			FiveHour:     ptrOf(92.0),
			FiveResetsAt: ptrOf(now.Add(10 * time.Minute)),
			WeekPercent:  ptrOf(95.0),
			WeekEven:     ptrOf(57.0),
			WeekResetsAt: ptrOf(now.Add(72 * time.Hour)),
		}
		why, recheck := quotaPaused(m, waypointAutopilotDefaults(), now)
		if pauseReason(why) != PauseWeekMax || recheck.Sub(now) <= maxReviewQuotaWait {
			t.Fatalf("quotaPaused = (%q, %v), want the week ceiling", why, recheck)
		}
	})

	t.Run("a named claude reviewer still runs under a reserve ceiling with autopilot off", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true), ReviewModel: ptrOf("claude/opus")},
		}); err != nil {
			t.Fatal(err)
		}
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 95.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Named under reserve", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.tick(time.Second)
		var n int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE models LIKE '%claude%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("claude audits = %d, want the named reviewer", n)
		}
		// Past its patience the named reviewer stays the round's audit: it
		// is not swapped for an off-Claude :other audit (audit #4040.2), and
		// no Claude reviewer starts beside it on the paused pool either
		// (audit #4060.1): it is waited for, to reviewAuditWait.
		roundAudit := func(id int64) (aid int64, alt string) {
			t.Helper()
			if err := a.s.db.R.QueryRow(`SELECT coalesce(audit_id, 0), audit_alt FROM work_log WHERE id = ?`, id).Scan(&aid, &alt); err != nil {
				t.Fatal(err)
			}
			return aid, alt
		}
		rid := a.step().reviewID.Int64
		named, _ := roundAudit(rid)
		if named == 0 {
			t.Fatal("the round has no audit")
		}
		a.tick(reviewAuditPatience + time.Minute)
		aid, alt := roundAudit(rid)
		var others int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key = ?`,
			fmt.Sprintf(reviewOtherAuditKey, rid)).Scan(&others); err != nil {
			t.Fatal(err)
		}
		if aid != named || others != 0 || alt != "" {
			t.Fatalf("round audit = %d (alt %q), %d :other audits; want the named reviewer #%d kept", aid, alt, others, named)
		}
		var reviewers int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key = ?`,
			fmt.Sprintf(reviewerAuditKey, rid)).Scan(&reviewers); err != nil {
			t.Fatal(err)
		}
		if reviewers != 0 {
			t.Fatalf("%d Claude reviewers started beside the named reviewer under the pause, want none", reviewers)
		}
		if d := a.step().detail; !strings.Contains(d, "the reviewer named for the project") || !strings.Contains(d, "no Claude review starts beside it") {
			t.Fatalf("step detail = %q, want it waiting on the named reviewer", d)
		}
	})

	t.Run("an overdue round deferred on a usage limit files a follow-up task and opens no PR", func(t *testing.T) {
		a, _, g := firstEnv(t)
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Overdue on quota", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-overdue" }); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.setClock(a.clockNow().Add(heldScreenWait + time.Minute))
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 100.0, now.Add(3*24*time.Hour).UnixMilli(), "box")
		st := a.step()
		review, err := roundByID(a.ctx, a.s.db.R, st.reviewID.Int64)
		if err != nil {
			t.Fatal(err)
		}
		if over, err := a.s.roundOverdue(a.ctx, st, review, now.UnixMilli()); err != nil || !over {
			t.Fatalf("roundOverdue = %v, %v", over, err)
		}
		var state, followupKey, shipStop string
		if err := a.s.db.R.QueryRow(`SELECT state, coalesce(json_extract(before_pr, '$.quota_followup'), ''), coalesce(json_extract(before_pr, '$.ship_stop'), '') FROM work_log WHERE id = ?`, review.id).Scan(&state, &followupKey, &shipStop); err != nil {
			t.Fatal(err)
		}
		if state != RoundSkipped || followupKey == "" || shipStop == "" {
			t.Fatalf("round = (%s, followup=%q, ship_stop=%q); want skipped with follow-up task and ship_stop", state, followupKey, shipStop)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs on overdue quota deferral, want 0", len(created))
		}
		if got, _, why, err := a.s.branchUnarmedBlock(a.ctx, "acme/app", "wp-overdue", 0); err != nil || got != 0 || why != "" {
			t.Fatalf("branchUnarmedBlock = (%d, %q, %v), want nothing holding the branch", got, why, err)
		}
	})
}

// The Claude quota gate is one rule for every place a round picks a model
// (claudeGate): off Claude first, Claude the last resort of the round's own
// audits under a pause that isn't hard, and never beside them (c9606).
func TestClaudeGateOneRule(t *testing.T) {
	claude := AgentModel{CLI: "claude", Model: "opus"}
	off := AgentModel{CLI: GatewayCLI, Model: "audit"}
	names := func(c []AgentModel) string { return strings.Join(auditModelNames(c), ",") }
	for _, c := range []struct {
		name        string
		gate        claudeGate
		chain       []AgentModel
		want        string
		ok          bool
		besideWants string
	}{
		{"no pause keeps the chain", claudeGate{}, []AgentModel{claude, off}, names([]AgentModel{claude, off}), true, names([]AgentModel{claude, off})},
		{"a pause goes off Claude first", claudeGate{why: "week"}, []AgentModel{claude, off}, names([]AgentModel{off}), true, names([]AgentModel{off})},
		{"a soft pause keeps Claude as the last resort", claudeGate{why: "week"}, []AgentModel{claude}, names([]AgentModel{claude}), true, ""},
		{"a hard pause refuses Claude", claudeGate{why: "week", hard: true}, []AgentModel{claude}, "", false, ""},
		{"a hard pause still runs off Claude", claudeGate{why: "week", hard: true}, []AgentModel{claude, off}, names([]AgentModel{off}), true, names([]AgentModel{off})},
	} {
		got, ok := c.gate.chain(c.chain)
		if ok != c.ok || ok && names(got) != c.want {
			t.Errorf("%s: chain = %q, %v; want %q, %v", c.name, names(got), ok, c.want, c.ok)
		}
		if b := names(c.gate.beside(c.chain)); b != c.besideWants {
			t.Errorf("%s: beside = %q, want %q", c.name, b, c.besideWants)
		}
	}
}
