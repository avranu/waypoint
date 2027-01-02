package core

import (
	"testing"
	"time"
)

// TestLaterResetDoesNotShadowFresherExhaustedWindow reproduces the WP-2683
// #7925 shadowing failure on the existing public API: an older reading from a
// window with a later resets_at must not shadow a fresher, still-active 100%
// exhausted reading with an earlier resets_at.
func TestLaterResetDoesNotShadowFresherExhaustedWindow(t *testing.T) {
	a := newAPEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("claude")},
		Merge:  true,
	}); err != nil {
		t.Fatal(err)
	}
	base := a.clockNow()
	earlyReset := base.Add(24 * time.Hour).UnixMilli()
	lateReset := base.Add(72 * time.Hour).UnixMilli()

	// Earlier time: a low 10% reading with a later resets_at (+72h).
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-b",
		Session:  "sess-b",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: lateReset},
	}); err != nil {
		t.Fatal(err)
	}

	// 8 hours later (> quota.Fresh): active account with earlier resets_at (+24h)
	// reports 100% exhaustion.
	a.setClock(base.Add(8 * time.Hour))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-a",
		Session:  "sess-a",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: earlyReset},
	}); err != nil {
		t.Fatal(err)
	}

	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.WeekPercent == nil || *ov.Meter.WeekPercent != 100 {
		t.Fatalf("Claude WeekPercent = %v, want 100 (must not be shadowed by older 10%% reading with later resets_at)", ov.Meter.WeekPercent)
	}
	if ov.Meter.PausedBecause == "" {
		t.Fatalf("Claude autopilot must be paused at 100%%, got PausedBecause=%q", ov.Meter.PausedBecause)
	}
}

// TestConcurrentMultiAccountExhaustedNotShadowedByLaterReset verifies that
// keying quota_samples by OAuth account prevents a concurrent second account
// with a later resets_at (at 10%) from dropping or shadowing a 100%-exhausted
// active account in AutopilotOverview and UsageOverview (WP-2683 #7925).
func TestConcurrentMultiAccountExhaustedNotShadowedByLaterReset(t *testing.T) {
	a := newAPEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("claude")},
		Merge:  true,
	}); err != nil {
		t.Fatal(err)
	}
	base := a.clockNow()
	acctAReset := base.Add(24 * time.Hour).UnixMilli()
	acctBReset := base.Add(72 * time.Hour).UnixMilli()

	// Account B (resets +72h) posts 10% first.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-b",
		Account:  "acct-b-uuid",
		Session:  "claude-cache",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: acctBReset},
	}); err != nil {
		t.Fatal(err)
	}

	// 5 minutes later, Account A (resets +24h, earlier!) posts 100%.
	a.setClock(base.Add(5 * time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-a",
		Account:  "acct-a-uuid",
		Session:  "claude-cache",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: acctAReset},
	}); err != nil {
		t.Fatal(err)
	}

	// Even if Account B posts 10% again 10 minutes later, both accounts are fresh
	// so Account A's 100% exhaustion still surfaces rather than being shadowed.
	a.setClock(base.Add(25 * time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-b",
		Account:  "acct-b-uuid",
		Session:  "claude-cache",
		SevenDay: &QuotaWindow{Percent: 12, ResetsAt: acctBReset},
	}); err != nil {
		t.Fatal(err)
	}

	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.WeekPercent == nil || *ov.Meter.WeekPercent != 100 {
		t.Fatalf("Claude WeekPercent = %v, want 100", ov.Meter.WeekPercent)
	}
	if ov.Meter.PausedBecause == "" {
		t.Fatalf("expected Claude autopilot paused at 100%%, got %q", ov.Meter.PausedBecause)
	}
	if ov.Meter.QuotaStale {
		t.Fatalf("expected fresh 100%% reading not marked stale")
	}

	usage, err := a.s.UsageOverview(a.ctx, a.admin, UsageQuery{Days: 7})
	if err != nil || usage.Quota == nil || len(usage.Quota.Windows) == 0 {
		t.Fatalf("UsageOverview quota missing: %+v err=%v", usage, err)
	}
	if got := usage.Quota.Windows[0].Percent; got != 100 {
		t.Fatalf("UsageOverview seven_day percent = %.1f, want 100", got)
	}
	if got := usage.Quota.Windows[0].Machine; got != "box-a" {
		t.Fatalf("UsageOverview seven_day machine = %q, want %q (must match selected account, not newer Account B)", got, "box-a")
	}

	// Even 7h later (> quota.Fresh), Account A's active 100% window cannot
	// un-exhaust before reset, so it remains selected over Account B's fresh 15%.
	a.setClock(base.Add(8 * time.Hour))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-b",
		Account:  "acct-b-uuid",
		Session:  "claude-cache",
		SevenDay: &QuotaWindow{Percent: 15, ResetsAt: acctBReset},
	}); err != nil {
		t.Fatal(err)
	}
	ov, err = a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.WeekPercent == nil || *ov.Meter.WeekPercent != 100 || !ov.Meter.QuotaStale {
		t.Fatalf("stale-but-active exhausted Account A must remain selected: pct=%v stale=%v, want 100 true", ov.Meter.WeekPercent, ov.Meter.QuotaStale)
	}

	// Once Account A's reset passes, Account B immediately takes over in both
	// AutopilotOverview and UsageOverview.
	a.setClock(base.Add(25 * time.Hour))
	ov, err = a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.WeekPercent == nil || *ov.Meter.WeekPercent != 15 {
		t.Fatalf("after Account A reset passed, WeekPercent = %v, want 15", ov.Meter.WeekPercent)
	}
	usage, err = a.s.UsageOverview(a.ctx, a.admin, UsageQuery{Days: 7})
	if err != nil || usage.Quota == nil || len(usage.Quota.Windows) == 0 {
		t.Fatalf("UsageOverview after reset missing: %+v err=%v", usage, err)
	}
	if got := usage.Quota.Windows[0].Percent; got != 15 {
		t.Fatalf("UsageOverview after Account A reset = %.1f, want 15 (must select at now, not maxAt)", got)
	}
}

