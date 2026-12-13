package scout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type funcRunner struct {
	fn func(ctx context.Context, req WorkerRequest) (WorkerResponse, error)
}

func (f funcRunner) Run(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
	return f.fn(ctx, req)
}

func TestScoutModelsAndExpensiveGuardrail(t *testing.T) {
	for alias, want := range map[string]ModelSpec{
		"haiku":                             {CLI: "claude", Model: "haiku"},
		"deepseek":                          {CLI: "opencode", Model: "opencode/deepseek-v4.1-flash-free"},
		"hydrogen":                          {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"flash":                             {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"claude/claude-haiku-5-5":           {CLI: "claude", Model: "claude-haiku-5-5"},
		"opencode/deepseek-v4.1-flash-free": {CLI: "opencode", Model: "opencode/deepseek-v4.1-flash-free"},
		"codex/gpt-5-mini":                  {CLI: "codex", Model: "gpt-5-mini"},
	} {
		got, err := ParseModelSpec(alias)
		if err != nil {
			t.Errorf("ParseModelSpec(%q) unexpected error: %v", alias, err)
			continue
		}
		if got.CLI != want.CLI || got.Model != want.Model {
			t.Errorf("ParseModelSpec(%q) = %+v, want %+v", alias, got, want)
		}
	}

	for _, bad := range []string{
		"claude/opus",
		"claude/claude-opus-5-5",
		"claude/claude-sonnet-5-5",
		"claude/claude-fable-5",
		"claude/claude-mythos-5",
		"antigravity/gemini-4-neon",
		"antigravity/gemini-pro-orchestrator",
		"codex/gpt-5-pro",
		"codex/gpt-5",
	} {
		if _, err := ParseModelSpec(bad); err == nil {
			t.Errorf("expected expensive model %q to be rejected", bad)
		}
	}
}

func TestScoutRunnerConcurrencyCapAndRepair(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")

	var active int32
	var maxActive int32
	var repairSeen sync.Map

	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		cur := atomic.AddInt32(&active, 1)
		for {
			prev := atomic.LoadInt32(&maxActive)
			if cur <= prev || atomic.CompareAndSwapInt32(&maxActive, prev, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		atomic.AddInt32(&active, -1)

		// Slice s1 fails JSON once, succeeds on repair.
		if req.SliceID == "s1" {
			if _, seen := repairSeen.LoadOrStore("s1", true); !seen {
				return WorkerResponse{RawText: "not json at all", Usage: TokenUsage{CostUSD: 0.01}}, nil
			}
		}
		// Slice s2 fails JSON both times -> schema_error (at most 1 retry).
		if req.SliceID == "s2" {
			return WorkerResponse{RawText: `{"verdict":"BOGUS"}`, Usage: TokenUsage{CostUSD: 0.01}}, nil
		}

		payload := `{"verdict":"CLEAN","summary":"verified access control","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func CheckAccessControl(role string) bool"}],"claims":[],"leads":[],"not_checked":[]}`
		return WorkerResponse{Structured: json.RawMessage(payload), Usage: TokenUsage{Input: 100, Output: 50, CostUSD: 0.01}}, nil
	}}

	m := Manifest{
		Goal: "check concurrency",
		Slices: []Slice{
			{ID: "s1", Question: "q1"},
			{ID: "s2", Question: "q2"},
			{ID: "s3", Question: "q3"},
			{ID: "s4", Question: "q4"},
			{ID: "s5", Question: "q5"},
			{ID: "s6", Question: "q6"},
		},
	}
	haiku, _ := ParseModelSpec("haiku")
	store := NewStore(t.TempDir())
	b, err := Run(context.Background(), RunConfig{
		RepoRoot:     root,
		RepoSlug:     "org/repo",
		Models:       []ModelSpec{haiku},
		Parallel:     2,
		SliceTimeout: 5 * time.Second,
		BatchTimeout: 20 * time.Second,
		NoDedup:      true,
	}, m, runner, store)
	if err != nil {
		t.Fatal(err)
	}
	if maxActive > 2 {
		t.Errorf("concurrency cap 2 exceeded: maxActive=%d", maxActive)
	}
	if maxActive < 2 {
		t.Errorf("expected parallel execution to hit concurrency 2, got %d", maxActive)
	}
	byID := map[string]SliceResult{}
	for _, sr := range b.Slices {
		byID[sr.SliceID] = sr
	}
	if byID["s1"].Status != StatusOK || !byID["s1"].Repaired {
		t.Errorf("s1 should succeed via repair: %+v", byID["s1"])
	}
	if byID["s2"].Status != StatusSchemaError {
		t.Errorf("s2 should end in schema_error after 1 retry: %+v", byID["s2"])
	}
}

func TestScoutCircuitBreakerFallbackAndBudgetCap(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")

	var primaryCalls int32
	var fallbackCalls int32

	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if req.Model.CLI == "claude" {
			atomic.AddInt32(&primaryCalls, 1)
			return WorkerResponse{RateLimited: true, ErrorKind: StatusRateLimited}, errors.New("hit your weekly limit")
		}
		atomic.AddInt32(&fallbackCalls, 1)
		payload := `{"verdict":"CLEAN","summary":"ok on fallback","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func CheckAccessControl(role string) bool"}],"claims":[],"leads":[],"not_checked":[]}`
		return WorkerResponse{Structured: json.RawMessage(payload), Usage: TokenUsage{CostUSD: 0.05}}, nil
	}}

	haiku, _ := ParseModelSpec("haiku")
	deepseek, _ := ParseModelSpec("deepseek")
	m := Manifest{
		Slices: []Slice{
			{ID: "s1", Question: "q1"},
			{ID: "s2", Question: "q2"},
			{ID: "s3", Question: "q3"},
		},
	}

	// Sequential (Parallel=1) so circuit breaker trips on s1 and skips primary on s2, s3.
	b, err := Run(context.Background(), RunConfig{
		RepoRoot:     root,
		Models:       []ModelSpec{haiku},
		Fallback:     &deepseek,
		Parallel:     1,
		SliceTimeout: 5 * time.Second,
		BatchTimeout: 20 * time.Second,
		BudgetUSD:    0.10, // s1 ($0.05) + s2 ($0.05) = $0.10 -> s3 budget_skipped
		NoDedup:      true,
	}, m, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if primaryCalls != 1 {
		t.Errorf("circuit breaker should trip after 1 primary rate-limit, got %d primary calls", primaryCalls)
	}
	if fallbackCalls != 2 {
		t.Errorf("budget cap ($0.10) should allow 2 fallback calls at $0.05 each and skip s3, got %d fallback calls", fallbackCalls)
	}
	budgetSkipped := 0
	fallbackUsed := 0
	for _, sr := range b.Slices {
		if sr.Status == StatusBudgetSkipped {
			budgetSkipped++
		}
		if sr.Status == StatusOK && sr.FallbackFrom == "claude/haiku" && sr.Model == deepseek.Canonical() {
			fallbackUsed++
		}
	}
	if fallbackUsed != 2 || budgetSkipped != 1 {
		t.Errorf("want 2 fallback OK + 1 budget_skipped, got slices=%+v", b.Slices)
	}
}

func TestScoutVerifyPassAndNonSuppression(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "auth.go", strings.Join([]string{
		"package auth",
		"func CheckSession(tok string) bool {",
		"    if len(tok) < 16 { return false }",
		"    return verifyHMACSignature(tok, activeSecret)",
		"}",
		"func CallerGuard(tok string) bool {",
		"    if tok == \"\" || !hasPrefixBearer(tok) { return false }",
		"    return CheckSession(tok)",
		"}",
	}, "\n")+"\n")

	var verifyCalls []string
	var mu sync.Mutex

	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		switch req.Stage {
		case "leaf":
			switch req.SliceID {
			case "s-finding":
				// 2 verified claims + 1 unverified claim (bad quote)
				out := LeafOutput{
					Verdict: VerdictFinding,
					Summary: "found issues",
					Checked: []Evidence{{Path: "auth.go", StartLine: 2, EndLine: 4, Quote: "return verifyHMACSignature(tok, activeSecret)"}},
					Claims: []LeafClaim{
						{
							Statement: "Claim 1: empty token bypasses CheckSession",
							Severity:  strPtr("high"),
							Scenario:  strPtr("empty string"),
							Evidence:  []Evidence{{Path: "auth.go", StartLine: 2, EndLine: 3, Quote: "if len(tok) < 16 { return false }"}},
						},
						{
							Statement: "Claim 2: CallerGuard does not check Bearer prefix",
							Severity:  strPtr("medium"),
							Scenario:  strPtr("missing bearer"),
							Evidence:  []Evidence{{Path: "auth.go", StartLine: 6, EndLine: 8, Quote: "func CallerGuard(tok string) bool {"}},
						},
						{
							Statement: "Claim 3: hallucinated evidence",
							Severity:  strPtr("low"),
							Scenario:  nil,
							Evidence:  []Evidence{{Path: "auth.go", StartLine: 1, EndLine: 2, Quote: "completely_nonexistent_line_of_code"}},
						},
					},
					Leads:      []string{},
					NotChecked: []string{},
				}
				raw, _ := json.Marshal(out)
				return WorkerResponse{Structured: raw}, nil
			case "s-clean":
				out := LeafOutput{
					Verdict:    VerdictClean,
					Summary:    "clean",
					Checked:    []Evidence{{Path: "auth.go", StartLine: 2, EndLine: 4, Quote: "return verifyHMACSignature(tok, activeSecret)"}},
					Claims:     []LeafClaim{},
					Leads:      []string{},
					NotChecked: []string{},
				}
				raw, _ := json.Marshal(out)
				return WorkerResponse{Structured: raw}, nil
			}
		case "verify":
			mu.Lock()
			verifyCalls = append(verifyCalls, req.SliceID)
			mu.Unlock()
			// Assert verifier prompt stripped scout model name.
			if strings.Contains(req.Prompt, "claude/haiku") {
				t.Errorf("verifier prompt leaked scout model name")
			}
			if req.SliceID == "C1" {
				// Verifier returns CONTESTED with hallucinated counter-quote -> MUST downgrade to INCONCLUSIVE.
				out := VerifyOutput{
					Verdict:  VerifyContested,
					Reason:   "refuted with fake quote",
					Evidence: []Evidence{{Path: "auth.go", StartLine: 2, EndLine: 4, Quote: "this_counter_quote_does_not_exist"}},
				}
				raw, _ := json.Marshal(out)
				return WorkerResponse{Structured: raw}, nil
			}
			if req.SliceID == "C2" {
				// Verifier returns CONTESTED with REAL verified counter-quote -> stays CONTESTED and visible in report.
				out := VerifyOutput{
					Verdict:  VerifyContested,
					Reason:   "CallerGuard explicitly enforces hasPrefixBearer",
					Evidence: []Evidence{{Path: "auth.go", StartLine: 7, EndLine: 7, Quote: `if tok == "" || !hasPrefixBearer(tok) { return false }`}},
				}
				raw, _ := json.Marshal(out)
				return WorkerResponse{Structured: raw}, nil
			}
		}
		return WorkerResponse{}, fmt.Errorf("unexpected call %s/%s", req.Stage, req.SliceID)
	}}

	haiku, _ := ParseModelSpec("haiku")
	b, err := Run(context.Background(), RunConfig{
		RepoRoot:     root,
		Models:       []ModelSpec{haiku},
		Verify:       true,
		NoDedup:      true,
		SliceTimeout: 5 * time.Second,
		BatchTimeout: 20 * time.Second,
	}, Manifest{
		Slices: []Slice{
			{ID: "s-finding", Question: "check auth"},
			{ID: "s-clean", Question: "check other"},
		},
	}, runner, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Only C1 and C2 (verified claims from FINDING slice) should be verified; C3 (unverified) skipped.
	if len(verifyCalls) != 2 {
		t.Fatalf("want exactly 2 verify calls (C1, C2), got %v", verifyCalls)
	}
	byID := map[string]ClaimRecord{}
	for _, cl := range b.Claims {
		byID[cl.ID] = cl
	}
	if byID["C3"].Verify != nil {
		t.Errorf("unverified claim C3 should not have been passed to verifier")
	}
	if byID["C1"].Verify == nil || byID["C1"].Verify.OriginalVerdict != VerifyContested || byID["C1"].Verify.EffectiveVerdict != VerifyInconclusive {
		t.Errorf("C1 hallucinated counter-quote should downgrade CONTESTED -> INCONCLUSIVE: %+v", byID["C1"].Verify)
	}
	if byID["C2"].Verify == nil || byID["C2"].Verify.EffectiveVerdict != VerifyContested {
		t.Errorf("C2 valid counter-quote should remain CONTESTED: %+v", byID["C2"].Verify)
	}

	md := RenderMarkdown(b)
	if !strings.Contains(md, "## CONTESTED BY VERIFIER") || !strings.Contains(md, "CallerGuard explicitly enforces hasPrefixBearer") {
		t.Errorf("valid CONTESTED claim must stay visible in report:\n%s", md)
	}
	if !strings.Contains(md, "## FAILED EVIDENCE / UNVERIFIED CLAIMS") || !strings.Contains(md, "C3") {
		t.Errorf("unverified claim C3 must appear in FAILED EVIDENCE section:\n%s", md)
	}
}

