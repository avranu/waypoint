package pipeline

import (
	"testing"
)

func TestPreTaskThreeTierMergeAndCustomOverrides(t *testing.T) {
	bTrue := true
	bFalse := false
	stale12 := 12
	stale6 := 6

	user := UserDefaults{
		UserID: 7,
		Overrides: ConfigOverride{
			PreTask: map[string]PreTaskBlockOverride{
				PreTaskPrepRefresh: {StaleHours: &stale12},
			},
		},
	}
	proj := ConfigOverride{
		PreTask: map[string]PreTaskBlockOverride{
			PreTaskGitSync: {Blocking: &bTrue},
		},
		CustomPreTask: []CustomPreTaskCommand{
			{ID: "gen_check", Phase: "", Command: "make generate-check", Enabled: true, Blocking: true},
			{ID: "env_lint", Phase: PreTaskPhasePreLaunch, Command: "echo ok", Enabled: true},
		},
	}
	repo := ConfigOverride{
		PreTask: map[string]PreTaskBlockOverride{
			PreTaskPrepRefresh: {StaleHours: &stale6},
			PreTaskStackBase:   {Enabled: &bFalse},
		},
		CustomPreTask: []CustomPreTaskCommand{
			// Repo disables project-wide gen_check and adds a repo-specific step.
			{ID: "gen_check", Command: "make generate-check", Enabled: false},
			{ID: "repo_setup", Command: "npm run codegen", Enabled: true, TimeoutSec: 90},
		},
	}

	eff, prov := Merge(user, proj, repo)

	byID := map[string]PreTaskBlock{}
	for _, b := range eff.PreTask {
		byID[b.ID] = b
	}

	if !byID[PreTaskGitSync].Enabled || !byID[PreTaskGitSync].Blocking || prov.PreTask[PreTaskGitSync] != SourceProject {
		t.Fatalf("git_sync = %+v prov=%q", byID[PreTaskGitSync], prov.PreTask[PreTaskGitSync])
	}
	if byID[PreTaskStackBase].Enabled || prov.PreTask[PreTaskStackBase] != SourceRepo {
		t.Fatalf("stack_base_detect should be opted out at repo scope: %+v prov=%q", byID[PreTaskStackBase], prov.PreTask[PreTaskStackBase])
	}
	if byID[PreTaskPrepRefresh].StaleHours != 6 || prov.PreTask[PreTaskPrepRefresh] != SourceRepo {
		t.Fatalf("prep_refresh stale_hours = %d prov=%q", byID[PreTaskPrepRefresh].StaleHours, prov.PreTask[PreTaskPrepRefresh])
	}
	if !byID[PreTaskContextMetrics].Enabled || prov.PreTask[PreTaskContextMetrics] != SourceSystem {
		t.Fatalf("context_metrics_refresh = %+v prov=%q", byID[PreTaskContextMetrics], prov.PreTask[PreTaskContextMetrics])
	}
	// Default-phase custom command resolves to post_worktree (H10).
	if gc := byID["gen_check"]; gc.Enabled || gc.Source != SourceRepo || gc.EffectivePhase() != PreTaskPhasePostWorktree {
		t.Fatalf("gen_check = %+v", gc)
	}
	if el := byID["env_lint"]; !el.Enabled || el.Source != SourceProject || el.EffectivePhase() != PreTaskPhasePreLaunch {
		t.Fatalf("env_lint = %+v", el)
	}
	if rs := byID["repo_setup"]; !rs.Enabled || rs.Source != SourceRepo || rs.EffectivePhase() != PreTaskPhasePostWorktree || rs.TimeoutSec != 90 || rs.CommandSHA256 != CommandDigest("npm run codegen") {
		t.Fatalf("repo_setup = %+v", rs)
	}
}

