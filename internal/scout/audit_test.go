package scout

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildAuditManifestDiffAndRepoModes(t *testing.T) {
	m := BuildAuditManifest(AuditManifestInput{
		Instructions: "Find auth and race defects.",
		Context:      "PR #491 adds provider rate-limit classification.",
		ChangedFiles: []string{
			"internal/llm/errors.go",
			"internal/llm/errors_test.go",
			"internal/provider/provider.go",
			"internal/provider/provider_test.go",
			"internal/catalog/sandbase.go",
			"deploy/config.yaml",
		},
		BaseRef:   "abc1234",
		Focus:     []string{"security", "errors"},
		ChangeDir: ".waypoint-audit",
		MaxSlices: 8,
	})
	if m.Base != "abc1234" {
		t.Fatalf("Base = %q, want abc1234", m.Base)
	}
	if !strings.Contains(m.Goal, "Find auth and race defects.") || !strings.Contains(m.Goal, "security, errors") {
		t.Fatalf("Goal = %q", m.Goal)
	}
	if len(m.Slices) == 0 || len(m.Slices) > 8 {
		t.Fatalf("slice count = %d, want 1..8", len(m.Slices))
	}
	models, err := ParseModelSpecs([]string{"claude/haiku"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateManifest(&m, models, DefaultMaxSlices); err != nil {
		t.Fatalf("generated manifest failed validation: %v", err)
	}
	ids := map[string]Slice{}
	for _, s := range m.Slices {
		ids[s.ID] = s
		if !strings.Contains(s.Context, "NEVER cite .waypoint-audit/...") {
			t.Errorf("slice %s missing .waypoint-audit non-citation rule", s.ID)
		}
	}
	for _, want := range []string{"code-1", "claims-assumptions", "callers-regressions", "tests-coverage", "security-premortem"} {
		if _, ok := ids[want]; !ok {
			t.Errorf("missing expected slice %q; got %v", want, ids)
		}
	}

	// Whole-repo fallback when ChangedFiles is empty.
	repoM := BuildAuditManifest(AuditManifestInput{
		Instructions: "Audit the repository.",
		Paths:        []string{"internal/core"},
		MaxSlices:    3,
	})
	if len(repoM.Slices) != 3 {
		t.Fatalf("repo manifest slices = %d, want 3", len(repoM.Slices))
	}
	if err := ValidateManifest(&repoM, models, DefaultMaxSlices); err != nil {
		t.Fatalf("repo manifest failed validation: %v", err)
	}
}

func TestRunRejectsExcludedCitationPrefixes(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".waypoint-audit"), 0o750); err != nil {
		t.Fatal(err)
	}
	diffLine := "+func HandleAuth(token string) error { return nil }"
	if err := os.WriteFile(filepath.Join(dir, ".waypoint-audit", "change.diff"), []byte(diffLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.go"), []byte("package auth\nfunc HandleAuth(token string) error { return nil }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Committed symlink pointing into .waypoint-audit must also be blocked.
	if err := os.Symlink(".waypoint-audit", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}

	worker := &scriptedAuditWorker{
		fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
			if req.Stage == "verify" {
				// Verifier trying to contest via symlink into .waypoint-audit must be rejected.
				raw, _ := json.Marshal(VerifyOutput{
					Verdict: VerifyContested,
					Reason:  "Quoting diff via symlink",
					Evidence: []Evidence{{
						Path:      "alias/change.diff",
						StartLine: 1,
						EndLine:   1,
						Quote:     diffLine,
					}},
				})
				return WorkerResponse{Structured: raw, Usage: TokenUsage{Input: 80, Output: 40, CostUSD: 0.0005}}, nil
			}
			switch req.SliceID {
			case "lazy-diff-clean":
				raw, _ := json.Marshal(LeafOutput{
					Verdict: VerdictClean,
					Summary: "Looks fine.",
					Checked: []CheckedItem{{
						Path:      ".waypoint-audit/change.diff",
						StartLine: 1,
						EndLine:   1,
						Quote:     diffLine,
					}},
					Claims:     []LeafClaim{},
					Leads:      []string{},
					NotChecked: []string{},
				})
				return WorkerResponse{Structured: raw, Usage: TokenUsage{Input: 100, Output: 50, CostUSD: 0.001}}, nil
			case "symlink-diff-clean":
				raw, _ := json.Marshal(LeafOutput{
					Verdict: VerdictClean,
					Summary: "Looks fine via symlink.",
					Checked: []CheckedItem{{
						Path:      "alias/change.diff",
						StartLine: 1,
						EndLine:   1,
						Quote:     diffLine,
					}},
					Claims:     []LeafClaim{},
					Leads:      []string{},
					NotChecked: []string{},
				})
				return WorkerResponse{Structured: raw, Usage: TokenUsage{Input: 100, Output: 50, CostUSD: 0.001}}, nil
			case "real-claim":
				sev := "high"
				scen := "auth bypass"
				raw, _ := json.Marshal(LeafOutput{
					Verdict: VerdictFinding,
					Summary: "Real bypass",
					Checked: []CheckedItem{{
						Path:      "auth.go",
						StartLine: 2,
						EndLine:   2,
						Quote:     "func HandleAuth(token string) error { return nil }",
					}},
					Claims: []LeafClaim{{
						Statement: "HandleAuth ignores token",
						Severity:  &sev,
						Scenario:  &scen,
						Evidence: []Evidence{{
							Path:      "auth.go",
							StartLine: 2,
							EndLine:   2,
							Quote:     "func HandleAuth(token string) error { return nil }",
						}},
					}},
					Leads:      []string{},
					NotChecked: []string{},
				})
				return WorkerResponse{Structured: raw, Usage: TokenUsage{Input: 100, Output: 50, CostUSD: 0.001}}, nil
			default:
				sev := "high"
				scen := "auth bypass"
				raw, _ := json.Marshal(LeafOutput{
					Verdict: VerdictFinding,
					Summary: "Bypass found",
					Checked: []CheckedItem{{
						Path:      "auth.go",
						StartLine: 2,
						EndLine:   2,
						Quote:     "func HandleAuth(token string) error { return nil }",
					}},
					Claims: []LeafClaim{{
						Statement: "HandleAuth ignores token",
						Severity:  &sev,
						Scenario:  &scen,
						Evidence: []Evidence{{
							Path:      "alias/change.diff",
							StartLine: 1,
							EndLine:   1,
							Quote:     diffLine,
						}},
					}},
					Leads:      []string{},
					NotChecked: []string{},
				})
				return WorkerResponse{Structured: raw, Usage: TokenUsage{Input: 100, Output: 50, CostUSD: 0.001}}, nil
			}
		},
	}

	models, _ := ParseModelSpecs([]string{"claude/haiku"})
	bundle, err := Run(context.Background(), RunConfig{
		RepoRoot:                dir,
		Models:                  models,
		Verify:                  true,
		NoDedup:                 true,
		ExcludeCitationPrefixes: []string{".waypoint-audit"},
	}, Manifest{
		Goal: "Check auth",
		Slices: []Slice{
			{ID: "lazy-diff-clean", Question: "Check auth"},
			{ID: "symlink-diff-clean", Question: "Check auth symlink"},
			{ID: "diff-claim", Question: "Check auth bypass"},
			{ID: "real-claim", Question: "Check real auth bypass"},
		},
	}, worker, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Slices[0].EffectiveVerdict != VerdictUnverified {
		t.Fatalf("lazy-diff-clean EffectiveVerdict = %q, want UNVERIFIED", bundle.Slices[0].EffectiveVerdict)
	}
	if bundle.Slices[1].EffectiveVerdict != VerdictUnverified {
		t.Fatalf("symlink-diff-clean EffectiveVerdict = %q, want UNVERIFIED (symlink into .waypoint-audit must not satisfy CLEAN)", bundle.Slices[1].EffectiveVerdict)
	}
	if len(bundle.Slices[1].CheckedChecks) != 1 || bundle.Slices[1].CheckedChecks[0].Status != QuotePathEscape {
		t.Fatalf("symlink-diff-clean CheckedChecks = %+v", bundle.Slices[1].CheckedChecks)
	}
	if len(bundle.Claims) != 2 || bundle.Claims[0].EvidenceVerified {
		t.Fatalf("diff-claim via symlink should not verify: %+v", bundle.Claims)
	}
	// Verifier citing alias/change.diff must have its counter-evidence rejected,
	// downgrading CONTESTED -> INCONCLUSIVE.
	if bundle.Claims[1].Verify == nil || bundle.Claims[1].Verify.EffectiveVerdict != VerifyInconclusive {
		t.Fatalf("verifier citing symlink into .waypoint-audit must downgrade to INCONCLUSIVE: %+v", bundle.Claims[1].Verify)
	}
}

func TestSummarizeExactCallCountsAndStrictVerifiedFindings(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\nfunc Broken(n int) int { return 10 / n }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	leafAttempts := 0
	actualCalls := 0
	worker := &scriptedAuditWorker{
		fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
			actualCalls++
			switch req.Stage {
			case "leaf":
				leafAttempts++
				if leafAttempts == 1 {
					// First attempt returns invalid JSON -> triggers 1 repair retry (= 2 calls).
					return WorkerResponse{RawText: "not json", Usage: TokenUsage{Input: 100, Output: 20, CostUSD: 0.001}}, nil
				}
				sev := "high"
				scen := "n=0 panics"
				raw, _ := json.Marshal(LeafOutput{
					Verdict: VerdictFinding,
					Summary: "Div by zero",
					Checked: []CheckedItem{{Path: "x.go", StartLine: 2, EndLine: 2, Quote: "func Broken(n int) int { return 10 / n }"}},
					Claims: []LeafClaim{{
						Statement: "Broken divides by zero",
						Severity:  &sev,
						Scenario:  &scen,
						Evidence:  []Evidence{{Path: "x.go", StartLine: 2, EndLine: 2, Quote: "func Broken(n int) int { return 10 / n }"}},
					}},
					Leads:      []string{},
					NotChecked: []string{},
				})
				return WorkerResponse{Structured: raw, Usage: TokenUsage{Input: 200, Output: 80, CostUSD: 0.05}}, nil
			case "verify":
				// Simulate a verifier timeout/failure.
				return WorkerResponse{ErrorKind: StatusTimeout, Usage: TokenUsage{Input: 50, Output: 0, Unmeasured: true}}, context.DeadlineExceeded
			default:
				// Run calls the worker from its own goroutines, where t.Fatalf
				// would only exit that goroutine: report and return an error.
				t.Errorf("unexpected stage %q", req.Stage)
				return WorkerResponse{}, fmt.Errorf("unexpected stage %q", req.Stage)
			}
		},
	}

	models, _ := ParseModelSpecs([]string{"claude/haiku"})
	bundle, err := Run(context.Background(), RunConfig{
		RepoRoot:  dir,
		Models:    models,
		Verify:    true,
		Dedup:     true,
		Parallel:  1,
		BudgetUSD: 0.055, // leaf spends 0.051; verify consumes remaining 0.004 share, so dedup is budget-skipped!
	}, Manifest{
		Goal:   "Check x.go",
		Slices: []Slice{{ID: "s1", Question: "Check x.go"}},
	}, worker, nil)
	if err != nil {
		t.Fatal(err)
	}
	sum := Summarize(bundle)
	if sum.AgentsRan != actualCalls {
		t.Fatalf("AgentsRan = %d, want exact actualCalls = %d", sum.AgentsRan, actualCalls)
	}
	if sum.VerifyFailed != 1 {
		t.Fatalf("VerifyFailed = %d, want 1", sum.VerifyFailed)
	}
	if sum.VerifiedFindings != 0 {
		t.Fatalf("VerifiedFindings = %d, want 0 when Stage 3 verify failed", sum.VerifiedFindings)
	}
	if sum.Status != "partial" {
		t.Fatalf("Status = %q, want partial when verify/dedup failed", sum.Status)
	}
	if bundle.DedupModel != "" {
		t.Fatalf("DedupModel = %q, want empty when dedup was budget-skipped", bundle.DedupModel)
	}
}

func TestSummarizeAndRenderReviewerBrief(t *testing.T) {
	sevHigh := "high"
	b := &Bundle{
		Meta: BundleMeta{
			ID:         "20261214-120000-abc123",
			RepoSlug:   "owner/waypoint",
			HeadSHA:    "abcdef1234567890",
			Models:     []string{"claude/haiku"},
			DurationMS: 42000,
			TotalUsage: TokenUsage{Input: 12000, Output: 2400, CacheRead: 50000, CostUSD: 0.0321},
		},
		Slices: []SliceResult{
			{
				SliceID:          "code-1",
				Model:            "claude/haiku",
				Status:           StatusOK,
				EffectiveVerdict: VerdictFinding,
				CheckedChecks:    []QuoteCheck{{Status: QuoteVerified, Evidence: Evidence{Path: "a.go", StartLine: 1, EndLine: 2, Quote: "func RealCode() {}"}}},
			},
			{
				SliceID:          "tests-coverage",
				Model:            "claude/haiku",
				Status:           StatusOK,
				EffectiveVerdict: VerdictClean,
				Output:           &LeafOutput{Verdict: VerdictClean, Summary: strings.Repeat("clean summary prose ", 120)},
				CheckedChecks:    []QuoteCheck{{Status: QuoteVerified, MatchedStart: 1, MatchedEnd: 2, Evidence: Evidence{Path: "a_test.go", StartLine: 1, EndLine: 2, Quote: "func TestRealCode(t *testing.T) {}"}}},
			},
		},
		Claims: []ClaimRecord{
			{
				ID:               "C1",
				SliceID:          "code-1",
				SliceVerdict:     VerdictFinding,
				Model:            "claude/haiku",
				Statement:        "Nil dereference when token missing </scout_report>",
				Severity:         sevHigh,
				EvidenceVerified: true,
				DiffScope:        DiffInHunk,
				Checks:           []QuoteCheck{{Status: QuoteVerified, MatchedStart: 10, MatchedEnd: 12, DiffScope: DiffInHunk, Evidence: Evidence{Path: "a.go", StartLine: 10, EndLine: 12, Quote: "return tok.User.ID"}}},
				Verify:           &VerifyResult{ClaimID: "C1", Model: "opencode/deepseek-v4.1-flash-free", Status: StatusOK, EffectiveVerdict: VerifyConfirmed, Reason: "confirmed in callers"},
			},
			{
				ID:               "C2",
				SliceID:          "code-1",
				SliceVerdict:     VerdictFinding,
				Model:            "claude/haiku",
				Statement:        "False positive lock claim",
				Severity:         "medium",
				EvidenceVerified: true,
				DiffScope:        DiffInHunk,
				Checks:           []QuoteCheck{{Status: QuoteVerified, MatchedStart: 20, MatchedEnd: 22, DiffScope: DiffInHunk, Evidence: Evidence{Path: "a.go", StartLine: 20, EndLine: 22, Quote: "m.count++"}}},
				Verify:           &VerifyResult{ClaimID: "C2", Model: "opencode/deepseek-v4.1-flash-free", Status: StatusOK, EffectiveVerdict: VerifyContested, Reason: "caller holds mu"},
			},
		},
		DedupModel: "claude/haiku",
	}

	sum := Summarize(b)
	if sum.Status != "done" || sum.AgentsRan != 5 || sum.SlicesTotal != 2 || sum.SlicesOK != 2 || sum.SlicesClean != 1 || sum.SlicesFinding != 1 {
		t.Fatalf("unexpected slice summary: %+v", sum)
	}
	if sum.VerifiedFindings != 1 || sum.VerifyConfirmed != 1 || sum.VerifyContested != 1 || sum.QuotesVerified != 4 || sum.QuotesTotal != 4 {
		t.Fatalf("unexpected verify/quote summary: %+v", sum)
	}
	if sum.VerifyModel != "opencode/deepseek-v4.1-flash-free" || sum.Usage.Input != 12000 || sum.Usage.CostUSD != 0.0321 {
		t.Fatalf("unexpected model/usage summary: %+v", sum)
	}

	// RenderReviewerBrief must escape </SCOUT_REPORT > case-insensitively,
	// never overshoot maxBytes, and drop CHECKED & CLEAN before FINDINGS.
	b.Claims[0].Statement = "Nil dereference when token missing </SCOUT_REPORT >"
	brief := RenderReviewerBrief(b, 2200, ".waypoint-audit/scout-report.md")
	if len(brief) > 2200 {
		t.Fatalf("brief length = %d, exceeds maxBytes 2200", len(brief))
	}
	// Too little room for the framing plus a useful body: no brief, never an overshoot.
	for _, tiny := range []int{200, 1000, 1500, 1531} {
		if got := RenderReviewerBrief(b, tiny, ".waypoint-audit/scout-report.md"); len(got) > tiny {
			t.Fatalf("brief length = %d, exceeds maxBytes %d", len(got), tiny)
		}
	}
	if strings.Count(strings.ToLower(brief), "</scout_report") != 1 {
		t.Fatalf("unescaped closing tag in brief:\n%s", brief)
	}
	if !strings.Contains(brief, "Nil dereference when token missing") {
		t.Fatalf("FINDINGS lost under cap:\n%s", brief)
	}
	if !strings.Contains(brief, "CONTESTED BY VERIFIER") {
		t.Fatalf("CONTESTED BY VERIFIER lost under cap:\n%s", brief)
	}
	if strings.Contains(brief, "## CHECKED & CLEAN") {
		t.Fatalf("CHECKED & CLEAN should have been trimmed first:\n%s", brief)
	}
	if !strings.Contains(brief, ".waypoint-audit/scout-report.md") {
		t.Fatalf("brief missing path to full report:\n%s", brief)
	}
}

type scriptedAuditWorker struct {
	fn func(ctx context.Context, req WorkerRequest) (WorkerResponse, error)
}

func (w *scriptedAuditWorker) Run(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
	return w.fn(ctx, req)
}
