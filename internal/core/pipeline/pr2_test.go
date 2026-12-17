package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/kernel/kerneltest"
)

func TestScanSecretsUnboundedAndCoversTestsAndDocs(t *testing.T) {
	// Build a diff containing 60 hygiene issues BEFORE 25 real secrets across
	// production code, *_test.go, and docs/*.md, in both --unified=0 and --unified=3 forms.
	var b strings.Builder
	b.WriteString("diff --git a/internal/app/foo.go b/internal/app/foo.go\n")
	b.WriteString("--- a/internal/app/foo.go\n+++ b/internal/app/foo.go\n")
	b.WriteString("@@ -1,2 +1,65 @@\n")
	b.WriteString(" package app\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, "+// TODO unlinked item %d\n", i)
	}
	b.WriteString("+const awsKey = \"AKIAIOSFODNN7REALKEY\"\n")                          // wp:allow-secret
	b.WriteString("+const ghPat = \"ghp_1234567890abcdef1234567890abcdef1234\"\n")       // wp:allow-secret
	b.WriteString("+const antKey = \"sk-ant-api03-abcdef1234567890ABCDEF1234567890\"\n") // wp:allow-secret
	b.WriteString(" func ok() {}\n")

	// Secrets inside a test file and a docs file must NOT be exempted.
	b.WriteString("diff --git a/internal/app/foo_test.go b/internal/app/foo_test.go\n")
	b.WriteString("--- a/internal/app/foo_test.go\n+++ b/internal/app/foo_test.go\n")
	b.WriteString("@@ -0,0 +1,4 @@\n")
	b.WriteString("+const stripeLive = \"sk_live_99aBcDeFgHiJkLmNoPqRsTuV\"\n")                      // wp:allow-secret
	b.WriteString("+const slackTok = \"xoxb-123456789012-123456789012-aBcDeFgHiJkLmNoPqRsTuVwX\"\n") // wp:allow-secret
	b.WriteString("+const dbURL = \"postgres://admin:S3cr3tP4ssw0rd@prod-db.internal:5432/app\"\n")  // wp:allow-secret
	b.WriteString("+const placeholder = \"ghp_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\"\n")

	b.WriteString("diff --git a/docs/setup.md b/docs/setup.md\n")
	b.WriteString("--- a/docs/setup.md\n+++ b/docs/setup.md\n")
	b.WriteString("@@ -0,0 +1,22 @@\n")
	for i := 0; i < 22; i++ {
		fmt.Fprintf(&b, "+export TOKEN_%d=\"glpat-AbCdEf1234567890xyZ%02d\"\n", i, i) // wp:allow-secret
	}

	findings := ScanSecrets(b.String())
	// Expect 3 (foo.go) + 3 (foo_test.go, placeholder ignored) + 22 (docs/setup.md) = 28 secrets!
	if len(findings) != 28 {
		t.Fatalf("got %d secret findings, want 28 (unbounded, no test/doc exemption): %+v", len(findings), findings)
	}
	for _, f := range findings {
		if strings.Contains(f.Message, "S3cr3tP4ssw0rd") || strings.Contains(f.Message, "AKIAIOSFODNN7REALKEY") { // wp:allow-secret
			t.Fatalf("secret finding leaked unredacted value: %q", f.Message)
		}
	}
}

