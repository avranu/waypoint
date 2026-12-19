package core

import (
	"testing"
	"time"
)

// TestReviewQuotaStatsHandlesNullWorkLogCounts verifies WP-2516: a completed
// post-reset work_log review row whose nullable found/fixed/rejected columns
// are NULL must not fail GetReviewQuotaStats with a SQL scan error (HTTP 500).
func TestReviewQuotaStatsHandlesNullWorkLogCounts(t *testing.T) {
	a, _ := auditAPEnv(t)
	now := a.clockNow().UTC().Truncate(time.Hour)
	a.setClock(now)

	exAt := now.UnixMilli()
	resAt := now.Add(time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO review_quota_events(
			project_id, user_id, repo, strategy, trigger_source, reason, quota_window,
			reset_at, exhausted_mid_turn, exhausted_at, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		a.p.ID, a.admin.User.ID, "acme/app", QuotaStrategyMidTurnExhausted, QuotaTriggerSessionTurn,
		"hit 100%", "five_hour", resAt, 1, exAt, exAt); err != nil {
		t.Fatal(err)
	}
	// Completed review row with NULL found/fixed/rejected, plus one populated row.
	endedNull := now.Add(2 * time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(
			project_id, user_id, kind, state, found, fixed, rejected, created_at, updated_at, ended_at)
		VALUES (?, ?, 'review', 'done', NULL, NULL, NULL, ?, ?, ?)`,
		a.p.ID, a.admin.User.ID, endedNull, endedNull, endedNull); err != nil {
		t.Fatal(err)
	}
	endedPop := now.Add(3 * time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(
			project_id, user_id, kind, state, found, fixed, rejected, created_at, updated_at, ended_at)
		VALUES (?, ?, 'review', 'done', 4, 3, 1, ?, ?, ?)`,
		a.p.ID, a.admin.User.ID, endedPop, endedPop, endedPop); err != nil {
		t.Fatal(err)
	}

	a.setClock(now.Add(6 * time.Hour))
	stats, err := a.s.GetReviewQuotaStats(a.ctx, a.admin, a.p.Key, 30, true)
	if err != nil {
		t.Fatalf("GetReviewQuotaStats failed on NULL work_log counts: %v", err)
	}
	if stats.MidTurnExhausted.Events != 1 ||
		stats.MidTurnExhausted.PostResetReviewFindings != 4 ||
		stats.MidTurnExhausted.PostResetReviewFixed != 3 ||
		stats.MidTurnExhausted.PostResetReviewRejected != 1 {
		t.Fatalf("unexpected post-reset review totals: %+v", stats.MidTurnExhausted)
	}
	if len(stats.Rows) != 1 || stats.Rows[0].PostResetReviewFindings != 4 || stats.Rows[0].PostResetReviewFixed != 3 {
		t.Fatalf("unexpected row totals: %+v", stats.Rows)
	}
}