func TestScoutNormalizeDedupGroupsExactPartition(t *testing.T) {
	surviving := []ClaimRecord{
		{ID: "C1", Statement: "SQL injection in search", Severity: "critical", Scenario: "query"},
		{ID: "C2", Statement: "Unescaped search query", Severity: "low", Scenario: "query"},
		{ID: "C3", Statement: "Missing timeout on HTTP client", Severity: "", Scenario: "hang"},
		{ID: "C4", Statement: "Omitted by LLM", Severity: "high", Scenario: "dropped"},
	}

	// Simulate an adversarial/buggy dedup model that:
	// - duplicates C1 across two groups and within one group
	// - invents unknown ID C999
	// - emits an empty group (containing only C999)
	// - omits C4 completely
	raw := []DedupGroup{
		{Title: "Only unknown", ClaimIDs: []string{"C999"}, Scenario: "bogus"},
		{Title: "Search injection", ClaimIDs: []string{"C2", "C1", "C2", "C999"}, Scenario: "query"},
		{Title: "Timeout with dup C1", ClaimIDs: []string{"C1", "C3"}, Scenario: "hang"},
	}

	got := NormalizeDedupGroups(raw, surviving)
	if len(got) != 3 {
		t.Fatalf("want 3 normalized groups (Search injection, restored C4, Timeout), got %d: %+v", len(got), got)
	}

	// Sorted by severity descending: critical (C2,C1) > high (restored C4) > medium (C3 default).
	if got[0].Severity != "critical" || strings.Join(got[0].ClaimIDs, ",") != "C2,C1" || got[0].Restored {
		t.Errorf("group[0] = %+v", got[0])
	}
	if got[1].Severity != "high" || strings.Join(got[1].ClaimIDs, ",") != "C4" || !got[1].Restored {
		t.Errorf("group[1] (restored singleton) = %+v", got[1])
	}
	if got[2].Severity != "medium" || strings.Join(got[2].ClaimIDs, ",") != "C3" || got[2].Restored {
		t.Errorf("group[2] (default medium, C1 deduped) = %+v", got[2])
	}

	// Verify exact partition: every surviving ID appears exactly once.
	counts := map[string]int{}
	for _, g := range got {
		for _, id := range g.ClaimIDs {
			counts[id]++
		}
	}
	for _, cl := range surviving {
		if counts[cl.ID] != 1 {
			t.Errorf("claim %s appeared %d times, want 1", cl.ID, counts[cl.ID])
		}
	}
	if len(counts) != len(surviving) {
		t.Errorf("unexpected extra IDs in partition: %v", counts)
	}
}