func TestEvalDeterministicAllFiveChecksAndModes(t *testing.T) {
	cfg := SystemDefaults()
	workStart := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	t.Run("diff hygiene warns by default and never blocks in warn mode", func(t *testing.T) {
		diff := "diff --git a/internal/foo.go b/internal/foo.go\n" +
			"--- a/internal/foo.go\n+++ b/internal/foo.go\n" +
			"@@ -1,0 +1,3 @@\n" +
			"+//nolint\n" +
			"+// TODO fix later\n" +
			"+const client_secret = cfg.Secret\n"
		rep := EvalDeterministic(cfg, DeterministicInput{
			Numstat: "3\t0\tinternal/foo.go\n",
			Diff:    diff,
		})
		if rep.Blocked {
			t.Fatalf("warn-mode hygiene/normal identifier should not block: failures=%v", rep.Failures)
		}
		foundHygieneWarn := false
		for _, r := range rep.Results {
			if r.Check == "diff_hygiene" && r.Verdict == VerdictWarn && len(r.Findings) == 2 {
				foundHygieneWarn = true
			}
		}
		if !foundHygieneWarn {
			t.Fatalf("expected diff_hygiene warn with 2 findings, got: %+v", rep.Results)
		}
	})

	t.Run("ui_screenshots rejects old reporter image and accepts verification shot; honors custom ui_globs", func(t *testing.T) {
		c := SystemDefaults()
		c.Deterministic["ui_screenshots"] = DeterministicConfig{
			Mode:    ModeBlock,
			UIGlobs: []string{"templates/**/*.tmpl"},
		}
		// Old reporter mockup uploaded before work started does NOT pass.
		rep := EvalDeterministic(c, DeterministicInput{
			Numstat:        "5\t0\ttemplates/home.tmpl\n",
			HasLinkedIssue: true,
			IssueKey:       "WP-2069",
			WorkStartedAt:  workStart,
			Screenshots: []ScreenshotInfo{{
				ID: 1, Name: "bug.png", ContentType: "image/png", Review: false, Agent: "",
				CreatedAt: workStart.Add(-time.Hour),
			}},
		})
		if !rep.Blocked {
			t.Fatalf("expected ui_screenshots block when only pre-work reporter image exists; results=%+v", rep.Results)
		}
		// Review screenshot passes.
		rep2 := EvalDeterministic(c, DeterministicInput{
			Numstat:        "5\t0\ttemplates/home.tmpl\n",
			HasLinkedIssue: true,
			IssueKey:       "WP-2069",
			WorkStartedAt:  workStart,
			Screenshots: []ScreenshotInfo{{
				ID: 2, Name: "shot.png", ContentType: "image/png", Review: true, Agent: "claude",
				CreatedAt: workStart.Add(5 * time.Minute),
			}},
		})
		for _, r := range rep2.Results {
			if r.Check == "ui_screenshots" && r.Verdict != VerdictPass {
				t.Fatalf("expected ui_screenshots pass with review shot, got %+v", r)
			}
		}
	})

	t.Run("targeted_tests rejects empty, failed, and untargeted runs in block mode", func(t *testing.T) {
		c := SystemDefaults()
		c.Deterministic["targeted_tests"] = DeterministicConfig{Mode: ModeBlock}

		// Empty test outcome must NOT pass.
		repEmpty := EvalDeterministic(c, DeterministicInput{
			Numstat: "10\t0\tinternal/core/pipeline/foo.go\n",
			TestEvidence: &TestEvidenceSnapshot{
				Outcome:     "empty",
				HasRunOnSHA: true,
				Passed:      0,
			},
		})
		if !repEmpty.Blocked {
			t.Fatalf("empty test outcome must block in block mode; results=%+v", repEmpty.Results)
		}

		// Untargeted package must block.
		repWrongPkg := EvalDeterministic(c, DeterministicInput{
			Numstat: "10\t0\tinternal/core/pipeline/foo.go\n",
			TestEvidence: &TestEvidenceSnapshot{
				Outcome:     "pass",
				HasRunOnSHA: true,
				Passed:      5,
				Packages:    []string{"git.jmann.me/claude/waypoint/internal/api"},
			},
		})
		if !repWrongPkg.Blocked {
			t.Fatalf("untargeted test package must block; results=%+v", repWrongPkg.Results)
		}

		// Matching package passes.
		repOK := EvalDeterministic(c, DeterministicInput{
			Numstat: "10\t0\tinternal/core/pipeline/foo.go\n",
			TestEvidence: &TestEvidenceSnapshot{
				Outcome:     "pass",
				HasRunOnSHA: true,
				Passed:      5,
				Packages:    []string{"git.jmann.me/claude/waypoint/internal/core/pipeline"},
			},
		})
		if repOK.Blocked {
			t.Fatalf("targeted passing tests should not block: failures=%v", repOK.Failures)
		}
	})

	t.Run("test_coverage_delta detects IsNew from --- /dev/null", func(t *testing.T) {
		c := SystemDefaults()
		c.Deterministic["test_coverage_delta"] = DeterministicConfig{Mode: ModeBlock}
		diff := "diff --git a/internal/core/new_feature.go b/internal/core/new_feature.go\n" +
			"new file mode 100644\n--- /dev/null\n+++ b/internal/core/new_feature.go\n" +
			"@@ -0,0 +1,5 @@\n+package core\n+func NewFeature() int { return 42 }\n"
		rep := EvalDeterministic(c, DeterministicInput{
			Numstat: "5\t0\tinternal/core/new_feature.go\n",
			Diff:    diff,
		})
		if !rep.Blocked {
			t.Fatalf("expected test_coverage_delta block for new production file without tests; profile=%+v results=%+v", rep.Profile, rep.Results)
		}
	})
}

