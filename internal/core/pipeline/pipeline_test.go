package pipeline

import (
	"context"
	"errors"
	"testing"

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
	if _, err := svc.ResetPipeline(ctx, admin, "WP", ""); err != nil {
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
