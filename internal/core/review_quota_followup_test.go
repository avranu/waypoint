package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestLowClaudeQuotaTriesCompetentModelFirstAndShipsArmed proves Item 3.3
// (WP-2393): when Claude quota is near exhaustion (88%, below the 90% pause
// cap) and server audit settings prioritize or restrict to claude/sonnet,
// Waypoint routes the pre-PR adversarial review to another competent
// non-Claude model first (never spending Claude quota), and once that review
// completes cleanly, opens and arms the pull request.
func TestLowClaudeQuotaTriesCompetentModelFirstAndShipsArmed(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   AuditModelSettingsInput
	}{
		{
			name: "claude_sonnet_first",
			in:   AuditModelSettingsInput{ClaudeSonnetFirst: ptrOf(true)},
		},
		{
			name: "claude_only_custom_chain",
			in:   AuditModelSettingsInput{Models: &[]string{"claude/sonnet"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, box, g := firstEnv(t)
			g.heads["wp-off-claude-armed"] = shippedHead
			a.s.Forges = sameRepoForge{g}

			if _, err := a.s.SetAuditModelSettings(a.ctx, a.admin, tc.in); err != nil {
				t.Fatal(err)
			}

			// Near-exhaustion Claude five-hour quota (88%), below 90% pause cap.
			fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
			a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
				a.admin.User.ID, a.clockNow().UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, fiveReset.UnixMilli(), "box")

			task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Route off Claude first", Agent: "claude"})
			a.take(task.Key, SessionHint{})
			res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
				in.Head = "wp-off-claude-armed"
				in.Title = task.Title
			})
			if err != nil || res.Held == "" || res.Pull != nil {
				t.Fatalf("ship = %+v, %v; want held for review", res, err)
			}
			a.stopWith("Ready for review.")
			roundID := a.step().reviewID.Int64
			a.tick(61 * time.Second)

			// Audit must run on a competent non-Claude model (gateway/audit),
			// never on claude/*.
			ra, au := a.roundAuditRow(roundID)
			if ra.id == 0 || au == nil {
				t.Fatalf("expected off-Claude audit to start, ra=%+v", ra)
			}
			for _, m := range au.Models {
				if strings.HasPrefix(strings.ToLower(m), "claude") {
					t.Fatalf("off-Claude primary audit included Claude model %q in %v", m, au.Models)
				}
			}
			var claudeAudits int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE models LIKE '%claude%'`).Scan(&claudeAudits); err != nil {
				t.Fatal(err)
			}
			if claudeAudits != 0 {
				t.Fatalf("started %d Claude audits under low Claude quota, want 0", claudeAudits)
			}

			// Complete the non-Claude audit cleanly (0 findings) -> PR opens ARMED.
			a.endAudit(box, "done")
			a.tick(reviewAuditRecheck + time.Second)
			a.s.Wait()

			if created, _, _, _ := g.snapshot(); len(created) != 1 {
				t.Fatalf("opened %d PRs after clean off-Claude review, want 1", len(created))
			}
			var armedAt *int64
			if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
				t.Fatal(err)
			}
			if armedAt == nil {
				t.Fatalf("PR opened after clean off-Claude review was NOT armed")
			}
		})
	}
}

// TestLowClaudeQuotaHighStakesFallsBackToCompetentOffClaudeBeforeDeferring
// proves that on a high-stakes change under near-exhaustion Claude quota (87%,
// below the 90% pause cap), when the primary audit at trustedAuditBar fails,
// Waypoint first tries an off-Claude competent audit (:other at reviewFloorBar)
// instead of spawning :sonnet or deferring immediately, and ships armed once it
// completes cleanly (WP-2393).
func TestLowClaudeQuotaHighStakesFallsBackToCompetentOffClaudeBeforeDeferring(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-high-stakes-offclaude"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, fiveReset.UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High stakes auth refactor", Agent: "claude", Priority: "urgent"})
	a.take(task.Key, SessionHint{})
	if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-high-stakes-offclaude"
		in.Title = task.Title
	}); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	a.stopWith("Ready for high-stakes review.")
	roundID := a.step().reviewID.Int64
	a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

	a.tick(61 * time.Second)
	ra, au := a.roundAuditRow(roundID)
	if ra.id == 0 || au == nil || au.Weakest != trustedAuditBar {
		t.Fatalf("primary high-stakes audit = %+v (ra=%+v), want weakest=%q", au, ra, trustedAuditBar)
	}

	// Primary high-stakes audit fails -> must try :other off-Claude at
	// reviewFloorBar first (NOT :sonnet, and NOT defer yet).
	a.endAudit(box, "failed")
	a.tick(time.Second)

	var sonnetCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":sonnet").Scan(&sonnetCount); err != nil {
		t.Fatal(err)
	}
	if sonnetCount != 0 {
		t.Fatalf("spawned %d :sonnet audits under low Claude quota, want 0", sonnetCount)
	}
	var otherWeakest string
	if err := a.s.db.R.QueryRow(`SELECT weakest FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":other").Scan(&otherWeakest); err != nil {
		t.Fatalf("expected off-Claude :other audit at reviewFloorBar: %v", err)
	}
	if otherWeakest != reviewFloorBar {
		t.Fatalf(":other weakest = %q, want %q", otherWeakest, reviewFloorBar)
	}

	// Complete the :other competent non-Claude audit cleanly -> opens ARMED PR.
	a.endAudit(box, "done")
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs after :other off-Claude audit passed, want 1", len(created))
	}
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatalf("PR opened after clean :other off-Claude audit was NOT armed")
	}
}

