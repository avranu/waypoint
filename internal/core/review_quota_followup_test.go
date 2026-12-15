package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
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
// proves that on a high-stakes pre-PR change under near-exhaustion Claude quota
// (87%, below the 90% pause cap):
//   - when primary audit at trustedAuditBar fails, Waypoint keeps trustedAuditBar
//     (never downgrading high-stakes pre-PR to reviewFloorBar), strips Claude
//     models, routes :other to a trustedAuditBar-capable off-Claude model
//     (cursor/grok-4.7-*), and ships armed once it completes cleanly;
//   - when no off-Claude model meets trustedAuditBar (only an unrated
//     non-gateway model exists), it refuses to run the below-bar model and
//     defers safely with a follow-up task and 0 PRs (WP-2393, Audit #4629.1/.6).
func TestLowClaudeQuotaHighStakesFallsBackToCompetentOffClaudeBeforeDeferring(t *testing.T) {
	t.Run("keeps trusted bar and routes to capable off-Claude model", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-high-stakes-offclaude"] = shippedHead
		a.s.Forges = sameRepoForge{g}
		// Give box the cursor CLI (alongside its gateway_audit feature) so
		// cursor/grok-4.7-* is available as a trustedAuditBar-capable
		// off-Claude fallback when primary gateway audit fails.
		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"cursor"}]' WHERE id = ?`, box.ID)
		// Include claude/sonnet in audit chain to verify off-Claude stripping is exercised.
		if _, err := a.s.SetAuditModelSettings(a.ctx, a.admin, AuditModelSettingsInput{
			Models: ptrOf([]string{"claude/sonnet", "gateway/audit"}),
		}); err != nil {
			t.Fatal(err)
		}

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
		for _, m := range au.Models {
			if strings.HasPrefix(strings.ToLower(m), "claude") {
				t.Fatalf("primary high-stakes audit included Claude model %q under low quota", m)
			}
		}

		// Primary high-stakes audit fails -> must try :other off-Claude at
		// trustedAuditBar (NOT downgraded to reviewFloorBar, NOT :sonnet).
		a.endAudit(box, "failed")
		a.tick(time.Second)

		var sonnetCount int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":sonnet").Scan(&sonnetCount); err != nil {
			t.Fatal(err)
		}
		if sonnetCount != 0 {
			t.Fatalf("spawned %d :sonnet audits under low Claude quota, want 0", sonnetCount)
		}
		var otherID int64
		var otherWeakest string
		if err := a.s.db.R.QueryRow(`SELECT id, weakest FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":other").Scan(&otherID, &otherWeakest); err != nil {
			t.Fatalf("expected off-Claude :other audit at trustedAuditBar: %v", err)
		}
		if otherWeakest != trustedAuditBar {
			t.Fatalf(":other weakest = %q, want %q (high-stakes pre-PR must not drop to floor bar)", otherWeakest, trustedAuditBar)
		}
		otherAudit, err := a.s.auditRow(a.ctx, otherID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range otherAudit.Models {
			if strings.HasPrefix(strings.ToLower(m), "claude") {
				t.Fatalf(":other high-stakes audit included Claude model %q under low quota", m)
			}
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
	})

	t.Run("unrated non-gateway model rejected at trusted bar and defers safely", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-high-stakes-unrated"] = shippedHead
		a.s.Forges = sameRepoForge{g}
		// Only gateway and an unrated non-gateway CLI (opencode) are online; NO cursor.
		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"opencode"}]' WHERE id = ?`, box.ID)
		if _, err := a.s.SetAuditModelSettings(a.ctx, a.admin, AuditModelSettingsInput{
			Models: ptrOf([]string{"claude/sonnet", "gateway/audit", "opencode/small-local"}),
		}); err != nil {
			t.Fatal(err)
		}

		fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, a.clockNow().UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, fiveReset.UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High stakes crypto change", Agent: "claude", Priority: "urgent"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-high-stakes-unrated"
			in.Title = task.Title
		}); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.stopWith("Ready for high-stakes review.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/crypto.go"]}' WHERE round_id = ?`, roundID)

		a.tick(61 * time.Second)
		_, au := a.roundAuditRow(roundID)
		if au == nil {
			t.Fatal("expected primary audit")
		}
		for _, m := range au.Models {
			if strings.HasPrefix(strings.ToLower(m), "opencode") || strings.HasPrefix(strings.ToLower(m), "claude") {
				t.Fatalf("high-stakes primary audit included unrated/Claude model %q: %v", m, au.Models)
			}
		}

		// Primary gateway audit fails -> no other trustedAuditBar-capable model ->
		// must defer with follow-up task and open 0 PRs (must not run opencode/small-local).
		a.endAudit(box, "failed")
		a.tick(time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs when no trusted-bar model could run, want 0", len(created))
		}
		var opencodeAudits int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE models LIKE '%opencode%'`).Scan(&opencodeAudits); err != nil {
			t.Fatal(err)
		}
		if opencodeAudits != 0 {
			t.Fatalf("ran %d audits on unrated opencode model for high-stakes round, want 0", opencodeAudits)
		}
		bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
		if bp == nil || bp.QuotaFollowup == "" {
			t.Fatalf("expected deferred round with follow-up task, got before_pr=%+v", bp)
		}
	})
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
	roundID2 := a.step().reviewID.Int64
	if roundID2 == 0 || roundID2 == roundID {
		t.Fatalf("second ship carried round %d, want a new round after deferred round %d", roundID2, roundID)
	}
	a.tick(61 * time.Second)
	// The repeat ship re-evaluates: its own off-Claude audit starts for the new round.
	var audit2 int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(audit_id, 0) FROM work_log WHERE id = ?`, roundID2).Scan(&audit2); err != nil {
		t.Fatal(err)
	}
	if audit2 == 0 {
		t.Fatalf("second round %d started no audit, want a fresh off-Claude audit before re-deferring", roundID2)
	}
	if au2, err := a.s.auditRow(a.ctx, audit2); err != nil {
		t.Fatal(err)
	} else if slices.ContainsFunc(au2.Models, func(m string) bool { return strings.HasPrefix(m, "claude/") }) {
		t.Fatalf("second round's audit #%d models = %v, want no Claude model under low quota", audit2, au2.Models)
	}
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()
	bp2 := roundBeforePR(a.ctx, a.s.db.R, roundID2)
	if bp2 == nil || !bp2.QuotaDeferred || bp2.ShipStop == "" || bp2.QuotaFollowup != followupKey {
		t.Fatalf("second round before_pr = %+v, want re-deferred with the same follow-up %s", bp2, followupKey)
	}
	var state2 string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID2).Scan(&state2); err != nil || state2 != RoundSkipped {
		t.Fatalf("second round state = %q (err=%v), want %q", state2, err, RoundSkipped)
	}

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

	// Before quota reset (including 1s before exact reset): follow-up task must
	// refuse with the hold error (Audit #4629.18).
	a.setClock(fiveReset.Add(-time.Second))
	if _, err := a.s.AgentTake(a.ctx, &Actor{User: a.admin.User, Agent: "claude"}, followupKey, "claude"); err == nil || !strings.Contains(err.Error(), "is on hold") {
		t.Fatalf("AgentTake at fiveReset-1s err = %v, want 'is on hold' refusal", err)
	}

	// At exact quota reset instant: hold lifts automatically, follow-up is
	// claimable, and resuming with a bare wp ship (without repeating -m or
	// --summary) preserves the deferred round's message/summary and opens an
	// ARMED PR cleanly (Audit #4629.13, #4629.18).
	a.setClock(fiveReset)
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
		t.Fatalf("expected follow-up %s to be claimable at exact reset instant: %v", followupKey, err)
	}
	a.take(task.Key, SessionHint{})
	if res3, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-defer-followup"
	}); err != nil || res3.Held == "" || res3.Pull != nil {
		t.Fatalf("post-reset ship = %+v, %v; want held for review", res3, err)
	}
	a.stopWith("Resuming review after reset.")
	resumedRoundID := a.step().reviewID.Int64
	resumedBP := roundBeforePR(a.ctx, a.s.db.R, resumedRoundID)
	if resumedBP == nil {
		t.Fatalf("resumed round %d has no before_pr", resumedRoundID)
	}
	if resumedBP.Message != msg || resumedBP.Summary != summary {
		t.Fatalf("resumed before_pr lost preserved intent: got msg=%q summary=%q, want msg=%q summary=%q",
			resumedBP.Message, resumedBP.Summary, msg, summary)
	}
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
		for _, m := range au.Models {
			if strings.HasPrefix(strings.ToLower(m), "claude") {
				t.Fatalf("session-only off-Claude audit included Claude model %q under 98%% weekly pause", m)
			}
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
	chain := a.s.defaultAuditChain(a.ctx)
	fixture := func() *CodeAudit {
		return &CodeAudit{
			ID:          1,
			projectID:   a.p.ID,
			ownerID:     a.admin.User.ID,
			Repo:        "acme/app",
			Purpose:     AuditReview,
			chain:       chain,
			Models:      auditModelNames(chain),
			authorModel: "gemini-4-neon",
		}
	}
	// Control: the same fixture may fall back while Claude quota is fine, so
	// the refusal below is the quota gate's, not the fixture's (review c10342).
	repo := &stepRepo{Forge: &Forge{BaseURL: "https://git.example"}, Repo: "acme/app"}
	if !a.s.localAuditFallbackAllowed(a.ctx, fixture(), repo, waiverNoModelAtBar) {
		t.Fatalf("localAuditFallbackAllowed = false with no Claude quota pressure, want true (control)")
	}
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, now.Add(2*time.Hour).UnixMilli(), "box")

	if a.s.localAuditFallbackAllowed(a.ctx, fixture(), repo, waiverNoModelAtBar) {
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
	// The move back to To Do is a status change like any other: its event is
	// recorded, so history, feeds and webhooks see it (audit 4638.4).
	var moved int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM events WHERE kind = ? AND issue_id = ?
		AND json_extract(data, '$.old_category') = ? AND json_extract(data, '$.new_category') = ?`,
		EvIssueStatus, followupID, CatInProgress, CatTodo).Scan(&moved); err != nil {
		t.Fatal(err)
	}
	if moved != 1 {
		t.Fatalf("status events moving %s from in progress to to do = %d, want 1", followupKey, moved)
	}
}

// TestOverdueRoundOnShortHoldFailsInsteadOfDeferring: a pre-PR round past
// heldScreenWait+roundLimitWait whose session a short (runaway) usage pause
// holds, while Claude quota isn't low, fails as a busy session's round does
// (its pull request then opens unarmed); it isn't deferred with a follow-up
// task, which is for quota that keeps the review from running (audit 4638.2).
func TestOverdueRoundOnShortHoldFailsInsteadOfDeferring(t *testing.T) {
	a, _, _ := heldEnv(t)
	a.stopWith("Waiting for the review.")
	roundID := a.step().reviewID.Int64
	runaway := func() {
		hour := a.clockNow().UnixMilli() - a.clockNow().UnixMilli()%3_600_000
		for i := range int64(4) {
			a.exec2(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
				a.admin.User.ID, hour+i*3_600_000, "box", "s", "", "claude-opus-5-5", 5_000_000)
		}
	}
	told := func(title string) int {
		var n int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE kind = ? AND title = ?`, NotifyAutopilot, title).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	review, err := roundByID(a.ctx, a.s.db.R, roundID)
	if err != nil || review == nil || review.state != RoundPending {
		t.Fatalf("round %d = %+v, %v; want pending", roundID, review, err)
	}
	// First the hold's own notice, within the window: "waiting" (audit 4748.2).
	a.setClock(a.clockNow().Add(heldScreenWait + time.Hour))
	runaway()
	if overdue, err := a.s.roundOverdue(a.ctx, a.step(), review, a.s.nowMS()); err != nil || overdue {
		t.Fatalf("roundOverdue inside the window = %v, %v; want held", overdue, err)
	}
	if n := told("A review is waiting on a usage limit"); n != 1 {
		t.Fatalf("waiting notices = %d, want 1", n)
	}
	a.setClock(a.clockNow().Add(roundLimitWait + time.Hour))
	runaway()
	overdue, err := a.s.roundOverdue(a.ctx, a.step(), review, a.s.nowMS())
	if err != nil || !overdue {
		t.Fatalf("roundOverdue = %v, %v; want overdue", overdue, err)
	}
	if n := told("A review gave up waiting on a usage limit"); n != 1 {
		t.Fatalf("gave-up notices = %d, want 1 (the waiting notice's key must not suppress it)", n)
	}
	var state, reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != RoundFailed || !strings.Contains(reason, "a usage limit held it") {
		t.Fatalf("round = (%q, %q), want failed on the short usage limit", state, reason)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.QuotaDeferred || bp.ShipStop != "" || bp.QuotaFollowup != "" {
		t.Fatalf("before_pr = %+v, want no deferral", bp)
	}
	var events int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events WHERE round_id = ?`, roundID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("quota events for round %d = %d (err=%v), want 0", roundID, events, err)
	}
}

// TestGatewayNoModelAtBarParksGatewayAtThatBar: once a gateway audit held to
// a bar is answered no_model_at_bar, low-quota routing stops counting the
// gateway as a competent model at that bar (only) until the refusal lapses,
// so a round isn't sent back to the same refusal before it defers (review
// c10337).
func TestGatewayNoModelAtBarParksGatewayAtThatBar(t *testing.T) {
	a, _ := auditAPEnv(t)
	hasGW := func(bar string) bool {
		return slices.ContainsFunc(a.s.competentOffClaudeChain(a.ctx, a.admin.User.ID, a.p.ID, "acme/app", bar), func(m AgentModel) bool { return m.CLI == GatewayCLI })
	}
	if !hasGW(trustedAuditBar) {
		t.Fatal("control: gateway not competent at the trusted bar before any refusal")
	}
	a.s.gatewayRefused.Store(gatewayBarKey(trustedAuditBar), gatewayRefusedModel{until: a.clockNow().Add(gatewayRefusedFor), why: gatewayNoModelAtBar})
	if hasGW(trustedAuditBar) {
		t.Fatal("gateway still competent at the trusted bar right after no_model_at_bar")
	}
	if !hasGW(reviewFloorBar) {
		t.Fatal("a refusal at the trusted bar parked the gateway at the floor bar too")
	}
	a.setClock(a.clockNow().Add(gatewayRefusedFor + time.Minute))
	a.exec2(`UPDATE runners SET last_seen_at = ?`, a.clockNow().UnixMilli())
	if !hasGW(trustedAuditBar) {
		t.Fatal("gateway still parked at the trusted bar after the refusal lapsed")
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
	dedupeKey := quota.FollowupDedupeKey(task.Key, "acme/app", "wp-hijack-check", shippedHead)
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

// TestLowClaudeQuotaDedupeReusesClaimedAndMarkerlessFollowup proves Audit
// #4629.3 and #4629.8 (WP-2393): if an open follow-up task has already been
// claimed (In Progress) AND/OR its HTML dedupe marker comment was edited out of
// its description, a repeat deferral on the same (repo, branch, headSHA) still
// reuses that follow-up task (via review_quota_events provenance) without
// creating a duplicate task and without yanking the active agent's claim.
func TestLowClaudeQuotaDedupeReusesClaimedAndMarkerlessFollowup(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-claimed-dedupe"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	now := a.clockNow()
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 91.0, now.Add(2*time.Hour).UnixMilli(), "box")

	orig := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "original task", Agent: "claude"})
	a.take(orig.Key, SessionHint{})
	if res, err := a.ship(orig.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-claimed-dedupe"
		in.Title = orig.Title
	}); err != nil || res.Held == "" {
		t.Fatalf("ship 1 = %+v, %v", res, err)
	}
	a.stopWith("Pushed.")
	round1 := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	var fuID int64
	var fuKey string
	if err := a.s.db.R.QueryRow(`SELECT e.retro_issue_id, p.key || '-' || i.number
		FROM review_quota_events e
		JOIN issues i ON i.id = e.retro_issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE e.round_id = ?`, round1).Scan(&fuID, &fuKey); err != nil {
		t.Fatalf("read follow-up: %v", err)
	}

	// Simulate someone editing away the HTML marker comment AND an agent
	// claiming the follow-up task (moving it In Progress).
	a.exec2(`UPDATE issues SET description = 'Edited description with no marker', hold_at = NULL, hold_until = NULL, hold_note = '' WHERE id = ?`, fuID)
	if _, err := a.s.AgentTake(a.ctx, &Actor{User: a.admin.User, Agent: "codex"}, fuKey, "codex"); err != nil {
		t.Fatalf("claim follow-up %s: %v", fuKey, err)
	}

	// Repeat wp ship on the original task for the same (repo, branch, headSHA)
	// while quota is still low -> must reuse fuKey without filing a duplicate
	// and without clearing codex's active claim or In Progress status.
	a.take(orig.Key, SessionHint{})
	if res2, err := a.ship(orig.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-claimed-dedupe"
		in.Title = orig.Title
	}); err != nil || res2.Held == "" {
		t.Fatalf("ship 2 = %+v, %v", res2, err)
	}
	a.stopWith("Retried ship.")
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs, want 0", len(created))
	}
	var totalFollowups int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issues WHERE project_id = ? AND id != ?`, a.p.ID, orig.ID).Scan(&totalFollowups); err != nil {
		t.Fatal(err)
	}
	if totalFollowups != 1 {
		t.Fatalf("follow-up task count = %d, want 1 (must reuse claimed/markerless follow-up)", totalFollowups)
	}
	fu, err := a.s.GetIssue(a.ctx, a.admin, fuKey)
	if err != nil {
		t.Fatal(err)
	}
	if fu.Status.Category != CatInProgress || fu.ClaimedBy != "codex" {
		t.Fatalf("reusing active follow-up yanked its claim/status: category=%q claimed_by=%q", fu.Status.Category, fu.ClaimedBy)
	}
}

