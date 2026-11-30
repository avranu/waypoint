package pipeline

import (
	"slices"
	"strings"
	"testing"
)

func TestMultiModelConfigDefaultsMergeAndValidation(t *testing.T) {
	def := SystemDefaults()
	if def.MultiModel.Enabled {
		t.Fatalf("expected conservative system default MultiModel.Enabled=false")
	}
	wantFams := []string{"grok", "claude", "gemini", "mistral", "deepseek"}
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
	if !strings.Contains(first.Problem, "Also noted") {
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
}