// TestLowClaudeQuotaNoCompetentModelPushesAndFilesIdempotentFollowup proves the
// full Item 3.3 fallback-exhausted lifecycle (WP-2393):
//  1. When Claude quota is near exhaustion and no competent non-Claude model
//     can complete the review, ZERO PRs are opened (never opens an unreviewed
//     unarmed PR) and zero LLM tokens are spent.
//  2. The branch stays pushed, ship intent/summary remain preserved on the
//     round, and a single follow-up task linked via `follows` is filed and held
//     until quota resets.
//  3. Both session (AwaitShipNews + passive message) and user (notification +
//     task comment) are clearly notified with the pushed branch and follow-up
//     task key.
//  4. Repeated checks / repeated wp ship calls on the same head while still low
//     on quota are strictly idempotent (still 1 follow-up task, 0 PRs).
//  5. Once quota resets, the hold automatically lifts so autopilot/agents can
//     claim the follow-up task, run the adversarial review, and ship an armed PR.
func TestLowClaudeQuotaNoCompetentModelPushesAndFilesIdempotentFollowup(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-defer-followup"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), QuotaPoolClaude, "five_hour", 89.0, fiveReset.UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Cache eviction fix", Agent: "claude", Priority: "high"})
	a.take(task.Key, SessionHint{})

	msg := "Fix cache eviction ordering"
	summary := "Fixed cache eviction race and added regression tests."
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-defer-followup"
		in.Title = task.Title
		in.Message = &msg
		in.Summary = &summary
	})
	if err != nil || res.Held == "" || res.Pull != nil {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	a.stopWith("Pushed branch; waiting for review.")
	roundID := a.step().reviewID.Int64
	a.tick(61 * time.Second)

	var aiCallsBefore int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM ai_calls`).Scan(&aiCallsBefore); err != nil {
		t.Fatal(err)
	}

	// Off-Claude audit fails -> no competent model left -> defer without PR.
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	var aiCallsAfter int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM ai_calls`).Scan(&aiCallsAfter); err != nil {
		t.Fatal(err)
	}
	if aiCallsAfter != aiCallsBefore {
		t.Fatalf("deferral spent %d LLM ai_calls, want 0", aiCallsAfter-aiCallsBefore)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs for unreviewed low-quota code, want 0", len(created))
	}

	bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
	if bp == nil || bp.QuotaFollowup == "" || bp.ShipStop == "" {
		t.Fatalf("before_pr = %+v, want quota_followup and ship_stop populated", bp)
	}
	if bp.Summary != summary || bp.Message != msg || bp.HeadSHA != shippedHead {
		t.Fatalf("ship intent lost on before_pr: summary=%q msg=%q sha=%q", bp.Summary, bp.Message, bp.HeadSHA)
	}
	followupKey := bp.QuotaFollowup

	fu, err := a.s.GetIssue(a.ctx, a.admin, followupKey)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fu.Description, "wp-defer-followup") || !strings.Contains(fu.Description, short(shippedHead)) {
		t.Fatalf("follow-up description missing branch/head: %q", fu.Description)
	}
	if fu.Hold == nil || fu.Hold.Until == nil || !fu.Hold.Until.Equal(fiveReset) {
		t.Fatalf("follow-up hold = %+v, want until %v", fu.Hold, fiveReset)
	}
	var followsCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issue_relations WHERE source_id = ? AND target_id = ? AND kind = 'follows'`, fu.ID, task.ID).Scan(&followsCount); err != nil || followsCount != 1 {
		t.Fatalf("follows relation count = %d (err=%v), want 1", followsCount, err)
	}

	// User notification and session message both name pushed branch and follow-up task key.
	var notices int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND body LIKE ? AND body LIKE ?`,
		a.admin.User.ID, "%wp-defer-followup%", "%"+followupKey+"%").Scan(&notices); err != nil || notices != 1 {
		t.Fatalf("user notifications naming branch & follow-up = %d (err=%v), want 1", notices, err)
	}
	var sessMsgs int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND body LIKE ? AND body LIKE ?`,
		a.session, "%wp-defer-followup%", "%"+followupKey+"%").Scan(&sessMsgs); err != nil || sessMsgs != 1 {
		t.Fatalf("session messages naming branch & follow-up = %d (err=%v), want 1", sessMsgs, err)
	}
	// AwaitShipNews reports ShipNewsEnded with no Pull and names both branch & follow-up key.
	news, err := a.s.AwaitShipNews(a.ctx, a.ag, a.cli, "box", task.Key, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if news.Outcome != ShipNewsEnded || news.Pull != nil || !strings.Contains(news.Text, "wp-defer-followup") || !strings.Contains(news.Text, followupKey) {
		t.Fatalf("AwaitShipNews = %+v, want ShipNewsEnded naming branch and %s with Pull=nil", news, followupKey)
	}

	// Idempotency: repeated ticks and a repeated wp ship on the same head while
	// still low on quota must NOT create a duplicate follow-up task or open a PR.
	a.tick(5 * time.Minute)
	a.take(task.Key, SessionHint{})
	if res2, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-defer-followup"
		in.Title = task.Title
		in.Message = &msg
		in.Summary = &summary
	}); err != nil || res2.Held == "" || res2.Pull != nil {
		t.Fatalf("second ship under low quota = %+v, %v; want held, no PR", res2, err)
	}
	a.stopWith("Retrying ship.")
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	var followupCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issues WHERE project_id = ? AND id != ?`, a.p.ID, task.ID).Scan(&followupCount); err != nil {
		t.Fatal(err)
	}
	if followupCount != 1 {
		t.Fatalf("follow-up task count after repeated check = %d, want 1 (idempotent)", followupCount)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs after repeated check under low quota, want 0", len(created))
	}

	// Before quota reset: follow-up task cannot be claimed.
	if _, err := a.s.AgentTake(a.ctx, &Actor{User: a.admin.User, Agent: "claude"}, followupKey, "claude"); err == nil {
		t.Fatalf("expected follow-up %s to stay held before quota reset", followupKey)
	}

	// After quota reset: hold lifts automatically, follow-up is claimable, and
	// resuming review + shipping opens an ARMED PR cleanly.
	a.setClock(fiveReset.Add(2 * time.Minute))
	a.exec2(`UPDATE runners SET last_seen_at = ?`, a.clockNow().UnixMilli())
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolClaude,
		Session:  "s-after-reset",
		FiveHour: &QuotaWindow{Percent: 5, ResetsAt: a.clockNow().Add(5 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.AgentTake(a.ctx, &Actor{User: a.admin.User, Agent: "claude"}, followupKey, "claude"); err != nil {
		t.Fatalf("expected follow-up %s to be claimable after quota reset: %v", followupKey, err)
	}
	a.take(task.Key, SessionHint{})
	if res3, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-defer-followup"
		in.Title = task.Title
		in.Message = &msg
		in.Summary = &summary
	}); err != nil || res3.Held == "" || res3.Pull != nil {
		t.Fatalf("post-reset ship = %+v, %v; want held for review", res3, err)
	}
	a.stopWith("Resuming review after reset.")
	a.tick(61 * time.Second)
	a.endAudit(box, "done")
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs after post-reset clean review, want 1", len(created))
	}
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatalf("post-reset reviewed PR was NOT armed")
	}
}