// TestLowClaudeQuotaOverduePrePRRoundDefersInsteadOfOpeningUnarmedPR proves
// Audit #4629.5 (WP-2393): when a pre-PR round becomes overdue (>2h) while
// Claude quota is near exhaustion (87% five-hour, below the 90% pause cap) and
// no competent off-Claude model can run, roundOverdue must defer with a
// follow-up task and open 0 PRs instead of marking RoundFailed and releasing
// an unreviewed unarmed PR.
func TestLowClaudeQuotaOverduePrePRRoundDefersInsteadOfOpeningUnarmedPR(t *testing.T) {
	a, _, g := firstEnv(t)
	g.heads["wp-overdue-low-quota"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	now := a.clockNow()
	fiveReset := now.Add(4 * time.Hour).UTC().Truncate(time.Second)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, fiveReset.UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Overdue low-quota task", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-overdue-low-quota"
		in.Title = task.Title
	}); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	a.stopWith("Pushed.")
	roundID := a.step().reviewID.Int64

	// Take runner offline so no off-Claude audit can run and session can't be
	// prompted, then advance past heldScreenWait (2h) while 87% quota holds.
	a.exec2(`UPDATE runners SET last_seen_at = 0`)
	a.setClock(now.Add(heldScreenWait + 10*time.Minute))
	a.tick(time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs for overdue low-quota pre-PR round, want 0", len(created))
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundSkipped {
		t.Fatalf("round state = %q, want %q (deferred, not failed)", state, RoundSkipped)
	}
	bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
	if bp == nil || bp.QuotaFollowup == "" {
		t.Fatalf("expected follow-up task recorded on overdue low-quota round, got before_pr=%+v", bp)
	}
}