func TestDiffProfileAllEightDomainsAndTaxonomy(t *testing.T) {
	paths := []string{
		"internal/db/migrations/0232_foo.sql",
		"internal/api/auth_handler.go",
		"internal/core/forge_retry_client.go",
		"internal/core/worker_pool.go",
		"internal/core/runner_jobs.go",
		"web/src/pages/Settings.tsx",
		"Dockerfile",
		"internal/core/json_parser.go",
	}
	prof := ClassifyDiff(paths, "", "", nil)
	for _, d := range AllDomains {
		if !prof.HasDomain(d) {
			t.Errorf("expected domain %q to be detected from %v; got %v", d, paths, prof.Domains)
		}
	}
	checklist := BuildTestChecklist(prof)
	for _, want := range []string{
		"Domain: Data & persistence",
		"Domain: API & security",
		"Domain: Failure & resilience",
		"Domain: Concurrency",
		"Domain: Jobs & workflows",
		"Domain: Frontend UI",
		"Domain: Configuration & operations",
		"Domain: Parsers, codecs & data transforms",
		"Stronger techniques",
	} {
		if !strings.Contains(checklist, want) {
			t.Errorf("BuildTestChecklist missing section %q", want)
		}
	}

	docsProf := ClassifyDiff([]string{"docs/DEPLOY.md", "README.md"}, "", "", nil)
	if docsProf.DiffType != DiffDocsOnly {
		t.Fatalf("docs diff type = %q, want %q", docsProf.DiffType, DiffDocsOnly)
	}
	testsMeta, _ := CheckMetaByID("tests")
	if testsMeta.AppliesToDiff(docsProf.DiffType) {
		t.Fatalf("tests check should be gated off on docs_only diff")
	}
}

func TestAggregateFindingsDedupeConsensusRankAndCap(t *testing.T) {
	in := []AggregatedFinding{
		{Title: "Single medium bug", Path: "a.go", Line: 10, Severity: "medium", Problem: "single check medium issue in handler alpha", From: []string{"quality.1"}},
		{Title: "Race on shared map", Path: "b.go", Line: 42, Severity: "medium", Problem: "concurrent unsynchronized write to shared pipeline map causes data race", From: []string{"quality.2"}},
		{Title: "Unsynchronized map write", Path: "b.go", Line: 44, Severity: "high", Problem: "concurrent unsynchronized write to shared pipeline map causes race", From: []string{"concurrency.1"}},
		{Title: "Critical SQL injection", Path: "c.go", Line: 8, Severity: "critical", Problem: "user input concatenated directly into SQL query string", From: []string{"security.1"}},
		{Title: "Low nit", Path: "d.go", Line: 5, Severity: "low", Problem: "unused comment left behind in helper", From: []string{"leftovers.1"}},
	}
	kept, dropped := AggregateFindings(in, 3)
	if len(kept) != 3 || len(dropped) != 1 {
		t.Fatalf("got kept=%d dropped=%d, want 3 and 1 (2 merged into 1, 1 capped)", len(kept), len(dropped))
	}
	if kept[0].Severity != "critical" {
		t.Fatalf("first finding should be critical, got %+v", kept[0])
	}
	// Merged b.go finding must have max severity "high" and consensus=2 with both lead IDs!
	if kept[1].Path != "b.go" || kept[1].Severity != "high" || kept[1].Consensus != 2 || len(kept[1].From) != 2 {
		t.Fatalf("expected merged high-severity consensus=2 finding at b.go, got %+v", kept[1])
	}
	if dropped[0].Path != "d.go" {
		t.Fatalf("expected low-severity d.go finding to be capped, got %+v", dropped[0])
	}
}

