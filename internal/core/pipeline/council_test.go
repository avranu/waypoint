package pipeline

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestMultiModelConfigDefaultsMergeAndValidation(t *testing.T) {
	def := SystemDefaults()
	if def.MultiModel.Enabled {
		t.Fatalf("expected conservative system default MultiModel.Enabled=false")
	}
	wantFams := []string{"grok", "gemini", "claude", "mistral", "deepseek"}
	if !slices.Equal(def.MultiModel.Families, wantFams) {
		t.Fatalf("default families = %v, want %v", def.MultiModel.Families, wantFams)
	}
	if !slices.Equal(def.MultiModel.TriggerStakes, []string{"high", "elevated"}) {
		t.Fatalf("default trigger_stakes = %v", def.MultiModel.TriggerStakes)
	}
	if !def.MultiModel.FirstRoundOnly || !def.MultiModel.ReportOpenLLMs || def.MultiModel.MaxConcurrentGateway != 4 {
		t.Fatalf("unexpected defaults: %+v", def.MultiModel)
	}

	// Sparse 3-tier merge: user opts in, project customizes families & target,
	// repo disables OpenLLMs feedback and clears target without clobbering families.
	on := true
	off := false
	userTarget := "gateway/google/gemini-2.5-pro"
	clearTarget := ""
	fams := []string{"grok", "gemini", "deepseek"}
	user := UserDefaults{
		UserID: 1,
		Overrides: ConfigOverride{
			MultiModel: &MultiModelOverride{
				Enabled: &on,
			},
		},
	}
	proj := ConfigOverride{
		MultiModel: &MultiModelOverride{
			Families: &fams,
			FamilyTargets: map[string]*string{
				"gemini": &userTarget,
			},
		},
	}
	repo := ConfigOverride{
		MultiModel: &MultiModelOverride{
			ReportOpenLLMs: &off,
			FamilyTargets: map[string]*string{
				"gemini": &clearTarget,
			},
		},
	}
	eff, prov := Merge(user, proj, repo)
	if !eff.MultiModel.Enabled {
		t.Fatalf("expected user opt-in MultiModel.Enabled=true to be inherited")
	}
	if !slices.Equal(eff.MultiModel.Families, fams) {
		t.Fatalf("expected project families %v, got %v", fams, eff.MultiModel.Families)
	}
	if eff.MultiModel.ReportOpenLLMs {
		t.Fatalf("expected repo ReportOpenLLMs=false override to win")
	}
	if _, exists := eff.MultiModel.FamilyTargets["gemini"]; exists {
		t.Fatalf("expected empty string repo override to clear inherited gemini target, got %+v", eff.MultiModel.FamilyTargets)
	}
	if prov.MultiModel != SourceRepo {
		t.Fatalf("provenance.MultiModel = %q, want repo", prov.MultiModel)
	}

	// ShouldRunMultiModel checks stakes tier and round index.
	if !eff.MultiModel.ShouldRunMultiModel("high", 1) {
		t.Fatal("expected high stakes round 1 to run")
	}
	if !eff.MultiModel.ShouldRunMultiModel("elevated", 1) {
		t.Fatal("expected elevated stakes round 1 to run")
	}
	if eff.MultiModel.ShouldRunMultiModel("normal", 1) {
		t.Fatal("expected normal stakes round 1 NOT to run")
	}
	if eff.MultiModel.ShouldRunMultiModel("high", 2) {
		t.Fatal("expected high stakes round 2 NOT to run when first_round_only=true")
	}
	eff.MultiModel.FirstRoundOnly = false
	if !eff.MultiModel.ShouldRunMultiModel("high", 2) {
		t.Fatal("expected high stakes round 2 to run when first_round_only=false")
	}

	// Validation rejects bad families, bad targets, bad stakes, out-of-range concurrency.
	badFam := []string{"notafamily"}
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{Families: &badFam}}); err == nil {
		t.Fatal("expected unknown family to fail validation")
	}
	badTarget := "-bad/model"
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{FamilyTargets: map[string]*string{"grok": &badTarget}}}); err == nil {
		t.Fatal("expected leading-hyphen target to fail validation")
	}
	noSlash := "gateway"
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{FamilyTargets: map[string]*string{"grok": &noSlash}}}); err == nil {
		t.Fatal("expected target without cli/model slash to fail validation")
	}
	badStakes := []string{"extreme"}
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{TriggerStakes: &badStakes}}); err == nil {
		t.Fatal("expected unknown trigger_stakes to fail validation")
	}
	tooMany := 7
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{MaxConcurrentGateway: &tooMany}}); err == nil {
		t.Fatal("expected max_concurrent_gateway=7 to fail validation")
	}
}