// TestLowQuotaRoundRunsOffClaudeWithItsSessionRunnerOffline: under low Claude
// quota a pre-PR round's off-Claude audit needs an audit runner, not the
// session's, so it starts when the round is due even with the session's
// runner offline, and isn't left to the round's deadline. Looks while it
// runs leave the round pending on it (nothing defers it under the audit), and
// its clean result opens the pull request armed (audits 4629.2, 4647.1).
func TestLowQuotaRoundRunsOffClaudeWithItsSessionRunnerOffline(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-offline-offclaude"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	now := a.clockNow()
	fiveReset := now.Add(5 * time.Hour).UTC().Truncate(time.Second)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, fiveReset.UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Off-Claude with the session offline", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-offline-offclaude"
		in.Title = task.Title
	}); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	a.stopWith("Pushed.")
	roundID := a.step().reviewID.Int64
	// The session's runner ("box") is offline; the audit runner, with the
	// gateway, stays online.
	look := func(d time.Duration) {
		t.Helper()
		a.s.Wait()
		a.setClock(a.clockNow().Add(d))
		a.exec2(`UPDATE runners SET last_seen_at = CASE name WHEN 'box' THEN 0 ELSE ? END`, a.clockNow().UnixMilli())
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()
	}
	roundState := func() string {
		t.Helper()
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	look(time.Minute)
	ra, au := a.roundAuditRow(roundID)
	if ra.id == 0 || au == nil {
		t.Fatalf("round %d (%s) started no off-Claude audit with its session's runner offline", roundID, roundState())
	}
	if slices.ContainsFunc(au.Models, func(m string) bool { return strings.HasPrefix(strings.ToLower(m), "claude") }) {
		t.Fatalf("audit models = %v, want none on Claude under low quota", au.Models)
	}
	for range 3 {
		look(reviewAuditRecheck + time.Second)
	}
	if st := roundState(); st != RoundPending {
		t.Fatalf("round while its off-Claude audit runs = %q (before_pr %+v), want pending", st, roundBeforePR(a.ctx, a.s.db.R, roundID))
	}
	if ra2, _ := a.roundAuditRow(roundID); ra2.id != ra.id {
		t.Fatalf("round audit = %d, want %d kept", ra2.id, ra.id)
	}
	a.endAudit(box, "done")
	look(reviewAuditRecheck + time.Second)
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); roundState() == RoundSkipped || (bp != nil && bp.QuotaFollowup != "") {
		t.Fatalf("round after a clean off-Claude audit = %q (before_pr %+v), want not deferred", roundState(), bp)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs after the clean off-Claude review, want 1", len(created))
	}
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatal("the reviewed pull request wasn't armed")
	}
}

