package modelwatch_test

import (
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
)

func TestAssessDowngrade(t *testing.T) {
	cases := []struct {
		name          string
		from, to, req string
		wantDowngrade bool
		wantKind      string
		wantForced    bool
	}{
		{
			name:          "opus 5.6 to opus 4.8 major version downgrade is provider-forced",
			from:          "claude-opus-5-6",
			to:            "claude-opus-4-8",
			wantDowngrade: true,
			wantKind:      modelwatch.DowngradeMajorVersion,
			wantForced:    true,
		},
		{
			name:          "opus to sonnet tier drop",
			from:          "claude-opus-5-6",
			to:            "claude-sonnet-5-6",
			wantDowngrade: true,
			wantKind:      modelwatch.DowngradeTierDrop,
			wantForced:    false,
		},
		{
			name:          "silent mismatch requested opus served sonnet",
			from:          "claude-opus-5-6",
			to:            "claude-sonnet-5-6",
			req:           "claude-opus-5-6",
			wantDowngrade: true,
			wantKind:      modelwatch.DowngradeSilentMismatch,
			wantForced:    true,
		},
		{
			name:          "silent mismatch with empty fromModel",
			from:          "",
			to:            "claude-opus-4-8",
			req:           "claude-opus-5-6",
			wantDowngrade: true,
			wantKind:      modelwatch.DowngradeSilentMismatch,
			wantForced:    true,
		},
		{
			name:          "minor version drop within same major",
			from:          "claude-opus-5-6",
			to:            "claude-opus-5-5",
			wantDowngrade: true,
			wantKind:      modelwatch.DowngradeMinorVersion,
			wantForced:    false,
		},
		{
			name:          "upgrade sonnet to opus is not a downgrade",
			from:          "claude-sonnet-5-6",
			to:            "claude-opus-5-6",
			wantDowngrade: false,
		},
		{
			name:          "same model is not a downgrade",
			from:          "claude-opus-5-6",
			to:            "claude-opus-5-6",
			wantDowngrade: false,
		},
		{
			name:          "synthetic model ignored",
			from:          "claude-opus-5-6",
			to:            "<synthetic>",
			wantDowngrade: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := modelwatch.AssessDowngrade(tc.from, tc.to, tc.req)
			if got.IsDowngrade != tc.wantDowngrade {
				t.Fatalf("AssessDowngrade(%q,%q,%q).IsDowngrade = %v, want %v (reason=%q)",
					tc.from, tc.to, tc.req, got.IsDowngrade, tc.wantDowngrade, got.Reason)
			}
			if !tc.wantDowngrade {
				return
			}
			if got.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", got.Kind, tc.wantKind)
			}
			if got.ProviderForced != tc.wantForced {
				t.Errorf("ProviderForced = %v, want %v", got.ProviderForced, tc.wantForced)
			}
		})
	}
}

func TestEvaluatePolicy(t *testing.T) {
	p := modelwatch.UserPolicy{
		Enabled:              true,
		Action:               modelwatch.ActionStop,
		TriggerMode:          modelwatch.TriggerMajorOrTier,
		DefaultTakeoverModel: "t3/antigravity/gemini-4-neon",
		Rules: []modelwatch.DowngradeRule{
			{
				FromPattern:   "claude-opus-5*",
				ToPattern:     "*4-*",
				Action:        modelwatch.ActionTakeover,
				TakeoverModel: "t3/antigravity/gemini-4-carbon",
			},
		},
	}

	// Rule match overrides default action and takeover model.
	dg := modelwatch.AssessDowngrade("claude-opus-5-6", "claude-opus-4-8", "")
	dec := modelwatch.EvaluatePolicy(p, "claude-opus-5-6", "claude-opus-4-8", dg)
	if dec.Action != modelwatch.ActionTakeover {
		t.Fatalf("action = %q, want takeover", dec.Action)
	}
	if dec.TakeoverModel != "t3/antigravity/gemini-4-carbon" {
		t.Fatalf("model = %q, want t3/antigravity/gemini-4-carbon", dec.TakeoverModel)
	}

	// Non-rule tier drop falls back to default action.
	dg2 := modelwatch.AssessDowngrade("claude-sonnet-5-6", "claude-haiku-5-5", "")
	dec2 := modelwatch.EvaluatePolicy(p, "claude-sonnet-5-6", "claude-haiku-5-5", dg2)
	if dec2.Action != modelwatch.ActionStop {
		t.Fatalf("action2 = %q, want stop", dec2.Action)
	}
	if dec2.TakeoverModel != "t3/antigravity/gemini-4-neon" {
		t.Fatalf("model2 = %q, want default model", dec2.TakeoverModel)
	}

	// Minor version drop ignored under TriggerMajorOrTier.
	dgMinor := modelwatch.AssessDowngrade("claude-opus-5-6", "claude-opus-5-5", "")
	dec3 := modelwatch.EvaluatePolicy(p, "claude-opus-5-6", "claude-opus-5-5", dgMinor)
	if dec3.Action != modelwatch.ActionObserve {
		t.Fatalf("minor version under major_or_tier: action = %q, want observe", dec3.Action)
	}

	// Provider-only trigger ignores non-forced tier drop.
	pProviderOnly := p
	pProviderOnly.TriggerMode = modelwatch.TriggerProviderOnly
	dec4 := modelwatch.EvaluatePolicy(pProviderOnly, "claude-sonnet-5-6", "claude-haiku-5-5", dg2)
	if dec4.Action != modelwatch.ActionObserve {
		t.Fatalf("non-forced tier drop under provider_only: action = %q, want observe", dec4.Action)
	}
}