func TestScoutPerSliceModelsAndCrossFamilyVerify(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\nfunc saveRecord(id string) error {\n\treturn writeUnsafe(id)\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "save.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	haiku, _ := ParseModelSpec("haiku")
	deepseek, _ := ParseModelSpec("deepseek")

	var mu sync.Mutex
	verifyModelByClaim := map[string]string{}
	leafModelsBySlice := map[string][]string{}

	runner := funcRunner{
		fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
			mu.Lock()
			switch req.Stage {
			case "leaf":
				leafModelsBySlice[req.SliceID] = append(leafModelsBySlice[req.SliceID], req.Model.Canonical())
			case "verify":
				verifyModelByClaim[req.SliceID] = req.Model.Canonical()
			}
			mu.Unlock()

			if req.Stage == "verify" {
				raw, _ := json.Marshal(VerifyOutput{
					Verdict: VerifyConfirmed,
					Reason:  "Confirmed writeUnsafe skips validation.",
					Evidence: []Evidence{{
						Path:      "save.go",
						StartLine: 3,
						EndLine:   4,
						Quote:     "return writeUnsafe(id)",
					}},
				})
				return WorkerResponse{Structured: raw, ToolCalls: 1}, nil
			}

			if req.SliceID == "s-finding" {
				raw, _ := json.Marshal(LeafOutput{
					Verdict: VerdictFinding,
					Summary: "Unsafe write found.",
					Checked: []CheckedItem{{Path: "save.go", StartLine: 3, EndLine: 4, Quote: "func saveRecord(id string) error"}},
					Claims: []LeafClaim{{
						Statement: "saveRecord calls writeUnsafe without validating id",
						Severity:  strPtr("high"),
						Scenario:  strPtr("empty id writes corrupt record"),
						Evidence:  []Evidence{{Path: "save.go", StartLine: 3, EndLine: 4, Quote: "return writeUnsafe(id)"}},
					}},
					Leads:      []string{},
					NotChecked: []string{},
				})
				return WorkerResponse{Structured: raw, ToolCalls: 2}, nil
			}

			raw, _ := json.Marshal(LeafOutput{
				Verdict:    VerdictClean,
				Summary:    "Clean check.",
				Checked:    []CheckedItem{{Path: "save.go", StartLine: 3, EndLine: 4, Quote: "func saveRecord(id string) error"}},
				Claims:     []LeafClaim{},
				Leads:      []string{},
				NotChecked: []string{},
			})
			return WorkerResponse{Structured: raw, ToolCalls: 1}, nil
		},
	}

	manifest := Manifest{
		Brief: "Audit saveRecord using prompt/focus_paths aliases and per-slice models",
		Slices: []Slice{
			{
				ID:         "s-finding",
				Prompt:     "Inspect saveRecord",
				FocusPaths: []string{"save.go"},
				Models:     []string{"haiku"},
			},
			{
				ID:       "s-both",
				Question: "Inspect saveRecord with default models",
			},
		},
	}

	cfg := RunConfig{
		RepoRoot: dir,
		Models:   []ModelSpec{haiku, deepseek},
		Verify:   true,
		NoDedup:  true,
	}
	b, err := Run(context.Background(), cfg, manifest, runner, nil)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if b.Manifest.Goal != manifest.Brief {
		t.Errorf("Goal = %q, want normalized Brief %q", b.Manifest.Goal, manifest.Brief)
	}
	if len(b.Slices) != 3 {
		t.Fatalf("want 3 expanded slice runs (1 on s-finding + 2 on s-both), got %d", len(b.Slices))
	}
	if len(leafModelsBySlice["s-finding"]) != 1 || leafModelsBySlice["s-finding"][0] != haiku.Canonical() {
		t.Errorf("s-finding ran on %v, want only [%s]", leafModelsBySlice["s-finding"], haiku.Canonical())
	}
	if len(leafModelsBySlice["s-both"]) != 2 {
		t.Errorf("s-both ran on %v, want 2 default models", leafModelsBySlice["s-both"])
	}
	if len(b.Claims) != 1 || b.Claims[0].SliceVerdict != VerdictFinding {
		t.Fatalf("unexpected claims: %+v", b.Claims)
	}
	if got := verifyModelByClaim["C1"]; got != deepseek.Canonical() {
		t.Errorf("auto cross-family verify model = %q, want %q (distinct from claim model %q)", got, deepseek.Canonical(), haiku.Canonical())
	}
}

func strPtr(s string) *string { return &s }
