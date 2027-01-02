package pipeline

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/kernel/kerneltest"
)

func ptrBool(v bool) *bool    { return &v }
func ptrStr(v string) *string { return &v }
func ptrInt(v int) *int       { return &v }

func TestThreeTierSparseInheritanceAndOptOut(t *testing.T) {
	// 1. Baseline system default: expanded=false, all 9 checks enabled.
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})
	if eff.ExpandedChecks {
		t.Fatalf("expected system default expanded_checks=false")
	}
	if prov.ExpandedChecks != SourceSystem {
		t.Fatalf("expected provenance system, got %q", prov.ExpandedChecks)
	}
	if !eff.Checks["tests"].Enabled {
		t.Fatalf("expected tests enabled by default")
	}

	// 2. User opts in via User Settings -> applies across all projects & repos.
	user := UserDefaults{
		UserID:         7,
		ExpandedChecks: true,
		Overrides: ConfigOverride{
			Checks: map[string]CheckOverride{
				"design": {Model: ptrStr("sonnet")},
			},
		},
	}
	eff, prov = Merge(user, ConfigOverride{}, ConfigOverride{})
	if !eff.ExpandedChecks || prov.ExpandedChecks != SourceUser {
		t.Fatalf("expected user opt-in expanded=true from user, got %v (%s)", eff.ExpandedChecks, prov.ExpandedChecks)
	}
	if eff.Checks["design"].Model != "sonnet" || prov.Checks["design"] != SourceUser {
		t.Fatalf("expected design model sonnet from user, got %+v (%s)", eff.Checks["design"], prov.Checks["design"])
	}

	// 3. Single repo opts OUT of expanded checks & disables 'claims', while
	//    inheriting 'design' model from user and all other checks from system.
	repoOv := ConfigOverride{
		ExpandedChecks: ptrBool(false),
		Checks: map[string]CheckOverride{
			"claims": {Enabled: ptrBool(false)},
		},
	}
	eff, prov = Merge(user, ConfigOverride{}, repoOv)
	if eff.ExpandedChecks || prov.ExpandedChecks != SourceRepo {
		t.Fatalf("expected repo opt-out expanded=false from repo, got %v (%s)", eff.ExpandedChecks, prov.ExpandedChecks)
	}
	if eff.Checks["claims"].Enabled || prov.Checks["claims"] != SourceRepo {
		t.Fatalf("expected claims disabled at repo layer, got %+v (%s)", eff.Checks["claims"], prov.Checks["claims"])
	}
	if eff.Checks["design"].Model != "sonnet" || !eff.Checks["design"].Enabled || prov.Checks["design"] != SourceUser {
		t.Fatalf("partial repo override must preserve inherited user design setting, got %+v (%s)", eff.Checks["design"], prov.Checks["design"])
	}
	if !eff.Checks["tests"].Enabled || prov.Checks["tests"] != SourceSystem {
		t.Fatalf("partial repo override must preserve system tests setting, got %+v (%s)", eff.Checks["tests"], prov.Checks["tests"])
	}
}

func TestValidateOverrideRejectsBadInputsAndCLIFlags(t *testing.T) {
	if err := ValidateOverride(ConfigOverride{
		Checks: map[string]CheckOverride{"unknown_check": {Enabled: ptrBool(false)}},
	}); err == nil {
		t.Fatalf("expected unknown check error")
	}
	for _, bad := range []string{"--evil-flag", "-m", "haiku; rm -rf /", "model with space"} {
		if err := ValidateOverride(ConfigOverride{
			Checks: map[string]CheckOverride{"tests": {Model: ptrStr(bad)}},
		}); err == nil {
			t.Fatalf("expected model %q to be rejected", bad)
		}
	}
	if err := ValidateOverride(ConfigOverride{
		Checks: map[string]CheckOverride{"tests": {Model: ptrStr("claude-sonnet-5-5")}},
	}); err != nil {
		t.Fatalf("unexpected validation error for valid model: %v", err)
	}
	// Boundary checks for loop.max_rounds: [1, MaxLoopRounds (50)].
	for _, valid := range []int{1, DefaultLoopMaxRounds, MaxLoopRounds} {
		if err := ValidateOverride(ConfigOverride{
			Loop: &LoopPolicyOverride{MaxRounds: ptrInt(valid)},
		}); err != nil {
			t.Fatalf("expected loop.max_rounds=%d to be accepted, got %v", valid, err)
		}
	}
	for _, invalid := range []int{0, -1, MaxLoopRounds + 1} {
		if err := ValidateOverride(ConfigOverride{
			Loop: &LoopPolicyOverride{MaxRounds: ptrInt(invalid)},
		}); err == nil {
			t.Fatalf("expected loop.max_rounds=%d to be rejected", invalid)
		}
	}
}