func TestAggregateCouncilFindingsC4AndH11(t *testing.T) {
	// C4: Two distinct findings from the SAME audit at the same file & line
	// with overlapping wording MUST NEVER be merged together.
	sameAudit := []CouncilFinding{
		{
			FindingID: 1, AuditID: 100, IsPrimary: true, Family: "grok",
			Path: "internal/core/auth.go", Line: 42, Severity: "high",
			Title:   "Token validation accepts expired session tokens",
			Problem: "Token validation checks signature but ignores expired session tokens timestamp.",
		},
		{
			FindingID: 2, AuditID: 100, IsPrimary: true, Family: "grok",
			Path: "internal/core/auth.go", Line: 43, Severity: "medium",
			Title:   "Token validation accepts revoked session tokens",
			Problem: "Token validation checks signature and ignores revoked session tokens state.",
		},
	}
	kept, dropped := AggregateCouncilFindings(sameAudit, 25)
	if len(kept) != 2 || len(dropped) != 0 {
		t.Fatalf("C4 violated: same-audit findings merged! kept=%d dropped=%d", len(kept), len(dropped))
	}
	for _, cl := range kept {
		if len(cl.Members) != 1 {
			t.Fatalf("C4 violated: cluster has %d members from same audit: %+v", len(cl.Members), cl.Members)
		}
	}

	// H11: Sibling critical upgrades primary medium and preserves both descriptions;
	// capping never drops primary findings or critical/high sibling findings.
	mixed := []CouncilFinding{
		{
			FindingID: 10, AuditID: 100, IsPrimary: true, Family: "grok",
			Path: "internal/core/pay.go", Line: 88, Severity: "medium",
			Title:   "Race condition in balance debit update",
			Problem: "Concurrent requests debit balance without transaction isolation check.",
		},
		{
			FindingID: 20, AuditID: 200, IsPrimary: false, Family: "gemini",
			Path: "internal/core/pay.go", Line: 90, Severity: "critical",
			Title:   "Critical double-spend race condition in balance debit update",
			Problem: "Concurrent requests debit balance without transaction isolation check causing negative balances.",
		},
		{
			FindingID: 30, AuditID: 300, IsPrimary: false, Family: "deepseek",
			Path: "internal/core/sql.go", Line: 15, Severity: "high",
			Title:   "Unchecked SQL error hides partial write",
			Problem: "Exec error is discarded leaving inconsistent rows.",
		},
		{
			FindingID: 40, AuditID: 300, IsPrimary: false, Family: "deepseek",
			Path: "internal/core/fmt.go", Line: 10, Severity: "low",
			Title:   "Minor comment typo",
			Problem: "Doc comment has a typo.",
		},
		{
			FindingID: 50, AuditID: 400, IsPrimary: false, Family: "mistral",
			Path: "internal/core/log.go", Line: 20, Severity: "low",
			Title:   "Verbose debug log line",
			Problem: "Debug log prints extra metadata on every call.",
		},
	}
	kept, dropped = AggregateCouncilFindings(mixed, 2)
	if len(kept) != 2 {
		t.Fatalf("expected 2 mandatory kept clusters (primary+critical and sibling high), got %d", len(kept))
	}
	if len(dropped) != 2 {
		t.Fatalf("expected 2 low sibling-only clusters capped, got %d", len(dropped))
	}
	first := kept[0]
	if first.PrimaryFindingID != 10 {
		t.Fatalf("expected upgraded cluster to preserve PrimaryFindingID=10, got %d", first.PrimaryFindingID)
	}
	if first.Severity != "critical" {
		t.Fatalf("H11 violated: sibling critical did not upgrade stored medium (got %q)", first.Severity)
	}
	if first.Consensus != 2 {
		t.Fatalf("expected consensus=2, got %d", first.Consensus)
	}
	if len(first.Members) != 2 {
		t.Fatalf("expected 2 merged members, got %+v", first.Members)
	}
	if !strings.Contains(first.Problem, "negative balances") || !strings.Contains(first.Problem, "(grok): Concurrent requests debit balance without transaction isolation check.") {
		t.Fatalf("expected both descriptions preserved, got %q", first.Problem)
	}
	for _, d := range dropped {
		if !d.Capped || d.Severity == "critical" || d.Severity == "high" || d.PrimaryFindingID != 0 {
			t.Fatalf("unexpected dropped cluster: %+v", d)
		}
	}

	// Audit #2459.14: confirm and refers_to are preserved on promoted clusters
	// and backfilled onto primary clusters when primary omitted them.
	withMeta := []CouncilFinding{
		{
			FindingID: 60, AuditID: 600, IsPrimary: true, Family: "grok",
			Path: "internal/core/a.go", Line: 10, Severity: "high",
			Title:   "Missing nonce verification",
			Problem: "Token handler accepts replayed nonce.",
		},
		{
			FindingID: 61, AuditID: 601, IsPrimary: false, Family: "gemini",
			Path: "internal/core/a.go", Line: 12, Severity: "high",
			Title:    "Missing nonce verification on replay",
			Problem:  "Token handler accepts replayed nonce without checking cache.",
			Confirm:  "Replay the same nonce twice and observe HTTP 200.",
			RefersTo: "r1.2",
		},
		{
			FindingID: 62, AuditID: 602, IsPrimary: false, Family: "deepseek",
			Path: "internal/core/b.go", Line: 42, Severity: "high",
			Title:    "Unclosed file descriptor on error path",
			Problem:  "File handle leaks when read fails.",
			Confirm:  "Inject read error and inspect lsof.",
			RefersTo: "r1.5",
		},
	}
	keptMeta, _ := AggregateCouncilFindings(withMeta, 10)
	if len(keptMeta) != 2 {
		t.Fatalf("expected 2 clusters, got %d", len(keptMeta))
	}
	if keptMeta[0].Confirm != "Replay the same nonce twice and observe HTTP 200." || keptMeta[0].RefersTo != "r1.2" {
		t.Fatalf("2459.14: primary cluster did not backfill confirm/refers_to: %+v", keptMeta[0])
	}
	if keptMeta[1].Confirm != "Inject read error and inspect lsof." || keptMeta[1].RefersTo != "r1.5" {
		t.Fatalf("2459.14: promoted sibling cluster lost confirm/refers_to: %+v", keptMeta[1])
	}

	// Audit #2493.16: 3-family severity upgrade preserves each prior family's
	// "Also noted (<family>):" label instead of attributing B's note to A.
	threeFam := []CouncilFinding{
		{
			FindingID: 70, AuditID: 700, IsPrimary: true, Family: "grok",
			Path: "internal/core/c.go", Line: 20, Severity: "low",
			Title:   "Token signature timing leak",
			Problem: "Grok saw constant-time compare missing on token check.",
		},
		{
			FindingID: 71, AuditID: 701, IsPrimary: false, Family: "gemini",
			Path: "internal/core/c.go", Line: 21, Severity: "medium",
			Title:   "Token signature timing leak in auth check",
			Problem: "Gemini noted constant-time compare missing on token check allowing timing side channel.",
		},
		{
			FindingID: 72, AuditID: 702, IsPrimary: false, Family: "deepseek",
			Path: "internal/core/c.go", Line: 22, Severity: "critical",
			Title:   "Critical token signature timing leak in auth check",
			Problem: "Deepseek confirmed constant-time compare missing on token check leaks HMAC bytes.",
		},
	}
	keptThree, _ := AggregateCouncilFindings(threeFam, 10)
	if len(keptThree) != 1 {
		t.Fatalf("2493.16: expected 1 merged cluster, got %d", len(keptThree))
	}
	prob := keptThree[0].Problem
	hasNote := func(fam, snippet string) bool {
		for _, line := range strings.Split(prob, "\n") {
			if fi, si := strings.Index(line, "("+fam+")"), strings.Index(line, snippet); fi >= 0 && si > fi {
				return true
			}
		}
		return false
	}
	if !hasNote("grok", "Grok saw") {
		t.Fatalf("2493.16: expected grok note attributed to grok on same line, got %q", prob)
	}
	if !hasNote("gemini", "Gemini noted") {
		t.Fatalf("2493.16: expected gemini note attributed to gemini (not misattributed to grok), got %q", prob)
	}

	// Audit #2493.30: canMergeCouncil negative cases stay separate.
	neg := []CouncilFinding{
		{FindingID: 80, AuditID: 800, Family: "grok", Path: "internal/a.go", Line: 10, Severity: "high", Title: "Missing nil check on session pointer", Problem: "Dereferencing session pointer without nil guard panics."},
		{FindingID: 81, AuditID: 801, Family: "gemini", Path: "internal/b.go", Line: 10, Severity: "high", Title: "Missing nil check on session pointer", Problem: "Dereferencing session pointer without nil guard panics."},    // different path
		{FindingID: 82, AuditID: 802, Family: "deepseek", Path: "internal/a.go", Line: 16, Severity: "high", Title: "Missing nil check on session pointer", Problem: "Dereferencing session pointer without nil guard panics."},  // line gap = 6 > 5
		{FindingID: 83, AuditID: 803, Family: "mistral", Path: "internal/a.go", Line: 0, Severity: "high", Title: "Missing nil check on session pointer", Problem: "Dereferencing session pointer without nil guard panics."},    // line-present vs line-absent
		{FindingID: 84, AuditID: 804, Family: "claude", Path: "internal/a.go", Line: 10, Severity: "high", Title: "SQL injection via raw string format", Problem: "Unescaped query parameter concatenated directly into WHERE."}, // low overlap
	}
	keptNeg, _ := AggregateCouncilFindings(neg, 20)
	if len(keptNeg) != 5 {
		t.Fatalf("2493.30: expected all 5 negative-case findings to remain separate, got %d", len(keptNeg))
	}

	// Audit #2509.2: merged cluster verdict uses conservative precedence
	// (confirmed > unrefuted > refuted) so one sibling's refutation never masks
	// another family's confirmed or unrefuted assertion.
	refThenUnref, _ := AggregateCouncilFindings([]CouncilFinding{
		{FindingID: 90, AuditID: 900, Family: "mistral", Path: "internal/v.go", Line: 30, Severity: "high", Verdict: "refuted", Evidence: "Old refutation note", Title: "Missing lock on cache map", Problem: "Concurrent write to cache map without mutex."},
		{FindingID: 91, AuditID: 901, Family: "deepseek", Path: "internal/v.go", Line: 31, Severity: "high", Verdict: "", Evidence: "", Title: "Missing lock on cache map", Problem: "Concurrent write to cache map without mutex."},
	}, 10)
	if len(refThenUnref) != 1 || refThenUnref[0].Verdict != "" || refThenUnref[0].Evidence != "" {
		t.Fatalf("2509.2/2518.10: refuted+unrefuted should clear refuted verdict AND stale refutation note, got %+v", refThenUnref)
	}
	refThenConf, _ := AggregateCouncilFindings([]CouncilFinding{
		{FindingID: 92, AuditID: 902, Family: "mistral", Path: "internal/v.go", Line: 40, Severity: "high", Verdict: "refuted", Evidence: "Wrong refutation", Title: "Unchecked close error", Problem: "File close error discarded on write."},
		{FindingID: 93, AuditID: 903, Family: "gemini", Path: "internal/v.go", Line: 41, Severity: "high", Verdict: "confirmed", Evidence: "Confirmed in file.go:41", Title: "Unchecked close error", Problem: "File close error discarded on write."},
	}, 10)
	if len(refThenConf) != 1 || refThenConf[0].Verdict != "confirmed" || refThenConf[0].Evidence != "Confirmed in file.go:41" {
		t.Fatalf("2509.2/2518.10: refuted+confirmed should become confirmed with confirmed evidence, got %+v", refThenConf)
	}
	bothRef, _ := AggregateCouncilFindings([]CouncilFinding{
		{FindingID: 94, AuditID: 904, Family: "mistral", Path: "internal/v.go", Line: 50, Severity: "high", Verdict: "refuted", Title: "Stale cache key", Problem: "Cache key omits tenant prefix."},
		{FindingID: 95, AuditID: 905, Family: "gemini", Path: "internal/v.go", Line: 51, Severity: "high", Verdict: "refuted", Title: "Stale cache key", Problem: "Cache key omits tenant prefix."},
	}, 10)
	if len(bothRef) != 1 || bothRef[0].Verdict != "refuted" {
		t.Fatalf("2509.2: refuted+refuted should stay refuted, got %+v", bothRef)
	}
}