// TestUsageOverviewAndAutopilotAgreeAcrossFreshnessBoundary verifies that when
// Account A is stale and non-exhausted (50% 8h ago) while Account B is fresh
// (15% 2h ago), both AutopilotOverview and UsageOverview select Account B using
// current time rather than maxAt (WP-2683).
func TestUsageOverviewAndAutopilotAgreeAcrossFreshnessBoundary(t *testing.T) {
	a := newAPEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("claude")},
		Merge:  true,
	}); err != nil {
		t.Fatal(err)
	}
	base := a.clockNow()
	resetA := base.Add(48 * time.Hour).UnixMilli()
	resetB := base.Add(96 * time.Hour).UnixMilli()

	// Account A posts 50% at t=0.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-a", Account: "acct-a", Session: "s-a",
		SevenDay: &QuotaWindow{Percent: 50, ResetsAt: resetA},
	}); err != nil {
		t.Fatal(err)
	}
	// Account B posts 15% at t=5h (within quota.Fresh of A at maxAt=5h).
	a.setClock(base.Add(5 * time.Hour))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-b", Account: "acct-b", Session: "s-b",
		SevenDay: &QuotaWindow{Percent: 15, ResetsAt: resetB},
	}); err != nil {
		t.Fatal(err)
	}
	// At t=7h: A is 7h old (stale, non-exhausted), B is 2h old (fresh).
	a.setClock(base.Add(7 * time.Hour))
	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := a.s.UsageOverview(a.ctx, a.admin, UsageQuery{Days: 7})
	if err != nil || usage.Quota == nil || len(usage.Quota.Windows) == 0 {
		t.Fatalf("UsageOverview missing: %+v err=%v", usage, err)
	}
	if ov.Meter.WeekPercent == nil || *ov.Meter.WeekPercent != 15 {
		t.Fatalf("Autopilot WeekPercent = %v, want 15", ov.Meter.WeekPercent)
	}
	if got := usage.Quota.Windows[0].Percent; got != 15 {
		t.Fatalf("UsageOverview seven_day = %.1f, want 15 (must agree with autopilot at now)", got)
	}
}

