package core

import (
	"slices"
	"strings"
	"testing"
)

// WP-2455 (Change 1): when a head is already reviewed and opts.Force is false,
// reviewPR skips before running verifyFindings (thread sync still runs),
// so stale open findings on an already-reviewed head never trigger redundant
// fix_check LLM calls. A force review (@waypoint full review) still runs verifyFindings.
func TestAlreadyReviewedSkipsBeforeVerifyFindings(t *testing.T) {
	se := newShipEnv(t, "github")
	se.gate("P2")
	se.sg.fileAt["1111111aaaa:app/login.go"] = "line1\nif user != nil {\nline3\n"
	se.sg.fileAt["2222222bbbb:app/login.go"] = "line1\nif user == nil {\nline3\n"

	// Open PR at H1 -> raises an open finding on app/login.go.
	se.pullHook("opened", testPR)
	if got := se.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review on H1: %+v", got)
	}
	if fs := se.findings(testPR.Number); len(fs) != 1 || fs[0].State != FindingOpen {
		t.Fatalf("expected 1 open finding on H1, got %+v", fs)
	}

	// Simulate H2 already reviewed (review marker posted on H2) while the H1
	// finding remains open with checked_sha != H2 (e.g. prior verifyFindings
	// failed or hit verifyMax).
	prH2 := testPR
	prH2.HeadSHA = "2222222bbbb"
	se.fg.setPR(se.f, "me/app", prH2, sampleDiff)
	// Update DB head to H2 without triggering review, and record a Waypoint review body on H2.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET head_sha = ? WHERE number = ?`, prH2.HeadSHA, prH2.Number); err != nil {
		t.Fatal(err)
	}
	author, _ := se.fg.TokenLogin(se.ctx, se.f)
	se.fg.mu.Lock()
	se.fg.reviews[mk(se.f, "me/app", prH2.Number)] = append(se.fg.reviews[mk(se.f, "me/app", prH2.Number)], ForgeComment{
		Author: author,
		Body:   "No issues found.\n" + reviewMarker(prH2.HeadSHA, ""),
	})
	se.fg.mu.Unlock()

	// Answer any fix_check / review call cleanly so we can count calls accurately.
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[],"verdict":"fixed","reason":"The comparison is now ==."}`
	se.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[],"verdict":"fixed","reason":"The comparison is now ==."}`

	comment := func(id int, body string) {
		t.Helper()
		err := se.hook(se.f, "issue_comment", map[string]any{
			"action":     "created",
			"issue":      map[string]any{"number": prH2.Number, "pull_request": map[string]any{}},
			"comment":    map[string]any{"id": id, "body": body, "user": map[string]string{"login": "sam"}},
			"repository": map[string]any{"full_name": "me/app"},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// 1. Non-force review on already-reviewed H2 must skip with "already reviewed"
	//    and make ZERO LLM calls (no fix_check).
	beforeCalls := len(se.llm.calls)
	comment(101, "@waypoint review")
	got := se.drain()
	if len(got) != 1 || got[0].Status != "skipped" || !strings.Contains(got[0].Summary, "already reviewed at "+short(prH2.HeadSHA)) {
		if len(got) == 1 {
			t.Fatalf("non-force review on H2: %+v", *got[0])
		}
		t.Fatalf("non-force review on H2: %+v", got)
	}
	if len(se.llm.calls) != beforeCalls {
		t.Fatalf("non-force already-reviewed skip made %d LLM calls (%v), want 0", len(se.llm.calls)-beforeCalls, se.llm.calls[beforeCalls:])
	}
	if fs := se.findings(prH2.Number); len(fs) != 1 || fs[0].State != FindingOpen || fs[0].checkedSHA == prH2.HeadSHA {
		t.Fatalf("finding should not have been verified on skipped non-force run: %+v", fs)
	}

	// 2. Force review (@waypoint full review) on H2 MUST run verifyFindings and call the LLM.
	beforeForce := len(se.llm.calls)
	comment(102, "@waypoint full review")
	got = se.drain()
	if len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("force review on H2: %+v", got)
	}
	if len(se.llm.calls) <= beforeForce {
		t.Fatalf("force review made 0 LLM calls, want verifyFindings + review calls")
	}
	if fs := se.findings(prH2.Number); len(fs) != 1 || fs[0].State != FindingFixed || fs[0].checkedSHA != prH2.HeadSHA {
		t.Fatalf("force review should have verified finding as fixed on H2: %+v", fs)
	}
}

// WP-2455 (Change 4b): deterministic diff-hygiene defect rules surface directly
// in PR reviews as VerifyTrusted findings with zero verify_review LLM calls,
// deduplicate against LLM findings on the same line, ignore heuristic/policy
// rules, and skip noise/ignored files.
func TestDeterministicHygieneInPRReview(t *testing.T) {
	t.Run("surfaces deterministic defect with zero verifier calls when LLM returns empty", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			file     string
			content  string
			diff     string
			wantSev  string
			wantRule string
			verified bool // the verifier reads the finding (a stub is a line regex's guess)
		}{
			{
				name:    "focused_test",
				file:    "web/app.test.ts",
				content: "describe('app', () => {\n  it.only('works', () => {\n    expect(1).toBe(1)\n  })\n})\n",
				diff: "diff --git a/web/app.test.ts b/web/app.test.ts\n" +
					"--- a/web/app.test.ts\n+++ b/web/app.test.ts\n" +
					"@@ -1,4 +1,4 @@\n" +
					" describe('app', () => {\n" +
					"-  it('works', () => {\n" +
					"+  it.only('works', () => {\n" +
					"     expect(1).toBe(1)\n" +
					"   })\n",
				wantSev:  "high",
				wantRule: "focused_test",
			},
			{
				name:    "stub",
				file:    "app/login.go",
				content: "package app\n\nfunc Login() {\n\tpanic(\"not implemented\")\n}\n",
				diff: "diff --git a/app/login.go b/app/login.go\n" +
					"--- a/app/login.go\n+++ b/app/login.go\n" +
					"@@ -1,3 +1,5 @@\n" +
					" package app\n" +
					" func Login() {\n" +
					"+\tpanic(\"not implemented\")\n" +
					" }\n",
				wantSev:  "high",
				wantRule: "stub",
				verified: true,
			},
			{
				name:    "silent_error_swallow",
				file:    "app/login.go",
				content: "package app\n\nfunc Login() {\n\tif err != nil {}\n}\n",
				diff: "diff --git a/app/login.go b/app/login.go\n" +
					"--- a/app/login.go\n+++ b/app/login.go\n" +
					"@@ -1,3 +1,4 @@\n" +
					" package app\n" +
					" func Login() {\n" +
					"+\tif err != nil {}\n" +
					" }\n",
				wantSev:  "medium",
				wantRule: "silent_error_swallow",
			},
			{
				name:    "commented_out_assertion",
				file:    "app/login_test.go",
				content: "package app\n\nfunc TestLogin(t *testing.T) {\n\t// t.Errorf(\"bad\")\n}\n",
				diff: "diff --git a/app/login_test.go b/app/login_test.go\n" +
					"--- a/app/login_test.go\n+++ b/app/login_test.go\n" +
					"@@ -1,4 +1,4 @@\n" +
					" package app\n" +
					" func TestLogin(t *testing.T) {\n" +
					"-\tt.Errorf(\"bad\")\n" +
					"+\t// t.Errorf(\"bad\")\n" +
					" }\n",
				wantSev:  "medium",
				wantRule: "commented_out_assertion",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				re := newReviewEnv(t)
				re.diffs = map[string]string{"1111111aaaa": tc.diff}
				re.fg.mu.Lock()
				re.fg.files[tc.file] = tc.content
				re.fg.mu.Unlock()
				re.llm.answers[museModel] = `{"findings":[]}`
				re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"drop","reason":"no","line":0,"severity":"","claim":""}]}`
				wantVerify := VerifyTrusted
				if tc.verified {
					re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"yes","line":0,"severity":"","claim":""}]}`
					wantVerify = VerifyKept
				}

				run := re.review(t)
				if len(run.Findings) != 1 {
					t.Fatalf("findings = %+v, want 1 deterministic finding", run.Findings)
				}
				f := run.Findings[0]
				if f.Model != "deterministic" || f.Verify != wantVerify || f.Severity != tc.wantSev || (!tc.verified && !strings.Contains(f.VerifyReason, tc.wantRule)) {
					t.Fatalf("unexpected finding: %+v", f)
				}
				if called := slices.Contains(re.llm.calls, mimoModel); called != tc.verified {
					t.Errorf("verifier model %s called = %v, want %v: %v", mimoModel, called, tc.verified, re.llm.calls)
				}
				if len(re.fg.lines) == 0 || len(re.fg.lines[0]) != 1 {
					t.Fatalf("expected deterministic finding to be posted inline, got lines=%+v", re.fg.lines)
				}
			})
		}
	})

	t.Run("deduplicates overlapping LLM finding on same line and skips verifier", func(t *testing.T) {
		re := newReviewEnv(t)
		diff := "diff --git a/web/app.test.ts b/web/app.test.ts\n" +
			"--- a/web/app.test.ts\n+++ b/web/app.test.ts\n" +
			"@@ -1,4 +1,4 @@\n" +
			" describe('app', () => {\n" +
			"-  it('works', () => {\n" +
			"+  it.only('works', () => {\n" +
			"     expect(1).toBe(1)\n" +
			"   })\n"
		re.diffs = map[string]string{"1111111aaaa": diff}
		re.fg.mu.Lock()
		re.fg.files["web/app.test.ts"] = "describe('app', () => {\n  it.only('works', () => {\n    expect(1).toBe(1)\n  })\n})\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[{"file":"web/app.test.ts","line":2,"severity":"high","claim":"it.only skips the rest of the test suite","suggestion":"","evidence":"it.only('works', () => {"}]}`
		re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"yes","line":0,"severity":"","claim":""}]}`

		run := re.review(t)
		if len(run.Findings) != 1 {
			t.Fatalf("findings = %+v, want 1 deduplicated finding", run.Findings)
		}
		f := run.Findings[0]
		if f.Model != "deterministic" || f.Verify != VerifyTrusted {
			t.Fatalf("expected deterministic VerifyTrusted finding, got %+v", f)
		}
		if slices.Contains(re.llm.calls, mimoModel) {
			t.Errorf("verifier model %s should not be called after deduping with deterministic finding: %v", mimoModel, re.llm.calls)
		}
	})

	t.Run("preserves higher-severity LLM finding on same line instead of downgrading", func(t *testing.T) {
		re := newReviewEnv(t)
		diff := "diff --git a/app/login.go b/app/login.go\n" +
			"--- a/app/login.go\n+++ b/app/login.go\n" +
			"@@ -1,3 +1,4 @@\n" +
			" package app\n" +
			" func Login() {\n" +
			"+\tif err != nil {}\n" +
			" }\n"
		re.diffs = map[string]string{"1111111aaaa": diff}
		re.fg.mu.Lock()
		re.fg.files["app/login.go"] = "package app\nfunc Login() {\n\tif err != nil {}\n}\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":3,"severity":"critical","claim":"Empty error check swallows the error, so a failed auth check grants unauthenticated admin access","suggestion":"","evidence":"if err != nil {}"}]}`
		re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"verified","line":0,"severity":"","claim":""}]}`

		run := re.review(t)
		if len(run.Findings) != 1 {
			t.Fatalf("findings = %+v, want 1 preserved critical finding", run.Findings)
		}
		f := run.Findings[0]
		if f.Severity != "critical" || f.Model == "deterministic" {
			t.Fatalf("expected critical LLM finding preserved, got %+v", f)
		}
	})

	t.Run("ignores heuristic policy rules like unlinked_todo and debug_log", func(t *testing.T) {
		re := newReviewEnv(t)
		diff := "diff --git a/app/login.go b/app/login.go\n" +
			"--- a/app/login.go\n+++ b/app/login.go\n" +
			"@@ -1,3 +1,5 @@\n" +
			" package app\n" +
			" func Login() {\n" +
			"+\t// TODO fix later\n" +
			" }\n" +
			"diff --git a/web/app.ts b/web/app.ts\n" +
			"--- a/web/app.ts\n+++ b/web/app.ts\n" +
			"@@ -1,2 +1,3 @@\n" +
			" export function run() {\n" +
			"+  console.log(\"x\")\n" +
			" }\n"
		re.diffs = map[string]string{"1111111aaaa": diff}
		re.fg.mu.Lock()
		re.fg.files["app/login.go"] = "package app\nfunc Login() {\n\t// TODO fix later\n}\n"
		re.fg.files["web/app.ts"] = "export function run() {\n  console.log(\"x\")\n}\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[]}`

		run := re.review(t)
		if len(run.Findings) != 0 {
			t.Fatalf("expected 0 findings for unlinked_todo/debug_log, got %+v", run.Findings)
		}
	})

	t.Run("skips noise and skipped files like vendor", func(t *testing.T) {
		re := newReviewEnv(t)
		diff := "diff --git a/app/ok.go b/app/ok.go\n" +
			"--- a/app/ok.go\n+++ b/app/ok.go\n" +
			"@@ -1,2 +1,3 @@\n" +
			" package app\n" +
			"+func Ok() bool { return true }\n" +
			"diff --git a/vendor/foo_test.go b/vendor/foo_test.go\n" +
			"--- a/vendor/foo_test.go\n+++ b/vendor/foo_test.go\n" +
			"@@ -1,3 +1,4 @@\n" +
			" package vendor\n" +
			" func TestFoo() {\n" +
			"+\tpanic(\"not implemented\")\n" +
			" }\n"
		re.diffs = map[string]string{"1111111aaaa": diff}
		re.fg.mu.Lock()
		re.fg.files["app/ok.go"] = "package app\nfunc Ok() bool { return true }\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[]}`

		run := re.review(t)
		if len(run.Findings) != 0 {
			t.Fatalf("expected 0 findings when stub is only in vendor/, got %+v", run.Findings)
		}
	})
}