func TestSparseOverrideValidationAndMergePR2Fields(t *testing.T) {
	modeBlock := ModeBlock
	maxRounds := 4
	maxFindings := 12
	judge := "opus"
	disableProbes := true

	projOv := ConfigOverride{
		Deterministic: map[string]DeterministicOverride{
			"targeted_tests": {Mode: &modeBlock},
		},
		Loop: &LoopPolicyOverride{
			MaxRounds:     &maxRounds,
			DisableProbes: &disableProbes,
		},
		Aggregator: &AggregatorOverride{
			MaxFindings: &maxFindings,
		},
		Checks: map[string]CheckOverride{
			"improve": {JudgeModel: &judge},
		},
	}
	if err := ValidateOverride(projOv); err != nil {
		t.Fatalf("valid override rejected: %v", err)
	}
	eff, prov := Merge(UserDefaults{}, projOv, ConfigOverride{})
	if eff.Deterministic["targeted_tests"].Mode != ModeBlock || prov.Deterministic["targeted_tests"] != SourceProject {
		t.Fatalf("deterministic merge mismatch: %+v %+v", eff.Deterministic["targeted_tests"], prov.Deterministic)
	}
	if eff.Loop.MaxRounds != 4 || !eff.Loop.DisableProbes || prov.Loop != SourceProject {
		t.Fatalf("loop merge mismatch: %+v prov=%s", eff.Loop, prov.Loop)
	}
	if eff.Aggregator.MaxFindings != 12 || prov.Aggregator != SourceProject {
		t.Fatalf("aggregator merge mismatch: %+v prov=%s", eff.Aggregator, prov.Aggregator)
	}
	if eff.Checks["improve"].JudgeModel != "opus" {
		t.Fatalf("judge_model merge mismatch: %+v", eff.Checks["improve"])
	}

	// Reject out-of-range loop policy & unknown deterministic check.
	badRounds := 99
	if err := ValidateOverride(ConfigOverride{Loop: &LoopPolicyOverride{MaxRounds: &badRounds}}); err == nil {
		t.Fatalf("expected invalid max_rounds=99 to fail validation")
	}
	if err := ValidateOverride(ConfigOverride{Deterministic: map[string]DeterministicOverride{"bogus": {Mode: &modeBlock}}}); err == nil {
		t.Fatalf("expected unknown deterministic check to fail validation")
	}

	// L8: explicit empty ui_globs slice must survive Merge without becoming nil.
	emptyGlobs := []string{}
	effEmpty, _ := Merge(UserDefaults{}, ConfigOverride{
		Deterministic: map[string]DeterministicOverride{
			"ui_screenshots": {UIGlobs: &emptyGlobs},
		},
	}, ConfigOverride{})
	if effEmpty.Deterministic["ui_screenshots"].UIGlobs == nil || len(effEmpty.Deterministic["ui_screenshots"].UIGlobs) != 0 {
		t.Fatalf("expected non-nil empty UIGlobs slice, got %#v", effEmpty.Deterministic["ui_screenshots"].UIGlobs)
	}
}