// TestMultiAccountQuotaLinesAndTripwirePreserved verifies quotaLinesForPool
// returns all accounts' lines (for Quota Guard) and checkQuotaJump evaluates
// jumps on the posting account's own series even when another account is 100%.
func TestMultiAccountQuotaLinesAndTripwirePreserved(t *testing.T) {
	a := newAPEnv(t)
	base := a.clockNow()
	resetA := base.Add(24 * time.Hour).UnixMilli()
	resetB := base.Add(72 * time.Hour).UnixMilli()

	// Account A is at 100%.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-a", Account: "acct-a", Session: "s-a",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: resetA},
	}); err != nil {
		t.Fatal(err)
	}
	// Account B jumps +20% in 10 minutes (default jump threshold is 10%).
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-b", Account: "acct-b", Session: "s-b",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: resetB},
	}); err != nil {
		t.Fatal(err)
	}
	a.setClock(base.Add(10 * time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-b", Account: "acct-b", Session: "s-b",
		SevenDay: &QuotaWindow{Percent: 30, ResetsAt: resetB},
	}); err != nil {
		t.Fatal(err)
	}

	// quotaLinesForPool must retain both accounts' lines.
	lines, err := quotaLinesForPool(a.ctx, a.s.db.R, a.admin.User.ID, QuotaPoolClaude, "seven_day", base.Add(-quotaWeek).UnixMilli(), base.Add(time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("quotaLinesForPool len = %d, want 2 (both accounts preserved for Quota Guard)", len(lines))
	}

	// Quota jump alert must have fired for Account B's +20% jump despite Account A at 100%.
	var alertAt int64
	if err := a.s.db.R.QueryRow(`SELECT at FROM quota_alerts WHERE user_id = ?`, a.admin.User.ID).Scan(&alertAt); err != nil || alertAt == 0 {
		t.Fatalf("expected quota_alerts row for Account B's +20%% jump, got at=%d err=%v", alertAt, err)
	}
}

// TestSingleNamedAccountNotShadowedByUnkeyedLaterResetAccount verifies that
// with one named account (100%, reset +24h) and an unkeyed legacy writer from
// a different account (10%, reset +72h), the unkeyed later-reset sample does
// not merge into the named account or shadow its 100% exhaustion (WP-2683).
func TestSingleNamedAccountNotShadowedByUnkeyedLaterResetAccount(t *testing.T) {
	a := newAPEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("claude")},
		Merge:  true,
	}); err != nil {
		t.Fatal(err)
	}
	base := a.clockNow()
	earlyReset := base.Add(24 * time.Hour).UnixMilli()
	lateReset := base.Add(72 * time.Hour).UnixMilli()

	// Named account A reports 100% (resets +24h).
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-a", Account: "acct-a", Session: "claude-cache",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: earlyReset},
	}); err != nil {
		t.Fatal(err)
	}
	// 5m later, unkeyed legacy client from another account reports 10% (resets +72h).
	a.setClock(base.Add(5 * time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "old-box", Session: "legacy-tui",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: lateReset},
	}); err != nil {
		t.Fatal(err)
	}

	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.WeekPercent == nil || *ov.Meter.WeekPercent != 100 {
		t.Fatalf("WeekPercent = %v, want 100 (unkeyed later-reset sample must not shadow single named account)", ov.Meter.WeekPercent)
	}
	if ov.Meter.PausedBecause == "" {
		t.Fatalf("expected Claude autopilot paused at 100%%, got %q", ov.Meter.PausedBecause)
	}
}