// TestMultiModelValidationBoundariesCleanAndTrigger proves Audits #2493.22,
// #2493.27, #2493.28, and #2493.29.
func TestMultiModelValidationBoundariesCleanAndTrigger(t *testing.T) {
	// 2493.22: unknown CLI in family_targets rejected.
	badCLI := "google/gemini-2.5-pro"
	if err := ValidateOverride(ConfigOverride{
		MultiModel: &MultiModelOverride{FamilyTargets: map[string]*string{"gemini": &badCLI}},
	}); err == nil {
		t.Fatal("2493.22: expected unknown CLI target google/gemini-2.5-pro to be rejected")
	}
	// WP-2473: direct OpenCode Zen family_targets rejected.
	for _, directZen := range []string{"opencode/opencode/deepseek-v4.1-flash-free", "opencode/deepseek-v4.1-flash-free", "opencode/beam-free"} {
		if err := ValidateOverride(ConfigOverride{
			MultiModel: &MultiModelOverride{FamilyTargets: map[string]*string{"deepseek": &directZen}},
		}); err == nil {
			t.Fatalf("WP-2473: expected direct OpenCode Zen target %s to be rejected", directZen)
		}
	}

	// 2493.27: size caps, boundaries, and valid/invalid max_concurrent_gateway.
	tenFams := []string{"grok", "claude", "gemini", "mistral", "deepseek", "gpt", "muse", "grok", "claude", "gemini"}
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{Families: &tenFams}}); err != nil {
		t.Fatalf("2493.27: 10 families should pass, got %v", err)
	}
	elevenFams := append(append([]string(nil), tenFams...), "mistral")
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{Families: &elevenFams}}); err == nil {
		t.Fatal("2493.27: 11 families should fail")
	}
	eightStakes := []string{"high", "elevated", "normal", "unknown", "all", "high", "elevated", "normal"}
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{TriggerStakes: &eightStakes}}); err != nil {
		t.Fatalf("2493.27: 8 trigger_stakes should pass, got %v", err)
	}
	nineStakes := append(append([]string(nil), eightStakes...), "all")
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{TriggerStakes: &nineStakes}}); err == nil {
		t.Fatal("2493.27: 9 trigger_stakes should fail")
	}
	tooManyTargets := make(map[string]*string, 17)
	validTarget := "gateway/audit"
	for i := range 17 {
		tooManyTargets[fmt.Sprintf("f%d", i)] = &validTarget
	}
	if err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{FamilyTargets: tooManyTargets}}); err == nil {
		t.Fatal("2493.27: 17 family_targets should fail")
	}
	for _, tc := range []struct {
		v    int
		want bool
	}{{0, false}, {1, true}, {6, true}, {7, false}} {
		v := tc.v
		err := ValidateOverride(ConfigOverride{MultiModel: &MultiModelOverride{MaxConcurrentGateway: &v}})
		if (err == nil) != tc.want {
			t.Errorf("2493.27: max_concurrent_gateway=%d err=%v, wantOK=%v", tc.v, err, tc.want)
		}
	}

	// 2493.28: ShouldRunMultiModel single-family guard, "all", and empty-stakes -> "unknown".
	single := MultiModelConfig{Enabled: true, Families: []string{"grok"}, TriggerStakes: []string{"high"}}
	if single.ShouldRunMultiModel("high", 1) {
		t.Fatal("2493.28: single-family council must not run")
	}
	allTier := MultiModelConfig{Enabled: true, Families: []string{"grok", "gemini"}, TriggerStakes: []string{"all"}}
	if !allTier.ShouldRunMultiModel("normal", 1) {
		t.Fatal("2493.28: trigger_stakes=[all] must match normal tier")
	}
	unkTier := MultiModelConfig{Enabled: true, Families: []string{"grok", "gemini"}, TriggerStakes: []string{"unknown"}}
	if !unkTier.ShouldRunMultiModel("", 1) {
		t.Fatal("2493.28: empty stakes string must map to unknown")
	}

	// 2493.29: CleanOverride lowercases/dedupes families, drops nil targets, keeps clear target.
	rawFams := []string{" Grok ", "CLAUDE", "grok", ""}
	rawStakes := []string{" HIGH ", "high", ""}
	clearTarget := "   "
	gwTarget := " gateway/audit "
	cleaned := CleanOverride(ConfigOverride{
		MultiModel: &MultiModelOverride{
			Families:      &rawFams,
			TriggerStakes: &rawStakes,
			FamilyTargets: map[string]*string{
				" Gemini ": &gwTarget,
				"Mistral":  &clearTarget,
				"Deepseek": nil,
				"   ":      &gwTarget,
			},
		},
	})
	if cleaned.MultiModel == nil || !slices.Equal(*cleaned.MultiModel.Families, []string{"grok", "claude"}) {
		t.Fatalf("2493.29: cleaned families = %v, want [grok claude]", cleaned.MultiModel)
	}
	if !slices.Equal(*cleaned.MultiModel.TriggerStakes, []string{"high"}) {
		t.Fatalf("2493.29: cleaned trigger_stakes = %v, want [high]", *cleaned.MultiModel.TriggerStakes)
	}
	if len(cleaned.MultiModel.FamilyTargets) != 2 || *cleaned.MultiModel.FamilyTargets["gemini"] != "gateway/audit" || *cleaned.MultiModel.FamilyTargets["mistral"] != "" {
		t.Fatalf("2493.29: unexpected cleaned family_targets = %+v", cleaned.MultiModel.FamilyTargets)
	}
}