// TestSessionOnlyQuotaPauseTriesOffClaudeThenDefersWithoutPR proves both
// branches for review_model=session under a long Claude quota pause (WP-2393):
//   - when a competent non-Claude model is available, it runs that review and
//     ships armed when clean;
//   - when no competent non-Claude model is available, it opens NO PR, keeps
//     the branch pushed, and files a single idempotent follow-up task held
//     until quota resets.
func TestSessionOnlyQuotaPauseTriesOffClaudeThenDefersWithoutPR(t *testing.T) {
	t.Run("competent off-Claude available ships armed", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-sess-offclaude"] = shippedHead
		a.s.Forges = sameRepoForge{g}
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

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Session-only off-Claude route", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-sess-offclaude"; in.Title = task.Title })
		if err != nil || res.Held == "" || res.Pull != nil {
			t.Fatalf("ship = %+v, %v; want held (no unreviewed PR)", res, err)
		}
		a.stopWith("Waiting on off-Claude review.")
		roundID := a.step().reviewID.Int64
		a.tick(61 * time.Second)

		ra, au := a.roundAuditRow(roundID)
		if ra.id == 0 || au == nil {
			t.Fatalf("expected off-Claude audit queued for session-only round under quota pause, ra=%+v", ra)
		}
		a.endAudit(box, "done")
		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("opened %d PRs after clean off-Claude review, want 1", len(created))
		}
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatalf("PR opened after clean off-Claude review was NOT armed")
		}
	})

	t.Run("no competent off-Claude available defers idempotently without PR", func(t *testing.T) {
		a, _, g := firstEnv(t)
		// Keep autopilot review runner features so review_model=session is
		// eligible, while removing gateway/audit providers so no competent
		// non-Claude model is available right now.
		a.exec2(`DELETE FROM ai_providers`)
		a.exec2(`UPDATE runners SET features = '["autopilot","autopilot_review"]'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(true),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true), ReviewModel: ptrOf(ReviewModelSession)},
		}); err != nil {
			t.Fatal(err)
		}
		now := a.clockNow()
		reset := now.Add(3 * 24 * time.Hour).UTC().Truncate(time.Second)
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, reset.UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Session-only no fallback", Agent: "claude"})
		a.take(task.Key, SessionHint{})
		res1, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-sess-defer"; in.Title = task.Title })
		if err != nil || res1.Pull != nil || res1.Held == "" {
			t.Fatalf("ship 1 = %+v, %v; want held deferral, no PR", res1, err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs on ship 1, want 0", len(created))
		}

		// Repeat wp ship on the same head while still paused -> reuses the same
		// follow-up task and still opens 0 PRs.
		a.take(task.Key, SessionHint{})
		res2, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-sess-defer"; in.Title = task.Title })
		if err != nil || res2.Pull != nil || res2.Held == "" {
			t.Fatalf("ship 2 = %+v, %v; want held deferral, no PR", res2, err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs on ship 2, want 0", len(created))
		}
		var followups int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issues WHERE project_id = ? AND id != ?`, a.p.ID, task.ID).Scan(&followups); err != nil {
			t.Fatal(err)
		}
		if followups != 1 {
			t.Fatalf("follow-up task count = %d, want 1 (idempotent)", followups)
		}
	})
}