// TestCarryDeferredBeforePROnlyResumesItsOwnDeferral: a bare wp ship takes
// the omitted intent of the quota-deferred round it resumes, the newest
// pre-PR round of the same task (or of the follow-up task the deferral filed)
// on the branch, and of no other: not another task's, not one a later round
// went on from, not one a pull request from the branch was opened since
// (audit 4647.2).
func TestCarryDeferredBeforePROnlyResumesItsOwnDeferral(t *testing.T) {
	a, _, _ := firstEnv(t)
	taskA := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Deferred task"})
	taskC := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Another task on the branch"})
	followup := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Follow-up"})
	now := a.clockNow().UnixMilli()
	deferred := func(id, issueID, at int64) {
		t.Helper()
		bp := fmt.Sprintf(`{"repo":"acme/app","branch":"wp-carry","head_sha":"%s","message":"M1","summary":"S1","title":"T1","draft":true,"quota_deferred":true,"quota_followup":"%s"}`, shippedHead, followup.Key)
		a.exec2(`INSERT INTO work_log(id, issue_id, project_id, kind, state, before_pr, created_at, updated_at) VALUES (?, ?, ?, 'review', ?, ?, ?, ?)`,
			id, issueID, a.p.ID, RoundSkipped, bp, at, at)
	}
	carry := func(issueID int64) beforePR {
		t.Helper()
		bp := beforePR{Repo: "acme/app", Branch: "wp-carry"}
		a.s.carryDeferredBeforePR(a.ctx, &bp, false, issueID)
		return bp
	}
	deferred(100, taskA.ID, now)
	if bp := carry(taskA.ID); bp.Message != "M1" || bp.Summary != "S1" || bp.Title != "T1" || !bp.Draft {
		t.Fatalf("the deferred task's own resume = %+v, want M1/S1/T1 draft", bp)
	}
	if bp := carry(followup.ID); bp.Message != "M1" {
		t.Fatalf("a resume from the deferral's follow-up task = %+v, want M1", bp)
	}
	if bp := carry(taskC.ID); bp.Message != "" || bp.Title != "" || bp.Draft {
		t.Fatalf("another task's ship of the branch = %+v, want nothing carried", bp)
	}
	if bp := carry(0); bp.Message != "" {
		t.Fatalf("a taskless ship of the branch = %+v, want nothing carried from a task's deferral", bp)
	}
	explicit := beforePR{Repo: "acme/app", Branch: "wp-carry", Message: "M2", Ready: true}
	a.s.carryDeferredBeforePR(a.ctx, &explicit, false, taskA.ID)
	if explicit.Message != "M2" || explicit.Draft || !explicit.Ready || explicit.Summary != "S1" {
		t.Fatalf("a resume naming its own message and ready = %+v, want M2 ready with S1 carried", explicit)
	}

	// A pull request opened from the branch since: the deferral isn't resumed.
	var forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	a.exec2(`INSERT INTO pull_requests(forge_id, repo, number, title, head_ref, base_ref, head_sha, state, created_at, updated_at)
		VALUES (?, 'acme/app', 7, 'Opened since', 'wp-carry', 'main', ?, 'open', ?, ?)`, forgeID, shippedHead, now+10, now+10)
	if bp := carry(taskA.ID); bp.Message != "" {
		t.Fatalf("resume after a pull request opened from the branch = %+v, want nothing carried", bp)
	}
	a.exec2(`DELETE FROM pull_requests WHERE number = 7`)

	// A later round of the task on the branch went on from the deferral.
	a.exec2(`INSERT INTO work_log(id, issue_id, project_id, kind, state, before_pr, created_at, updated_at) VALUES (101, ?, ?, 'review', ?, ?, ?, ?)`,
		taskA.ID, a.p.ID, RoundDone, `{"repo":"acme/app","branch":"wp-carry","message":"later"}`, now+20, now+20)
	if bp := carry(taskA.ID); bp.Message != "" {
		t.Fatalf("resume after a later round went on = %+v, want nothing carried", bp)
	}
	// Deferred again after it: that newest deferral is resumed.
	deferred(102, taskA.ID, now+30)
	if bp := carry(taskA.ID); bp.Message != "M1" {
		t.Fatalf("resume of the newest deferral = %+v, want M1", bp)
	}
}