func TestUserDefaultsCannotWeakenProjectCouncil(t *testing.T) {
	on, off := true, false
	emptyStakes := []string{}
	singleFam := []string{"gemini"}
	weakTarget := "gateway/google/gemini-2.0-flash"

	// validateUserOverride must accept multi_model.enabled (both true and false)
	// and reject any other multi_model field on account defaults.
	if err := validateUserOverride(ConfigOverride{MultiModel: &MultiModelOverride{Enabled: &on}}); err != nil {
		t.Fatalf("expected multi_model.enabled=true allowed on account defaults: %v", err)
	}
	if err := validateUserOverride(ConfigOverride{MultiModel: &MultiModelOverride{Enabled: &off}}); err != nil {
		t.Fatalf("expected multi_model.enabled=false allowed on account defaults: %v", err)
	}
	for _, tc := range []struct {
		name string
		mm   *MultiModelOverride
	}{
		{"families", &MultiModelOverride{Families: &singleFam}},
		{"trigger_stakes", &MultiModelOverride{TriggerStakes: &emptyStakes}},
		{"report_openllms", &MultiModelOverride{ReportOpenLLMs: &off}},
		{"first_round_only", &MultiModelOverride{FirstRoundOnly: &on}},
		{"family_targets", &MultiModelOverride{FamilyTargets: map[string]*string{"gemini": &weakTarget}}},
	} {
		if err := validateUserOverride(ConfigOverride{MultiModel: tc.mm}); err == nil {
			t.Fatalf("expected validateUserOverride to reject account-default multi_model.%s", tc.name)
		}
	}

	// Merge (tightenOnly) must strip weakening user-layer fields even if already
	// stored, so a project setting only multi_model.enabled=true keeps system
	// families, trigger_stakes, and report_openllms=true.
	eff, _ := Merge(
		UserDefaults{
			UserID: 7,
			Overrides: ConfigOverride{
				MultiModel: &MultiModelOverride{
					Enabled:        &off,
					Families:       &singleFam,
					TriggerStakes:  &emptyStakes,
					ReportOpenLLMs: &off,
					FamilyTargets:  map[string]*string{"gemini": &weakTarget},
				},
			},
		},
		ConfigOverride{MultiModel: &MultiModelOverride{Enabled: &on}},
		ConfigOverride{},
	)
	if !eff.MultiModel.Enabled {
		t.Fatal("project multi_model.enabled=true must win")
	}
	if !eff.MultiModel.ShouldRunMultiModel("high", 1) {
		t.Fatalf("shipper account defaults weakened project council: %+v", eff.MultiModel)
	}
	if !eff.MultiModel.ReportOpenLLMs || len(eff.MultiModel.FamilyTargets) != 0 || !slices.Equal(eff.MultiModel.Families, DefaultCouncilFamilies) {
		t.Fatalf("shipper account defaults leaked into project council: %+v", eff.MultiModel)
	}
}