// TestLocalAuditFallbackBlockedUnderLowClaudeQuota verifies that settleAudit's
// localAuditFallbackAllowed refuses to silently append claude/sonnet onto a
// pre-PR AuditReview audit when Claude quota is nearing exhaustion (WP-2393).
func TestLocalAuditFallbackBlockedUnderLowClaudeQuota(t *testing.T) {
	a, _ := auditAPEnv(t)
	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, now.Add(2*time.Hour).UnixMilli(), "box")

	chain := a.s.defaultAuditChain(a.ctx)
	au := &CodeAudit{
		ID:          1,
		projectID:   a.p.ID,
		ownerID:     a.admin.User.ID,
		Repo:        "acme/app",
		Purpose:     AuditReview,
		chain:       chain,
		Models:      auditModelNames(chain),
		authorModel: "gemini-4-neon",
	}
	if a.s.localAuditFallbackAllowed(a.ctx, au, nil, true) {
		t.Fatalf("localAuditFallbackAllowed = true under 87%% five_hour Claude quota, want false")
	}
}

// TestLowClaudeQuotaSelfFollowupReDeferredWithoutSelfRelationOrClaudeFallback
// proves Finding 1 (WP-2393): when the follow-up task F itself runs later and
// ships while Claude quota is still low and no competent off-Claude model can
// run, Waypoint re-holds F (moving it back to To Do and releasing its claim)
// instead of failing relateRetroTask(F, F) and falling through to Claude.
func TestLowClaudeQuotaSelfFollowupReDeferredWithoutSelfRelationOrClaudeFallback(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-self-followup"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	now := a.clockNow()
	firstReset := now.Add(2 * time.Hour).UTC().Truncate(time.Second)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 92.0, firstReset.UnixMilli(), "box")

	orig := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "original task", Agent: "claude"})
	a.take(orig.Key, SessionHint{})
	res1, err := a.ship(orig.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-self-followup"
		in.Title = orig.Title
	})
	if err != nil || res1.Pull != nil || res1.Held == "" {
		t.Fatalf("ship 1 = %+v, %v; want held", res1, err)
	}
	a.stopWith("Pushed branch; waiting for review.")
	round1 := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	var followupID int64
	var followupKey string
	if err := a.s.db.R.QueryRow(`SELECT e.retro_issue_id, p.key || '-' || i.number
		FROM review_quota_events e
		JOIN issues i ON i.id = e.retro_issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE e.round_id = ?`, round1).Scan(&followupID, &followupKey); err != nil {
		t.Fatalf("read follow-up task: %v", err)
	}

	// Advance past firstReset; weekly quota is still low with a later reset.
	a.setClock(firstReset.Add(15 * time.Minute))
	a.exec2(`UPDATE runners SET last_seen_at = ?`, a.clockNow().UnixMilli())
	later := a.clockNow()
	weekReset := later.Add(24 * time.Hour).UTC().Truncate(time.Second)
	a.exec2(`DELETE FROM quota_samples WHERE user_id = ?`, a.admin.User.ID)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, later.UnixMilli(), QuotaPoolClaude, "seven_day", 96.0, weekReset.UnixMilli(), "box")

	// Follow-up task F runs and ships the same branch/head while quota is still low.
	a.take(followupKey, SessionHint{})
	res2, err := a.ship(followupKey, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-self-followup"
		in.Title = orig.Title
	})
	if err != nil || res2.Pull != nil || res2.Held == "" {
		t.Fatalf("ship 2 on follow-up %s = %+v, %v; want held", followupKey, res2, err)
	}
	a.stopWith("Re-running review on follow-up task.")
	round2 := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	// Must NOT fall through to a Claude :sonnet review and must NOT open a PR.
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs on self-followup deferral, want 0", len(created))
	}
	var claudeAudits int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key = ?`, fmt.Sprintf(reviewerAuditKey, round2)).Scan(&claudeAudits); err != nil {
		t.Fatal(err)
	}
	if claudeAudits != 0 {
		t.Fatalf("spawned %d Claude reviewer audits on self-followup deferral, want 0", claudeAudits)
	}
	// Still only 1 follow-up task (F itself), moved back to To Do, unclaimed, with refreshed hold.
	var totalFollowups int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issues WHERE project_id = ? AND id != ?`, a.p.ID, orig.ID).Scan(&totalFollowups); err != nil {
		t.Fatal(err)
	}
	if totalFollowups != 1 {
		t.Fatalf("follow-up task count = %d, want 1 (re-held F itself)", totalFollowups)
	}
	iss, err := a.s.GetIssue(a.ctx, a.admin, followupKey)
	if err != nil {
		t.Fatal(err)
	}
	if iss.Status.Category != CatTodo {
		t.Fatalf("follow-up %s status category = %q, want %q", followupKey, iss.Status.Category, CatTodo)
	}
	if iss.ClaimedBy != "" {
		t.Fatalf("follow-up %s claimed_by = %q, want empty", followupKey, iss.ClaimedBy)
	}
	if iss.Hold == nil || iss.Hold.Until == nil || !iss.Hold.Until.After(later) {
		t.Fatalf("follow-up %s hold = %+v, want refreshed hold after %s", followupKey, iss.Hold, later)
	}
}