func TestPR2AdversarialReviewRegressions(t *testing.T) {
	t.Run("H3: empty or clipped diff records VerdictSkipped instead of VerdictPass", func(t *testing.T) {
		cfg := SystemDefaults()
		rep := EvalDeterministic(cfg, DeterministicInput{Numstat: "5\t0\tinternal/foo.go\n", Clipped: true})
		for _, r := range rep.Results {
			if (r.Check == "secrets" || r.Check == "diff_hygiene") && r.Verdict != VerdictSkipped {
				t.Fatalf("expected %s to be skipped on empty/clipped diff, got %+v", r.Check, r)
			}
		}
		repEmpty := EvalDeterministic(cfg, DeterministicInput{})
		for _, r := range repEmpty.Results {
			if (r.Check == "secrets" || r.Check == "diff_hygiene" || r.Check == "targeted_tests") && r.Verdict != VerdictSkipped {
				t.Fatalf("expected %s to be skipped when no diff/issue/evidence is provided, got %+v", r.Check, r)
			}
		}
	})

	t.Run("H4 & H5: secret scanner catches prefixed/JSON/unquoted/PGP/example-host and avoids false positives", func(t *testing.T) {
		diff := strings.Join([]string{
			"diff --git a/config/.env b/config/.env",
			"--- a/config/.env",
			"+++ b/config/.env",
			"@@ -0,0 +1,12 @@",
			"+MY_API_KEY=AbCdEfGhIjKlMnOpQrStUvWx1234", // wp:allow-secret
			"+PROD_AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYz987654321", // wp:allow-secret
			"+DB_URL=postgres://admin:S3cr3tP4ss!@db.example-corp.com:5432/prod",   // wp:allow-secret
			"+PGP_KEY=-----BEGIN PGP PRIVATE KEY BLOCK-----",                       // wp:allow-secret
			"+DEV_DB=postgres://postgres:postgres@localhost:5432/app",
			"+TPL_DB=postgres://user:${DB_PASSWORD}@prod-db.internal:5432/app",
			"+TPL_DB2=postgres://user:{password}@prod-db.internal:5432/app",
			"+API_KEY=\"WAYPOINT_FORGE_API_KEY_FILE\"",
			"+ACCESS_TOKEN=\"x-forwarded-access-token\"",
			"+SYNTHETIC=\"ghp_1234567890abcdef1234567890abcdef1234\" # wp:allow-secret",
			"diff --git a/config/secrets.json b/config/secrets.json",
			"--- a/config/secrets.json",
			"+++ b/config/secrets.json",
			"@@ -0,0 +1,2 @@",
			"+{\"service_api_key\": \"ZyXwVuTsRqPoNmLkJiHgFeDc9876\"}", // wp:allow-secret
			"+{\"webhook_secret\": \"not-a-secret-header-slug-name\"}",
		}, "\n") + "\n"
		findings := ScanSecrets(diff)
		if len(findings) != 5 {
			t.Fatalf("got %d findings, want 5 (MY_API_KEY, PROD_AWS_SECRET_ACCESS_KEY, example-corp DB URL, PGP BLOCK, JSON service_api_key): %+v", len(findings), findings)
		}
	})

	t.Run("M2: OtherFiles forces DiffMixed and cmd/test/main.go is production code", func(t *testing.T) {
		pMixed := ClassifyDiff([]string{"docs/README.md", "assets/data.txt"}, "", "", nil)
		if pMixed.DiffType != DiffMixed {
			t.Fatalf("docs + other file diff type = %q, want %q", pMixed.DiffType, DiffMixed)
		}
		pCmdTest := ClassifyDiff([]string{"cmd/test/main.go"}, "", "", nil)
		if len(pCmdTest.CodeFiles) != 1 || len(pCmdTest.TestFiles) != 0 {
			t.Fatalf("cmd/test/main.go should be CodeFiles (not TestFiles), got code=%v test=%v", pCmdTest.CodeFiles, pCmdTest.TestFiles)
		}
		if pTD := ClassifyDiff([]string{"internal/foo_test.go", "docs/README.md"}, "", "", nil); pTD.DiffType != DiffMixed {
			t.Fatalf("tests + docs diff type = %q, want %q", pTD.DiffType, DiffMixed)
		}
		if pCD := ClassifyDiff([]string{"Makefile", "docs/README.md"}, "", "", nil); pCD.DiffType != DiffMixed {
			t.Fatalf("config + docs diff type = %q, want %q", pCD.DiffType, DiffMixed)
		}
		// Deleting production code + editing tests must NOT be classified as tests_only (c8011).
		delCodeDiff := strings.Join([]string{
			"diff --git a/internal/core/old.go b/internal/core/old.go",
			"deleted file mode 100644",
			"--- a/internal/core/old.go",
			"+++ /dev/null",
			"@@ -1,2 +0,0 @@",
			"-package core",
			"-func Old() {}",
			"diff --git a/internal/core/new_test.go b/internal/core/new_test.go",
			"--- a/internal/core/new_test.go",
			"+++ b/internal/core/new_test.go",
			"@@ -1,0 +1,2 @@",
			"+package core",
			"+func TestNew(t *testing.T) {}",
		}, "\n") + "\n"
		if pDelCode := ClassifyDiff(nil, delCodeDiff, "0\t2\tinternal/core/old.go\n2\t0\tinternal/core/new_test.go\n", nil); pDelCode.DiffType == DiffTestsOnly {
			t.Fatalf("deleting production code + editing tests must not classify as tests_only, got %q", pDelCode.DiffType)
		}
		// EvalDeterministic preserves precomputed Domains when Diff is omitted (c8012).
		repDom := EvalDeterministic(SystemDefaults(), DeterministicInput{
			Paths:   []string{"internal/core/util.go"},
			Domains: []string{DomainConcurrency, DomainDataPersistence},
		})
		if !repDom.Profile.HasDomain(DomainConcurrency) || !repDom.Profile.HasDomain(DomainDataPersistence) {
			t.Fatalf("expected EvalDeterministic to preserve stored Domains, got %v", repDom.Profile.Domains)
		}
		if uncovered := uncoveredChangedDirs([]string{"git.jmann.me/claude/waypoint/internal/api"}, []string{"main.go"}); len(uncovered) != 1 {
			t.Fatalf("subpackage test must NOT cover root-level main.go, got uncovered=%v", uncovered)
		}
		if uncovered := uncoveredChangedDirs([]string{"git.jmann.me/claude/waypoint"}, []string{"main.go"}); len(uncovered) != 0 {
			t.Fatalf("root module package should cover root-level main.go, got uncovered=%v", uncovered)
		}
	})

	t.Run("M3: AggregateFindings keeps distinct findings separate and preserves both problem texts on merge", func(t *testing.T) {
		in := []AggregatedFinding{
			{Title: "Missing timeout", Path: "handler.go", Line: 0, Severity: "medium", Problem: "http request handler lacks context timeout on upstream call", From: []string{"error_handling.1"}},
			{Title: "Nil deref", Path: "handler.go", Line: 10, Severity: "high", Problem: "http request handler dereferences nil user pointer on missing session", From: []string{"quality.1"}},
			{Title: "Concurrent map write", Path: "store.go", Line: 50, Severity: "medium", Problem: "unsynchronized concurrent write to shared cache map causes runtime panic", From: []string{"quality.2"}},
			{Title: "Unsynchronized map write", Path: "store.go", Line: 52, Severity: "high", Problem: "unsynchronized concurrent write to shared cache map without mutex lock", From: []string{"concurrency.1"}},
		}
		kept, dropped := AggregateFindings(in, 10)
		if len(dropped) != 0 || len(kept) != 3 {
			t.Fatalf("expected 3 kept (2 distinct in handler.go + 1 merged in store.go), got kept=%d dropped=%d: %+v", len(kept), len(dropped), kept)
		}
		foundMerged := false
		for _, k := range kept {
			if k.Path == "store.go" {
				foundMerged = true
				if k.Consensus != 2 || !strings.Contains(k.Problem, "runtime panic") || !strings.Contains(k.Problem, "mutex lock") {
					t.Fatalf("merged finding should preserve both problem texts and consensus=2, got %+v", k)
				}
			}
		}
		if !foundMerged {
			t.Fatalf("expected merged store.go finding in %+v", kept)
		}
	})

	t.Run("M7 & M8: deleted test file, pytest/rust skip markers, moved assertions, and per-dir Go package targeting", func(t *testing.T) {
		deletedTestDiff := strings.Join([]string{
			"diff --git a/internal/core/old_test.go b/internal/core/old_test.go",
			"deleted file mode 100644",
			"--- a/internal/core/old_test.go",
			"+++ /dev/null",
			"@@ -1,3 +0,0 @@",
			"-package core",
			"-func TestOld(t *testing.T) {",
			"-  t.Fatalf(\"boom\")",
			"-}",
			"diff --git a/internal/core/prod.go b/internal/core/prod.go",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/internal/core/prod.go",
			"@@ -0,0 +1,2 @@",
			"+package core",
			"+func Prod() {}",
		}, "\n") + "\n"
		prof := ClassifyDiff(nil, deletedTestDiff, "0\t3\tinternal/core/old_test.go\n2\t0\tinternal/core/prod.go\n", nil)
		if len(prof.TestFiles) != 0 {
			t.Fatalf("deleted test file must NOT count as changed test coverage, got TestFiles=%v", prof.TestFiles)
		}
		hygiene := scanDiffHygiene(deletedTestDiff, nil)
		if len(hygiene) == 0 || hygiene[0].Rule != "deleted_assertion" {
			t.Fatalf("expected deleted_assertion on deleted test file, got %+v", hygiene)
		}

		// @pytest.mark.skip and #[ignore] must match; moved assertion across hunks in same file must NOT trigger deleted_assertion.
		hygDiff := strings.Join([]string{
			"diff --git a/tests/test_api.py b/tests/test_api.py",
			"--- a/tests/test_api.py",
			"+++ b/tests/test_api.py",
			"@@ -1,0 +1,2 @@",
			"+@pytest.mark.skip(reason='flaky')",
			"+def test_foo(): pass",
			"diff --git a/tests/lib_test.rs b/tests/lib_test.rs",
			"--- a/tests/lib_test.rs",
			"+++ b/tests/lib_test.rs",
			"@@ -1,0 +1,2 @@",
			"+#[ignore]",
			"+fn it_works() {}",
			"diff --git a/internal/core/moved_test.go b/internal/core/moved_test.go",
			"--- a/internal/core/moved_test.go",
			"+++ b/internal/core/moved_test.go",
			"@@ -10,1 +10,0 @@",
			"-  t.Fatalf(\"old place\")",
			"@@ -30,0 +30,1 @@",
			"+  t.Fatalf(\"new place\")",
		}, "\n") + "\n"
		hyg2 := scanDiffHygiene(hygDiff, nil)
		if len(hyg2) != 2 {
			t.Fatalf("expected exactly 2 skipped_test findings (pytest + rust) and 0 moved-assertion false positives, got %+v", hyg2)
		}

		// Every changed Go directory must be covered; subpackage pipeline does NOT cover parent core.
		c := SystemDefaults()
		c.Deterministic["targeted_tests"] = DeterministicConfig{Mode: ModeBlock}
		repSub := EvalDeterministic(c, DeterministicInput{
			Numstat: "5\t0\tinternal/core/auth.go\n5\t0\tinternal/core/pipeline/foo.go\n",
			TestEvidence: &TestEvidenceSnapshot{
				Outcome:     "pass",
				HasRunOnSHA: true,
				Passed:      10,
				Packages:    []string{"git.jmann.me/claude/waypoint/internal/core/pipeline"},
			},
		})
		if !repSub.Blocked {
			t.Fatalf("testing only subpackage internal/core/pipeline must NOT cover internal/core; results=%+v", repSub.Results)
		}
	})

	t.Run("L1: pre-work agent bug screenshot does not satisfy ui_screenshots", func(t *testing.T) {
		c := SystemDefaults()
		c.Deterministic["ui_screenshots"] = DeterministicConfig{Mode: ModeBlock}
		workStart := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		rep := EvalDeterministic(c, DeterministicInput{
			Numstat:        "5\t0\tweb/src/pages/Settings.tsx\n",
			HasLinkedIssue: true,
			IssueKey:       "WP-2069",
			IssueCreatedAt: workStart.Add(-2 * time.Hour),
			WorkStartedAt:  workStart,
			Screenshots: []ScreenshotInfo{{
				ID: 1, Name: "bug.png", ContentType: "image/png", Review: false, Agent: "claude/sonnet",
				CreatedAt: workStart.Add(-2 * time.Hour),
			}},
		})
		if !rep.Blocked {
			t.Fatalf("pre-work agent-uploaded bug image must NOT satisfy ui_screenshots; results=%+v", rep.Results)
		}
	})

	t.Run("M6: deleting a test file and editing config is DiffMixed, not DiffConfigOnly", func(t *testing.T) {
		delTestDiff := strings.Join([]string{
			"diff --git a/internal/core/x_test.go b/internal/core/x_test.go",
			"deleted file mode 100644",
			"--- a/internal/core/x_test.go",
			"+++ /dev/null",
			"@@ -1,2 +0,0 @@",
			"-package core",
			"-func TestX(t *testing.T) {}",
			"diff --git a/Makefile b/Makefile",
			"--- a/Makefile",
			"+++ b/Makefile",
			"@@ -1,1 +1,2 @@",
			" all:",
			"+	@echo ok",
		}, "\n") + "\n"
		prof := ClassifyDiff(nil, delTestDiff, "0\t2\tinternal/core/x_test.go\n1\t0\tMakefile\n", nil)
		if prof.DiffType != DiffMixed {
			t.Fatalf("deleted test + config edit classified as %q, want %q", prof.DiffType, DiffMixed)
		}
	})
}