func TestNormalizeRepo(t *testing.T) {
	if got := NormalizeRepo("  Org/My-Repo.git/ "); got != "org/my-repo" {
		t.Fatalf("NormalizeRepo = %q, want org/my-repo", got)
	}
}

func TestStoreCRUDCASAuthAndServerDerivedEfficacy(t *testing.T) {
	env := kerneltest.New(t)
	ctx := context.Background()
	admin := env.User("alice", true)
	now := env.K.NowMS()

	res, err := env.K.DB.W.ExecContext(ctx,
		`INSERT INTO projects(key, name, created_at, updated_at) VALUES ('WP', 'Waypoint', ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("insert project: %v", err)
	}
	pid, _ := res.LastInsertId()

	st, svc := New(env.K, RoleChecker{
		ProjectIDByKey: func(_ context.Context, key string) (int64, error) {
			if key == "WP" {
				return pid, nil
			}
			return 0, kernel.ErrNotFound
		},
		RequireRead:  func(_ context.Context, _ *kernel.Actor, _ int64) error { return nil },
		RequireOwner: func(_ context.Context, _ *kernel.Actor, _ int64) error { return nil },
	})

	// 1. Agent shell using human's account MUST be refused (RequirePersonDirect, C2/H16).
	agentShell := &kernel.Actor{User: admin.User, AgentEnv: "claude"}
	if _, err := svc.SaveUserPipelineDefaults(ctx, agentShell, SaveUserDefaultsInput{
		ExpandedChecks: ptrBool(true),
	}); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("expected agent shell write to be forbidden, got %v", err)
	}
	if _, err := svc.SavePipeline(ctx, agentShell, "WP", "", SaveOverrideInput{
		Overrides: ConfigOverride{ExpandedChecks: ptrBool(false)},
	}); !errors.Is(err, kernel.ErrForbidden) {
		t.Fatalf("expected agent shell project write to be forbidden, got %v", err)
	}

	// 2. Direct human opts in via User Settings -> applies to all repos automatically.
	ud, err := svc.SaveUserPipelineDefaults(ctx, admin, SaveUserDefaultsInput{
		ExpectedVersion: ptrInt(0),
		ExpandedChecks:  ptrBool(true),
	})
	if err != nil || !ud.ExpandedChecks || ud.Version != 1 {
		t.Fatalf("SaveUserPipelineDefaults: %+v %v", ud, err)
	}
	// Stale version fails with ErrConflict (CAS).
	if _, err := svc.SaveUserPipelineDefaults(ctx, admin, SaveUserDefaultsInput{
		ExpectedVersion: ptrInt(0),
		ExpandedChecks:  ptrBool(false),
	}); !errors.Is(err, kernel.ErrConflict) {
		t.Fatalf("expected CAS conflict on user defaults, got %v", err)
	}

	// 3. Repo A inherits expanded=true; Repo B explicitly opts out (case-normalized).
	resA, err := svc.GetPipeline(ctx, admin, "WP", "Org/Repo-A")
	if err != nil || !resA.Effective.ExpandedChecks || resA.Source != SourceUser {
		t.Fatalf("Repo A should inherit user opt-in: %+v %v", resA, err)
	}
	resB, err := svc.SavePipeline(ctx, admin, "WP", "Org/Repo-B.git", SaveOverrideInput{
		ExpectedVersion: ptrInt(0),
		Overrides:       ConfigOverride{ExpandedChecks: ptrBool(false)},
	})
	if err != nil || resB.Repo != "org/repo-b" || resB.Effective.ExpandedChecks || resB.Source != SourceRepo || resB.Version != 1 {
		t.Fatalf("Repo B opt-out failed: %+v %v", resB, err)
	}
	// Concurrent save with wrong version returns ErrConflict.
	if _, err := svc.SavePipeline(ctx, admin, "WP", "org/repo-b", SaveOverrideInput{
		ExpectedVersion: ptrInt(0),
		Overrides:       ConfigOverride{ExpandedChecks: ptrBool(true)},
	}); !errors.Is(err, kernel.ErrConflict) {
		t.Fatalf("expected CAS conflict on repo override, got %v", err)
	}
	// Case-insensitive lookup finds same row (no duplicate).
	resB2, err := svc.GetPipeline(ctx, admin, "WP", "ORG/REPO-B")
	if err != nil || resB2.Effective.ExpandedChecks || len(resB2.RepoOverrides) != 1 {
		t.Fatalf("case-insensitive repo lookup failed: %+v %v", resB2, err)
	}

	// Resetting project scope MUST NOT delete repo-b override.
	if _, err := svc.ResetPipeline(ctx, admin, "WP", "", nil); err != nil {
		t.Fatalf("ResetPipeline project: %v", err)
	}
	resBAfter, err := svc.GetPipeline(ctx, admin, "WP", "org/repo-b")
	if err != nil || resBAfter.Effective.ExpandedChecks || resBAfter.Version != 1 {
		t.Fatalf("resetting project scope deleted repo override: %+v %v", resBAfter, err)
	}

	// 4. Server-derived check runs & SyncAuditMarksTx -> exact non-double-counted precision.
	fRes, err := env.K.DB.W.ExecContext(ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh', 'github', 'https://github.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert forge: %v", err)
	}
	fid, _ := fRes.LastInsertId()
	aRes, err := env.K.DB.W.ExecContext(ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/repo-a', 'branch', 'feat', 'done', 'grok', 'review-round:1', 'review', ?)`, pid, fid, admin.ID(), now)
	if err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	aid, _ := aRes.LastInsertId()

	if err := st.RecordCheckRunTx(ctx, env.K.DB.W, CheckRunRecord{
		ProjectID:      pid,
		Repo:           "Org/Repo-A",
		AuditID:        &aid,
		Phase:          PhasePreShip,
		Category:       CategoryLLMCheck,
		CheckName:      "tests",
		Model:          "haiku",
		Verdict:        VerdictFail,
		FindingsCount:  4,
		ConfirmedCount: 3,
		CostUSD:        0.004,
		DurationMS:     1200,
	}); err != nil {
		t.Fatalf("RecordCheckRunTx: %v", err)
	}
	if err := st.SyncAuditMarksTx(ctx, env.K.DB.W, aid, map[string]AuditCheckMarkCounts{
		"tests": {Fixed: 2, Rejected: 1},
	}); err != nil {
		t.Fatalf("SyncAuditMarksTx: %v", err)
	}
	rep, err := svc.PipelineEfficacy(ctx, admin, "WP", "org/repo-a", 30)
	if err != nil || rep.TotalRuns != 1 || len(rep.ByCheck) != 1 {
		t.Fatalf("PipelineEfficacy: %+v %v", rep, err)
	}
	chk := rep.ByCheck[0]
	// ConfirmationRate = 3/4 = 0.75; SettledPrecision = 2/(2+1) = 0.667; PriorWeight = (1+2)/(2+3) = 0.6
	if chk.ConfirmationRate != 0.75 || chk.SettledPrecision != 0.667 || chk.PriorWeight != 0.6 {
		t.Fatalf("unexpected precision math: %+v", chk)
	}
}