// TestLowClaudeQuotaTasklessBranchRepeatShipNeverOpensPR proves Finding 2
// (WP-2393): repeating wp ship on a taskless branch after a planReview low-quota
// deferral must re-evaluate the review and never return open=true to open an
// unreviewed pull request.
func TestLowClaudeQuotaTasklessBranchRepeatShipNeverOpensPR(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["taskless-low-quota"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 91.0, now.Add(2*time.Hour).UnixMilli(), "box")

	res1, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
		in.Head = "taskless-low-quota"
		in.Title = "taskless change"
	})
	if err != nil || res1.Pull != nil || res1.Held == "" {
		t.Fatalf("taskless ship 1 = %+v, %v; want held", res1, err)
	}
	a.stopWith("Pushed taskless branch.")
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs after deferral 1, want 0", len(created))
	}

	// Repeat wp ship on the same taskless branch while quota is still low:
	// MUST NOT open an unreviewed PR.
	res2, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
		in.Head = "taskless-low-quota"
		in.Title = "taskless change"
	})
	if err != nil {
		t.Fatalf("taskless ship 2 err: %v", err)
	}
	if res2.Pull != nil || res2.Held == "" {
		t.Fatalf("taskless ship 2 = %+v; want held (no unreviewed PR opened)", res2)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs on repeat taskless ship, want 0", len(created))
	}
	a.stopWith("Retried taskless ship.")
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs after deferral 2, want 0", len(created))
	}
	var followups int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issues WHERE project_id = ?`, a.p.ID).Scan(&followups); err != nil {
		t.Fatal(err)
	}
	if followups != 1 {
		t.Fatalf("follow-up task count = %d, want 1 (idempotent across repeat taskless ship)", followups)
	}
}

// TestLowClaudeQuotaFollowupDedupeIgnoresSpoofedUserIssue proves Finding 5
// (WP-2393): a pre-existing issue manually seeded with the dedupe marker (no
// review_quota_events provenance row) cannot hijack follow-up deduplication.
func TestLowClaudeQuotaFollowupDedupeIgnoresSpoofedUserIssue(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-hijack-check"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 91.0, now.Add(2*time.Hour).UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "target task", Agent: "claude"})
	dedupeKey := quotaFollowupDedupeKey(task.Key, "acme/app", "wp-hijack-check", shippedHead)
	spoofed := a.issue(a.admin, IssueInput{
		Project:     a.p.Key,
		Type:        "task",
		Title:       "unrelated issue with spoofed marker",
		Description: quotaFollowupMarker(dedupeKey) + "\nnot a real quota follow-up",
	})

	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-hijack-check"
		in.Title = task.Title
	})
	if err != nil || res.Pull != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v; want held", res, err)
	}
	a.stopWith("Pushed branch.")
	roundID := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	var recordedID int64
	if err := a.s.db.R.QueryRow(`SELECT retro_issue_id FROM review_quota_events WHERE round_id = ?`, roundID).Scan(&recordedID); err != nil {
		t.Fatalf("read review_quota_events: %v", err)
	}
	if recordedID == 0 || recordedID == spoofed.ID {
		t.Fatalf("recorded follow-up issue id = %d, spoofed id = %d; dedupe must ignore spoofed user issue", recordedID, spoofed.ID)
	}
}