// A credential assigned with Go's := or a typed declaration is found as one
// assigned with = (audit 2467.4).
func TestScanSecretsFindsShortAndTypedAssignments(t *testing.T) {
	const v = "Zk3qP9vLm2Xt8RbN4cJw7YsD1fGh6AeU" // wp:allow-secret
	for _, line := range []string{
		`clientSecret := "` + v + `"`,
		`apiKey := ` + "`" + v + "`",
		`var clientSecret string = "` + v + `"`,
		`const apiKey: string = "` + v + `"`,
		`let api_key: &str = "` + v + `";`,
		`  "client_secret": "` + v + `",`,
	} {
		diff := "diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -0,0 +1,1 @@\n+" + line + "\n"
		if f := ScanSecrets(diff); len(f) != 1 || f[0].Rule != "generic_secret_literal" {
			t.Errorf("%s: findings = %+v, want one generic_secret_literal", line, f)
		}
	}
}

// A shipper's account defaults can make a gate stricter but never weaker, nor
// change the review loop: they apply in projects other people own (audit
// 2467.5).
func TestUserDefaultsOnlyTightenGatesAndLeaveTheLoop(t *testing.T) {
	off, block, one := ModeOff, ModeBlock, 1
	globs := []string{"nowhere/**"}
	user := UserDefaults{UserID: 7, Overrides: ConfigOverride{
		Deterministic: map[string]DeterministicOverride{
			"secrets":        {Mode: &off},
			"targeted_tests": {Mode: &block},
			"ui_screenshots": {UIGlobs: &globs},
		},
		Loop: &LoopPolicyOverride{MaxRounds: &one},
	}}
	eff, prov := Merge(user, ConfigOverride{}, ConfigOverride{})
	def := SystemDefaults()
	if eff.Deterministic["secrets"].Mode != ModeBlock || prov.Deterministic["secrets"] != SourceSystem {
		t.Errorf("secrets = %+v (%s), want the system's block", eff.Deterministic["secrets"], prov.Deterministic["secrets"])
	}
	if eff.Deterministic["targeted_tests"].Mode != ModeBlock || prov.Deterministic["targeted_tests"] != SourceUser {
		t.Errorf("targeted_tests = %+v, want the user's stricter block", eff.Deterministic["targeted_tests"])
	}
	if eff.Loop != def.Loop || len(eff.Deterministic["ui_screenshots"].UIGlobs) != len(def.Deterministic["ui_screenshots"].UIGlobs) {
		t.Errorf("loop %+v, ui globs %v: want the system's", eff.Loop, eff.Deterministic["ui_screenshots"].UIGlobs)
	}
	// The project may still weaken it, for everyone who ships there.
	eff, _ = Merge(user, ConfigOverride{Deterministic: map[string]DeterministicOverride{"secrets": {Mode: &off}}}, ConfigOverride{})
	if eff.Deterministic["secrets"].Mode != ModeOff {
		t.Errorf("project override = %+v, want off", eff.Deterministic["secrets"])
	}
	for _, bad := range []ConfigOverride{{Loop: user.Overrides.Loop}, {Deterministic: map[string]DeterministicOverride{"secrets": {Mode: &off}}}, {Deterministic: map[string]DeterministicOverride{"ui_screenshots": {UIGlobs: &globs}}}} {
		if err := validateUserOverride(bad); err == nil {
			t.Errorf("saving %+v as account defaults must be refused", bad)
		}
	}
}