// TestUnkeyedJumpTriggersAlertWhenFoldedIntoMultiAccount verifies checkQuotaJump
// still fires when an unkeyed (account="") reading is folded into a matching
// named account in a multi-account setup (WP-2683).
func TestUnkeyedJumpTriggersAlertWhenFoldedIntoMultiAccount(t *testing.T) {
	a := newAPEnv(t)
	base := a.clockNow()
	resetA := base.Add(24 * time.Hour).UnixMilli()
	resetB := base.Add(72 * time.Hour).UnixMilli()

	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-a", Account: "acct-a", Session: "s-a",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: resetA},
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-b", Account: "acct-b", Session: "s-b",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: resetB},
	}); err != nil {
		t.Fatal(err)
	}
	// Legacy unkeyed client posts a +25% jump matching Account B's reset.
	a.setClock(base.Add(10 * time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "legacy-box", Session: "legacy-tui",
		SevenDay: &QuotaWindow{Percent: 35, ResetsAt: resetB},
	}); err != nil {
		t.Fatal(err)
	}

	var alertAt int64
	if err := a.s.db.R.QueryRow(`SELECT at FROM quota_alerts WHERE user_id = ?`, a.admin.User.ID).Scan(&alertAt); err != nil || alertAt == 0 {
		t.Fatalf("expected quota_alerts row for folded unkeyed +25%% jump, got at=%d err=%v", alertAt, err)
	}
}

// TestQuotaGuardMultiAccountSeesExhaustedAccountPhase verifies that when
// Account A is 100% exhausted (reset +24h) and Account B is at 10% (reset +72h),
// Quota Guard's check and guardPhase report Account A's 100% / GuardPhaseOver
// rather than letting Account B's later reset mask it (WP-2683).
func TestQuotaGuardMultiAccountSeesExhaustedAccountPhase(t *testing.T) {
	a := newAPEnv(t)
	base := a.clockNow().UTC().Truncate(time.Hour)
	a.setClock(base)
	resetA := base.Add(24 * time.Hour).UnixMilli()
	resetB := base.Add(72 * time.Hour).UnixMilli()

	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-a", Account: "acct-a", Session: "s-a",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: resetA},
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-b", Account: "acct-b", Session: "s-b",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: resetB},
	}); err != nil {
		t.Fatal(err)
	}

	a.setClock(base.Add(2 * time.Hour))
	check, err := a.s.quotaGuardCheck(a.ctx, a.admin.User.ID, base, base.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if check.WeekPercent == nil || *check.WeekPercent != 100 {
		t.Fatalf("quotaGuardCheck WeekPercent = %v, want 100 (must not be masked by later-reset Account B)", check.WeekPercent)
	}
	if len(check.Hours) < 2 || check.Hours[1].Phase != GuardPhaseOver {
		t.Fatalf("quotaGuardCheck hour[1].Phase = %+v, want %q", check.Hours, GuardPhaseOver)
	}
}