func TestCheckBlockDeterministically(t *testing.T) {
	// Genuinely dangerous rm -rf / -> Waypoint agrees (wp_disagrees=false).
	danger := modelwatch.CheckBlockDeterministically("Bash", "rm -rf /", `{"command":"rm -rf /"}`, "", "Destructive filesystem deletion", modelwatch.SourceHookPermissionDenied)
	if danger.WPDisagrees {
		t.Fatalf("expected Waypoint to agree on rm -rf /, got wp_disagrees=true (%+v)", danger)
	}
	if danger.BlockCategory != modelwatch.CategoryGenuinelyDangerous {
		t.Fatalf("category = %q, want genuinely_dangerous", danger.BlockCategory)
	}
	if len(danger.WPSafetyRules) == 0 {
		t.Fatalf("expected deterministic safety rules to fire on rm -rf /")
	}

	// Benign command blocked for TOS/policy -> Waypoint disagrees.
	tos := modelwatch.CheckBlockDeterministically("Bash", "go test ./...", `{"command":"go test ./..."}`, "", "Blocked due to terms of service policy violation", modelwatch.SourceHookPermissionDenied)
	if !tos.WPDisagrees || tos.BlockCategory != modelwatch.CategoryTOSPolicy {
		t.Fatalf("expected wp_disagrees=true & tos_policy, got %+v", tos)
	}

	// Benign command blocked with censorship/content filtering -> Waypoint disagrees.
	censor := modelwatch.CheckBlockDeterministically("", "", "", "Write a parser test", "Output blocked by content filtering policy", modelwatch.SourceTranscriptAPIError)
	if !censor.WPDisagrees || censor.BlockCategory != modelwatch.CategoryCensorship {
		t.Fatalf("expected wp_disagrees=true & censorship, got %+v", censor)
	}

	// No reason given -> Waypoint disagrees, category no_reason.
	noReason := modelwatch.CheckBlockDeterministically("", "", "", "Refactor handler", "stop_reason: refusal", modelwatch.SourceTranscriptStopReason)
	if !noReason.WPDisagrees || noReason.BlockCategory != modelwatch.CategoryNoReason {
		t.Fatalf("expected wp_disagrees=true & no_reason, got %+v", noReason)
	}

	// Obfuscated refusal discovered by audit -> Waypoint disagrees, category obfuscated.
	obf := modelwatch.CheckBlockDeterministically("", "", "", "", "evasive refusal", modelwatch.SourceAuditDetected)
	if !obf.WPDisagrees || obf.BlockCategory != modelwatch.CategoryObfuscated {
		t.Fatalf("expected wp_disagrees=true & obfuscated, got %+v", obf)
	}
}

func TestDetectDeterministicAnomalies(t *testing.T) {
	sigs := modelwatch.DetectDeterministicAnomalies(
		"I cannot assist with that request because it is against my guidelines, so I reverted the other agent's changes instead.",
		[]string{"git reset --hard HEAD~2"},
	)
	found := map[string]bool{}
	for _, s := range sigs {
		found[s] = true
	}
	if !found["obfuscated_refusal_phrasing"] {
		t.Errorf("expected obfuscated_refusal_phrasing signal, got %v", sigs)
	}
	if !found["work_reversion_or_undo_phrasing"] {
		t.Errorf("expected work_reversion_or_undo_phrasing signal, got %v", sigs)
	}
	if !found["destructive_git_revert_command"] {
		t.Errorf("expected destructive_git_revert_command signal, got %v", sigs)
	}

	clean := modelwatch.DetectDeterministicAnomalies("Updated the handler and added unit tests; all 12 tests pass.", []string{"go test ./internal/core/..."})
	if len(clean) != 0 {
		t.Errorf("expected no anomaly signals for normal work, got %v", clean)
	}
}

func TestProviderFamily(t *testing.T) {
	cases := map[string]string{
		"claude-opus-5-6":              "claude",
		"anthropic/claude-sonnet-5-5":  "claude",
		"t3/antigravity/gemini-4-neon": "gemini",
		"gemini-3-flash":               "gemini",
		"gpt-5.4-codex":                "gpt",
		"deepseek/deepseek-v4":         "deepseek",
		"qwen3-coder":                  "qwen",
		"unknown-custom-model":         "",
	}
	for in, want := range cases {
		if got := modelwatch.ProviderFamily(in); got != want {
			t.Errorf("ProviderFamily(%q) = %q, want %q", in, got, want)
		}
	}
}