func TestEfficacyAlarmsSurviveDiffTypeSplittingAndNameSlices(t *testing.T) {
	ctx := context.Background()
	env := kerneltest.New(t)
	now := env.K.Now()
	nowMS := env.K.NowMS()
	res, err := env.K.DB.W.ExecContext(ctx,
		`INSERT INTO projects(key, name, created_at, updated_at) VALUES ('WP', 'Waypoint', ?, ?)`, nowMS, nowMS)
	if err != nil {
		t.Fatalf("insert project: %v", err)
	}
	pid, _ := res.LastInsertId()
	st, _ := New(env.K, RoleChecker{})

	var recs []CheckRunRecord
	// M5: 24 errored runs split 8/8/8 across three diff types -> rollup alarm must still fire.
	for _, dt := range []string{DiffCode, DiffMixed, DiffConfigOnly} {
		for range 8 {
			recs = append(recs, CheckRunRecord{
				ProjectID: pid,
				Repo:      "org/repo",
				Phase:     PhasePreShip,
				Category:  CategoryLLMCheck,
				CheckName: "security",
				Model:     "haiku",
				DiffType:  dt,
				Verdict:   VerdictError,
				CreatedAt: now,
			})
		}
	}
	// M5: 12 low-precision settled findings split 4/4/4 across three diff types -> rollup low_precision must fire.
	for _, dt := range []string{DiffCode, DiffMixed, DiffTestsOnly} {
		for range 4 {
			recs = append(recs, CheckRunRecord{
				ProjectID:     pid,
				Repo:          "org/repo",
				Phase:         PhasePreShip,
				Category:      CategoryLLMCheck,
				CheckName:     "improve",
				Model:         "haiku",
				JudgeModel:    "sonnet",
				DiffType:      dt,
				Verdict:       VerdictFail,
				FindingsCount: 1,
				RejectedCount: 1,
				CreatedAt:     now,
			})
		}
	}
	// LOW #1: healthy rollup overall, but one specific slice (haiku -> opus, docs_only) fails 10/10 times.
	for range 20 {
		recs = append(recs, CheckRunRecord{
			ProjectID:  pid,
			Repo:       "org/repo",
			Phase:      PhasePreShip,
			Category:   CategoryLLMCheck,
			CheckName:  "design",
			Model:      "haiku",
			JudgeModel: "sonnet",
			DiffType:   DiffCode,
			Verdict:    VerdictPass,
			CreatedAt:  now,
		})
	}
	for range 10 {
		recs = append(recs, CheckRunRecord{
			ProjectID:  pid,
			Repo:       "org/repo",
			Phase:      PhasePreShip,
			Category:   CategoryLLMCheck,
			CheckName:  "design",
			Model:      "haiku",
			JudgeModel: "opus",
			DiffType:   DiffDocsOnly,
			Verdict:    VerdictError,
			CreatedAt:  now,
		})
	}
	if err := st.RecordCheckRuns(ctx, kernel.SystemActor(), recs); err != nil {
		t.Fatalf("RecordCheckRuns: %v", err)
	}

	rep, err := st.Efficacy(ctx, pid, "org/repo", 30)
	if err != nil {
		t.Fatalf("Efficacy: %v", err)
	}
	var gotSecErr, gotImprovePrec, gotDesignSlice bool
	for _, al := range rep.Alarms {
		switch {
		case al.Kind == "check_errors" && al.Target == "security" && strings.Contains(al.Message, "24/24"):
			gotSecErr = true
		case al.Kind == "low_precision" && al.Target == "improve" && strings.Contains(al.Message, "0 fixed / 12 settled"):
			gotImprovePrec = true
		case al.Kind == "check_errors" && al.Target == "design" && strings.Contains(al.Message, "haiku -> opus, docs_only"):
			gotDesignSlice = true
		}
	}
	if !gotSecErr || !gotImprovePrec || !gotDesignSlice {
		t.Fatalf("missing expected alarms (secErr=%v improvePrec=%v designSlice=%v); alarms=%+v",
			gotSecErr, gotImprovePrec, gotDesignSlice, rep.Alarms)
	}
}