// TestPRQuotaSkipArmHoldWorkLogClausePositiveAndNegative proves Audit #4629.17
// (WP-2393): prQuotaSkipArmHold's work_log subquery refuses to lift the hold
// for a later quota-skipped round and DOES lift it for a later clean pre-PR
// round whose audit covered the same (repo, branch, head_sha) with commit_count > 0.
func TestPRQuotaSkipArmHoldWorkLogClausePositiveAndNegative(t *testing.T) {
	a, _, g := firstEnv(t)
	a.s.Forges = sameRepoForge{g}

	now := a.clockNow().UnixMilli()
	var forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	var prID int64
	if err := a.s.db.W.QueryRow(`INSERT INTO pull_requests(forge_id, repo, number, title, head_ref, base_ref, head_sha, state, created_at, updated_at)
		VALUES (?, 'acme/app', 42, 'Test PR', 'wp-arm-hold', 'main', ?, 'open', ?, ?) RETURNING id`,
		forgeID, shippedHead, now, now).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	// Seed initial quota-skip event on round 10.
	bpJSON := fmt.Sprintf(`{"repo":"acme/app","branch":"wp-arm-hold","head_sha":"%s"}`, shippedHead)
	a.exec2(`INSERT INTO work_log(id, kind, state, audit_note, before_pr, created_at, updated_at)
		VALUES (10, 'review', 'skipped', ?, ?, ?, ?)`,
		quotaSkippedNote+": five-hour at 90%", bpJSON, now, now)
	a.exec2(`INSERT INTO review_quota_events(project_id, round_id, user_id, repo, branch, head_sha, strategy, trigger_source, reason, created_at)
		VALUES (?, 10, ?, 'acme/app', 'wp-arm-hold', ?, ?, 'openllms_failed', 'five-hour at 90%', ?)`,
		a.p.ID, a.admin.User.ID, shippedHead, QuotaStrategySkipped, now)

	held, _, err := a.s.prQuotaSkipArmHold(a.ctx, prID)
	if err != nil || !held {
		t.Fatalf("initial prQuotaSkipArmHold = (%v, %v), want (true, nil)", held, err)
	}

	// Negative case: a later done round marked as quota-skipped must NOT lift the hold.
	var skippedAuditID int64
	if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, commit_count, request_key, owner_id, created_at, finished_at)
		VALUES (?, ?, 'acme/app', 'branch', 'wp-arm-hold', ?, ?, 1, 'review-round:20', ?, ?, ?) RETURNING id`,
		a.p.ID, forgeID, shippedHead, AuditDone, a.admin.User.ID, now+1000, now+1000).Scan(&skippedAuditID); err != nil {
		t.Fatal(err)
	}
	a.exec2(`INSERT INTO work_log(id, kind, state, audit_id, audit_note, before_pr, created_at, updated_at)
		VALUES (20, 'review', 'done', ?, ?, ?, ?, ?)`,
		skippedAuditID, quotaSkippedNote+": five-hour at 90%", bpJSON, now+1000, now+1000)

	held, _, err = a.s.prQuotaSkipArmHold(a.ctx, prID)
	if err != nil || !held {
		t.Fatalf("prQuotaSkipArmHold after quota-skipped round = (%v, %v), want (true, nil)", held, err)
	}

	// Positive case: a later clean pre-PR round (no pr_id on audit) covering
	// the same head_sha with commit_count > 0 MUST lift the hold.
	var cleanAuditID int64
	if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, commit_count, request_key, owner_id, created_at, finished_at)
		VALUES (?, ?, 'acme/app', 'branch', 'wp-arm-hold', ?, ?, 2, 'review-round:30', ?, ?, ?) RETURNING id`,
		a.p.ID, forgeID, shippedHead, AuditDone, a.admin.User.ID, now+2000, now+2000).Scan(&cleanAuditID); err != nil {
		t.Fatal(err)
	}
	a.exec2(`INSERT INTO work_log(id, kind, state, audit_id, audit_note, before_pr, created_at, updated_at)
		VALUES (30, 'review', 'done', ?, '', ?, ?, ?)`,
		cleanAuditID, bpJSON, now+2000, now+2000)

	held, _, err = a.s.prQuotaSkipArmHold(a.ctx, prID)
	if err != nil || held {
		t.Fatalf("prQuotaSkipArmHold after clean work_log round = (%v, %v), want (false, nil)", held, err)
	}
}
