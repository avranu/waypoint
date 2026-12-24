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
	if len(got) != 1 || got[0].Status != "skipped" || !strings.Contains(got[0].Summary, "already reviewed at ") || !strings.Contains(got[0].Summary, short(prH2.HeadSHA)) {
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
// ignore heuristic/policy rules, and skip noise/ignored files.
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

	t.Run("opts.SkipFiles suppresses deterministic hygiene findings for matched files", func(t *testing.T) {
		re := newReviewEnv(t)
		list, err := re.s.ListAutomations(re.ctx, re.admin, re.p.Key)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range list {
			if len(a.Rule.Actions) == 0 || a.Rule.Actions[0].Type != "review" {
				continue
			}
			r := a.Rule
			if r.Actions[0].Extra == nil {
				r.Actions[0].Extra = map[string]any{}
			}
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

// A rule's finding and a model's on one line are two findings, whatever their
// severities and whatever the verifier says of the model's: neither is dropped
// or replaced for the other, and what the verifier drops is kept on record
// (audits 4728.1, 4714.8, 4797.1, 4812.1, 4812.3). A model that repeats a rule's
// finding against its prompt costs a second comment; that is the chosen side
// (4746.1, 4824.1), as every way of matching the two lost real findings.
func TestRuleAndModelFindingsDontAffectEachOther(t *testing.T) {
	const swallow, focus, stub = "if err := logToken(tok); err != nil {}", "it." + "only('works', () => { logToken(tok) })", `logToken(tok); panic("not implemented")`
	env := func(t *testing.T, file, code string) *reviewEnv {
		re := newReviewEnv(t)
		re.s.putSetting(re.ctx, settingDropPost, "0")
		diff := "diff --git a/" + file + " b/" + file + "\n--- a/" + file + "\n+++ b/" + file +
			"\n@@ -1,3 +1,4 @@\n package app\n func Login() {\n+\t" + code + "\n }\n"
		re.diffs = map[string]string{"1111111aaaa": diff, "2222222bbbb": diff}
		re.fg.mu.Lock()
		re.fg.files[file] = "package app\nfunc Login() {\n\t" + code + "\n}\n"
		re.fg.mu.Unlock()
		return re
	}
	answer := func(file, code, sev string) string {
		return fmt.Sprintf(`{"findings":[{"file":%q,"line":3,"severity":%q,"claim":"Session token logged in plaintext","suggestion":"","evidence":%q}]}`, file, sev, code)
	}
	const keep, drop = `{"verdicts":[{"n":1,"verdict":"keep","reason":"yes","line":0,"severity":"","claim":""}]}`,
		`{"verdicts":[{"n":1,"verdict":"drop","reason":"no","line":0,"severity":"","claim":""}]}`
	for _, tc := range []struct {
		name, file, code, sev, verdicts string
		rule, model                     string // "SEVERITY STATE" each ends as
	}{
		{"less severe", "app/login.test.ts", focus, "low", keep, "high open", "low open"},
		{"as severe", "app/login.go", swallow, "medium", keep, "medium open", "medium open"},
		{"more severe", "app/login.go", swallow, "critical", keep, "medium open", "critical open"},
		{"the model's dropped", "app/login.go", swallow, "critical", drop, "medium open", "critical dropped"},
		{"the model's made weaker", "app/login.test.ts", focus, "critical",
			`{"verdicts":[{"n":1,"verdict":"correct","reason":"test only","line":0,"severity":"medium","claim":""}]}`, "high open", "medium open"},
		{"a stub dropped, the model's kept", "app/login.go", stub, "high",
			`{"verdicts":[{"n":1,"verdict":"keep","reason":"yes","line":0,"severity":"","claim":""},{"n":2,"verdict":"drop","reason":"unreachable","line":0,"severity":"","claim":""}]}`, "high dropped", "high open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			re := env(t, tc.file, tc.code)
			re.llm.answers[museModel] = answer(tc.file, tc.code, tc.sev)
			re.llm.answers[mimoModel] = tc.verdicts
			run := re.review(t)
			got := map[bool]string{}
			for _, f := range run.Findings {
				got[f.Model == "deterministic"] = f.Severity + " " + f.State
			}
			if len(run.Findings) != 2 || got[true] != tc.rule || got[false] != tc.model {
				t.Errorf("rule's %q, model's %q of %+v; want %q and %q", got[true], got[false], run.Findings, tc.rule, tc.model)
			}
		})
	}

	t.Run("a new head doesn't post them again", func(t *testing.T) {
		re := env(t, "app/login.go", swallow)
		re.llm.answers[museModel] = answer("app/login.go", swallow, "critical")
		re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"yes","line":0,"severity":"","claim":""}],"verdict":"open","reason":"still there"}`
		if run := re.review(t); len(run.Findings) != 2 {
			t.Fatalf("first review: %+v", run.Findings)
		}
		re.pullHook("synchronize", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "2222222bbbb", State: "open"})
		if got := re.drain(); len(got) != 1 || got[0].Status != "done" || len(got[0].Findings) != 0 {
			t.Fatalf("second review: %+v", got)
		}
	})

	t.Run("the reviewer is told what the rules found", func(t *testing.T) {
		re := env(t, "app/login.go", swallow)
		re.llm.answers[museModel] = `{"findings":[]}`
		re.review(t)
		if !slices.ContainsFunc(re.llm.prompts, func(p string) bool {
			before, after, ok := strings.Cut(p, "app/login.go:3")
			return ok && strings.Contains(before[max(0, len(before)-64):], "medium") && strings.Contains(after, "Do not report these findings")
		}) {
			t.Errorf("no prompt lists the rule's finding and says not to report it: %q", re.llm.prompts)
		}
	})
}