func TestValidatePreTaskOverridesRejectsInvalidInputs(t *testing.T) {
	badStale := 999
	badTimeout := 2
	validStale := 12

	cases := []struct {
		name        string
		ov          ConfigOverride
		allowCustom bool
	}{
		{
			name:        "unknown built-in",
			ov:          ConfigOverride{PreTask: map[string]PreTaskBlockOverride{"nope": {}}},
			allowCustom: true,
		},
		{
			name:        "stale_hours on non-prep_refresh",
			ov:          ConfigOverride{PreTask: map[string]PreTaskBlockOverride{PreTaskGitSync: {StaleHours: &validStale}}},
			allowCustom: true,
		},
		{
			name:        "stale_hours out of range",
			ov:          ConfigOverride{PreTask: map[string]PreTaskBlockOverride{PreTaskPrepRefresh: {StaleHours: &badStale}}},
			allowCustom: true,
		},
		{
			name:        "timeout_sec out of range",
			ov:          ConfigOverride{PreTask: map[string]PreTaskBlockOverride{PreTaskGitSync: {TimeoutSec: &badTimeout}}},
			allowCustom: true,
		},
		{
			name:        "custom command disallowed at user scope",
			ov:          ConfigOverride{CustomPreTask: []CustomPreTaskCommand{{ID: "c1", Command: "echo hi", Enabled: true}}},
			allowCustom: false,
		},
		{
			name:        "custom id collides with built-in",
			ov:          ConfigOverride{CustomPreTask: []CustomPreTaskCommand{{ID: PreTaskGitSync, Command: "echo hi", Enabled: true}}},
			allowCustom: true,
		},
		{
			name:        "duplicate custom id",
			ov:          ConfigOverride{CustomPreTask: []CustomPreTaskCommand{{ID: "c1", Command: "echo 1", Enabled: true}, {ID: "c1", Command: "echo 2", Enabled: true}}},
			allowCustom: true,
		},
		{
			name:        "invalid custom phase",
			ov:          ConfigOverride{CustomPreTask: []CustomPreTaskCommand{{ID: "c1", Phase: "mid_flight", Command: "echo hi", Enabled: true}}},
			allowCustom: true,
		},
		{
			name:        "empty custom command",
			ov:          ConfigOverride{CustomPreTask: []CustomPreTaskCommand{{ID: "c1", Command: "   ", Enabled: true}}},
			allowCustom: true,
		},
		{
			name:        "NUL byte in custom command",
			ov:          ConfigOverride{CustomPreTask: []CustomPreTaskCommand{{ID: "c1", Command: "echo\x00hi", Enabled: true}}},
			allowCustom: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidatePreTaskOverrides(tc.ov, tc.allowCustom); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestPreTaskUserDefaultsTightenOnly(t *testing.T) {
	bTrue := true
	bFalse := false
	stale6 := 6
	stale720 := 720
	timeout30 := 30

	// Weakening pre-task values at user scope must be rejected by ValidateUserOverride.
	for name, bad := range map[string]ConfigOverride{
		"disable stack_base": {PreTask: map[string]PreTaskBlockOverride{PreTaskStackBase: {Enabled: &bFalse}}},
		"weaken blocking":    {PreTask: map[string]PreTaskBlockOverride{PreTaskGitSync: {Blocking: &bFalse}}},
		"loosen stale_hours": {PreTask: map[string]PreTaskBlockOverride{PreTaskPrepRefresh: {StaleHours: &stale720}}},
		"set timeout_sec":    {PreTask: map[string]PreTaskBlockOverride{PreTaskGitSync: {TimeoutSec: &timeout30}}},
	} {
		if err := ValidateUserOverride(bad); err == nil {
			t.Fatalf("ValidateUserOverride should reject %s", name)
		}
	}

	// Tightening pre-task values at user scope must be accepted.
	good := ConfigOverride{
		PreTask: map[string]PreTaskBlockOverride{
			PreTaskGitSync:     {Enabled: &bTrue, Blocking: &bTrue},
			PreTaskPrepRefresh: {StaleHours: &stale6},
		},
	}
	if err := ValidateUserOverride(good); err != nil {
		t.Fatalf("ValidateUserOverride rejected tightening override: %v", err)
	}

	// Even if a stored user override carries weak values, Merge must strip them
	// so another owner's project setting only stack_base_detect.blocking=true
	// keeps enabled=true and default stale_hours.
	user := UserDefaults{
		UserID: 9,
		Overrides: ConfigOverride{
			PreTask: map[string]PreTaskBlockOverride{
				PreTaskStackBase:   {Enabled: &bFalse},
				PreTaskGitSync:     {Enabled: &bFalse},
				PreTaskPrepRefresh: {StaleHours: &stale720},
			},
		},
	}
	proj := ConfigOverride{
		PreTask: map[string]PreTaskBlockOverride{
			PreTaskStackBase: {Blocking: &bTrue},
		},
	}
	eff, prov := Merge(user, proj, ConfigOverride{})
	byID := map[string]PreTaskBlock{}
	for _, b := range eff.PreTask {
		byID[b.ID] = b
	}
	if !byID[PreTaskStackBase].Enabled || !byID[PreTaskStackBase].Blocking || prov.PreTask[PreTaskStackBase] != SourceProject {
		t.Fatalf("user default weakened project stack_base_detect: %+v prov=%q", byID[PreTaskStackBase], prov.PreTask[PreTaskStackBase])
	}
	if !byID[PreTaskGitSync].Enabled || prov.PreTask[PreTaskGitSync] != SourceSystem {
		t.Fatalf("user default disabled git_sync: %+v prov=%q", byID[PreTaskGitSync], prov.PreTask[PreTaskGitSync])
	}
	if byID[PreTaskPrepRefresh].StaleHours != 24 || prov.PreTask[PreTaskPrepRefresh] != SourceSystem {
		t.Fatalf("user default loosened prep_refresh stale_hours: %+v prov=%q", byID[PreTaskPrepRefresh], prov.PreTask[PreTaskPrepRefresh])
	}
}