// TestUnkeyedJumpAlertWithOtherUnkeyedWindowPresent verifies 6264.1: when
// byAcct[""] exists (e.g. from an unmatched prior-week unkeyed reading) and a
// legacy unkeyed jump folds into a matching named account, quotaLinesForAccount
// returns the folded named account's lines so checkQuotaJump still alerts.
func TestUnkeyedJumpAlertWithOtherUnkeyedWindowPresent(t *testing.T) {
	a := newAPEnv(t)
	base := a.clockNow()
	priorReset := base.Add(-48 * time.Hour).UnixMilli()
	curReset := base.Add(72 * time.Hour).UnixMilli()

	// Prior-week unkeyed reading stays in byAcct[""] during the 7d pass.
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine, session, account) VALUES (?,?,?,?,?,?,?,?,?)`,
		a.admin.User.ID, base.Add(-72*time.Hour).UnixMilli(), QuotaPoolClaude, "seven_day", 40, priorReset, "old-box", "old-tui", ""); err != nil {
		t.Fatal(err)
	}
	// Current week named account starts at 10%.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-a", Account: "acct-a", Session: "claude-cache",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: curReset},
	}); err != nil {
		t.Fatal(err)
	}
	// Unkeyed legacy client posts a +25% jump matching acct-a's current week reset.
	a.setClock(base.Add(10 * time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "old-box", Session: "legacy-tui",
		SevenDay: &QuotaWindow{Percent: 35, ResetsAt: curReset},
	}); err != nil {
		t.Fatal(err)
	}

	var alertAt int64
	if err := a.s.db.R.QueryRow(`SELECT at FROM quota_alerts WHERE user_id = ?`, a.admin.User.ID).Scan(&alertAt); err != nil || alertAt == 0 {
		t.Fatalf("expected quota_alerts row despite unmatched prior-week unkeyed row in byAcct[\"\"], got at=%d err=%v", alertAt, err)
	}
}

// TestQuotaGuardMultiAccountFiveHourAndEarlySpend verifies 6264.2: guardPhase
// checks five_hour via guardActiveLineAt (not last reset-sorted line) and
// guardEarlySpend selects the active week line via guardActiveLineAt.
func TestQuotaGuardMultiAccountFiveHourAndEarlySpend(t *testing.T) {
	a := newAPEnv(t)
	base := a.clockNow().UTC().Truncate(time.Hour)
	a.setClock(base)

	// Account A: 5h at 100% (resets +2h), 7d at 50% (resets +4h, inside 12h spend-left window).
	// Account B: 5h at 10% (resets +5h), 7d at 10% (resets +72h, outside spend-left window).
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-a",
		Account:  "acct-a",
		Session:  "s-a",
		FiveHour: &QuotaWindow{Percent: 100, ResetsAt: base.Add(2 * time.Hour).UnixMilli()},
		SevenDay: &QuotaWindow{Percent: 50, ResetsAt: base.Add(4 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-b",
		Account:  "acct-b",
		Session:  "s-b",
		FiveHour: &QuotaWindow{Percent: 10, ResetsAt: base.Add(5 * time.Hour).UnixMilli()},
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: base.Add(72 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}

	// Record a spend-left autopilot start at base+30m (3.5h before Account A's reset -> legitimate!).
	if _, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps(user_id, project_id, state, reason, stop_at, created_at, due_at, updated_at, spend) VALUES (?,?,?,?,?,?,?,?,1)`,
		a.admin.User.ID, a.p.ID, StepStarted, "", base.Add(30*time.Minute).UnixMilli(), base.Add(30*time.Minute).UnixMilli(), base.Add(30*time.Minute).UnixMilli(), base.Add(30*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	a.setClock(base.Add(2 * time.Hour))
	check, err := a.s.quotaGuardCheck(a.ctx, a.admin.User.ID, base, base.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(check.Hours) < 2 || check.Hours[1].Phase != GuardPhaseOver {
		t.Fatalf("five_hour 100%% on Account A masked by Account B: hours=%+v, want hour[1].Phase=%q", check.Hours, GuardPhaseOver)
	}
	if len(check.EarlySpend) != 0 {
		t.Fatalf("legitimate spend-left start on Account A falsely flagged as EarlySpend: %+v", check.EarlySpend)
	}
}

// TestRollingUpgradeLegacyEmptyAccountMergesWithKeyedAccount verifies that an
// un-upgraded idle TUI session (account="") repeating 10% on the same window
// cannot overwrite or shadow an upgraded runner's 100% reading (account="uuid").
func TestRollingUpgradeLegacyEmptyAccountMergesWithKeyedAccount(t *testing.T) {
	a := newAPEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("claude")},
		Merge:  true,
	}); err != nil {
		t.Fatal(err)
	}
	base := a.clockNow()
	reset := base.Add(24 * time.Hour).UnixMilli()

	// Legacy idle TUI session (account="") posts 10% early.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "runner1",
		Session:  "idle-tui-1",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: reset},
	}); err != nil {
		t.Fatal(err)
	}

	// Upgraded runner posts 100% with account UUID on the same window.
	a.setClock(base.Add(2 * time.Hour))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "runner2",
		Account:  "acct-a-uuid",
		Session:  "claude-cache",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: reset},
	}); err != nil {
		t.Fatal(err)
	}

	// Legacy idle TUI repeats 10% 30m later.
	a.setClock(base.Add(2*time.Hour + 30*time.Minute))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "runner1",
		Session:  "idle-tui-1",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: reset},
	}); err != nil {
		t.Fatal(err)
	}

	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.WeekPercent == nil || *ov.Meter.WeekPercent != 100 {
		t.Fatalf("WeekPercent = %v, want 100 (legacy idle TUI repeat must not regress keyed 100%% reading)", ov.Meter.WeekPercent)
	}
}