// WP-2455: mergeDeterministicHygiene drops only an LLM finding about the same
// problem, in the same file.
func TestMergeDeterministicHygiene(t *testing.T) {
	det := Finding{File: "a.go", Line: 3, Severity: "medium", Claim: "Silent error swallow: empty error check at a.go:3", Model: "deterministic", Verify: VerifyTrusted}
	t.Run("an unrelated LLM finding on the same line is kept", func(t *testing.T) {
		llm := Finding{File: "a.go", Line: 3, Severity: "medium", Claim: "user input reaches a SQL query unescaped"}
		got, sup := mergeDeterministicHygiene([]Finding{llm}, []Finding{det})
		if len(got) != 2 || len(sup) != 0 {
			t.Fatalf("merged = %+v, superseded = %+v; want both findings", got, sup)
		}
	})
	t.Run("a duplicate of equal or lower severity is dropped", func(t *testing.T) {
		llm := Finding{File: "a.go", Line: 3, Severity: "low", Claim: "empty error check swallows the error"}
		got, sup := mergeDeterministicHygiene([]Finding{llm}, []Finding{det})
		if len(got) != 1 || got[0].Model != "deterministic" || len(sup) != 0 {
			t.Fatalf("merged = %+v, superseded = %+v; want only the deterministic one", got, sup)
		}
	})
	t.Run("a stricter duplicate supersedes, and is restored if verification drops it", func(t *testing.T) {
		llm := Finding{File: "a.go", Line: 3, Severity: "critical", Claim: "empty error check swallows an auth error"}
		got, sup := mergeDeterministicHygiene([]Finding{llm}, []Finding{det})
		if len(got) != 1 || got[0].Model == "deterministic" || len(sup) != 1 {
			t.Fatalf("merged = %+v, superseded = %+v; want the LLM finding, det superseded", got, sup)
		}
		if back := restoreSuperseded(got, sup); len(back) != 1 {
			t.Errorf("restore with the LLM finding kept = %+v, want it as is", back)
		}
		if back := restoreSuperseded(nil, sup); len(back) != 1 || back[0].Model != "deterministic" {
			t.Errorf("restore after the LLM finding was dropped = %+v, want the deterministic one back", back)
		}
	})
	t.Run("another file's finding on the same line is not a duplicate", func(t *testing.T) {
		llm := Finding{File: "b.go", Line: 3, Severity: "low", Claim: "empty error check swallows the error"}
		got, _ := mergeDeterministicHygiene([]Finding{llm}, []Finding{det})
		if len(got) != 2 {
			t.Fatalf("merged = %+v, want both", got)
		}
	})
}
