package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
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
		re.llm.answers[museModel] = `{"findings":[{"file":"web/app.test.ts","line":2,"severity":"high","claim":"it.only skips the rest of the test suite","suggestion":"","evidence":"it.only('works', () => {","rule_hit":1}]}`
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
		re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":3,"severity":"critical","claim":"Empty error check swallows the error, so a failed auth check grants unauthenticated admin access","suggestion":"","evidence":"if err != nil {}","rule_hit":1}]}`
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

	t.Run("keeps unrelated same-line LLM finding alongside deterministic finding", func(t *testing.T) {
		re := newReviewEnv(t)
		diff := "diff --git a/app/login.go b/app/login.go\n" +
			"--- a/app/login.go\n+++ b/app/login.go\n" +
			"@@ -1,3 +1,4 @@\n" +
			" package app\n" +
			" func Login(token string) {\n" +
			"+\tif err := logToken(token); err != nil {}\n" +
			" }\n"
		re.diffs = map[string]string{"1111111aaaa": diff}
		re.fg.mu.Lock()
		re.fg.files["app/login.go"] = "package app\nfunc Login(token string) {\n\tif err := logToken(token); err != nil {}\n}\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":3,"severity":"medium","claim":"Session token logged in plaintext via logToken","suggestion":"","evidence":"if err := logToken(token); err != nil {}"}]}`
		re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"verified","line":0,"severity":"","claim":""}]}`

		run := re.review(t)
		if len(run.Findings) != 2 {
			t.Fatalf("findings = %+v, want both unrelated LLM finding and deterministic silent_error_swallow", run.Findings)
		}
		var sawLLM, sawDet bool
		for _, f := range run.Findings {
			if f.Model == "deterministic" && strings.Contains(f.VerifyReason, "silent_error_swallow") {
				sawDet = true
			} else if strings.Contains(f.Claim, "Session token") {
				sawLLM = true
			}
		}
		if !sawLLM || !sawDet {
			t.Fatalf("expected both unrelated LLM finding and deterministic finding, got %+v", run.Findings)
		}
	})

	t.Run("restores superseded deterministic finding when verifier drops higher-severity LLM finding", func(t *testing.T) {
		re := newReviewEnv(t)
		re.s.putSetting(re.ctx, settingDropPost, "0")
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
		re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":3,"severity":"critical","claim":"Swallowing auth verification error grants unauthenticated admin access","suggestion":"","evidence":"if err != nil {}","rule_hit":1}]}`
		re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"drop","reason":"not auth path","line":0,"severity":"","claim":""}]}`

		run := re.review(t)
		var open, dropped []BotFinding
		for _, f := range run.Findings {
			switch f.State {
			case FindingOpen:
				open = append(open, f)
			case FindingDropped:
				dropped = append(dropped, f)
			}
		}
		if len(open) != 1 || len(dropped) != 1 {
			t.Fatalf("open=%+v dropped=%+v, want 1 open restored deterministic finding and 1 dropped LLM finding", open, dropped)
		}
		f := open[0]
		if f.Model != "deterministic" || f.Verify != VerifyTrusted || !strings.Contains(f.VerifyReason, "silent_error_swallow") {
			t.Fatalf("expected restored deterministic finding, got %+v", f)
		}
		if len(re.fg.lines) == 0 || len(re.fg.lines[0]) != 1 {
			t.Fatalf("expected restored deterministic finding posted inline, got lines=%+v", re.fg.lines)
		}
	})

	t.Run("a deferred finding whose LLM finding was already raised is not posted (c10466)", func(t *testing.T) {
		for name, earlier := range map[string]string{
			"in the model's words": "Swallowing auth verification error grants unauthenticated admin access",
			"in the rule's words":  "",
		} {
			t.Run(name, func(t *testing.T) {
				re := newReviewEnv(t)
				re.s.putSetting(re.ctx, settingDropPost, "0")
				diff := "diff --git a/app/login.go b/app/login.go\n" +
					"--- a/app/login.go\n+++ b/app/login.go\n" +
					"@@ -1,3 +1,4 @@\n" +
					" package app\n" +
					" func Login() {\n" +
					"+\tif err != nil {}\n" +
					" }\n"
				re.diffs = map[string]string{"1111111aaaa": diff, "2222222bbbb": diff}
				re.fg.mu.Lock()
				re.fg.files["app/login.go"] = "package app\nfunc Login() {\n\tif err != nil {}\n}\n"
				re.fg.mu.Unlock()
				const critical = `{"findings":[{"file":"app/login.go","line":3,"severity":"critical","claim":"Swallowing auth verification error grants unauthenticated admin access","suggestion":"","evidence":"if err != nil {}","rule_hit":1}]}`
				re.llm.answers[museModel] = critical
				re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"yes","line":0,"severity":"","claim":""}]}`
				if earlier == "" { // the first review posts only the rule's finding
					re.llm.answers[museModel] = `{"findings":[]}`
				}
				if run := re.review(t); len(run.Findings) != 1 || (earlier != "" && run.Findings[0].Claim != earlier) {
					t.Fatalf("first review: %+v", run.Findings)
				}

				re.llm.answers[museModel] = critical
				re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"drop","reason":"not auth path","line":0,"severity":"","claim":""}],"verdict":"open","reason":"still there"}`
				re.pullHook("synchronize", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "2222222bbbb", State: "open"})
				got := re.drain()
				if len(got) != 1 || got[0].Status != "done" {
					t.Fatalf("second review: %+v", got)
				}
				for _, f := range got[0].Findings {
					if f.State != FindingDropped {
						t.Errorf("posted again: %+v", f)
					}
				}
			})
		}
	})

	t.Run("a deferred stub is verified before it comes back", func(t *testing.T) {
		re := newReviewEnv(t)
		re.s.putSetting(re.ctx, settingDropPost, "0")
		re.diffs = map[string]string{"1111111aaaa": "diff --git a/app/login.go b/app/login.go\n" +
			"--- a/app/login.go\n+++ b/app/login.go\n" +
			"@@ -1,3 +1,4 @@\n" +
			" package app\n" +
			" func Login() {\n" +
			"+\tpanic(\"not implemented\")\n" +
			" }\n"}
		re.fg.mu.Lock()
		re.fg.files["app/login.go"] = "package app\nfunc Login() {\n\tpanic(\"not implemented\")\n}\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":3,"severity":"critical","claim":"Login is not implemented, so every request crashes the server","suggestion":"","evidence":"panic(\"not implemented\")","rule_hit":1}]}`
		re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"drop","reason":"unreachable","line":0,"severity":"","claim":""}]}`

		run := re.review(t)
		if len(run.Findings) != 2 {
			t.Fatalf("findings = %+v, want the model's and the rule's, both dropped", run.Findings)
		}
		for _, f := range run.Findings {
			if f.State != FindingDropped || f.Verify != VerifyDropped {
				t.Errorf("posted without the verifier's say: %+v", f)
			}
		}
	})

	// Audit 4797.1: the link between the two findings outlives the verifier's
	// rewording, and the rule's comes back when the verifier makes the other weaker.
	t.Run("a verifier's correction keeps the link (4797.1)", func(t *testing.T) {
		const reworded = "A failed authentication check is treated as success, allowing anonymous administrator access"
		for _, tc := range []struct {
			name, file, code, claim, correct string
			wantModel, wantSev               string
		}{
			{"reworded", "app/login.go", "if err != nil {}", "Swallowing auth verification error grants unauthenticated admin access",
				`{"n":1,"verdict":"correct","reason":"reworded","line":0,"severity":"","claim":"` + reworded + `"}`, museModel, "critical"},
			{"made weaker than the rule's", "app/login.test.ts", "it.only('works', () => {})", "Only one test runs, so a broken login ships",
				`{"n":1,"verdict":"correct","reason":"CI runs them elsewhere","line":0,"severity":"medium","claim":""}`, "deterministic", "high"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				re := newReviewEnv(t)
				re.diffs = map[string]string{"1111111aaaa": "diff --git a/" + tc.file + " b/" + tc.file + "\n" +
					"--- a/" + tc.file + "\n+++ b/" + tc.file + "\n@@ -1,3 +1,4 @@\n package app\n func Login() {\n+\t" + tc.code + "\n }\n"}
				re.fg.mu.Lock()
				re.fg.files[tc.file] = "package app\nfunc Login() {\n\t" + tc.code + "\n}\n"
				re.fg.mu.Unlock()
				re.llm.answers[museModel] = fmt.Sprintf(`{"findings":[{"file":%q,"line":3,"severity":"critical","claim":%q,"suggestion":"","evidence":%q,"rule_hit":1}]}`, tc.file, tc.claim, tc.code)
				re.llm.answers[mimoModel] = `{"verdicts":[` + tc.correct + `]}`
				run := re.review(t)
				if len(run.Findings) != 1 || run.Findings[0].Model != tc.wantModel || run.Findings[0].Severity != tc.wantSev {
					t.Fatalf("findings = %+v, want one, %s by %s", run.Findings, tc.wantSev, tc.wantModel)
				}
			})
		}
	})

	t.Run("the reviewer is shown what the rules found, by number", func(t *testing.T) {
		re := newReviewEnv(t)
		re.diffs = map[string]string{"1111111aaaa": "diff --git a/app/login.go b/app/login.go\n" +
			"--- a/app/login.go\n+++ b/app/login.go\n@@ -1,3 +1,4 @@\n package app\n func Login() {\n+\tif err != nil {}\n }\n"}
		re.llm.answers[museModel] = `{"findings":[]}`
		re.review(t)
		if !slices.ContainsFunc(re.llm.prompts, func(p string) bool {
			return strings.Contains(p, "1. (medium) Empty error check at app/login.go:3")
		}) {
			t.Errorf("no prompt lists the rule's finding: %q", re.llm.prompts)
		}
	})

	t.Run("does not starve focused_test behind 60 unlinked TODOs", func(t *testing.T) {
		re := newReviewEnv(t)
		var diffBuf, fileBuf strings.Builder
		diffBuf.WriteString("diff --git a/web/app.test.ts b/web/app.test.ts\n--- a/web/app.test.ts\n+++ b/web/app.test.ts\n@@ -1,1 +1,62 @@\n describe('app', () => {\n")
		fileBuf.WriteString("describe('app', () => {\n")
		for i := range 60 {
			line := fmt.Sprintf("  // TO"+"DO clean up %d", i)
			diffBuf.WriteString("+" + line + "\n")
			fileBuf.WriteString(line + "\n")
		}
		focusLine := "  it." + "only('still caught', () => {})"
		diffBuf.WriteString("+" + focusLine + "\n")
		fileBuf.WriteString(focusLine + "\n")

		re.diffs = map[string]string{"1111111aaaa": diffBuf.String()}
		re.fg.mu.Lock()
		re.fg.files["web/app.test.ts"] = fileBuf.String()
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[]}`

		run := re.review(t)
		if len(run.Findings) != 1 || run.Findings[0].Model != "deterministic" || !strings.Contains(run.Findings[0].VerifyReason, "focused_test") {
			t.Fatalf("findings = %+v, want 1 focused_test deterministic finding", run.Findings)
		}
	})

	t.Run("respects diff_hygiene mode off in project pipeline config", func(t *testing.T) {
		re := newReviewEnv(t)
		off := pipeline.ModeOff
		if _, err := re.s.SavePipeline(re.ctx, re.admin, re.p.Key, "", SavePipelineOverrideInput{
			Overrides: pipeline.ConfigOverride{
				Deterministic: map[string]pipeline.DeterministicOverride{
					"diff_hygiene": {Mode: &off},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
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
		re.llm.answers[museModel] = `{"findings":[]}`

		run := re.review(t)
		if len(run.Findings) != 0 {
			t.Fatalf("expected 0 deterministic findings when diff_hygiene is off, got %+v", run.Findings)
		}
	})

	t.Run("deduplicates lower-severity LLM finding into higher-severity deterministic with zero verifier calls", func(t *testing.T) {
		re := newReviewEnv(t)
		diff := "diff --git a/web/app.test.ts b/web/app.test.ts\n" +
			"--- a/web/app.test.ts\n+++ b/web/app.test.ts\n" +
			"@@ -1,4 +1,4 @@\n" +
			" describe('app', () => {\n" +
			"-  it('works', () => {\n" +
			"+  it." + "only('works', () => {\n" +
			"     expect(1).toBe(1)\n" +
			"   })\n"
		re.diffs = map[string]string{"1111111aaaa": diff}
		re.fg.mu.Lock()
		re.fg.files["web/app.test.ts"] = "describe('app', () => {\n  it." + "only('works', () => {\n    expect(1).toBe(1)\n  })\n})\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[{"file":"web/app.test.ts","line":2,"severity":"low","claim":"focused test skips remaining tests","suggestion":"","evidence":"it.only('works', () => {","rule_hit":1}]}`

		run := re.review(t)
		if len(run.Findings) != 1 || run.Findings[0].Model != "deterministic" || run.Findings[0].Severity != "high" {
			t.Fatalf("findings = %+v, want 1 high deterministic finding", run.Findings)
		}
		if slices.Contains(re.llm.calls, mimoModel) {
			t.Errorf("verifier model %s should not be called: %v", mimoModel, re.llm.calls)
		}
	})

	t.Run("opts.SkipFiles suppresses deterministic hygiene findings for matched files", func(t *testing.T) {
		re := newReviewEnv(t)
		list, err := re.s.ListAutomations(re.ctx, re.admin, re.p.Key)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range list {
			if a.Name != "Review pull requests" {
				continue
			}
			r := a.Rule
			r.Actions[0].Extra["skip_files"] = []any{"generated/**"}
			if _, err := re.s.UpdateAutomation(re.ctx, re.admin, a.ID, AutomationInput{Rule: &r}); err != nil {
				t.Fatal(err)
			}
		}
		diff := "diff --git a/app/ok.go b/app/ok.go\n" +
			"--- a/app/ok.go\n+++ b/app/ok.go\n" +
			"@@ -1,2 +1,3 @@\n" +
			" package app\n" +
			"+func Ok() bool { return true }\n" +
			"diff --git a/generated/stub.go b/generated/stub.go\n" +
			"--- a/generated/stub.go\n+++ b/generated/stub.go\n" +
			"@@ -1,2 +1,3 @@\n" +
			" package generated\n" +
			"+func Stub() { if err != nil {} }\n"
		re.diffs = map[string]string{"1111111aaaa": diff}
		re.fg.mu.Lock()
		re.fg.files["app/ok.go"] = "package app\nfunc Ok() bool { return true }\n"
		re.fg.files["generated/stub.go"] = "package generated\nfunc Stub() { if err != nil {} }\n"
		re.fg.mu.Unlock()
		re.llm.answers[museModel] = `{"findings":[]}`

		run := re.review(t)
		if len(run.Findings) != 0 {
			t.Fatalf("expected 0 findings when file matches skip_files, got %+v", run.Findings)
		}
	})
}

func TestLinkRuleHit(t *testing.T) {
	hits := []Finding{
		{File: "app/login.go", Line: 10, Severity: "medium", Claim: "Empty error check", RuleHit: 1},
		{File: "app/pay.go", Line: 40, Severity: "high", Claim: "Unimplemented stub/panic added", RuleHit: 2},
	}
	for _, tc := range []struct {
		name    string
		f       Finding
		want    int
		repeats bool
	}{
		// However much the words match the rule's, no number means no link
		// (c10431, c10475).
		{"no number", Finding{File: "app/pay.go", Line: 40, Severity: "medium", Claim: "The stubborn retry loop never gives up; the stub/panic placeholder is not implemented"}, 0, false},
		{"no more severe", Finding{File: "app/login.go", Line: 10, Severity: "medium", Claim: "x", RuleHit: 1}, 1, true},
		{"more severe", Finding{File: "app/login.go", Line: 12, Severity: "critical", Claim: "x", RuleHit: 1}, 1, false},
		{"a short file name", Finding{File: "login.go", Line: 10, Severity: "low", Claim: "x", RuleHit: 1}, 1, true},
		{"another file", Finding{File: "app/other.go", Line: 10, Severity: "low", Claim: "x", RuleHit: 1}, 0, false},
		{"another part of the file", Finding{File: "app/login.go", Line: 90, Severity: "low", Claim: "x", RuleHit: 1}, 0, false},
		{"a number not listed", Finding{File: "app/login.go", Line: 10, Severity: "low", Claim: "x", RuleHit: 3}, 0, false},
		{"a negative number", Finding{File: "app/login.go", Line: 10, Severity: "low", Claim: "x", RuleHit: -1}, 0, false},
	} {
		if got, repeats := linkRuleHit(tc.f, hits); got.RuleHit != tc.want || repeats != tc.repeats {
			t.Errorf("%s: linked to %d, repeats %v; want %d, %v", tc.name, got.RuleHit, repeats, tc.want, tc.repeats)
		}
	}
}

func TestMergeDeterministicHygiene(t *testing.T) {
	swallow := Finding{File: "app/login.go", Line: 10, Severity: "medium", Claim: "Empty error check", Model: "deterministic", RuleHit: 1}
	focus := Finding{File: "web/app.test.ts", Line: 20, Severity: "high", Claim: "Focused test", Model: "deterministic", RuleHit: 2}
	linked := Finding{File: "app/login.go", Line: 10, Severity: "critical", Claim: "Admin access without a login", Model: museModel, RuleHit: 1}
	other := Finding{File: "app/login.go", Line: 10, Severity: "low", Claim: "Empty error check", Model: museModel}

	merged, deferred := mergeDeterministicHygiene([]Finding{linked, other}, []Finding{swallow, focus})
	if len(merged) != 3 || len(deferred) != 1 || deferred[0].RuleHit != 1 {
		t.Fatalf("merged=%+v deferred=%+v, want only the linked rule finding deferred", merged, deferred)
	}
	if back := uncoveredHygiene(merged, deferred); len(back) != 0 {
		t.Errorf("back=%+v, want nothing next to the critical finding", back)
	}
	if back := uncoveredHygiene([]Finding{other, focus}, deferred); len(back) != 1 {
		t.Errorf("back=%+v, want the rule's once the linked one is dropped", back)
	}
	weaker := linked
	weaker.Severity = "low"
	back := uncoveredHygiene([]Finding{weaker, other}, deferred)
	if got := restoreHygiene([]Finding{weaker, other}, back); len(back) != 1 || len(got) != 2 || got[0].Claim != other.Claim || got[1].Model != "deterministic" {
		t.Errorf("restored=%+v, want the rule's in place of the weaker one", got)
	}
	// The verifier dropped the rule's finding too: the weaker one stays.
	if got := restoreHygiene([]Finding{weaker}, nil); len(got) != 1 {
		t.Errorf("restored=%+v, want the model's finding left", got)
	}
	// Merging reviewers keeps the link, whichever of them gave it.
	plain := linked
	plain.RuleHit, plain.Model = 0, mimoModel
	if got := mergeReviewers([][]Finding{{plain}, {linked}}); len(got) != 1 || got[0].RuleHit != 1 {
		t.Errorf("merged reviewers=%+v, want one finding, still linked", got)
	}
}