// TestStaleNonExhaustedPoolExcludedFromCombinedPacing proves a multi-day-old
// non-exhausted Claude reading does not drag down combined weekly pacing while
// fresh pools are active, whereas a stale 100%-exhausted pool still counts.
func TestStaleNonExhaustedPoolExcludedFromCombinedPacing(t *testing.T) {
	a := newAPEnv(t)
	base := a.clockNow()
	weekReset := base.Add(5 * 24 * time.Hour).UnixMilli()

	// Claude sampled 48h ago at 10%.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Session:  "old-tui",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: weekReset},
	}); err != nil {
		t.Fatal(err)
	}

	// 48h later: Antigravity Gemini reports a fresh 50% reading.
	a.setClock(base.Add(48 * time.Hour))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 50, ResetsAt: weekReset},
	}); err != nil {
		t.Fatal(err)
	}

	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.CombinedPoolCount != 1 {
		t.Fatalf("CombinedPoolCount = %d, want 1 (48h-stale 10%% Claude pool must not skew combined pace)", ov.Meter.CombinedPoolCount)
	}
	if ov.Meter.CombinedWeekPercent == nil || *ov.Meter.CombinedWeekPercent != 50 {
		t.Fatalf("CombinedWeekPercent = %v, want 50", ov.Meter.CombinedWeekPercent)
	}
	var claudePool *AutopilotQuotaPool
	for _, p := range ov.Meter.Pools {
		if p.Pool == QuotaPoolClaude {
			claudePool = p
		}
	}
	if claudePool == nil || !claudePool.QuotaStale {
		t.Fatalf("expected Claude pool to be marked QuotaStale=true, got %+v", claudePool)
	}

	// Contrast: if Claude was 100% exhausted 8h ago (still stale, before reset),
	// it stays included in combined pacing (75% = avg of 100 and 50).
	a.setClock(base.Add(48 * time.Hour))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Session:  "claude-cache",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: weekReset},
	}); err != nil {
		t.Fatal(err)
	}
	a.setClock(base.Add(56 * time.Hour))
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 50, ResetsAt: weekReset},
	}); err != nil {
		t.Fatal(err)
	}
	ov, err = a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.CombinedPoolCount != 2 || ov.Meter.CombinedWeekPercent == nil || *ov.Meter.CombinedWeekPercent != 75 {
		t.Fatalf("stale exhausted pool should count in combined pacing: count=%d pct=%v, want 2 and 75", ov.Meter.CombinedPoolCount, ov.Meter.CombinedWeekPercent)
	}
}