func TestEfficacyAlarmsFiltersResetCASAndUTF8(t *testing.T) {
	ctx := context.Background()
	env := kerneltest.New(t)
	admin := env.User("admin", true)
	nowMS := env.K.NowMS()
	res, err := env.K.DB.W.ExecContext(ctx,
		`INSERT INTO projects(key, name, created_at, updated_at) VALUES ('WP', 'Waypoint', ?, ?)`, nowMS, nowMS)
	if err != nil {
		t.Fatalf("insert project: %v", err)
	}
	pid, _ := res.LastInsertId()
	st, svc := New(env.K, RoleChecker{
		ProjectIDByKey: func(_ context.Context, key string) (int64, error) {
			if key == "WP" {
				return pid, nil
			}
			return 0, kernel.ErrNotFound
		},
		RequireRead:  func(_ context.Context, _ *kernel.Actor, _ int64) error { return nil },
		RequireOwner: func(_ context.Context, _ *kernel.Actor, _ int64) error { return nil },
	})

	// 1. Monotonic ResetOverride CAS + listRepoOverrides excludes reset repos (audit 2383.17).
	if _, err := svc.SavePipeline(ctx, admin, "WP", "org/a", SaveOverrideInput{
		ExpectedVersion: ptrInt(0),
		Overrides:       ConfigOverride{ExpandedChecks: ptrBool(true)},
	}); err != nil {
		t.Fatalf("save v1: %v", err)
	}
	resAfterReset, err := svc.ResetPipeline(ctx, admin, "WP", "org/a", nil)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if resAfterReset.Version != 2 || len(resAfterReset.RepoOverrides) != 0 {
		t.Fatalf("expected monotonic v2 and empty RepoOverrides after reset, got v=%d repos=%v", resAfterReset.Version, resAfterReset.RepoOverrides)
	}
	if _, err := svc.SavePipeline(ctx, admin, "WP", "org/a", SaveOverrideInput{
		ExpectedVersion: ptrInt(1),
		Overrides:       ConfigOverride{ExpandedChecks: ptrBool(false)},
	}); !errors.Is(err, kernel.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale pre-reset v1, got %v", err)
	}

	// A reset is compare-and-swap too: one by a client that read v2 doesn't
	// erase the override saved since as v3 (2463.5).
	if _, err := svc.SavePipeline(ctx, admin, "WP", "org/a", SaveOverrideInput{
		ExpectedVersion: ptrInt(2),
		Overrides:       ConfigOverride{Checks: map[string]CheckOverride{"claims": {Enabled: ptrBool(false)}}},
	}); err != nil {
		t.Fatalf("save v3: %v", err)
	}
	if _, err := svc.ResetPipeline(ctx, admin, "WP", "org/a", ptrInt(2)); !errors.Is(err, kernel.ErrConflict) {
		t.Fatalf("expected ErrConflict for a reset over v2 when v3 is stored, got %v", err)
	}
	if kept, err := svc.GetPipeline(ctx, admin, "WP", "org/a"); err != nil || kept.Version != 3 || kept.Effective.Checks["claims"].Enabled {
		t.Fatalf("a stale reset erased the override saved since: %+v %v", kept, err)
	}
	if res, err := svc.ResetPipeline(ctx, admin, "WP", "org/a", ptrInt(3)); err != nil || res.Version != 4 {
		t.Fatalf("reset at the current version: %+v %v", res, err)
	}

	// Each change is in the audit log with who made it and what it replaced (2463.4).
	if _, err := svc.SaveUserPipelineDefaults(ctx, admin, SaveUserDefaultsInput{ExpandedChecks: ptrBool(true)}); err != nil {
		t.Fatalf("save defaults: %v", err)
	}
	rows, err := env.K.DB.R.QueryContext(ctx, `SELECT action, user_id, detail FROM audit_log WHERE action LIKE 'pipeline.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var action, detail string
		var uid int64
		if err := rows.Scan(&action, &uid, &detail); err != nil {
			t.Fatal(err)
		}
		if uid != admin.ID() {
			t.Fatalf("%s recorded for user %d, want %d", action, uid, admin.ID())
		}
		got = append(got, action+": "+detail)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		action string
		parts  []string
	}{
		{"pipeline.save", []string{"org/a", "which was {}", `set to {"expanded_checks":true}`}},
		{"pipeline.reset", []string{"org/a", `which was {"expanded_checks":true}, reset`}},
		{"pipeline.save", []string{"org/a", "which was {}", `set to {"checks":{"claims":{"enabled":false}}}`}},
		{"pipeline.reset", []string{"org/a", `which was {"checks":{"claims":{"enabled":false}}}, reset`}},
		{"pipeline.defaults", []string{"which were expanded=false", "set to expanded=true"}},
	}
	if len(got) != len(want) {
		t.Fatalf("audit log count = %d, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w.action+": ") {
			t.Errorf("audit[%d] action = %q, want prefix %q", i, got[i], w.action+": ")
		}
		for _, p := range w.parts {
			if !strings.Contains(got[i], p) {
				t.Errorf("audit[%d] = %q, missing %q", i, got[i], p)
			}
		}
	}

	// 2. UTF-8 multi-byte summary truncation stays valid UTF-8 (audit 2382.15).
	longUTF8 := ""
	for i := 0; i < 400; i++ {
		longUTF8 += "語"
	}
	if err := st.RecordCheckRunTx(ctx, env.K.DB.W, CheckRunRecord{
		ProjectID: pid, Repo: "org/a", Phase: PhasePreShip, Category: CategoryLLMCheck,
		CheckName: "quality", Model: "haiku", Verdict: VerdictError, Summary: longUTF8,
	}); err != nil {
		t.Fatalf("RecordCheckRunTx UTF-8: %v", err)
	}
	runs, err := st.ListCheckRunsFiltered(ctx, pid, ListCheckRunsFilter{CheckName: "quality", Limit: 5})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListPipelineRuns: %v %+v", err, runs)
	}
	if len(runs[0].Summary) > 1000 || !utf8.ValidString(runs[0].Summary) {
		t.Fatalf("summary truncation corrupted UTF-8 (len=%d valid=%v)", len(runs[0].Summary), utf8.ValidString(runs[0].Summary))
	}

	// 3. Alarms (check_errors & low_precision) + repo filter + days window (audit 2382.26).
	now := env.K.Now()
	for i := 0; i < 9; i++ {
		_ = st.RecordCheckRunTx(ctx, env.K.DB.W, CheckRunRecord{
			ProjectID: pid, Repo: "org/a", Phase: PhasePreShip, Category: CategoryLLMCheck,
			CheckName: "quality", Model: "haiku", Verdict: VerdictError, CostUSD: 0.001, CreatedAt: now,
		})
	}
	// 12 settled findings on "claims" with only 2 fixed / 10 rejected (16.7% < 30%) -> low_precision alarm.
	_ = st.RecordCheckRunTx(ctx, env.K.DB.W, CheckRunRecord{
		ProjectID: pid, Repo: "org/a", Phase: PhasePreShip, Category: CategoryLLMCheck,
		CheckName: "claims", Model: "haiku", Verdict: VerdictFail,
		FindingsCount: 12, ConfirmedCount: 12, FixedCount: 2, RejectedCount: 10, CreatedAt: now,
	})
	// Old run (45 days ago) on org/a and fresh run on org/b must be isolated by filters.
	_ = st.RecordCheckRunTx(ctx, env.K.DB.W, CheckRunRecord{
		ProjectID: pid, Repo: "org/a", Phase: PhasePreShip, Category: CategoryLLMCheck,
		CheckName: "design", Model: "haiku", Verdict: VerdictPass, CreatedAt: now.Add(-45 * 24 * time.Hour),
	})
	_ = st.RecordCheckRunTx(ctx, env.K.DB.W, CheckRunRecord{
		ProjectID: pid, Repo: "org/b", Phase: PhasePreShip, Category: CategoryLLMCheck,
		CheckName: "tests", Model: "sonnet", Verdict: VerdictPass, CreatedAt: now,
	})

	repA, err := svc.PipelineEfficacy(ctx, admin, "WP", "org/a", 30)
	if err != nil {
		t.Fatalf("PipelineEfficacy org/a: %v", err)
	}
	if repA.TotalRuns != 11 {
		t.Fatalf("expected 11 runs in 30d window for org/a (excluding 45d old and org/b), got %d", repA.TotalRuns)
	}
	var gotErrAlarm, gotPrecAlarm bool
	for _, al := range repA.Alarms {
		if al.Kind == "check_errors" && al.Target == "quality" {
			gotErrAlarm = true
		}
		if al.Kind == "low_precision" && al.Target == "claims" {
			gotPrecAlarm = true
		}
	}
	if !gotErrAlarm || !gotPrecAlarm {
		t.Fatalf("expected check_errors and low_precision alarms, got %+v", repA.Alarms)
	}
	repB, err := svc.PipelineEfficacy(ctx, admin, "WP", "org/b", 30)
	if err != nil || repB.TotalRuns != 1 || len(repB.Alarms) != 0 {
		t.Fatalf("expected isolated org/b report with 1 run and 0 alarms, got %+v %v", repB, err)
	}
}

// An enabled expanded check doesn't run while expanded checks are off, and the
// summary counts what runs (2463.2).
func TestConfigRunsGatesExpandedChecks(t *testing.T) {
	cfg := SystemDefaults()
	if cfg.Runs("security") || cfg.Checks["security"].Runs || !cfg.GatedOff("security") || !cfg.Runs("tests") || !cfg.Checks["tests"].Runs || cfg.GatedOff("tests") {
		t.Fatalf("expanded off: security must be gated off and tests run")
	}
	for _, tok := range []string{"expanded=off", "multi_model=off", "checks=10/21", "deterministic=6/6", "max_rounds=25", "max_findings=25"} {
		if got := cfg.FormatSummary(); !strings.Contains(got, tok) {
			t.Fatalf("summary with expanded off %q missing %q", got, tok)
		}
	}
	tVal := true
	fVal := false
	mergedOn, _ := Merge(UserDefaults{UserID: 1, ExpandedChecks: true}, ConfigOverride{}, ConfigOverride{})
	if !mergedOn.Checks["security"].Runs || !mergedOn.Checks["tests"].Runs {
		t.Fatalf("merged expanded on: security and tests must have Runs=true, got %+v", mergedOn.Checks)
	}
	mergedOff, _ := Merge(UserDefaults{UserID: 1, ExpandedChecks: true}, ConfigOverride{ExpandedChecks: &tVal, Checks: map[string]CheckOverride{"security": {Enabled: &fVal}}}, ConfigOverride{})
	if mergedOff.Checks["security"].Runs || mergedOff.Checks["security"].Enabled {
		t.Fatalf("merged disabled security must have Runs=false, got %+v", mergedOff.Checks["security"])
	}
	cfg.ExpandedChecks = true
	if !cfg.Runs("security") || cfg.GatedOff("security") {
		t.Fatalf("expanded on: security must run")
	}
	for _, tok := range []string{"expanded=on", "multi_model=off", "checks=21/21", "deterministic=6/6", "max_rounds=25", "max_findings=25"} {
		if got := cfg.FormatSummary(); !strings.Contains(got, tok) {
			t.Fatalf("summary with expanded on %q missing %q", got, tok)
		}
	}
	cfg.Checks["security"] = CheckConfig{Enabled: false}
	if cfg.Runs("security") || cfg.GatedOff("security") {
		t.Fatalf("a disabled check neither runs nor is gated off")
	}
}

// Each server-side runs filter narrows to its rows, the days window drops old
// rows, the limit clamps above 200, and q's % and _ match only themselves
// (2603.12).
func TestListCheckRunsFilteredFieldsWindowLimitAndLikeEscape(t *testing.T) {
	ctx := context.Background()
	env := kerneltest.New(t)
	nowMS := env.K.NowMS()
	res, err := env.K.DB.W.ExecContext(ctx,
		`INSERT INTO projects(key, name, created_at, updated_at) VALUES ('WP', 'Waypoint', ?, ?)`, nowMS, nowMS)
	if err != nil {
		t.Fatalf("insert project: %v", err)
	}
	pid, _ := res.LastInsertId()
	st, _ := New(env.K, RoleChecker{})
	rec := func(r CheckRunRecord) {
		t.Helper()
		r.ProjectID = pid
		r.Phase = cmp.Or(r.Phase, PhasePreShip)
		r.Verdict = cmp.Or(r.Verdict, VerdictPass)
		if err := st.RecordCheckRunTx(ctx, env.K.DB.W, r); err != nil {
			t.Fatal(err)
		}
	}
	rec(CheckRunRecord{Category: CategoryLLMCheck, CheckName: "quality", Model: "haiku", JudgeModel: "sonnet", DiffType: DiffCode, Summary: "50% done"})
	rec(CheckRunRecord{Category: CategoryDeterministic, CheckName: "secrets", Model: "", DiffType: DiffDocsOnly, Summary: "500 done a_b"})
	rec(CheckRunRecord{Category: CategoryLLMCheck, CheckName: "design", Model: "opus", Summary: "axb", CreatedAt: env.K.Now().Add(-10 * 24 * time.Hour)})

	names := func(f ListCheckRunsFilter) []string {
		t.Helper()
		runs, err := st.ListCheckRunsFiltered(ctx, pid, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range runs {
			out = append(out, r.CheckName)
		}
		slices.Sort(out)
		return out
	}
	s := func(v string) *string { return &v }
	for _, c := range []struct {
		name string
		f    ListCheckRunsFilter
		want []string
	}{
		{"category", ListCheckRunsFilter{Category: CategoryDeterministic}, []string{"secrets"}},
		{"model", ListCheckRunsFilter{Model: s("opus")}, []string{"design"}},
		{"empty model", ListCheckRunsFilter{Model: s("")}, []string{"secrets"}},
		{"judge model", ListCheckRunsFilter{JudgeModel: s("sonnet")}, []string{"quality"}},
		{"diff type", ListCheckRunsFilter{DiffType: s(DiffDocsOnly)}, []string{"secrets"}},
		{"days window", ListCheckRunsFilter{Days: 7}, []string{"quality", "secrets"}},
		{"wider window", ListCheckRunsFilter{Days: 30}, []string{"design", "quality", "secrets"}},
		{"literal percent", ListCheckRunsFilter{Query: "50%"}, []string{"quality"}},
		{"literal underscore", ListCheckRunsFilter{Query: "a_b"}, []string{"secrets"}},
	} {
		if got := names(c.f); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	if got := escapeLike(` A_%\b `); got != `a\_\%\\b` {
		t.Errorf("escapeLike = %q", got)
	}

	for i := 0; i < 205; i++ {
		rec(CheckRunRecord{Category: CategoryLLMCheck, CheckName: "filler", Model: "haiku"})
	}
	for _, c := range []struct{ limit, want int }{{200, 200}, {201, 50}, {0, 50}} {
		runs, err := st.ListCheckRunsFiltered(ctx, pid, ListCheckRunsFilter{CheckName: "filler", Limit: c.limit})
		if err != nil || len(runs) != c.want {
			t.Errorf("limit %d: %d rows (err %v), want %d", c.limit, len(runs), err, c.want)
		}
	}
}

// TestSavePipelineValidationStoresNothingAndCleanOverride covers save-time
// validation through SavePipeline (unknown check, invalid model, >64 checks,
// 80-char boundary) verifying rejected saves store nothing, plus CleanOverride
// trimming/deduplication/pruning (WP-2103 / 2382.33).
func TestSavePipelineValidationStoresNothingAndCleanOverride(t *testing.T) {
	ctx := context.Background()
	env := kerneltest.New(t)
	admin := env.User("admin", true)
	nowMS := env.K.NowMS()
	res, err := env.K.DB.W.ExecContext(ctx,
		`INSERT INTO projects(key, name, created_at, updated_at) VALUES ('WP', 'Waypoint', ?, ?)`, nowMS, nowMS)
	if err != nil {
		t.Fatalf("insert project: %v", err)
	}
	pid, _ := res.LastInsertId()
	_, svc := New(env.K, RoleChecker{
		ProjectIDByKey: func(_ context.Context, key string) (int64, error) {
			if key == "WP" {
				return pid, nil
			}
			return 0, kernel.ErrNotFound
		},
		RequireRead:  func(_ context.Context, _ *kernel.Actor, _ int64) error { return nil },
		RequireOwner: func(_ context.Context, _ *kernel.Actor, _ int64) error { return nil },
	})

	// Seed a known-good v1 override so we can prove rejected saves never mutate or bump version.
	seeded, err := svc.SavePipeline(ctx, admin, "WP", "org/app", SaveOverrideInput{
		ExpectedVersion: ptrInt(0),
		Overrides: ConfigOverride{
			Checks: map[string]CheckOverride{"tests": {Model: ptrStr("sonnet")}},
		},
	})
	if err != nil || seeded.Version != 1 {
		t.Fatalf("seed v1: %+v %v", seeded, err)
	}

	tooMany := make(map[string]CheckOverride, 65)
	for i := 0; i < 65; i++ {
		tooMany[strings.Repeat("k", 1)+string(rune('a'+i%26))+strings.Repeat("x", i/26)] = CheckOverride{Enabled: ptrBool(false)}
	}
	model80 := strings.Repeat("m", 80)
	model81 := strings.Repeat("m", 81)

	badCases := []struct {
		name    string
		ov      ConfigOverride
		wantErr string
	}{
		{"unknown check", ConfigOverride{Checks: map[string]CheckOverride{"no_such_check": {Enabled: ptrBool(false)}}}, "unknown check"},
		{"flag model", ConfigOverride{Checks: map[string]CheckOverride{"tests": {Model: ptrStr("--evil")}}}, "invalid model"},
		{"shell metachar model", ConfigOverride{Checks: map[string]CheckOverride{"tests": {Model: ptrStr("haiku;id")}}}, "invalid model"},
		{"judge model invalid", ConfigOverride{Checks: map[string]CheckOverride{"improve": {JudgeModel: ptrStr("-bad")}}}, "invalid judge_model"},
		{"over 64 checks", ConfigOverride{Checks: tooMany}, "too many check overrides"},
		{"81-char model", ConfigOverride{Checks: map[string]CheckOverride{"tests": {Model: ptrStr(model81)}}}, "invalid model"},
		{"81-char judge_model", ConfigOverride{Checks: map[string]CheckOverride{"improve": {JudgeModel: ptrStr(model81)}}}, "invalid judge_model"},
	}
	for _, tc := range badCases {
		_, err := svc.SavePipeline(ctx, admin, "WP", "org/app", SaveOverrideInput{
			ExpectedVersion: ptrInt(1),
			Overrides:       tc.ov,
		})
		if !kernel.IsInvalid(err) || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: expected InvalidError containing %q, got %v", tc.name, tc.wantErr, err)
		}
		got, err := svc.GetPipeline(ctx, admin, "WP", "org/app")
		if err != nil {
			t.Fatalf("%s: GetPipeline: %v", tc.name, err)
		}
		if got.Version != 1 || got.RepoOverride.Checks["tests"].Model == nil || *got.RepoOverride.Checks["tests"].Model != "sonnet" || len(got.RepoOverride.Checks) != 1 {
			t.Fatalf("%s: rejected save mutated stored state: v=%d ov=%+v", tc.name, got.Version, got.RepoOverride)
		}
	}

	// Exact 80-char model slug is accepted at the upper boundary.
	saved80, err := svc.SavePipeline(ctx, admin, "WP", "org/app", SaveOverrideInput{
		ExpectedVersion: ptrInt(1),
		Overrides:       ConfigOverride{Checks: map[string]CheckOverride{"tests": {Model: ptrStr(model80)}}},
	})
	if err != nil || saved80.Version != 2 || saved80.Effective.Checks["tests"].Model != model80 {
		t.Fatalf("80-char model boundary failed: %+v %v", saved80, err)
	}

	// CleanOverride trims whitespace, drops empty/blank entries, lowercases modes,
	// deduplicates lists, and omits empty nested structs.
	globs := []string{"  *.tsx ", "", "*.tsx", "web/**"}
	fams := []string{" Grok ", "grok", "", "GEMINI"}
	stakes := []string{" High ", "high", " "}
	cleaned := CleanOverride(ConfigOverride{
		Checks: map[string]CheckOverride{
			"tests":  {Model: ptrStr("  sonnet  "), JudgeModel: ptrStr("   ")},
			"claims": {Model: ptrStr("  ")}, // becomes empty -> dropped
		},
		Deterministic: map[string]DeterministicOverride{
			"secrets":        {Mode: ptrStr("  WARN ")},
			"ui_screenshots": {UIGlobs: &globs},
			"diff_hygiene":   {Mode: ptrStr("  ")}, // becomes empty -> dropped
		},
		Loop:       &LoopPolicyOverride{},
		Aggregator: &AggregatorOverride{},
		MultiModel: &MultiModelOverride{
			Families:      &fams,
			TriggerStakes: &stakes,
		},
	})
	if len(cleaned.Checks) != 1 || cleaned.Checks["tests"].Model == nil || *cleaned.Checks["tests"].Model != "sonnet" || cleaned.Checks["tests"].JudgeModel != nil {
		t.Fatalf("CleanOverride checks = %+v", cleaned.Checks)
	}
	if _, ok := cleaned.Checks["claims"]; ok {
		t.Fatalf("CleanOverride should drop empty check override: %+v", cleaned.Checks)
	}
	if len(cleaned.Deterministic) != 2 || *cleaned.Deterministic["secrets"].Mode != "warn" {
		t.Fatalf("CleanOverride deterministic = %+v", cleaned.Deterministic)
	}
	if !slices.Equal(*cleaned.Deterministic["ui_screenshots"].UIGlobs, []string{"*.tsx", "web/**"}) {
		t.Fatalf("CleanOverride ui_globs = %v", *cleaned.Deterministic["ui_screenshots"].UIGlobs)
	}
	if cleaned.Loop != nil || cleaned.Aggregator != nil {
		t.Fatalf("CleanOverride should drop empty Loop/Aggregator: loop=%+v agg=%+v", cleaned.Loop, cleaned.Aggregator)
	}
	if cleaned.MultiModel == nil || !slices.Equal(*cleaned.MultiModel.Families, []string{"grok", "gemini"}) || !slices.Equal(*cleaned.MultiModel.TriggerStakes, []string{"high"}) {
		t.Fatalf("CleanOverride multi_model = %+v", cleaned.MultiModel)
	}

	// Unwired ResolveIssueInProject fails loudly with an internal error, not ErrNotFound (2840.6).
	if _, err := svc.ListCheckRunsFiltered(ctx, admin, "WP", ListCheckRunsFilter{IssueKey: "WP-1"}); err == nil || errors.Is(err, kernel.ErrNotFound) {
		t.Fatalf("nil ResolveIssueInProject should return a non-ErrNotFound error, got %v", err)
	}
}
