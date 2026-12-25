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
	"unicode/utf8"
)

type funcRunner struct {
	fn func(ctx context.Context, req WorkerRequest) (WorkerResponse, error)
}

func (f funcRunner) Run(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
	return f.fn(ctx, req)
}

func TestScoutModelsAndExpensiveGuardrail(t *testing.T) {
	for alias, want := range map[string]ModelSpec{
		"haiku":                      {CLI: "claude", Model: "haiku"},
		"deepseek":                   {CLI: "opencode", Model: DefaultOpenLLMsDeepSeekModel},
		"openllms/deepseek":          {CLI: "opencode", Model: DefaultOpenLLMsDeepSeekModel},
		"opencode/deepseek":          {CLI: "opencode", Model: DefaultOpenLLMsDeepSeekModel},
		"opencode/openllms/deepseek": {CLI: "opencode", Model: DefaultOpenLLMsDeepSeekModel},
		"openllms/free":              {CLI: "opencode", Model: "openllms/free"},
		"openllms/orcarouter/deepseek/deepseek-v4.1-flash-free": {CLI: "opencode", Model: "openllms/orcarouter/deepseek/deepseek-v4.1-flash-free"},
		"openllms/ovh/DeepSeek-V4.1-Flash-1017":                 {CLI: "opencode", Model: "openllms/ovh/DeepSeek-V4.1-Flash-1017"},
		"opencode/openllms/free":                                {CLI: "opencode", Model: "openllms/free"},
		"hydrogen":                                              {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"flash":                                                 {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"antigravity/flash":                                     {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"agy/flash":                                             {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"antigravity/hydrogen":                                  {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"agy/hydrogen":                                          {CLI: "antigravity", Model: "gemini-4-hydrogen"},
		"claude/claude-haiku-5-5":                               {CLI: "claude", Model: "claude-haiku-5-5"},
		"codex/gpt-5-mini":                                      {CLI: "codex", Model: "gpt-5-mini"},
		"codex/o4-mini":                                         {CLI: "codex", Model: "o4-mini"},
		"codex/o3-mini":                                         {CLI: "codex", Model: "o3-mini"},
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

	// Verify antigravity/flash and agy/hydrogen deduplicate with flash/hydrogen.
	deduped, err := ParseModelSpecs([]string{"flash", "antigravity/flash", "agy/hydrogen", "hydrogen"})
	if err != nil || len(deduped) != 1 || deduped[0].Canonical() != "antigravity/gemini-4-hydrogen" {
		t.Errorf("prefixed antigravity aliases did not canonicalize/dedup: %+v (%v)", deduped, err)
	}

	// The deepseek alias runs OpenLLMs' free route (no stale upstream model id);
	// its spellings deduplicate, and a spelled-out upstream id stays its own model.
	dsDedup, err := ParseModelSpecs([]string{
		"deepseek",
		"openllms/deepseek",
		"opencode/deepseek",
		"opencode/openllms/deepseek",
		"openllms/free",
		"opencode/openllms/free",
	})
	if err != nil || len(dsDedup) != 1 || dsDedup[0].Model != "openllms/free" || dsDedup[0].Canonical() != "opencode/openllms/free" {
		t.Fatalf("deepseek OpenLLMs spellings did not canonicalize/dedup to opencode/openllms/free: %+v (%v)", dsDedup, err)
	}
	if DefaultOpenLLMsDeepSeekModel != "openllms/free" {
		t.Errorf("DefaultOpenLLMsDeepSeekModel = %q, want openllms/free", DefaultOpenLLMsDeepSeekModel)
	}
	if fam := ModelFamily(dsDedup[0]); fam != "openllms" {
		t.Errorf("ModelFamily(%+v) = %q, want openllms", dsDedup[0], fam)
	}
	if id, ok := OpenLLMsModelID(dsDedup[0]); !ok || id != "free" {
		t.Errorf("OpenLLMsModelID(%+v) = (%q, %v), want (free, true)", dsDedup[0], id, ok)
	}
	// opencode/openllms/free is a cheap scout model; the paid review route and
	// direct OpenCode Zen are not.
	if err := CheckCheapModel(dsDedup[0]); err != nil {
		t.Errorf("CheckCheapModel(opencode/openllms/free) = %v, want nil", err)
	}
	if err := CheckCheapModel(ModelSpec{Raw: "opencode/openllms/review", CLI: "opencode", Model: "openllms/review"}); err == nil {
		t.Errorf("CheckCheapModel should reject the paid-fallback opencode/openllms/review route")
	}
	if err := CheckCheapModel(ModelSpec{Raw: "opencode/deepseek-v4.1-flash-free", CLI: "opencode", Model: "deepseek-v4.1-flash-free"}); err == nil {
		t.Errorf("CheckCheapModel should reject direct OpenCode Zen")
	}
	if _, err := ParseModelSpec("opencode/openllms/review"); err == nil {
		t.Errorf("ParseModelSpec should reject opencode/openllms/review")
	}
	if IsDirectOpenCodeZen(dsDedup[0]) {
		t.Errorf("OpenLLMs-routed deepseek must not be classified as direct OpenCode Zen")
	}

	// Direct OpenCode Zen models MUST be rejected with a clear message pointing to OpenLLMs.
	for _, zen := range []string{
		"opencode/deepseek-v4.1-flash-free",
		"OPENCODE/deepseek-v4.1-flash-free",
		"opencode/opencode/deepseek-v4.1-flash-free",
		"opencode/big-pickle",
		"opencode/beam-free",
		"opencode/muse-spark-1.3-contributor-free",
	} {
		_, err := ParseModelSpec(zen)
		if err == nil {
			t.Errorf("expected direct OpenCode Zen model %q to be rejected", zen)
			continue
		}
		if !strings.Contains(err.Error(), "OpenCode Zen") || !strings.Contains(err.Error(), "OpenLLMs") {
			t.Errorf("direct Zen error for %q should point to OpenLLMs, got: %v", zen, err)
		}
	}
	directZenSpec := ModelSpec{Raw: "opencode/deepseek-v4.1-flash-free", CLI: "opencode", Model: "opencode/deepseek-v4.1-flash-free"}
	if !IsDirectOpenCodeZen(directZenSpec) {
		t.Errorf("expected IsDirectOpenCodeZen(%+v) = true", directZenSpec)
	}
	if bare := (ModelSpec{Raw: "opencode/beam-free", CLI: "opencode", Model: "beam-free"}); !IsDirectOpenCodeZen(bare) {
		t.Errorf("expected IsDirectOpenCodeZen(%+v) = true", bare)
	}
	if err := CheckCheapModel(directZenSpec); err == nil || !strings.Contains(err.Error(), "OpenLLMs") {
		t.Errorf("CheckCheapModel should reject direct OpenCode Zen spec, got: %v", err)
	}

	for _, bad := range []string{
		"claude/opus",
		"claude/claude-opus-5-5",
		"claude/claude-sonnet-5-5",
		"claude/claude-fable-5",
		"claude/claude-mythos-5",
		"antigravity/gemini-4-neon",
		"antigravity/gemini-pro-orchestrator",
		"antigravity/gemini-4-pro",
		"gemini-4-pro",
		"codex/gpt-5-pro",
		"codex/gpt-5",
		"o3-pro",
		"codex/o3-pro",
		"codex/o3",
		"codex/o1",
		"openai/gpt-5",
		"claude/unknown-future-model",
		"antigravity/gemini-4-carbon",
		"opencode/vendor/mystery-v2",
		"opencode/orcarouter/deepseek/deepseek-v4.1-flash-free",
		"opencode/openllms/",
		"openllms/claude-opus-5-5",
		"openllms/vendor/mystery-v2",
	} {
		if _, err := ParseModelSpec(bad); err == nil {
			t.Errorf("expected expensive/unlisted model %q to be rejected", bad)
		}
	}
	if err := CheckCheapModel(ModelSpec{Raw: "openai/gpt-5", CLI: "openai", Model: "gpt-5"}); err == nil {
		t.Errorf("CheckCheapModel should reject unlisted openai/gpt-5")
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
			return WorkerResponse{RateLimited: true, PlanLimit: true, ErrorKind: StatusRateLimited}, errors.New("hit your weekly limit")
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
	if !b.Meta.Partial {
		t.Errorf("expected Partial=true when any slice is budget_skipped")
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

func TestScoutTransient429DoesNotTripCircuitBreaker(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")

	var primaryCalls int32
	var fallbackCalls int32

	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if req.Model.CLI == "claude" {
			n := atomic.AddInt32(&primaryCalls, 1)
			if n == 1 {
				// Transient 429 on slice 1 (RateLimited=true, PlanLimit=false) -> should fall back for slice 1
				// WITHOUT poisoning claude for slices 2 and 3.
				return WorkerResponse{RateLimited: true, PlanLimit: false, ErrorKind: StatusRateLimited}, errors.New("HTTP 429 too many requests")
			}
		} else {
			atomic.AddInt32(&fallbackCalls, 1)
		}
		payload := `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func CheckAccessControl(role string) bool"}],"claims":[],"leads":[],"not_checked":[]}`
		return WorkerResponse{Structured: json.RawMessage(payload)}, nil
	}}

	haiku, _ := ParseModelSpec("haiku")
	deepseek, _ := ParseModelSpec("deepseek")
	b, err := Run(context.Background(), RunConfig{
		RepoRoot: root,
		Models:   []ModelSpec{haiku},
		Fallback: &deepseek,
		Parallel: 1,
		NoDedup:  true,
	}, Manifest{
		Slices: []Slice{{ID: "s1", Question: "q1"}, {ID: "s2", Question: "q2"}, {ID: "s3", Question: "q3"}},
	}, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if primaryCalls != 3 {
		t.Errorf("transient 429 should NOT trip batch circuit breaker: got %d primary calls, want 3", primaryCalls)
	}
	if fallbackCalls != 1 {
		t.Errorf("only slice 1 should have fallen back, got %d fallback calls", fallbackCalls)
	}
	if b.Meta.Partial {
		t.Errorf("all slices succeeded (1 via fallback), expected Partial=false")
	}
}

func TestScoutInFlightBudgetReservationCap(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")

	haiku, _ := ParseModelSpec("haiku")
	// Negative budget rejected.
	if _, err := Run(context.Background(), RunConfig{
		RepoRoot:  root,
		Models:    []ModelSpec{haiku},
		BudgetUSD: -1,
		NoDedup:   true,
	}, Manifest{Slices: []Slice{{ID: "s1", Question: "q1"}}}, funcRunner{fn: func(context.Context, WorkerRequest) (WorkerResponse, error) {
		return WorkerResponse{}, nil
	}}, nil); err == nil {
		t.Fatalf("expected negative BudgetUSD to be rejected")
	}

	const n = 6
	var arrived int32
	allArrived := make(chan struct{})
	var mu sync.Mutex
	var caps []float64

	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		mu.Lock()
		caps = append(caps, req.MaxBudgetUSD)
		mu.Unlock()
		if atomic.AddInt32(&arrived, 1) == n {
			close(allArrived)
		}
		select {
		case <-allArrived:
		case <-time.After(2 * time.Second):
		}
		payload := `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func CheckAccessControl(role string) bool"}],"claims":[],"leads":[],"not_checked":[]}`
		return WorkerResponse{Structured: json.RawMessage(payload), Usage: TokenUsage{CostUSD: 0.02}}, nil
	}}

	slices := make([]Slice, n)
	for i := 0; i < n; i++ {
		slices[i] = Slice{ID: fmt.Sprintf("s%d", i+1), Question: "check"}
	}
	_, err := Run(context.Background(), RunConfig{
		RepoRoot:  root,
		Models:    []ModelSpec{haiku},
		BudgetUSD: 2.00,
		NoDedup:   true,
	}, Manifest{Slices: slices}, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != n {
		t.Fatalf("expected %d concurrent captures, got %d", n, len(caps))
	}
	sum := 0.0
	for i, c := range caps {
		if c <= 0 || c >= 2.00 {
			t.Errorf("worker[%d] got invalid MaxBudgetUSD=%f (must be in (0, 2.00))", i, c)
		}
		sum += c
	}
	if sum > 2.00+1e-6 {
		t.Errorf("sum of simultaneous in-flight MaxBudgetUSD caps = %f, exceeds BudgetUSD 2.00 (caps=%v)", sum, caps)
	}
}

func TestScoutValidateOutputsStrictAndCleanWithClaims(t *testing.T) {
	// 1. ValidateLeafOutput rejects CLEAN with non-empty claims.
	cleanWithClaims := []byte(`{
		"verdict":"CLEAN",
		"summary":"no bugs",
		"checked":[{"path":"a.go","start_line":1,"end_line":1,"quote":"func SomethingImportant() {}"}],
		"claims":[{"statement":"actually a bug","severity":"low","scenario":null,"evidence":[]}],
		"leads":[],
		"not_checked":[]
	}`)
	if _, err := ValidateLeafOutput(cleanWithClaims); err == nil {
		t.Errorf("expected ValidateLeafOutput to reject CLEAN with non-empty claims")
	}

	// 2. Reject null and empty required strings in ValidateLeafOutput.
	for name, bad := range map[string]string{
		"top-null":       `null`,
		"summary-null":   `{"verdict":"CLEAN","summary":null,"checked":[],"claims":[],"leads":[],"not_checked":[]}`,
		"summary-empty":  `{"verdict":"CLEAN","summary":"   ","checked":[],"claims":[],"leads":[],"not_checked":[]}`,
		"verdict-null":   `{"verdict":null,"summary":"ok","checked":[],"claims":[],"leads":[],"not_checked":[]}`,
		"lead-null-elem": `{"verdict":"CLEAN","summary":"ok","checked":[],"claims":[],"leads":[null],"not_checked":[]}`,
		"ev-path-null":   `{"verdict":"CLEAN","summary":"ok","checked":[{"path":null,"start_line":1,"end_line":1,"quote":"q"}],"claims":[],"leads":[],"not_checked":[]}`,
		"ev-path-empty":  `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"  ","start_line":1,"end_line":1,"quote":"q"}],"claims":[],"leads":[],"not_checked":[]}`,
		"ev-line-null":   `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"a.go","start_line":null,"end_line":1,"quote":"q"}],"claims":[],"leads":[],"not_checked":[]}`,
		"ev-quote-null":  `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"a.go","start_line":1,"end_line":1,"quote":null}],"claims":[],"leads":[],"not_checked":[]}`,
		"stmt-null":      `{"verdict":"FINDING","summary":"ok","checked":[],"claims":[{"statement":null,"severity":null,"scenario":null,"evidence":[]}],"leads":[],"not_checked":[]}`,
		"stmt-empty":     `{"verdict":"FINDING","summary":"ok","checked":[],"claims":[{"statement":"  ","severity":null,"scenario":null,"evidence":[]}],"leads":[],"not_checked":[]}`,
	} {
		if _, err := ValidateLeafOutput([]byte(bad)); err == nil {
			t.Errorf("ValidateLeafOutput(%s) expected error, got nil", name)
		}
	}

	// 3. Reject null and empty required strings in ValidateVerifyOutput.
	for name, bad := range map[string]string{
		"top-null":     `null`,
		"verdict-null": `{"verdict":null,"reason":"because","evidence":[]}`,
		"reason-null":  `{"verdict":"CONFIRMED","reason":null,"evidence":[]}`,
		"reason-empty": `{"verdict":"CONFIRMED","reason":" \t ","evidence":[]}`,
		"ev-path-null": `{"verdict":"CONFIRMED","reason":"ok","evidence":[{"path":null,"start_line":1,"end_line":1,"quote":"q"}]}`,
	} {
		if _, err := ValidateVerifyOutput([]byte(bad)); err == nil {
			t.Errorf("ValidateVerifyOutput(%s) expected error, got nil", name)
		}
	}

	// 4. Reject null and empty required strings in ValidateDedupOutput.
	for name, bad := range map[string]string{
		"top-null":      `null`,
		"title-null":    `{"groups":[{"title":null,"claim_ids":["C1"],"scenario":"s","note":null}]}`,
		"title-empty":   `{"groups":[{"title":"  ","claim_ids":["C1"],"scenario":"s","note":null}]}`,
		"scenario-null": `{"groups":[{"title":"t","claim_ids":["C1"],"scenario":null,"note":null}]}`,
		"claim-id-null": `{"groups":[{"title":"t","claim_ids":[null],"scenario":"s","note":null}]}`,
	} {
		if _, err := ValidateDedupOutput([]byte(bad)); err == nil {
			t.Errorf("ValidateDedupOutput(%s) expected error, got nil", name)
		}
	}

	// 5. Run triggers 1 bounded repair retry when leaf returns CLEAN with non-empty claims.
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package a\nfunc CheckInvariantAlways(v int) bool { return v > 0 }\n")
	calls := 0
	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		calls++
		if calls == 1 {
			return WorkerResponse{Structured: cleanWithClaims}, nil
		}
		fixed := `{"verdict":"FINDING","summary":"fixed verdict","checked":[{"path":"a.go","start_line":2,"end_line":2,"quote":"func CheckInvariantAlways(v int) bool"}],"claims":[{"statement":"off by one","severity":"low","scenario":null,"evidence":[{"path":"a.go","start_line":2,"end_line":2,"quote":"func CheckInvariantAlways(v int) bool"}]}],"leads":[],"not_checked":[]}`
		return WorkerResponse{Structured: json.RawMessage(fixed)}, nil
	}}
	haiku, _ := ParseModelSpec("haiku")
	b, err := Run(context.Background(), RunConfig{RepoRoot: root, Models: []ModelSpec{haiku}, NoDedup: true}, Manifest{
		Slices: []Slice{{ID: "s1", Question: "q"}},
	}, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || !b.Slices[0].Repaired || b.Slices[0].EffectiveVerdict != VerdictFinding {
		t.Errorf("expected CLEAN+claims to trigger repair: calls=%d slice=%+v", calls, b.Slices[0])
	}
}

func TestScoutVerifyFamilyFailureConfirmedDowngradeAndReportFormatting(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "raw.go", "package raw\nconst BacktickSample = `hello_world_raw_string`\nfunc SecondCheck(x int) bool { return x != 42 }\n")

	haiku, _ := ParseModelSpec("claude/haiku")
	haiku55, _ := ParseModelSpec("claude/claude-haiku-5-5")
	deepseek, _ := ParseModelSpec("deepseek")

	var mu sync.Mutex
	verifyModels := map[string]string{}

	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if req.Stage == "leaf" {
			out := LeafOutput{
				Verdict: VerdictFinding,
				Summary: "found 3 claims",
				Checked: []CheckedItem{{Path: "raw.go", StartLine: 2, EndLine: 2, Quote: "const BacktickSample = `hello_world_raw_string`"}},
				Claims: []LeafClaim{
					{
						Statement: "Claim 1: verifier times out",
						Severity:  strPtr("high"),
						Evidence:  []Evidence{{Path: "raw.go", StartLine: 2, EndLine: 2, Quote: "const BacktickSample = `hello_world_raw_string`"}},
					},
					{
						Statement: "Claim 2: verifier confirms without verified evidence",
						Severity:  strPtr("medium"),
						Evidence:  []Evidence{{Path: "raw.go", StartLine: 3, EndLine: 3, Quote: "func SecondCheck(x int) bool { return x != 42 }"}},
					},
				},
				Leads:      []string{},
				NotChecked: []string{},
			}
			raw, _ := json.Marshal(out)
			return WorkerResponse{Structured: raw, Usage: TokenUsage{Input: 100, Output: 50, Unpriced: true}}, nil
		}
		if req.Stage == "verify" {
			mu.Lock()
			verifyModels[req.SliceID] = req.Model.Canonical()
			mu.Unlock()
			if req.SliceID == "C1" {
				return WorkerResponse{ErrorKind: StatusTimeout}, context.DeadlineExceeded
			}
			// C2: CONFIRMED with empty evidence -> MUST downgrade to INCONCLUSIVE!
			raw, _ := json.Marshal(VerifyOutput{
				Verdict:  VerifyConfirmed,
				Reason:   "looks true without quotes",
				Evidence: []Evidence{},
			})
			return WorkerResponse{Structured: raw}, nil
		}
		return WorkerResponse{}, fmt.Errorf("unexpected %s", req.Stage)
	}}

	b, err := Run(context.Background(), RunConfig{
		RepoRoot: root,
		// Two Claude models first, then DeepSeek: pickVerifyModel MUST skip haiku55 (same family "claude") and pick deepseek!
		Models:  []ModelSpec{haiku, haiku55, deepseek},
		Verify:  true,
		NoDedup: true,
	}, Manifest{
		Slices: []Slice{{ID: "s1", Question: "q1", Models: []string{"claude/haiku"}}},
	}, runner, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Verify cross-family selection skipped claude/claude-haiku-5-5 and chose deepseek.
	if got := verifyModels["C1"]; got != deepseek.Canonical() {
		t.Errorf("pickVerifyModel chose %q, want different family %q (not second claude model)", got, deepseek.Canonical())
	}

	byID := map[string]ClaimRecord{}
	for _, cl := range b.Claims {
		byID[cl.ID] = cl
	}
	// C1: verifier timed out -> EffectiveVerdict=INCONCLUSIVE, flag=verify_failed_timeout.
	if byID["C1"].Verify == nil || byID["C1"].Verify.EffectiveVerdict != VerifyInconclusive || byID["C1"].Verify.Status != StatusTimeout {
		t.Fatalf("C1 failed verifier not marked inconclusive: %+v", byID["C1"].Verify)
	}
	if !strings.Contains(strings.Join(byID["C1"].Verify.Flags, ","), "verify_failed_timeout") {
		t.Errorf("C1 missing verify_failed_timeout flag: %v", byID["C1"].Verify.Flags)
	}
	// C2: CONFIRMED without verified evidence -> downgraded to INCONCLUSIVE.
	if byID["C2"].Verify == nil || byID["C2"].Verify.EffectiveVerdict != VerifyInconclusive {
		t.Fatalf("C2 CONFIRMED without evidence should downgrade to INCONCLUSIVE: %+v", byID["C2"].Verify)
	}
	if !strings.Contains(strings.Join(byID["C2"].Verify.Flags, ","), "confirmed_without_verified_evidence") {
		t.Errorf("C2 missing confirmed_without_verified_evidence flag: %v", byID["C2"].Verify.Flags)
	}

	md := RenderMarkdown(b)
	if !strings.Contains(md, "LLM Verify: 0 confirmed, 0 contested, 1 inconclusive, 1 failed") {
		t.Errorf("report header missing failed verify count:\n%s", md)
	}
	if !strings.Contains(md, "[VERIFY FAILED: timeout]") {
		t.Errorf("report missing [VERIFY FAILED: timeout] badge:\n%s", md)
	}
	if !strings.Contains(md, "+ unpriced tokens") {
		t.Errorf("report missing + unpriced tokens annotation:\n%s", md)
	}
	// Quote with backticks rendered as multi-backtick Markdown code span: ``const BacktickSample = `hello_world_raw_string` ``
	if !strings.Contains(md, "`` const BacktickSample = `hello_world_raw_string` ``") && !strings.Contains(md, "``const BacktickSample = `hello_world_raw_string` ``") {
		// Note: quote ends with backtick, so mdCodeSpan adds spaces around it!
		t.Errorf("backtick quote did not render with double-backtick fenced span:\n%s", md)
	}

	// Same-model verify badge check vs cross-model verify badge check.
	sameModelBundle := &Bundle{
		Meta: BundleMeta{ID: "same-1", RepoSlug: "org/repo"},
		Claims: []ClaimRecord{
			{
				ID:               "C1",
				SliceID:          "s1",
				SliceVerdict:     VerdictFinding,
				Model:            "claude/haiku",
				Statement:        "same model claim",
				Severity:         "high",
				EvidenceVerified: true,
				Checks:           []QuoteCheck{{Evidence: Evidence{Path: "a.go", Quote: "`leading_and_trailing`"}, Status: QuoteVerified, MatchedStart: 1, MatchedEnd: 1, DiffScope: DiffInHunk}},
				Verify:           &VerifyResult{ClaimID: "C1", Model: "claude/haiku", Status: StatusOK, EffectiveVerdict: VerifyConfirmed, Reason: "checked"},
			},
			{
				ID:               "C2",
				SliceID:          "s1",
				SliceVerdict:     VerdictFinding,
				Model:            "claude/haiku",
				Statement:        "cross model claim",
				Severity:         "high",
				EvidenceVerified: true,
				Checks:           []QuoteCheck{{Evidence: Evidence{Path: "a.go", Quote: "plain_code_quote_here"}, Status: QuoteVerified, MatchedStart: 2, MatchedEnd: 2, DiffScope: DiffInHunk}},
				Verify:           &VerifyResult{ClaimID: "C2", Model: "opencode/opencode/deepseek-v4.1-flash-free", Status: StatusOK, EffectiveVerdict: VerifyConfirmed, Reason: "checked"},
			},
		},
	}
	sameMD := RenderMarkdown(sameModelBundle)
	if !strings.Contains(sameMD, "[CONFIRMED, same-model]") {
		t.Errorf("expected [CONFIRMED, same-model] badge:\n%s", sameMD)
	}
	if !strings.Contains(sameMD, "**[HIGH] C2: cross model claim** [CONFIRMED]") {
		t.Errorf("expected cross-model [CONFIRMED] badge without same-model:\n%s", sameMD)
	}
	if !strings.Contains(sameMD, "`` `leading_and_trailing` ``") {
		t.Errorf("expected padded multi-backtick code span for leading/trailing backticks:\n%s", sameMD)
	}
}

func TestScoutPromptsAndUTF8RepairTruncation(t *testing.T) {
	leaf := BuildLeafPrompt("find bugs", Slice{
		ID:       "s1",
		Kind:     "verify-claims",
		Question: "Check auth",
		Paths:    []string{"auth.go"},
		Context:  "extra ctx",
	})
	if !strings.Contains(leaf, "verify-claims") || !strings.Contains(leaf, "auth.go") || !strings.Contains(leaf, "extra ctx") {
		t.Errorf("BuildLeafPrompt missing expected parts: %s", leaf)
	}

	verify := BuildVerifyPrompt(ClaimRecord{
		ID:        "C1",
		Model:     "claude/haiku",
		Statement: "missing nil check",
		Scenario:  "nil input",
		Checks:    []QuoteCheck{{Evidence: Evidence{Path: "a.go", Quote: "return ptr.Value"}, Status: QuoteVerified, MatchedStart: 5, MatchedEnd: 5}},
	})
	if strings.Contains(verify, "claude/haiku") || !strings.Contains(verify, "missing nil check") || !strings.Contains(verify, "a.go:5-5") {
		t.Errorf("BuildVerifyPrompt unexpected output: %s", verify)
	}

	dedup := BuildDedupPrompt([]ClaimRecord{{
		ID:        "C1",
		Severity:  "high",
		Statement: "race condition",
		Scenario:  "parallel writes",
		Checks:    []QuoteCheck{{Evidence: Evidence{Path: "b.go", Quote: "m[k] = v"}, Status: QuoteVerified, MatchedStart: 10, MatchedEnd: 10}},
	}})
	if !strings.Contains(dedup, "C1 [high]: race condition") || !strings.Contains(dedup, "b.go:10-10") {
		t.Errorf("BuildDedupPrompt unexpected output: %s", dedup)
	}

	// BuildRepairPrompt with long multi-byte UTF-8 input must truncate on valid rune boundaries.
	multiRaw := strings.Repeat("🚀日本語", 600)     // > 1500 runes, multi-byte UTF-8
	multiPrompt := strings.Repeat("αβγδε", 600) // > 2000 runes, multi-byte UTF-8
	repair := BuildRepairPrompt(multiPrompt, multiRaw, "bad json", LeafSchemaJSON)
	if !utf8.ValidString(repair) {
		t.Fatalf("BuildRepairPrompt produced invalid UTF-8 after truncation")
	}
	if !strings.Contains(repair, "...[truncated]") {
		t.Errorf("BuildRepairPrompt did not truncate long inputs")
	}
}

func TestScoutStage4DedupTimeoutFallbackAndQueuedBudget(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "svc.go", "package svc\nfunc ProcessOrder(id string) error { return doCharge(id) }\nfunc RefundOrder(id string) error { return doRefund(id) }\n")
	haiku, _ := ParseModelSpec("haiku")
	deepseek, _ := ParseModelSpec("deepseek")

	makeFinding := func(stmt, quote string, line int) json.RawMessage {
		raw, _ := json.Marshal(LeafOutput{
			Verdict: VerdictFinding,
			Summary: "found defect",
			Checked: []CheckedItem{{Path: "svc.go", StartLine: line, EndLine: line, Quote: quote}},
			Claims: []LeafClaim{{
				Statement: stmt,
				Severity:  strPtr("high"),
				Scenario:  strPtr("caller passes empty id"),
				Evidence:  []Evidence{{Path: "svc.go", StartLine: line, EndLine: line, Quote: quote}},
			}},
			Leads:      []string{},
			NotChecked: []string{},
		})
		return raw
	}

	// 1. Explicit Dedup: true.
	var dedupCalls int32
	runnerExplicit := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if req.Stage == "dedup" {
			atomic.AddInt32(&dedupCalls, 1)
			raw, _ := json.Marshal(DedupOutput{Groups: []DedupGroup{{
				Title:    "Unvalidated order ID",
				ClaimIDs: []string{"C1"},
				Scenario: "empty id",
			}}})
			return WorkerResponse{Structured: raw}, nil
		}
		return WorkerResponse{Structured: makeFinding("missing id check", "func ProcessOrder(id string) error { return doCharge(id) }", 2)}, nil
	}}
	bExp, err := Run(context.Background(), RunConfig{RepoRoot: root, Models: []ModelSpec{haiku}, Dedup: true}, Manifest{
		Slices: []Slice{{ID: "s1", Question: "q1"}},
	}, runnerExplicit, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dedupCalls != 1 || len(bExp.DedupGroups) != 1 || bExp.DedupError != "" {
		t.Fatalf("explicit dedup failed: calls=%d groups=%+v err=%q", dedupCalls, bExp.DedupGroups, bExp.DedupError)
	}

	// 2. Auto-threshold dedup (DedupThreshold=1, 2 surviving claims -> triggers dedup automatically).
	var autoDedupCalls int32
	runnerAuto := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if req.Stage == "dedup" {
			atomic.AddInt32(&autoDedupCalls, 1)
			raw, _ := json.Marshal(DedupOutput{Groups: []DedupGroup{{
				Title:    "Order ID checks missing",
				ClaimIDs: []string{"C1", "C2"},
				Scenario: "empty id",
			}}})
			return WorkerResponse{Structured: raw}, nil
		}
		if req.SliceID == "s1" {
			return WorkerResponse{Structured: makeFinding("ProcessOrder skips validation", "func ProcessOrder(id string) error { return doCharge(id) }", 2)}, nil
		}
		return WorkerResponse{Structured: makeFinding("RefundOrder skips validation", "func RefundOrder(id string) error { return doRefund(id) }", 3)}, nil
	}}
	bAuto, err := Run(context.Background(), RunConfig{RepoRoot: root, Models: []ModelSpec{haiku}, DedupThreshold: 1}, Manifest{
		Slices: []Slice{{ID: "s1", Question: "q1"}, {ID: "s2", Question: "q2"}},
	}, runnerAuto, nil)
	if err != nil {
		t.Fatal(err)
	}
	if autoDedupCalls != 1 || len(bAuto.DedupGroups) != 1 || len(bAuto.DedupGroups[0].ClaimIDs) != 2 {
		t.Fatalf("auto-threshold dedup failed: calls=%d groups=%+v", autoDedupCalls, bAuto.DedupGroups)
	}

	// 3. Dedup error fallback -> DedupError populated and report shows ungrouped findings + failure note.
	runnerDedupErr := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if req.Stage == "dedup" {
			return WorkerResponse{}, errors.New("dedup backend unavailable")
		}
		return WorkerResponse{Structured: makeFinding("ProcessOrder skips validation", "func ProcessOrder(id string) error { return doCharge(id) }", 2)}, nil
	}}
	bDedupErr, err := Run(context.Background(), RunConfig{RepoRoot: root, Models: []ModelSpec{haiku}, Dedup: true}, Manifest{
		Slices: []Slice{{ID: "s1", Question: "q1"}},
	}, runnerDedupErr, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bDedupErr.DedupError == "" || len(bDedupErr.DedupGroups) != 0 {
		t.Fatalf("expected DedupError fallback, got err=%q groups=%+v", bDedupErr.DedupError, bDedupErr.DedupGroups)
	}
	mdDedupErr := RenderMarkdown(bDedupErr)
	if !strings.Contains(mdDedupErr, "ProcessOrder skips validation") || !strings.Contains(mdDedupErr, "Dedup pass failed") {
		t.Errorf("dedup error report missing ungrouped finding or error note:\n%s", mdDedupErr)
	}

	// 4. Slice timeout -> StatusTimeout and Partial=true.
	runnerTimeout := funcRunner{fn: func(ctx context.Context, _ WorkerRequest) (WorkerResponse, error) {
		<-ctx.Done()
		return WorkerResponse{ErrorKind: StatusTimeout}, ctx.Err()
	}}
	bTO, err := Run(context.Background(), RunConfig{
		RepoRoot:     root,
		Models:       []ModelSpec{haiku},
		SliceTimeout: 40 * time.Millisecond,
		BatchTimeout: 2 * time.Second,
		NoDedup:      true,
	}, Manifest{Slices: []Slice{{ID: "s-timeout", Question: "hang"}}}, runnerTimeout, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bTO.Slices[0].Status != StatusTimeout || !bTO.Meta.Partial {
		t.Errorf("expected StatusTimeout + Partial=true, got slice=%+v partial=%v", bTO.Slices[0], bTO.Meta.Partial)
	}

	// 5. Fallback also rate-limited -> StatusRateLimited, FallbackFrom set, Partial=true.
	runnerBothRL := funcRunner{fn: func(_ context.Context, _ WorkerRequest) (WorkerResponse, error) {
		return WorkerResponse{RateLimited: true, PlanLimit: true, ErrorKind: StatusRateLimited}, errors.New("quota exceeded")
	}}
	bBothRL, err := Run(context.Background(), RunConfig{
		RepoRoot: root,
		Models:   []ModelSpec{haiku},
		Fallback: &deepseek,
		NoDedup:  true,
	}, Manifest{Slices: []Slice{{ID: "s-rl", Question: "q"}}}, runnerBothRL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bBothRL.Slices[0].Status != StatusRateLimited || bBothRL.Slices[0].FallbackFrom != haiku.Canonical() || !bBothRL.Meta.Partial {
		t.Errorf("expected fallback-also-rate-limited result, got slice=%+v partial=%v", bBothRL.Slices[0], bBothRL.Meta.Partial)
	}

	// 6. Queued budget re-check: Parallel=1, 2 slices start concurrently; slice 1 holds semaphore and spends full budget;
	// slice 2 is queued on semaphore, acquires it after slice 1 finishes, re-checks budget, and skips without invoking runner.
	var queuedInvocations int32
	startedFirst := make(chan struct{})
	runnerQueued := funcRunner{fn: func(_ context.Context, _ WorkerRequest) (WorkerResponse, error) {
		if atomic.AddInt32(&queuedInvocations, 1) == 1 {
			close(startedFirst)
			time.Sleep(40 * time.Millisecond)
		}
		payload := `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"svc.go","start_line":2,"end_line":2,"quote":"func ProcessOrder(id string) error { return doCharge(id) }"}],"claims":[],"leads":[],"not_checked":[]}`
		return WorkerResponse{Structured: json.RawMessage(payload), Usage: TokenUsage{CostUSD: 0.20}}, nil
	}}
	bQueued, err := Run(context.Background(), RunConfig{
		RepoRoot:  root,
		Models:    []ModelSpec{haiku},
		Parallel:  1,
		BudgetUSD: 0.10,
		NoDedup:   true,
	}, Manifest{Slices: []Slice{{ID: "q1", Question: "1"}, {ID: "q2", Question: "2"}}}, runnerQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	if queuedInvocations != 1 {
		t.Errorf("queued second slice should have skipped after re-checking budget: invocations=%d", queuedInvocations)
	}
	skipped := 0
	for _, sr := range bQueued.Slices {
		if sr.Status == StatusBudgetSkipped {
			skipped++
		}
	}
	if skipped != 1 || !bQueued.Meta.Partial {
		t.Errorf("expected 1 budget_skipped + Partial=true, got slices=%+v partial=%v", bQueued.Slices, bQueued.Meta.Partial)
	}
}

func TestScoutRateLimitWithNilErrorHasMessage(t *testing.T) {
	runner := funcRunner{fn: func(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
		return WorkerResponse{RateLimited: true, ErrorKind: StatusRateLimited}, nil
	}}
	m := ModelSpec{CLI: "claude", Model: "haiku"}
	cfg := RunConfig{Parallel: 1, SliceTimeout: time.Second, BudgetUSD: 1}
	sr := runLeafTask(context.Background(), newBatchState(cfg), cfg, "g", Slice{ID: "s1", Question: "q"}, m, runner)
	if sr.Status != StatusRateLimited || !strings.Contains(sr.Error, "rate or plan limit") {
		t.Errorf("rate-limited slice should carry a message, got status=%s error=%q", sr.Status, sr.Error)
	}
}

// A call that ran but reported no cost (it timed out, or its model has no
// price) is charged an estimate, not its reserved share (the whole remaining
// budget at Parallel=1); one that never launched a model is charged nothing.
// The bundle keeps the estimate apart from CostUSD and the report says so.
func TestScoutUnknownSpendIsChargedAnEstimate(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")
	payload := `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func CheckAccessControl(role string) bool"}],"claims":[],"leads":[],"not_checked":[]}`
	var calls int32
	runner := funcRunner{fn: func(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			return WorkerResponse{NotStarted: true}, errors.New("scout CLI \"claude\" (claude) not found on PATH")
		case 2:
			return WorkerResponse{ErrorKind: StatusTimeout}, context.DeadlineExceeded
		case 3:
			return WorkerResponse{Structured: json.RawMessage(payload), Usage: TokenUsage{Input: 10000, Output: 1000, Unpriced: true}}, nil
		}
		return WorkerResponse{Structured: json.RawMessage(payload), Usage: TokenUsage{CostUSD: 0.01}}, nil
	}}
	haiku, _ := ParseModelSpec("haiku")
	m := Manifest{Slices: []Slice{{ID: "s1", Question: "q"}, {ID: "s2", Question: "q"}, {ID: "s3", Question: "q"}, {ID: "s4", Question: "q"}}}
	b, err := Run(context.Background(), RunConfig{
		RepoRoot: root, Models: []ModelSpec{haiku}, Parallel: 1,
		SliceTimeout: 5 * time.Second, BatchTimeout: 20 * time.Second,
		BudgetUSD: 1.0, NoDedup: true,
	}, m, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, sr := range b.Slices {
		if sr.Status == StatusBudgetSkipped {
			t.Errorf("slice %s was budget_skipped though the estimates are far below $1: %+v", sr.SliceID, b.Slices)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Errorf("want 4 calls, got %d", got)
	}
	u := b.Meta.TotalUsage
	if !u.Unpriced || !u.Unmeasured {
		t.Errorf("bundle should record unpriced and unmeasured spend, got %+v", u)
	}
	// The timeout is charged the no-figure floor; the unpriced call its
	// tokens at the fallback rate; the not-started call nothing.
	floor := priceUnknownTokens(unknownToolReadTokens, unknownAnswerTokens, 0)
	tokens := priceUnknownTokens(10000, 1000, 0)
	if u.BudgetEstimateUSD < floor+tokens-1e-9 || u.BudgetEstimateUSD > 0.5 {
		t.Errorf("BudgetEstimateUSD = %f, want about %f (timeout) + %f (unpriced tokens)", u.BudgetEstimateUSD, floor, tokens)
	}
	if u.CostUSD < 0.01-1e-9 || u.CostUSD > 0.01+1e-9 {
		t.Errorf("CostUSD should hold only the reported $0.01, got %f", u.CostUSD)
	}
	if md := RenderMarkdown(b); !strings.Contains(md, "charged to --budget at an estimated $") {
		t.Errorf("report should say unknown spend was charged to --budget at an estimate:\n%s", md)
	}
}

// --budget must still stop a batch whose CLI reports no usage at all
// (opencode's plain-text finish) or whose model has no price.
func TestScoutBudgetBoundsUnmeasuredAndUnpricedRuns(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")
	payload := `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func CheckAccessControl(role string) bool"}],"claims":[],"leads":[],"not_checked":[]}`
	for name, usage := range map[string]TokenUsage{
		"unmeasured": {Unmeasured: true},
		"unpriced":   {Input: 50000, Output: 5000, Unpriced: true},
	} {
		t.Run(name, func(t *testing.T) {
			var calls int32
			runner := funcRunner{fn: func(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
				atomic.AddInt32(&calls, 1)
				return WorkerResponse{Structured: json.RawMessage(payload), Usage: usage}, nil
			}}
			haiku, _ := ParseModelSpec("haiku")
			var m Manifest
			for i := range 50 {
				m.Slices = append(m.Slices, Slice{ID: fmt.Sprintf("s%d", i), Question: "q"})
			}
			b, err := Run(context.Background(), RunConfig{
				RepoRoot: root, Models: []ModelSpec{haiku}, Parallel: 1,
				SliceTimeout: 5 * time.Second, BatchTimeout: 20 * time.Second,
				BudgetUSD: 0.01, NoDedup: true,
			}, m, runner, nil)
			if err != nil {
				t.Fatal(err)
			}
			skipped := 0
			for _, sr := range b.Slices {
				if sr.Status == StatusBudgetSkipped {
					skipped++
				}
			}
			if got := atomic.LoadInt32(&calls); got != 1 || skipped != 49 || !b.Meta.Partial {
				t.Errorf("a $0.01 budget should stop after the first estimated call: calls=%d budget_skipped=%d partial=%v", got, skipped, b.Meta.Partial)
			}
		})
	}
}

// A call with no figure is charged at least the batch's mean measured call.
func TestScoutUnknownSpendEstimateUsesMeasuredMean(t *testing.T) {
	bs := newBatchState(RunConfig{Parallel: 1, BudgetUSD: 10})
	floor := bs.unknownSpendEstimate(spendUnknown, TokenUsage{Unmeasured: true}, "")
	if want := priceUnknownTokens(unknownToolReadTokens, unknownAnswerTokens, 0); floor != want {
		t.Errorf("no measured calls: estimate %f, want the floor %f", floor, want)
	}
	share, _, err := bs.reserveBudget(context.Background(), "claude")
	if err != nil {
		t.Fatal(err)
	}
	bs.reconcileBudget("claude", share, 0.9, true)
	if got := bs.unknownSpendEstimate(spendUnknown, TokenUsage{Unmeasured: true}, ""); got != 0.9 {
		t.Errorf("after a measured $0.90 call: estimate %f, want 0.9", got)
	}
	if got := bs.unknownSpendEstimate(spendUnpricedTokens, TokenUsage{Input: 1000, Unpriced: true}, ""); got != priceUnknownTokens(1000, 0, 0) {
		t.Errorf("unpriced tokens should be priced at the fallback rate, got %f", got)
	}
}

// CheckRunConfig is what a dry run shares with Run, so it must refuse a
// premium fallback, verify or dedup model however the spec was built.
func TestScoutCheckRunConfigRejectsPremiumSideModels(t *testing.T) {
	m := Manifest{Goal: "g", Slices: []Slice{{ID: "s1", Question: "q"}}}
	premium := ModelSpec{CLI: "claude", Model: "claude-opus-4", Raw: "claude/opus"}
	base := RunConfig{Models: []ModelSpec{{CLI: "claude", Model: "haiku", Raw: "haiku"}}}
	if err := CheckRunConfig(base, &m); err != nil {
		t.Fatalf("cheap config refused: %v", err)
	}
	for name, cfg := range map[string]RunConfig{
		"fallback": {Models: base.Models, Fallback: &premium},
		"verify":   {Models: base.Models, VerifyModel: &premium},
		"dedup":    {Models: base.Models, DedupModel: &premium},
		"budget":   {Models: base.Models, BudgetUSD: -1},
	} {
		if err := CheckRunConfig(cfg, &m); err == nil {
			t.Errorf("%s: CheckRunConfig accepted it", name)
		}
	}
}

// A rate or plan limit that refused a call before it reported any usage
// spent nothing, however its worker labeled the missing figure (the CLI
// driver marks a finish with no tokens Unmeasured): it is charged nothing,
// and the bundle doesn't claim unreported spend for it (4482.1). A limited
// call that did report tokens spent them, priced or not, and is charged.
func TestScoutLimitedCallsAreChargedOnlyWhatTheyReported(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")
	haiku, _ := ParseModelSpec("haiku")
	for name, tc := range map[string]struct {
		resp       WorkerResponse
		wantCharge bool
	}{
		"rate-limited, unmeasured": {WorkerResponse{RateLimited: true, ErrorKind: StatusRateLimited, Usage: TokenUsage{Unmeasured: true}}, false},
		"plan-limited, unmeasured": {WorkerResponse{RateLimited: true, PlanLimit: true, ErrorKind: StatusRateLimited, Usage: TokenUsage{Unmeasured: true}}, false},
		"rate-limited, no usage":   {WorkerResponse{RateLimited: true, ErrorKind: StatusRateLimited}, false},
		"rate-limited, unpriced":   {WorkerResponse{RateLimited: true, ErrorKind: StatusRateLimited, Usage: TokenUsage{Input: 50000, Output: 5000, Unpriced: true}}, true},
		"rate-limited, priced":     {WorkerResponse{RateLimited: true, ErrorKind: StatusRateLimited, Usage: TokenUsage{CostUSD: 0.02}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			var calls int32
			runner := funcRunner{fn: func(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
				atomic.AddInt32(&calls, 1)
				return tc.resp, errors.New("429 Too Many Requests")
			}}
			m := Manifest{Slices: []Slice{{ID: "s1", Question: "q"}, {ID: "s2", Question: "q"}}}
			b, err := Run(context.Background(), RunConfig{
				RepoRoot: root, Models: []ModelSpec{haiku}, Parallel: 1,
				SliceTimeout: 5 * time.Second, BatchTimeout: 20 * time.Second,
				BudgetUSD: 0.01, NoDedup: true,
			}, m, runner, nil)
			if err != nil {
				t.Fatal(err)
			}
			skipped := 0
			for _, sr := range b.Slices {
				if sr.Status == StatusBudgetSkipped {
					skipped++
				}
			}
			u := b.Meta.TotalUsage
			charged := u.CostUSD+u.BudgetEstimateUSD > 0
			if charged != tc.wantCharge {
				t.Errorf("charged=%v, want %v: %+v", charged, tc.wantCharge, u)
			}
			if !tc.wantCharge && (skipped != 0 || u.Unmeasured || u.Unpriced) {
				t.Errorf("a refused call that reported nothing must not use budget or be reported as unmeasured spend: budget_skipped=%d usage=%+v", skipped, u)
			}
			if tc.wantCharge && skipped != 1 {
				t.Errorf("a limited call that reported spend over a $0.01 budget should stop the batch: budget_skipped=%d usage=%+v", skipped, u)
			}
		})
	}
}

// classifySpend is the one rule for what a call is charged; every way a
// worker can end a call lands in exactly one kind.
func TestScoutClassifySpend(t *testing.T) {
	fail := errors.New("boom")
	for name, tc := range map[string]struct {
		r    WorkerResponse
		err  error
		want spendKind
	}{
		"priced":                 {WorkerResponse{Usage: TokenUsage{CostUSD: 0.01}}, nil, spendMeasured},
		"free model":             {WorkerResponse{Usage: TokenUsage{Input: 10}}, nil, spendMeasured},
		"unpriced":               {WorkerResponse{Usage: TokenUsage{Input: 10, Unpriced: true}}, nil, spendUnpricedTokens},
		"no usage reported":      {WorkerResponse{Usage: TokenUsage{Unmeasured: true}}, nil, spendUnknown},
		"timeout":                {WorkerResponse{ErrorKind: StatusTimeout}, context.DeadlineExceeded, spendUnknown},
		"failed after launch":    {WorkerResponse{}, fail, spendUnknown},
		"not started":            {WorkerResponse{NotStarted: true, Usage: TokenUsage{Unmeasured: true}}, fail, spendNothing},
		"limited, no figure":     {WorkerResponse{RateLimited: true, Usage: TokenUsage{Unmeasured: true}}, fail, spendNothing},
		"plan limit, nil err":    {WorkerResponse{PlanLimit: true}, nil, spendNothing},
		"limit kind, no figure":  {WorkerResponse{ErrorKind: StatusRateLimited, Usage: TokenUsage{Unmeasured: true}}, fail, spendNothing},
		"limited after priced":   {WorkerResponse{RateLimited: true, Usage: TokenUsage{CostUSD: 0.02}}, fail, spendMeasured},
		"limited after unpriced": {WorkerResponse{RateLimited: true, Usage: TokenUsage{Input: 10, Unpriced: true}}, fail, spendUnpricedTokens},
	} {
		if got := classifySpend(tc.r, tc.err); got != tc.want {
			t.Errorf("%s: classifySpend = %d, want %d", name, got, tc.want)
		}
	}
}

// A model that can't be set up (its CLI never launched, or refused the call as
// signed out, unkeyed or misconfigured) fails over to --fallback on another CLI
// like a plan limit does: the failing model is spent for the rest of the batch,
// and the failed call is charged nothing (WP-2722).
func TestScoutSetupFailureFailsOverToCrossProviderFallback(t *testing.T) {
	cases := []struct {
		name string
		fail func() (WorkerResponse, error)
	}{
		{"not started", func() (WorkerResponse, error) {
			return WorkerResponse{NotStarted: true}, errors.New(`scout CLI "claude" (claude) not found on PATH`)
		}},
		{"setup error", func() (WorkerResponse, error) {
			return WorkerResponse{ErrorKind: StatusSetupError}, errors.New("claude exited with error: exit status 1 (Not logged in · Please run /login)")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "app.go", "package app\nfunc CheckAccessControl(role string) bool { return role == \"admin\" }\n")
			payload := `{"verdict":"CLEAN","summary":"ok on fallback","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func CheckAccessControl(role string) bool"}],"claims":[],"leads":[],"not_checked":[]}`
			var primaryCalls, fallbackCalls int32
			runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
				if req.Model.CLI == "claude" {
					atomic.AddInt32(&primaryCalls, 1)
					return tc.fail()
				}
				atomic.AddInt32(&fallbackCalls, 1)
				return WorkerResponse{Structured: json.RawMessage(payload), Usage: TokenUsage{CostUSD: 0.01}}, nil
			}}
			haiku, _ := ParseModelSpec("haiku")
			free, _ := ParseModelSpec("opencode/openllms/free")
			m := Manifest{Slices: []Slice{{ID: "s1", Question: "q1"}, {ID: "s2", Question: "q2"}, {ID: "s3", Question: "q3"}}}
			b, err := Run(context.Background(), RunConfig{
				RepoRoot: root, Models: []ModelSpec{haiku}, Fallback: &free, Parallel: 1,
				SliceTimeout: 5 * time.Second, BatchTimeout: 20 * time.Second,
				BudgetUSD: 1.0, NoDedup: true,
			}, m, runner, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := atomic.LoadInt32(&primaryCalls); got != 1 {
				t.Errorf("the failing model should be tried once and then skipped, got %d calls", got)
			}
			if got := atomic.LoadInt32(&fallbackCalls); got != 3 {
				t.Errorf("fallback should serve all 3 slices, got %d calls", got)
			}
			for _, sr := range b.Slices {
				if sr.Status != StatusOK || sr.Model != free.Canonical() || sr.FallbackFrom != "claude/haiku" || sr.FallbackReason != StatusSetupError {
					t.Errorf("slice %s = status %q model %q fallback_from %q reason %q, want ok on %s from claude/haiku reason %q (err %q)",
						sr.SliceID, sr.Status, sr.Model, sr.FallbackFrom, sr.FallbackReason, free.Canonical(), StatusSetupError, sr.Error)
				}
			}
			md := RenderMarkdown(b)
			if !strings.Contains(md, "failed setup/auth") || strings.Contains(md, "hit rate/plan limit") {
				t.Errorf("report misattributed setup fallback:\n%s", md)
			}
			u := b.Meta.TotalUsage
			if u.CostUSD < 0.03-1e-9 || u.CostUSD > 0.03+1e-9 {
				t.Errorf("CostUSD = %f, want only the fallback's 3 x $0.01", u.CostUSD)
			}
			if u.BudgetEstimateUSD != 0 || u.Unmeasured || u.Unpriced {
				t.Errorf("the failed setup must not be charged an estimate or flag unknown spend, got %+v", u)
			}
		})
	}
}

// With no --fallback, a setup error is reported as one (not a generic error)
// and the model is not written off: the next slice still tries it.
func TestScoutSetupFailureWithoutFallbackIsReportedAndRetriedPerSlice(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc A() {}\n")
	var calls int32
	runner := funcRunner{fn: func(context.Context, WorkerRequest) (WorkerResponse, error) {
		atomic.AddInt32(&calls, 1)
		return WorkerResponse{ErrorKind: StatusSetupError}, errors.New("authentication required")
	}}
	haiku, _ := ParseModelSpec("haiku")
	m := Manifest{Slices: []Slice{{ID: "s1", Question: "q1"}, {ID: "s2", Question: "q2"}}}
	b, err := Run(context.Background(), RunConfig{
		RepoRoot: root, Models: []ModelSpec{haiku}, Parallel: 1,
		SliceTimeout: 5 * time.Second, BatchTimeout: 20 * time.Second, BudgetUSD: 1.0, NoDedup: true,
	}, m, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("without a fallback each slice should try the model, got %d calls", got)
	}
	for _, sr := range b.Slices {
		if sr.Status != StatusSetupError {
			t.Errorf("slice %s status = %q, want %q", sr.SliceID, sr.Status, StatusSetupError)
		}
	}
	if u := b.Meta.TotalUsage; u.BudgetEstimateUSD != 0 {
		t.Errorf("setup failures are charged nothing, got %+v", u)
	}
}

// When both primary and fallback fail setup, each is marked spent before
// releasing its provider semaphore so queued siblings never retry either
// broken CLI and never double-wrap the spent error message (WP-2868).
func TestScoutSetupFailureBothPrimaryAndFallbackTripCircuitBreaker(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "app.go", "package app\nfunc A() {}\n")
	var primaryCalls, fallbackCalls int32
	runner := funcRunner{fn: func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if req.Model.CLI == "claude" {
			atomic.AddInt32(&primaryCalls, 1)
			return WorkerResponse{NotStarted: true}, errors.New(`scout CLI "claude" (claude) not found on PATH`)
		}
		atomic.AddInt32(&fallbackCalls, 1)
		return WorkerResponse{ErrorKind: StatusSetupError}, errors.New("opencode exited with error: missing API key")
	}}
	haiku, _ := ParseModelSpec("haiku")
	free, _ := ParseModelSpec("opencode/openllms/free")
	m := Manifest{Slices: []Slice{
		{ID: "s1", Question: "q1"},
		{ID: "s2", Question: "q2"},
		{ID: "s3", Question: "q3"},
		{ID: "s4", Question: "q4"},
	}}
	b, err := Run(context.Background(), RunConfig{
		RepoRoot: root, Models: []ModelSpec{haiku}, Fallback: &free, Parallel: 1,
		SliceTimeout: 5 * time.Second, BatchTimeout: 20 * time.Second,
		BudgetUSD: 1.0, NoDedup: true,
	}, m, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&primaryCalls); got != 1 {
		t.Errorf("primary should be tried once and then skipped, got %d calls", got)
	}
	if got := atomic.LoadInt32(&fallbackCalls); got != 1 {
		t.Errorf("fallback should be tried once and then skipped, got %d calls", got)
	}
	for _, sr := range b.Slices {
		if sr.Status != StatusSetupError {
			t.Errorf("slice %s status = %q, want %q (err %q)", sr.SliceID, sr.Status, StatusSetupError, sr.Error)
		}
		if strings.Count(sr.Error, "could not start earlier in batch") > 1 {
			t.Errorf("slice %s error double-wrapped spent message: %q", sr.SliceID, sr.Error)
		}
	}
}