// TestRecordQuotaPreservesCachedTimestampWithinFresh proves a cached local
// quota reading fetched 2h ago keeps its true observation timestamp rather than
// being stamped as now.
func TestRecordQuotaPreservesCachedTimestampWithinFresh(t *testing.T) {
	a := newAPEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("claude")},
		Merge:  true,
	}); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow()
	fetchedAt := now.Add(-2 * time.Hour)
	weekReset := now.Add(24 * time.Hour).UnixMilli()

	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-a",
		Account:  "acct-a-uuid",
		Session:  "claude-cache",
		At:       fetchedAt.UnixMilli(),
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: weekReset},
	}); err != nil {
		t.Fatal(err)
	}

	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.QuotaSampled == nil || !ov.Meter.QuotaSampled.Equal(fetchedAt.UTC()) {
		t.Fatalf("QuotaSampled = %v, want %v (true cached fetch timestamp)", ov.Meter.QuotaSampled, fetchedAt.UTC())
	}

	// An explicitly stale reading (in.At <= now - quota.Fresh) must be dropped
	// rather than silently re-stamped as fresh at now.
	staleFetchedAt := now.Add(-6*time.Hour - time.Second)
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box-a",
		Account:  "acct-a-uuid",
		Session:  "claude-cache",
		At:       staleFetchedAt.UnixMilli(),
		SevenDay: &QuotaWindow{Percent: 25, ResetsAt: weekReset},
	}); err != nil {
		t.Fatal(err)
	}
	ov, err = a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.QuotaSampled == nil || !ov.Meter.QuotaSampled.Equal(fetchedAt.UTC()) {
		t.Fatalf("stale in.At re-stamped as fresh: QuotaSampled = %v, want %v", ov.Meter.QuotaSampled, fetchedAt.UTC())
	}
}

// TestUsageOverviewMachineScopedToSelectedAccount verifies that UsageOverview
// attributes Machine strictly to the selected account even when another account
// posted at the exact same timestamp and overlapping reset window (WP-2683).
func TestUsageOverviewMachineScopedToSelectedAccount(t *testing.T) {
	a := newAPEnv(t)
	now := a.clockNow()
	reset := now.Add(24 * time.Hour).UnixMilli()

	// Account A (100%) on box-a and Account B (10%) on box-b at the same timestamp
	// and matching reset window (B inserted second -> higher row id).
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-a", Account: "acct-a", Session: "s-a",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: reset},
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine: "box-b", Account: "acct-b", Session: "s-b",
		SevenDay: &QuotaWindow{Percent: 10, ResetsAt: reset},
	}); err != nil {
		t.Fatal(err)
	}

	usage, err := a.s.UsageOverview(a.ctx, a.admin, UsageQuery{Days: 7})
	if err != nil || usage.Quota == nil || len(usage.Quota.Windows) == 0 {
		t.Fatalf("UsageOverview missing: %+v err=%v", usage, err)
	}
	if got := usage.Quota.Windows[0].Machine; got != "box-a" {
		t.Fatalf("UsageOverview Machine = %q, want %q (must filter by selected account)", got, "box-a")
	}

	// Legacy empty-account branch (acct == ""): when an unkeyed sample wins
	// selection and shares timestamp/reset with named accounts, Machine must
	// strictly filter account = '' and attribute the unkeyed sample's machine.
	a2 := newAPEnv(t)
	now2 := a2.clockNow()
	reset2 := now2.Add(48 * time.Hour).UnixMilli()
	// Two named accounts sharing reset2 so the unkeyed sample stays in acct == ""
	// (ambiguous match, matches == 2) rather than folding into one named account.
	// Insert unkeyed first so named accounts have higher row IDs at the same at/reset.
	for _, rec := range []struct {
		machine, account string
		pct              float64
	}{
		{"legacy-box", "", 95},
		{"box-a", "acct-a", 10},
		{"box-b", "acct-b", 20},
	} {
		if err := a2.s.RecordQuota(a2.ctx, a2.admin, UsageQuotaInput{
			Machine: rec.machine, Account: rec.account, Session: "s-" + rec.machine,
			SevenDay: &QuotaWindow{Percent: rec.pct, ResetsAt: reset2},
		}); err != nil {
			t.Fatal(err)
		}
	}
	usage2, err := a2.s.UsageOverview(a2.ctx, a2.admin, UsageQuery{Days: 7})
	if err != nil || usage2.Quota == nil || len(usage2.Quota.Windows) == 0 {
		t.Fatalf("UsageOverview (empty account) missing: %+v err=%v", usage2, err)
	}
	if got := usage2.Quota.Windows[0].Machine; got != "legacy-box" {
		t.Fatalf("UsageOverview empty-account Machine = %q, want %q", got, "legacy-box")
	}
}
