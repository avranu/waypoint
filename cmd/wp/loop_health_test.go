package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// TestLoopNoHardcodedRoundCapAndPostAuditReverification proves WP-2732's core
// bug fix: a loop started without --max-rounds has NO arbitrary 6-round (or
// 25-round, or total-nudge) cap. It continues cleanly past round 6 when making
// real forward progress, re-verifies a post-audit commit after round 6, and
// also frees legacy pre-upgrade state entries that carried the old default 6.
func TestLoopNoHardcodedRoundCapAndPostAuditReverification(t *testing.T) {
	repo := initTempGitRepo(t)
	c, out, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-nocap")

	if err := cmdLoopStart(c, []string{"--require-ship", "Ship complete feature with full verification"}); err != nil {
		t.Fatalf("cmdLoopStart: %v", err)
	}
	_, l := findLoopKey(&c.state, "sess-nocap", repo, true)
	if l == nil {
		t.Fatalf("default loop must exist in state")
	}
	if l.MaxRounds != 0 || l.MaxRoundsExplicit {
		t.Fatalf("default loop must have no hardcoded round cap, got MaxRounds=%d explicit=%v", l.MaxRounds, l.MaxRoundsExplicit)
	}
	if strings.Contains(out.String(), "round 1/6") {
		t.Fatalf("default loop output must not show hardcoded /6 cap: %s", out.String())
	}

	stopIn := hookEventInput{SessionID: "sess-nocap", Cwd: repo, HookEventName: harness.EventStop}

	// Simulate 7 distinct forward-progress rounds (each touching a distinct area
	// with a distinct gap) — previously hard-killed at 6/6!
	gaps := []struct {
		file, summary, gap string
	}{
		{"auth/login.go", "Auth session cookie missing HttpOnly", "Add HttpOnly flag on login cookie in auth/login.go:10"},
		{"billing/invoice.go", "Tax rounding off by 1 cent", "Round subtotal before currency format in billing/invoice.go:22"},
		{"search/index.go", "Empty query returns 500", "Handle empty search input gracefully in search/index.go:15"},
		{"ui/header.tsx", "Mobile nav overlaps logo", "Fix 390px header flex wrap in ui/header.tsx:40"},
		{"export/csv.go", "Commas in notes unescaped", "Quote CSV fields containing commas in export/csv.go:18"},
		{"notify/email.go", "Missing unsubscribe header", "Add List-Unsubscribe header in notify/email.go:31"},
		{"metrics/rollup.go", "Timezone offset off by 1h", "Normalize rollup window to UTC in metrics/rollup.go:12"},
	}
	for i, g := range gaps {
		commitFile(t, repo, g.file, fmt.Sprintf("package p\n// iteration %d\n", i+1), fmt.Sprintf("fix %s", g.file))
		if err := cmdLoopRecord(c, []string{
			"--verdict", "fail",
			"--verifier-model", "claude-sonnet-5-5",
			"--summary", g.summary,
			"--gaps", g.gap,
		}); err != nil {
			t.Fatalf("round %d fail record: %v", i+1, err)
		}
		rep := c.evalLoopStop(stopIn)
		if rep.Decision != "continue" || strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
			t.Fatalf("round %d (making real progress) must NOT fail closed, got %+v", i+1, rep)
		}
	}

	// Now simulate round 8 PASS + post-audit fix commit requiring fresh re-verification!
	commitFile(t, repo, "metrics/rollup.go", "package p\n// utc normalized\n", "fix utc rollup")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "All 7 areas verified end-to-end",
		"--evidence", "Executed real checks across auth, billing, search, mobile UI, CSV, email, and metrics",
	}); err != nil {
		t.Fatalf("round 8 pass: %v", err)
	}
	// Pre-PR audit requests one final commit after round 8 PASS:
	commitFile(t, repo, "audit/polish.go", "package p\n// post-audit fix\n", "address pre-PR audit finding")
	rep := c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "wp loop verify-prompt") {
		t.Fatalf("post-audit commit past round 6 must smoothly request fresh re-verification, got %+v", rep)
	}
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "gemini-4-neon",
		"--summary", "Fresh post-audit re-verification passed",
		"--evidence", "Verified post-audit polish commit and re-ran full behavioral suite",
	}); err != nil {
		t.Fatalf("post-audit pass: %v", err)
	}
	if stillUnmet := c.recordLoopShip("sess-nocap", repo); stillUnmet {
		t.Fatalf("expected all gates satisfied after post-audit pass + ship")
	}
	rep = c.evalLoopStop(stopIn)
	if rep.Decision != "" {
		t.Fatalf("expected clean exit after ship on verified post-audit HEAD, got %+v", rep)
	}
	_, final := findLoopKey(&c.state, "sess-nocap", repo, false)
	if final == nil || final.Status != "passed" {
		t.Fatalf("expected passed loop after 8+ rounds and post-audit commit, got %+v", final)
	}

	// Legacy state compatibility: a persisted pre-upgrade loop with max_rounds=6
	// (MaxRoundsExplicit=false) at Round=7 must NOT be blocked by the stale 6/6 cap.
	if _, err := c.armLoop("sess-legacy", repo, loopStartOpts{
		Mode: "ralph",
		Goal: "Legacy upgraded loop",
	}); err != nil {
		t.Fatal(err)
	}
	_ = c.updateState(func(s *State) {
		s.Loops["sess-legacy"].MaxRounds = 6
		s.Loops["sess-legacy"].MaxRoundsExplicit = false
		s.Loops["sess-legacy"].Round = 7
		s.Loops["sess-legacy"].TotalNudges = 50
	})
	rep = c.evalLoopStop(hookEventInput{SessionID: "sess-legacy", Cwd: repo, HookEventName: harness.EventStop})
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "wp loop verify-prompt") || strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
		t.Fatalf("legacy loop with stale MaxRounds=6 and high TotalNudges must continue to verification, got %+v", rep)
	}
}

// TestLoopGraduatedInterventionLadderOnChurn proves that whack-a-mole regex/file
// churn escalates smoothly through Level 1 (Ground & Refocus) -> Level 2
// (Architectural Reassessment & Cross-Family Handoff) -> Level 3 (Fail-Closed
// Stop), and injects churn context into verify-prompt.
func TestLoopGraduatedInterventionLadderOnChurn(t *testing.T) {
	repo := initTempGitRepo(t)
	c, out, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-churn")

	if err := cmdLoopStart(c, []string{"Extract structured dates accurately without brittle regexes"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-churn", Cwd: repo, HookEventName: harness.EventStop}

	// Round 1: initial regex attempt in extract.go -> FAIL (healthy first failure, Level 0).
	commitFile(t, repo, "internal/extract.go", "package x\nimport \"regexp\"\nvar dateRE = regexp.MustCompile(`[0-9]{4}-[0-9]{2}`)\n", "regex attempt 1")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "Date regex misses month names",
		"--gaps", "internal/extract.go:3 dateRE fails on 'Jan 2026'",
	}); err != nil {
		t.Fatal(err)
	}
	if c.state.Loops["sess-churn"].VerifyLadder.Level != loopInterventionNone {
		t.Fatalf("first normal failure must stay at Level 0, got %d", c.state.Loops["sess-churn"].VerifyLadder.Level)
	}

	// Round 2: mutate the SAME regex literal in extract.go -> heuristic-churn trips!
	// Expect Level 1 (Ground & Refocus) — NOT a hard stop!
	commitFile(t, repo, "internal/extract.go", "package x\nimport \"regexp\"\nvar dateRE = regexp.MustCompile(`([0-9]{4}-[0-9]{2}|Jan [0-9]{4})`)\n", "regex attempt 2")
	out.Reset()
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "Date regex still breaks on abbreviated formats",
		"--gaps", "internal/extract.go:3 dateRE fails on 'Feb. 2026'",
	}); err != nil {
		t.Fatal(err)
	}
	if c.state.Loops["sess-churn"].VerifyLadder.Level != loopInterventionGround {
		t.Fatalf("heuristic-churn on round 2 must trigger Level 1 (ground), got level %d\nout=%s", c.state.Loops["sess-churn"].VerifyLadder.Level, out.String())
	}
	if !strings.Contains(out.String(), "Ground & Refocus") || !strings.Contains(out.String(), "heuristic-churn") {
		t.Fatalf("expected Level 1 ground warning with heuristic-churn in record output:\n%s", out.String())
	}

	// Stop on the same failed HEAD keeps Level 1 (does NOT skip to Level 2 yet)
	// and echoes the grounding guidance.
	rep := c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Ground & Refocus") {
		t.Fatalf("expected Level 1 Ground & Refocus on Stop, got %+v", rep)
	}
	if c.state.Loops["sess-churn"].VerifyLadder.Level != loopInterventionGround {
		t.Fatalf("must not jump to Level 2 before a new round fails, got %d", c.state.Loops["sess-churn"].VerifyLadder.Level)
	}

	// verify-prompt must inject Layer 3 churn context!
	out.Reset()
	if err := cmdLoopVerifyPrompt(c, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Loop Health & Churn Context") || !strings.Contains(out.String(), "internal/extract.go") {
		t.Fatalf("verify-prompt missing Layer 3 churn context:\n%s", out.String())
	}

	// Round 3: agent STILL mutates the same regex literal -> persists after Level 1!
	// Expect Level 2 (Architectural Reassessment & Cross-Family Handoff).
	commitFile(t, repo, "internal/extract.go", "package x\nimport \"regexp\"\nvar dateRE = regexp.MustCompile(`([0-9]{4}-[0-9]{2}|(Jan|Feb)\\.? [0-9]{4})`)\n", "regex attempt 3")
	out.Reset()
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "Date regex still failing edge cases",
		"--gaps", "internal/extract.go:3 dateRE fails on 'March 3, 2026'",
	}); err != nil {
		t.Fatal(err)
	}
	if c.state.Loops["sess-churn"].VerifyLadder.Level != loopInterventionReassess {
		t.Fatalf("persistent churn after Level 1 must escalate to Level 2 (reassess), got %d", c.state.Loops["sess-churn"].VerifyLadder.Level)
	}
	if !strings.Contains(out.String(), "Architectural Reassessment & Handoff") || !strings.Contains(out.String(), "already used: [claude]") {
		t.Fatalf("expected Level 2 architectural reassessment + cross-family hint:\n%s", out.String())
	}

	// Recording an architectural reassessment checkpoint surfaces in status & verify-prompt
	// without resetting the intervention level (anti-gaming).
	if err := cmdLoopReassess(c, []string{"--summary", "Switching from regex to structured date parser", "--handoff-model", "gemini-4-neon"}); err != nil {
		t.Fatalf("cmdLoopReassess: %v", err)
	}
	if c.state.Loops["sess-churn"].VerifyLadder.Level != loopInterventionReassess {
		t.Fatalf("wp loop reassess must not bypass intervention level, got %d", c.state.Loops["sess-churn"].VerifyLadder.Level)
	}
	out.Reset()
	if err := cmdLoopVerifyPrompt(c, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Switching from regex to structured date parser") {
		t.Fatalf("verify-prompt should show recorded reassessment:\n%s", out.String())
	}

	// Round 4: agent STILL churns on the same regex -> persists after Level 2!
	// Next Stop must escalate to Level 3 (fail-closed exhausted_notice) and then disarm cleanly.
	commitFile(t, repo, "internal/extract.go", "package x\nimport \"regexp\"\nvar dateRE = regexp.MustCompile(`([0-9]{4}-[0-9]{2}|(Jan|Feb|Mar)\\.? [0-9]{4})`)\n", "regex attempt 4")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "gemini-4-neon",
		"--summary", "Still patching dateRE regex instead of parser",
		"--gaps", "internal/extract.go:3 dateRE fails on ISO timestamps",
	}); err != nil {
		t.Fatal(err)
	}
	rep = c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Do NOT claim the goal is complete") || !strings.Contains(rep.Reason, "persistent loop health failure") {
		t.Fatalf("expected Level 3 fail-closed escalation after Level 1 + Level 2 failed to break churn, got %+v", rep)
	}
	// Second Stop disarms cleanly with status=exhausted.
	rep = c.evalLoopStop(stopIn)
	if rep.Decision != "" || c.state.Loops["sess-churn"].Status != "exhausted" {
		t.Fatalf("expected clean release + exhausted status, got rep=%+v status=%s", rep, c.state.Loops["sess-churn"].Status)
	}
}

// TestLoopTreeOscillationAndScopeDriftSignals proves deterministic detection of
// A -> B -> A tree reverts, added test skips, explicit --drift, and identical
// check-failure stagnation, plus clean recovery when a real fix passes.
func TestLoopTreeOscillationAndScopeDriftSignals(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-osc")

	if err := cmdLoopStart(c, []string{"Fix parser edge cases"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-osc", Cwd: repo, HookEventName: harness.EventStop}

	// Commit A -> fail, Commit B -> fail (different gap), Commit C (reverts back to tree A!)
	commitFile(t, repo, "parser.go", "package p\nconst v = 1\n", "state A")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Empty input panic", "--gaps", "Handle nil slice"}); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, "parser.go", "package p\nconst v = 2\n", "state B")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Unicode token wrong", "--gaps", "Decode UTF-8 runes"}); err != nil {
		t.Fatal(err)
	}
	// Revert back to state A's exact content (new commit SHA, identical git tree!).
	commitFile(t, repo, "parser.go", "package p\nconst v = 1\n", "revert back to state A")
	rep := c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "oscillation") || !strings.Contains(rep.Reason, "Ground & Refocus") {
		t.Fatalf("expected immediate oscillation detection on A->B->A tree revert, got %+v", rep)
	}

	// Test-skip / scope drift detection: adding a test skip in a failing commit trips scope_drift.
	skipSnippet := "package p\nimport \"testing\"\nfunc TestEdge(t *testing.T) { " + "t." + "Skip(\"flaky\") }\n"
	commitFile(t, repo, "parser_test.go", skipSnippet, "skip failing test")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Test skipped instead of fixed", "--gaps", "Fix parser edge case"}); err != nil {
		t.Fatal(err)
	}
	h := analyzeLoopHealth(c.state.Loops["sess-osc"], repo, gitCurrentHead(repo))
	if !h.Tripped || !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigScopeDrift)) {
		t.Fatalf("expected scope_drift when t.Skip added in failing round, got %+v", h)
	}

	// Recovery: fixing the real issue and recording PASS resets all ladders to 0!
	commitFile(t, repo, "parser_test.go", "package p\nimport \"testing\"\nfunc TestEdge(t *testing.T) {}\n", "restore test")
	commitFile(t, repo, "parser.go", "package p\nconst v = 3\n", "real fix")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "gemini-4-neon",
		"--summary", "Real fix verified with restored tests",
		"--evidence", "Ran full parser tests without skips and verified UTF-8 + nil inputs",
	}); err != nil {
		t.Fatal(err)
	}
	if c.state.Loops["sess-osc"].maxInterventionLevel() != loopInterventionNone {
		t.Fatalf("PASS must reset all intervention ladders to 0, got %d", c.state.Loops["sess-osc"].maxInterventionLevel())
	}
}

// TestLoopCheckSameErrorStagnationEscalation proves that repeating the same
// normalized reality-probe error with varying timestamps/durations across
// commits triggers Level 1 -> Level 2 -> Level 3, while changing error output
// resets CheckSameErrStreak cleanly.
func TestLoopCheckSameErrorStagnationEscalation(t *testing.T) {
	repo := initTempGitRepo(t)
	runFile := filepath.Join(t.TempDir(), "run.txt")
	modeFile := filepath.Join(t.TempDir(), "mode.txt")
	probePath := filepath.Join(repo, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then echo 'completely different database schema mismatch' >&2; exit 1; fi\nc=$(cat %q 2>/dev/null || echo 0)\nc=$((c+1))\necho $c > %q\necho \"ECONNREFUSED 127.0.0.1:5432 at 2026-12-23T10:00:0${c}Z (${c}5ms)\" >&2\nexit 1\n", modeFile, runFile, runFile)
	if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, ".waypoint/verify", probe, "add failing probe")

	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-chk")
	if err := cmdLoopStart(c, []string{"Make probe pass"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-chk", Cwd: repo, HookEventName: harness.EventStop}

	// Changing error output resets CheckSameErrStreak to 1!
	commitFile(t, repo, "work.txt", "try 0\n", "attempt 0")
	_ = cmdLoopCheck(c, nil)
	_ = os.WriteFile(modeFile, []byte("diff"), 0o644)
	commitFile(t, repo, "work.txt", "try 0b\n", "attempt 0b")
	_ = cmdLoopCheck(c, nil)
	if streak := c.state.Loops["sess-chk"].CheckSameErrStreak; streak != 1 {
		t.Fatalf("different error output must reset CheckSameErrStreak to 1, got %d", streak)
	}
	_ = os.Remove(modeFile)

	// 3 failing check runs across 3 distinct commits with varying timestamps/durations -> Level 1 ground!
	for i := 1; i <= 3; i++ {
		commitFile(t, repo, "work.txt", fmt.Sprintf("try %d\n", i), fmt.Sprintf("attempt %d", i))
		if err := cmdLoopCheck(c, nil); err == nil {
			t.Fatalf("expected check to fail on attempt %d", i)
		}
	}
	rep := c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Ground & Refocus") || !strings.Contains(rep.Reason, "same error output") {
		t.Fatalf("expected Level 1 ground on 3 identical normalized check failures, got %+v", rep)
	}

	// 4th identical check failure -> Level 2 architectural reassessment!
	commitFile(t, repo, "work.txt", "try 4\n", "attempt 4")
	_ = cmdLoopCheck(c, nil)
	rep = c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Architectural Reassessment & Handoff") {
		t.Fatalf("expected Level 2 reassess on 4th identical check failure, got %+v", rep)
	}

	// 5th identical check failure -> Level 3 fail-closed stop!
	commitFile(t, repo, "work.txt", "try 5\n", "attempt 5")
	_ = cmdLoopCheck(c, nil)
	rep = c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
		t.Fatalf("expected Level 3 fail-closed escalation on 5th identical check failure, got %+v", rep)
	}
}

// TestLoopShrinkingMultiGapCountsAsForwardProgress proves that closing 1 of 2
// gaps across consecutive rounds does NOT falsely trip recurring_gap.
func TestLoopShrinkingMultiGapCountsAsForwardProgress(t *testing.T) {
	l := &sessionLoop{
		OriginalGoal: "Fix auth and layout",
		History: []loopRoundRecord{
			{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "Two gaps remain", Gaps: "Missing CSRF validation on POST; Mobile drawer overflows at 390px"},
			{Round: 2, HeadSHA: "2222222", Verdict: "fail", Summary: "One gap remains", Gaps: "Mobile drawer overflows at 390px"},
		},
	}
	h := analyzeLoopHealth(l, "", "2222222")
	if h.Tripped {
		t.Fatalf("shrinking gap count (2 -> 1) is forward progress and must not trip churn: %+v", h)
	}

	// If the remaining single gap STILL persists on round 3 without shrinking, THEN trip recurring_gap!
	l.History = append(l.History, loopRoundRecord{
		Round: 3, HeadSHA: "3333333", Verdict: "fail", Summary: "Still overflowing", Gaps: "Mobile drawer overflows at 390px",
	})
	h = analyzeLoopHealth(l, "", "3333333")
	if !h.Tripped || !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigRecurringGap)) {
		t.Fatalf("expected recurring_gap when same gap persists into round 3, got %+v", h)
	}
}

// TestLoopAudit5808SingleFileDifferentGapsNeverFailCloses proves 5808.2:
// A focused bugfix staying inside one file (parser.go) across 6+ rounds where
// each round fixes its prior defect and raises a DIFFERENT remaining gap must
// NEVER fail-close via file_churn/hunk_churn alone (advisory only).
func TestLoopAudit5808SingleFileDifferentGapsNeverFailCloses(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-singlefile")

	if err := cmdLoopStart(c, []string{"Fix all edge cases in parser.go"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-singlefile", Cwd: repo, HookEventName: harness.EventStop}

	cases := []struct {
		summary, gap string
	}{
		{"Nil slice panic", "parser.go:10 panics when tokens slice is nil"},
		{"Quoted string escape", "parser.go:18 drops escaped double quotes inside string literals"},
		{"UTF-8 BOM handling", "parser.go:25 leaves leading UTF-8 byte-order mark in first key"},
		{"Trailing comma", "parser.go:31 rejects valid trailing comma in multiline list"},
		{"Comment before EOF", "parser.go:40 fails when final comment has no trailing newline"},
		{"Nested bracket depth", "parser.go:44 miscounts nested array bracket depth"},
	}
	for i, tc := range cases {
		commitFile(t, repo, "parser.go", fmt.Sprintf("package p\n// fix %d\n", i+1), fmt.Sprintf("fix %d", i+1))
		if err := cmdLoopRecord(c, []string{
			"--verdict", "fail",
			"--verifier-model", "claude-sonnet-5-5",
			"--summary", tc.summary,
			"--gaps", tc.gap,
		}); err != nil {
			t.Fatalf("round %d record: %v", i+1, err)
		}
		rep := c.evalLoopStop(stopIn)
		if rep.Decision != "continue" || strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
			t.Fatalf("single-file forward progress round %d must NOT fail-close on file/hunk churn alone, got %+v", i+1, rep)
		}
	}
}

// TestLoopAudit5808RecurringGapAllowsTwoCommitFixBeforeEscalating proves 5808.1:
// On advancing commits (different HEAD each round), 2 consecutive fails on a
// hard single gap stay at Level 0 (no hair-trigger escalation); 3rd triggers
// Level 1 (ground), 4th Level 2 (reassess), 5th Level 3 (fail-closed stop).
func TestLoopAudit5808RecurringGapAllowsTwoCommitFixBeforeEscalating(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-recgap")

	if err := cmdLoopStart(c, []string{"Fix nil slice handling in parser"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-recgap", Cwd: repo, HookEventName: harness.EventStop}

	// Rounds 1 & 2 on distinct commits: must stay Level 0 (normal iterative fixing).
	for i := 1; i <= 2; i++ {
		commitFile(t, repo, "parser.go", fmt.Sprintf("package p\nvar step = %d\n", i), fmt.Sprintf("partial fix %d", i))
		if err := cmdLoopRecord(c, []string{
			"--verdict", "fail",
			"--verifier-model", "claude-sonnet-5-5",
			"--summary", "Nil slice still fails",
			"--gaps", "Handle nil slice in parser.go:10",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.state.Loops["sess-recgap"].VerifyLadder.Level; got != loopInterventionNone {
		t.Fatalf("2 advancing commits on one gap must stay at Level 0, got level %d", got)
	}

	// Round 3: still same gap -> Level 1 (ground).
	commitFile(t, repo, "parser.go", "package p\nvar step = 3\n", "partial fix 3")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nil slice still fails", "--gaps", "Handle nil slice in parser.go:10"}); err != nil {
		t.Fatal(err)
	}
	if got := c.state.Loops["sess-recgap"].VerifyLadder.Level; got != loopInterventionGround {
		t.Fatalf("3rd advancing fail on same gap must reach Level 1, got %d", got)
	}

	// Round 4: still same gap -> Level 2 (reassess/handoff), NOT fail-closed yet!
	commitFile(t, repo, "parser.go", "package p\nvar step = 4\n", "partial fix 4")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nil slice still fails", "--gaps", "Handle nil slice in parser.go:10"}); err != nil {
		t.Fatal(err)
	}
	rep := c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Architectural Reassessment & Handoff") || strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
		t.Fatalf("4th fail on same gap should be Level 2 reassess (not fail-closed), got %+v", rep)
	}

	// Round 5: still same gap after Level 1 + Level 2 -> Level 3 fail-closed stop.
	commitFile(t, repo, "parser.go", "package p\nvar step = 5\n", "partial fix 5")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nil slice still fails", "--gaps", "Handle nil slice in parser.go:10"}); err != nil {
		t.Fatal(err)
	}
	rep = c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
		t.Fatalf("5th fail on same gap after Level 1 + Level 2 must fail-close, got %+v", rep)
	}
}

// TestLoopAudit5808CheckCounterEmptyAndErrorCycleEscalation proves 5808.3:
// Failing checks with changing numeric counters, empty output, or oscillating
// error messages (E1 -> E2 -> E1) trip health and escalate cleanly through
// Level 1 -> Level 2 -> Level 3 instead of looping forever at Round 1.
func TestLoopAudit5808CheckCounterEmptyAndErrorCycleEscalation(t *testing.T) {
	// Subcase A: probe prints incrementing counter each run.
	t.Run("counter_output", func(t *testing.T) {
		repo := initTempGitRepo(t)
		counterFile := filepath.Join(t.TempDir(), "count.txt")
		probePath := filepath.Join(repo, ".waypoint", "verify")
		if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
			t.Fatal(err)
		}
		probe := fmt.Sprintf("#!/bin/sh\nc=$(cat %q 2>/dev/null || echo 0)\nc=$((c+1))\necho $c > %q\necho \"probe failure run #$c at line $((10+c))\" >&2\nexit 1\n", counterFile, counterFile)
		if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, ".waypoint/verify", probe, "add counter probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-counter")
		if err := cmdLoopStart(c, []string{"Make counter probe pass"}); err != nil {
			t.Fatal(err)
		}
		stopIn := hookEventInput{SessionID: "sess-counter", Cwd: repo, HookEventName: harness.EventStop}

		var gotFailClosed bool
		for i := 1; i <= 6; i++ {
			commitFile(t, repo, "work.txt", fmt.Sprintf("v%d\n", i), fmt.Sprintf("commit %d", i))
			_ = cmdLoopCheck(c, nil)
			rep := c.evalLoopStop(stopIn)
			if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
				gotFailClosed = true
				break
			}
		}
		if !gotFailClosed {
			t.Fatalf("counter-printing failing probe must escalate and fail-close, never loop forever")
		}
	})

	// Subcase B: probe exits 1 with completely empty output.
	t.Run("empty_output", func(t *testing.T) {
		repo := initTempGitRepo(t)
		probePath := filepath.Join(repo, ".waypoint", "verify")
		if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
			t.Fatal(err)
		}
		probe := "#!/bin/sh\nexit 1\n"
		if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, ".waypoint/verify", probe, "add silent failing probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-empty")
		if err := cmdLoopStart(c, []string{"Make silent probe pass"}); err != nil {
			t.Fatal(err)
		}
		stopIn := hookEventInput{SessionID: "sess-empty", Cwd: repo, HookEventName: harness.EventStop}

		var gotFailClosed bool
		for i := 1; i <= 6; i++ {
			commitFile(t, repo, "work.txt", fmt.Sprintf("v%d\n", i), fmt.Sprintf("commit %d", i))
			_ = cmdLoopCheck(c, nil)
			rep := c.evalLoopStop(stopIn)
			if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
				gotFailClosed = true
				break
			}
		}
		if !gotFailClosed {
			t.Fatalf("empty-output failing probe must escalate and fail-close")
		}
	})

	// Subcase C: probe alternates between two distinct errors E1 -> E2 -> E1 -> E2 -> E1 (whack-a-mole cycle).
	t.Run("error_cycle", func(t *testing.T) {
		repo := initTempGitRepo(t)
		toggleFile := filepath.Join(t.TempDir(), "toggle.txt")
		probePath := filepath.Join(repo, ".waypoint", "verify")
		if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
			t.Fatal(err)
		}
		probe := fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then rm -f %q; echo 'alpha auth failure' >&2; else touch %q; echo 'beta database timeout' >&2; fi\nexit 1\n", toggleFile, toggleFile, toggleFile)
		if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, ".waypoint/verify", probe, "add alternating probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-cycle")
		if err := cmdLoopStart(c, []string{"Make alternating probe pass"}); err != nil {
			t.Fatal(err)
		}
		stopIn := hookEventInput{SessionID: "sess-cycle", Cwd: repo, HookEventName: harness.EventStop}

		var gotFailClosed bool
		for i := 1; i <= 6; i++ {
			commitFile(t, repo, "work.txt", fmt.Sprintf("v%d\n", i), fmt.Sprintf("commit %d", i))
			_ = cmdLoopCheck(c, nil)
			rep := c.evalLoopStop(stopIn)
			if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
				gotFailClosed = true
				break
			}
		}
		if !gotFailClosed {
			t.Fatalf("alternating E1->E2->E1 failing probe must trip oscillation and fail-close")
		}
	})
}

// TestLoopAudit5808IgnoredGateAcrossNewCommitsEscalates proves 5808.4:
// Repeatedly committing a new HEAD while ignoring a requested gate (check or
// verify) without ever running it cannot bypass detection forever; running the
// gate resets IgnoredStageStreak cleanly.
func TestLoopAudit5808IgnoredGateAcrossNewCommitsEscalates(t *testing.T) {
	repo := initTempGitRepo(t)
	probePath := filepath.Join(repo, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(probePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, ".waypoint/verify", "#!/bin/sh\nexit 0\n", "add passing probe")

	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-ignore")
	if err := cmdLoopStart(c, []string{"Never skip check gate"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-ignore", Cwd: repo, HookEventName: harness.EventStop}

	var gotGround, gotReassess, gotFailClosed bool
	for i := 1; i <= 6; i++ {
		commitFile(t, repo, "ignored.txt", fmt.Sprintf("commit %d without running check\n", i), fmt.Sprintf("ignore %d", i))
		rep := c.evalLoopStop(stopIn)
		if strings.Contains(rep.Reason, "Ground & Refocus") {
			gotGround = true
		}
		if strings.Contains(rep.Reason, "Architectural Reassessment") {
			gotReassess = true
		}
		if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
			gotFailClosed = true
			break
		}
	}
	if !gotGround || !gotReassess || !gotFailClosed {
		t.Fatalf("ignoring check gate across new commits must walk ground -> reassess -> fail-close; got ground=%v reassess=%v failClosed=%v", gotGround, gotReassess, gotFailClosed)
	}
}

// TestLoopAudit5813HistorySignalsClearWhenLatestRoundBreaksChurn proves 5813.1:
// A historical A->B->A revert or earlier regex churn must NOT poison later
// healthy rounds that touch different areas/gaps.
func TestLoopAudit5813HistorySignalsClearWhenLatestRoundBreaksChurn(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-clear")

	if err := cmdLoopStart(c, []string{"Fix parser and auth issues"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-clear", Cwd: repo, HookEventName: harness.EventStop}

	// Rounds 1-3: A -> B -> A revert triggers oscillation at Round 3 (Level 1).
	commitFile(t, repo, "parser.go", "package p\nconst v = 1\n", "state A")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Parser token issue", "--gaps", "Handle escaped quotes in parser.go:10"}); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, "parser.go", "package p\nconst v = 2\n", "state B")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Parser UTF-8 issue", "--gaps", "Decode runes in parser.go:20"}); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, "parser.go", "package p\nconst v = 1\n", "revert A")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Reverted parser fix", "--gaps", "Restore UTF-8 handling in parser.go:20"}); err != nil {
		t.Fatal(err)
	}
	if c.state.Loops["sess-clear"].VerifyLadder.Level != loopInterventionGround {
		t.Fatalf("expected Level 1 on A->B->A revert, got %d", c.state.Loops["sess-clear"].VerifyLadder.Level)
	}

	// Rounds 4 & 5: agent breaks out of revert and moves on to completely unrelated healthy fixes!
	commitFile(t, repo, "auth.go", "package p\nfunc auth() {}\n", "fix auth")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Auth cookie flag missing", "--gaps", "Set HttpOnly in auth.go:2"}); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, "billing.go", "package p\nfunc bill() {}\n", "fix billing")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Invoice rounding off", "--gaps", "Round cents in billing.go:2"}); err != nil {
		t.Fatal(err)
	}
	rep := c.evalLoopStop(stopIn)
	if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
		t.Fatalf("stale historical oscillation must not fail-close later healthy rounds, got %+v", rep)
	}
	if c.state.Loops["sess-clear"].VerifyLadder.Level != loopInterventionNone {
		t.Fatalf("2 consecutive clean rounds must decay VerifyLadder back to 0, got %d", c.state.Loops["sess-clear"].VerifyLadder.Level)
	}
}

// TestLoopAudit5813DirtyGateResetsOnCommit proves 5813.2:
// Stopping with a dirty tree, committing, recording FAIL, and repeating across
// 5+ rounds must NOT accumulate IgnoredStageStreak or fail-close.
func TestLoopAudit5813DirtyGateResetsOnCommit(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-dirty-ok")

	if err := cmdLoopStart(c, []string{"Complete multi-round feature"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-dirty-ok", Cwd: repo, HookEventName: harness.EventStop}

	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("f%d.go", i)
		if err := os.WriteFile(filepath.Join(repo, name), []byte(fmt.Sprintf("package p\nvar v%d = %d\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
		rep := c.evalLoopStop(stopIn)
		if rep.Decision != "continue" || strings.Contains(rep.Reason, "Do NOT claim the goal is complete") || strings.Contains(rep.Reason, "was not executed") {
			t.Fatalf("round %d dirty stop after committing previous round must not trip ignored_gate, got %+v", i, rep)
		}
		commitFile(t, repo, name, fmt.Sprintf("package p\nvar v%d = %d\n", i, i), fmt.Sprintf("commit %d", i))
		if err := cmdLoopRecord(c, []string{
			"--verdict", "fail",
			"--verifier-model", "claude-sonnet-5-5",
			"--summary", fmt.Sprintf("Remaining feature piece %d", i),
			"--gaps", fmt.Sprintf("Implement module part %d in %s:2", i, name),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestLoopAudit5813ShrinkingCheckErrorCountsNotStagnation proves 5813.3:
// Steadily falling error counts (50 -> 30 -> 12 -> 5 -> 2 errors) must NOT
// hash identically or fail-close as stagnation.
func TestLoopAudit5813ShrinkingCheckErrorCountsNotStagnation(t *testing.T) {
	repo := initTempGitRepo(t)
	countFile := filepath.Join(t.TempDir(), "errs.txt")
	probePath := filepath.Join(repo, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := fmt.Sprintf("#!/bin/sh\necho \"FAIL: $(cat %q) errors remaining\" >&2\nexit 1\n", countFile)
	if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, ".waypoint/verify", probe, "add shrinking-count probe")

	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-shrink-chk")
	if err := cmdLoopStart(c, []string{"Fix all type errors"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-shrink-chk", Cwd: repo, HookEventName: harness.EventStop}

	for i, n := range []int{50, 30, 12, 5, 2} {
		if err := os.WriteFile(countFile, []byte(fmt.Sprintf("%d", n)), 0o644); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "work.go", fmt.Sprintf("package p\n// %d left\n", n), fmt.Sprintf("fix batch %d", i+1))
		_ = cmdLoopCheck(c, nil)
		rep := c.evalLoopStop(stopIn)
		if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") || strings.Contains(rep.Reason, "same error output") {
			t.Fatalf("shrinking error count (%d errors) must NOT trip check stagnation, got %+v", n, rep)
		}
	}
}

// TestLoopAudit5813DiffBasedRegexChurnWithoutKeywordInSummary proves 5813.4:
// Mutating the same regex literal across 2 consecutive review-fix commits
// (after the initial authoring commit) trips heuristic-churn from the git diff
// even when summaries never mention "regex", and clears once a later round
// moves off that regex (5813.1).
func TestLoopAudit5813DiffBasedRegexChurnWithoutKeywordInSummary(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-diffre")

	if err := cmdLoopStart(c, []string{"Parse user dates accurately"}); err != nil {
		t.Fatal(err)
	}
	// Commit 1: initial authoring commit.
	commitFile(t, repo, "internal/dates.go", "package x\nimport \"regexp\"\nvar pat = regexp.MustCompile(`[0-9]{4}-[0-9]{2}`)\n", "initial parser")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "Month names not matched",
		"--gaps", "internal/dates.go:3 fails on Jan 2026",
	}); err != nil {
		t.Fatal(err)
	}
	// Commit 2: 1st review-fix commit mutating pat.
	commitFile(t, repo, "internal/dates.go", "package x\nimport \"regexp\"\nvar pat = regexp.MustCompile(`([0-9]{4}-[0-9]{2}|Jan [0-9]{4})`)\n", "fix attempt 1")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "Abbreviated months still broken",
		"--gaps", "internal/dates.go:3 fails on Feb. 2026",
	}); err != nil {
		t.Fatal(err)
	}
	// Commit 3: 2nd consecutive review-fix commit mutating the SAME pat literal.
	commitFile(t, repo, "internal/dates.go", "package x\nimport \"regexp\"\nvar pat = regexp.MustCompile(`([0-9]{4}-[0-9]{2}|(Jan|Feb)\\.? [0-9]{4})`)\n", "fix attempt 2")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "March dates still broken",
		"--gaps", "internal/dates.go:3 fails on Mar 2026",
	}); err != nil {
		t.Fatal(err)
	}
	h := analyzeLoopHealth(c.state.Loops["sess-diffre"], repo, gitCurrentHead(repo))
	if !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigHeuristicChurn)) {
		t.Fatalf("diff-based heuristic-churn must fire without 'regex' in summary, got %+v", h)
	}

	// Commit 4: agent moves off regex to an unrelated clean fix -> heuristic-churn clears!
	commitFile(t, repo, "internal/other.go", "package x\nfunc helper() {}\n", "fix unrelated helper")
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "claude-sonnet-5-5",
		"--summary", "Formatting helper needs trim",
		"--gaps", "internal/other.go:2 trim trailing space",
	}); err != nil {
		t.Fatal(err)
	}
	h2 := analyzeLoopHealth(c.state.Loops["sess-diffre"], repo, gitCurrentHead(repo))
	if strings.Contains(strings.Join(h2.signalKinds(), ","), string(loopSigHeuristicChurn)) {
		t.Fatalf("heuristic-churn must clear when latest round stops mutating the regex, got %+v", h2)
	}
}

// TestLoopAudit5813NegatedDriftAndSingleCheckAfterLevel2AndAlternatingStages
// proves 5813.6, 5813.7, 5813.8, 5813.9, 5813.15, 5813.16, 5813.21, 5813.22,
// 5813.26, 5813.27, and 5813.38.
func TestLoopAudit5813NegatedDriftAndEdgeCases(t *testing.T) {
	// 5813.7: Negated drift phrasing and "turn off task notifications" must NOT trip scope_drift.
	l := &sessionLoop{
		OriginalGoal: "Turn off task notifications when muted",
		History: []loopRoundRecord{
			{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "Nil case panics; no scope drift and no unrelated changes", Gaps: "Fix turn off task notifications toggle"},
		},
	}
	if h := analyzeLoopHealth(l, "", "1111111"); h.Tripped {
		t.Fatalf("negated drift phrasing must not trip scope_drift, got %+v", h)
	}

	// 5813.16: Goal saying "do not skip" must NOT suppress test-skip drift detection.
	l2 := &sessionLoop{
		OriginalGoal: "Fix flaky integration test and do not skip it",
		History: []loopRoundRecord{
			{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "Still failing", AddedSkips: []string{"foo_test.go"}},
		},
	}
	if h := analyzeLoopHealth(l2, "", "1111111"); !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigScopeDrift)) {
		t.Fatalf("negated 'do not skip' goal must still flag AddedSkips as scope_drift, got %+v", h)
	}

	// 5813.8: Alternating dirty <-> clean verify Stops without ever recording a verdict must fail-close.
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-alt")
	if err := cmdLoopStart(c, []string{"Alternating stages test"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-alt", Cwd: repo, HookEventName: harness.EventStop}
	altFile := filepath.Join(repo, "toggle.tmp")
	var altClosed bool
	for i := 0; i < 15; i++ {
		if i%2 == 0 {
			_ = os.WriteFile(altFile, []byte("x"), 0o644)
		} else {
			_ = os.Remove(altFile)
		}
		rep := c.evalLoopStop(stopIn)
		if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
			altClosed = true
			break
		}
	}
	_ = os.Remove(altFile)
	if !altClosed {
		t.Fatalf("alternating dirty <-> verify Stops without ever recording a verdict must fail-close")
	}

	// 5813.6: Single failed check after verifier-driven Level 2 must NOT immediately fail-close.
	repo2 := initTempGitRepo(t)
	probePath := filepath.Join(repo2, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := "#!/bin/sh\nif [ ! -f .ok ]; then echo 'compile typo' >&2; exit 1; fi\nexit 0\n"
	if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo2, ".waypoint/verify", probe, "add probe")
	commitFile(t, repo2, ".ok", "ok\n", "pass initially")
	c2, _, _ := newLoopTestCLI(t)
	t.Chdir(repo2)
	t.Setenv("WAYPOINT_SESSION", "sess-l2chk")
	if err := cmdLoopStart(c2, []string{"Fix parser cleanly"}); err != nil {
		t.Fatal(err)
	}
	// Reach verifier-driven Level 2 via 4 fails on same recurring gap.
	for i := 1; i <= 4; i++ {
		commitFile(t, repo2, "p.go", fmt.Sprintf("package p\nvar x = %d\n", i), fmt.Sprintf("try %d", i))
		_ = cmdLoopCheck(c2, nil)
		_ = cmdLoopRecord(c2, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nil slice fails", "--gaps", "Handle nil slice in p.go:2"})
	}
	if c2.state.Loops["sess-l2chk"].VerifyLadder.Level != loopInterventionReassess {
		t.Fatalf("expected Level 2 before single failed check, got %d", c2.state.Loops["sess-l2chk"].VerifyLadder.Level)
	}
	// Break check once (compile typo) and Stop -> must NOT immediately fail-close!
	_ = os.Remove(filepath.Join(repo2, ".ok"))
	commitFile(t, repo2, "p.go", "package p\nvar x = 5\n", "typo commit")
	_ = cmdLoopCheck(c2, nil)
	rep := c2.evalLoopStop(hookEventInput{SessionID: "sess-l2chk", Cwd: repo2, HookEventName: harness.EventStop})
	if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
		t.Fatalf("single failed check after verifier-driven Level 2 must not fail-close immediately, got %+v", rep)
	}

	// 5813.9: 3 dirty check failures with different outputs must NOT trip "same HEAD" stagnation.
	repo3 := initTempGitRepo(t)
	errFile := filepath.Join(t.TempDir(), "msg.txt")
	p3 := filepath.Join(repo3, ".waypoint", "verify")
	_ = os.MkdirAll(filepath.Dir(p3), 0o755)
	ps3 := fmt.Sprintf("#!/bin/sh\ncat %q >&2\nexit 1\n", errFile)
	_ = os.WriteFile(p3, []byte(ps3), 0o755)
	commitFile(t, repo3, ".waypoint/verify", ps3, "add probe")
	c3, _, _ := newLoopTestCLI(t)
	t.Chdir(repo3)
	t.Setenv("WAYPOINT_SESSION", "sess-dirtychk")
	_ = cmdLoopStart(c3, []string{"Edit and test before committing"})
	for i, msg := range []string{"alpha error", "beta error", "gamma error"} {
		_ = os.WriteFile(errFile, []byte(msg+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(repo3, "wip.go"), []byte(fmt.Sprintf("package p // %d\n", i)), 0o644)
		_ = cmdLoopCheck(c3, nil)
	}
	if h := analyzeLoopHealth(c3.state.Loops["sess-dirtychk"], repo3, gitCurrentHead(repo3)); h.Tripped {
		t.Fatalf("3 dirty check edits with distinct errors must not trip same-HEAD stagnation, got %+v", h)
	}

	// 5813.15: --handoff-model recorded via wp loop reassess must appear in loopTriedFamilies.
	if err := cmdLoopReassess(c3, []string{"--summary", "Switching architecture to structured parser", "--handoff-model", "gemini-4-neon"}); err != nil {
		t.Fatalf("cmdLoopReassess: %v", err)
	}
	if fams := loopTriedFamilies(c3.state.Loops["sess-dirtychk"]); !strings.Contains(strings.Join(fams, ","), "gemini") {
		t.Fatalf("expected --handoff-model family 'gemini' in loopTriedFamilies, got %v", fams)
	}

	// 5813.22: Legacy pre-upgrade loop with explicit max_rounds=3 (!= old default 6) is preserved.
	legExplicit := &sessionLoop{MaxRounds: 3, MaxRoundsExplicit: false}
	if got := legExplicit.effectiveMaxRounds(); got != 3 {
		t.Fatalf("legacy explicit max_rounds=3 must be preserved on upgrade, got %d", got)
	}
	legDefault := &sessionLoop{MaxRounds: 6, MaxRoundsExplicit: false}
	if got := legDefault.effectiveMaxRounds(); got != 0 {
		t.Fatalf("legacy default max_rounds=6 must become unlimited on upgrade, got %d", got)
	}

	// 5813.26 & 5813.27: --max-rounds 0 / negative and reassess short summary.
	if _, err := parseLoopPromptFlags("ralph", "--max-rounds -1 goal"); err == nil {
		t.Fatalf("expected error on --max-rounds -1")
	}
	if opts, err := parseLoopPromptFlags("ralph", "--max-rounds 0 goal"); err != nil || opts.MaxRounds != 0 {
		t.Fatalf("expected --max-rounds 0 unlimited, got opts=%+v err=%v", opts, err)
	}
	if err := cmdLoopReassess(c3, []string{"--summary", "too short"}); err == nil {
		t.Fatalf("expected usage error for short reassess --summary")
	}

	// 5813.21: Test skip in z_test.go past an 80 KiB change in a.go must still be detected.
	repo4 := initTempGitRepo(t)
	c4, _, _ := newLoopTestCLI(t)
	t.Chdir(repo4)
	t.Setenv("WAYPOINT_SESSION", "sess-bigdiff")
	_ = cmdLoopStart(c4, []string{"Fix big file without skipping tests"})
	bigPayload := "package p\nvar big = `" + strings.Repeat("abcdefghij\n", 8000) + "`\n"
	skipPayload := "package p\nimport \"testing\"\nfunc TestZ(t *testing.T) { " + "t." + "Skip(\"later\") }\n"
	_ = os.WriteFile(filepath.Join(repo4, "a.go"), []byte(bigPayload), 0o644)
	_ = os.WriteFile(filepath.Join(repo4, "z_test.go"), []byte(skipPayload), 0o644)
	commitFile(t, repo4, "a.go", bigPayload, "add large a.go")
	commitFile(t, repo4, "z_test.go", skipPayload, "skip z_test.go")
	if err := cmdLoopRecord(c4, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Still broken", "--gaps", "Fix z"}); err != nil {
		t.Fatal(err)
	}
	if hist := c4.state.Loops["sess-bigdiff"].History; len(hist) == 0 || len(hist[0].AddedSkips) == 0 || hist[0].AddedSkips[0] != "z_test.go" {
		t.Fatalf("expected AddedSkips=[z_test.go] past 64KiB diff, got %+v", hist)
	}

	// 5813.38: Passing check on a dirty tree must NOT clear CheckFailStreak / CheckHistory.
	repo5 := initTempGitRepo(t)
	p5 := filepath.Join(repo5, ".waypoint", "verify")
	_ = os.MkdirAll(filepath.Dir(p5), 0o755)
	ps5 := "#!/bin/sh\nif [ ! -f .ok ]; then echo 'fail' >&2; exit 1; fi\nexit 0\n"
	_ = os.WriteFile(p5, []byte(ps5), 0o755)
	commitFile(t, repo5, ".waypoint/verify", ps5, "add probe")
	c5, _, _ := newLoopTestCLI(t)
	t.Chdir(repo5)
	t.Setenv("WAYPOINT_SESSION", "sess-dirtypass")
	_ = cmdLoopStart(c5, []string{"Keep streak until clean pass"})
	_ = cmdLoopCheck(c5, nil) // fails cleanly -> CheckFailStreak = 1
	_ = os.WriteFile(filepath.Join(repo5, ".ok"), []byte("ok\n"), 0o644)
	if err := cmdLoopCheck(c5, nil); err != nil {
		t.Fatalf("dirty check pass: %v", err)
	}
	if l5 := c5.state.Loops["sess-dirtypass"]; l5.LastCheckPassed || l5.CheckFailStreak == 0 {
		t.Fatalf("dirty passing check must keep LastCheckPassed=false and preserve CheckFailStreak, got passed=%v streak=%d", l5.LastCheckPassed, l5.CheckFailStreak)
	}

	// #11722: @pytest.mark.skip at start of line must be detected by detectAddedTestSkips.
	pyDiff := "+++ b/test_auth.py\n+" + "@pytest.mark." + "skip(reason=\"todo\")\n+def test_login(): pass\n"
	if got := detectAddedTestSkips(pyDiff); len(got) != 1 || got[0] != "test_auth.py" {
		t.Fatalf("expected @pytest.mark.skip detected in test_auth.py, got %v", got)
	}

	// #11723: Adjacent file:line refs separated by a single space must both be extracted.
	if refs := extractFileLineRefs("a.go:1 b.go:2"); len(refs) != 2 || refs[0].path != "a.go" || refs[1].path != "b.go" {
		t.Fatalf("expected both a.go:1 and b.go:2 extracted, got %+v", refs)
	}

	// 5812.2 / #11724: Same-HEAD stagnation clears once a new commit advances HEAD.
	lStag := &sessionLoop{NoProgressStreak: 2, LastFailHead: "aaaaaaa1111111"}
	if h := analyzeLoopHealth(lStag, "", "bbbbbbb2222222"); h.Tripped {
		t.Fatalf("same-HEAD stagnation must clear after committing new HEAD, got %+v", h)
	}
	if h := analyzeLoopHealth(lStag, "", "aaaaaaa1111111"); !h.Tripped || !strings.Contains(h.Signals[0].Detail, "aaaaaaa") {
		t.Fatalf("same-HEAD stagnation must fire on LastFailHead and cite it, got %+v", h)
	}

	// 5812.3: Test skip persists across subsequent failing rounds until removed.
	t.Chdir(repo4)
	t.Setenv("WAYPOINT_SESSION", "sess-bigdiff")
	commitFile(t, repo4, "other.go", "package p\nvar ok = 1\n", "unrelated edit leaving skip in place")
	if err := cmdLoopRecord(c4, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Still broken", "--gaps", "Fix other"}); err != nil {
		t.Fatal(err)
	}
	if hist := c4.state.Loops["sess-bigdiff"].History; len(hist) < 2 || len(hist[1].AddedSkips) == 0 {
		t.Fatalf("skip left in place must remain flagged on round 2, got %+v", hist)
	}

	// #11726: Explicit --drift flag on cmdLoopRecord triggers scope_drift even with neutral summary.
	commitFile(t, repo4, "z_test.go", "package p\nimport \"testing\"\nfunc TestZ(t *testing.T) {}\n", "remove skip")
	if err := cmdLoopRecord(c4, []string{"--verdict", "fail", "--drift", "--verifier-model", "claude-sonnet-5-5", "--summary", "Neutral summary", "--gaps", "Check requirements"}); err != nil {
		t.Fatal(err)
	}
	if h := analyzeLoopHealth(c4.state.Loops["sess-bigdiff"], repo4, gitCurrentHead(repo4)); !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigScopeDrift)) {
		t.Fatalf("explicit --drift flag must trip scope_drift, got %+v", h)
	}

	// 5812.24: Model slugs containing 'o1'/'o3'/'o4' as substrings inside other words must not map to gpt.
	if fam := loopModelFamily("apollo1-flash"); fam != "" {
		t.Fatalf("apollo1-flash must not map to gpt, got %q", fam)
	}
	if fam := loopModelFamily("openai/o3-mini"); fam != "gpt" {
		t.Fatalf("openai/o3-mini must map to gpt, got %q", fam)
	}
}

// TestLoopAudit5847FailingCheckResetsUnverifiedStopStreak proves 5847.1:
// A converging check loop running 8+ commit -> `wp loop check` (fail) -> Stop
// cycles (past loopUnverifiedStopThreshold=6) resets UnverifiedStopStreak on
// each clean check and never trips ignored_gate, while a dirty-tree check does
// NOT clear a dirty gate or UnverifiedStopStreak.
func TestLoopAudit5847FailingCheckResetsUnverifiedStopStreak(t *testing.T) {
	repo := initTempGitRepo(t)
	countFile := filepath.Join(t.TempDir(), "errs.txt")
	probePath := filepath.Join(repo, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := fmt.Sprintf("#!/bin/sh\necho \"FAIL: $(cat %q) errors remaining\" >&2\nexit 1\n", countFile)
	if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, ".waypoint/verify", probe, "add shrinking probe")

	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-5847-1")
	if err := cmdLoopStart(c, []string{"Converge shrinking check errors past 6 cycles"}); err != nil {
		t.Fatal(err)
	}
	stopIn := hookEventInput{SessionID: "sess-5847-1", Cwd: repo, HookEventName: harness.EventStop}

	for i, n := range []int{80, 65, 50, 35, 22, 12, 6, 3, 1} {
		if err := os.WriteFile(countFile, []byte(fmt.Sprintf("%d", n)), 0o644); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "work.go", fmt.Sprintf("package p\n// %d left\n", n), fmt.Sprintf("fix batch %d", i+1))
		_ = cmdLoopCheck(c, nil)
		if streak := c.state.Loops["sess-5847-1"].UnverifiedStopStreak; streak != 0 {
			t.Fatalf("clean failing check cycle %d must reset UnverifiedStopStreak to 0, got %d", i+1, streak)
		}
		rep := c.evalLoopStop(stopIn)
		if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") ||
			strings.Contains(rep.Reason, "ignored_gate") ||
			strings.Contains(rep.Reason, "without completing check") {
			t.Fatalf("converging check cycle %d (%d errors) must not trip ignored_gate or fail-close, got %+v", i+1, n, rep)
		}
	}

	// Dirty check must NOT clear IgnoredStage=="dirty" or reset UnverifiedStopStreak.
	if err := os.WriteFile(filepath.Join(repo, "dirty.go"), []byte("package p\n// uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = c.evalLoopStop(stopIn) // hits dirty gate
	prevStreak := c.state.Loops["sess-5847-1"].UnverifiedStopStreak
	_ = cmdLoopCheck(c, nil) // runs while dirty
	l := c.state.Loops["sess-5847-1"]
	if l.IgnoredStage != "dirty" || l.UnverifiedStopStreak < prevStreak {
		t.Fatalf("dirty check must not clear dirty gate or UnverifiedStopStreak, got stage=%q streak=%d (was %d)", l.IgnoredStage, l.UnverifiedStopStreak, prevStreak)
	}
}

// TestLoopAudit5847NestedTestSkipsDetectedAndPersist proves 5847.2:
// Nested test files (cmd/wp/foo_test.go, web/src/Foo.Test.ts, pkg/tests/test_auth.py)
// flag AddedSkips and scope_drift, and stay flagged across later unrelated commits.
func TestLoopAudit5847NestedTestSkipsDetectedAndPersist(t *testing.T) {
	cases := []struct {
		name    string
		relPath string
		content string
		clean   string
	}{
		{
			name:    "nested_go_test",
			relPath: "pkg/sub/foo_test.go",
			content: "package sub\nimport \"testing\"\nfunc TestFoo(t *testing.T) { " + "t." + "Skip(\"later\") }\n",
			clean:   "package sub\nimport \"testing\"\nfunc TestFoo(t *testing.T) {}\n",
		},
		{
			name:    "nested_pytest_prefix",
			relPath: "pkg/tests/test_auth.py",
			content: "@" + "pytest.mark." + "skip(reason=\"flaky\")\ndef test_login():\n    pass\n",
			clean:   "def test_login():\n    assert True\n",
		},
		{
			name:    "nested_ts_mixed_case",
			relPath: "web/src/components/Widget.Test.ts",
			content: "it." + "skip('renders', () => {});\n",
			clean:   "it('renders', () => {});\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTempGitRepo(t)
			c, _, _ := newLoopTestCLI(t)
			t.Chdir(repo)
			sid := "sess-5847-2-" + tc.name
			t.Setenv("WAYPOINT_SESSION", sid)
			if err := cmdLoopStart(c, []string{"Fix nested tests without skipping"}); err != nil {
				t.Fatal(err)
			}
			commitFile(t, repo, tc.relPath, tc.content, "add nested skip")
			if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Still broken", "--gaps", "Fix real bug"}); err != nil {
				t.Fatal(err)
			}
			hist := c.state.Loops[sid].History
			if len(hist) != 1 || len(hist[0].AddedSkips) != 1 || hist[0].AddedSkips[0] != tc.relPath {
				t.Fatalf("expected AddedSkips=[%s], got %+v", tc.relPath, hist)
			}
			h := analyzeLoopHealth(c.state.Loops[sid], repo, gitCurrentHead(repo))
			if !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigScopeDrift)) {
				t.Fatalf("expected scope_drift for %s, got %+v", tc.relPath, h)
			}
			// Unrelated commit leaving the nested skip in place must keep it flagged.
			commitFile(t, repo, "pkg/unrelated.go", "package pkg\nvar x = 1\n", "unrelated edit")
			if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Still broken 2", "--gaps", "Fix other bug"}); err != nil {
				t.Fatal(err)
			}
			hist = c.state.Loops[sid].History
			if len(hist) < 2 || len(hist[1].AddedSkips) != 1 || hist[1].AddedSkips[0] != tc.relPath {
				t.Fatalf("nested skip must persist across later round, got %+v", hist)
			}
			// Removing the skip clears AddedSkips.
			commitFile(t, repo, tc.relPath, tc.clean, "restore test")
			if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Other gap", "--gaps", "Polish output"}); err != nil {
				t.Fatal(err)
			}
			hist = c.state.Loops[sid].History
			if len(hist[2].AddedSkips) != 0 {
				t.Fatalf("removing nested skip must clear AddedSkips, got %+v", hist[2].AddedSkips)
			}
		})
	}
}

// TestLoopAudit5847CheckNonConvergenceSignalsWithoutHardCap proves the check-phase
// non-cap churn/non-convergence signals (5847.3): worsening error counts, recurring
// file:line locations with reworded errors, and check-phase regex churn all trip
// check health, while 8 sequential distinct failures across distinct files do not
// hit a hardcoded cap.
func TestLoopAudit5847CheckNonConvergenceSignalsWithoutHardCap(t *testing.T) {
	t.Run("non_shrinking_error_count", func(t *testing.T) {
		repo := initTempGitRepo(t)
		countFile := filepath.Join(t.TempDir(), "cnt.txt")
		probePath := filepath.Join(repo, ".waypoint", "verify")
		_ = os.MkdirAll(filepath.Dir(probePath), 0o755)
		probe := fmt.Sprintf("#!/bin/sh\necho \"FAIL: $(cat %q) errors remaining\" >&2\nexit 1\n", countFile)
		_ = os.WriteFile(probePath, []byte(probe), 0o755)
		commitFile(t, repo, ".waypoint/verify", probe, "add count probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-5847-3-cnt")
		_ = cmdLoopStart(c, []string{"Fix type errors"})
		stopIn := hookEventInput{SessionID: "sess-5847-3-cnt", Cwd: repo, HookEventName: harness.EventStop}

		var gotFailClosed bool
		for i, n := range []int{10, 12, 11, 13, 15} {
			_ = os.WriteFile(countFile, []byte(fmt.Sprintf("%d", n)), 0o644)
			commitFile(t, repo, "work.go", fmt.Sprintf("package p\nvar x = %d\n", i), fmt.Sprintf("try %d", i))
			_ = cmdLoopCheck(c, nil)
			rep := c.evalLoopStop(stopIn)
			if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
				gotFailClosed = true
				break
			}
		}
		if !gotFailClosed {
			t.Fatalf("non-shrinking check error count (10->12->11->13->15) must escalate and fail-close")
		}
	})

	t.Run("recurring_check_file_line", func(t *testing.T) {
		repo := initTempGitRepo(t)
		msgFile := filepath.Join(t.TempDir(), "msg.txt")
		probePath := filepath.Join(repo, ".waypoint", "verify")
		_ = os.MkdirAll(filepath.Dir(probePath), 0o755)
		probe := fmt.Sprintf("#!/bin/sh\ncat %q >&2\nexit 1\n", msgFile)
		_ = os.WriteFile(probePath, []byte(probe), 0o755)
		commitFile(t, repo, ".waypoint/verify", probe, "add ref probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-5847-3-ref")
		_ = cmdLoopStart(c, []string{"Fix parser check"})

		msgs := []string{
			"db.go:10: nil pointer dereference\n",
			"db.go:10: slice bounds out of range\n",
			"db.go:11: unexpected EOF token\n",
		}
		for i, msg := range msgs {
			_ = os.WriteFile(msgFile, []byte(msg), 0o644)
			commitFile(t, repo, "db.go", fmt.Sprintf("package p\nvar step = %d\n", i), fmt.Sprintf("try %d", i))
			_ = cmdLoopCheck(c, nil)
		}
		h := analyzeLoopHealth(c.state.Loops["sess-5847-3-ref"], repo, gitCurrentHead(repo))
		if !h.hasCheckBlocking() || !strings.Contains(strings.Join(h.summaryLines(4), "\n"), "db.go:11") {
			t.Fatalf("3 distinct errors at same file:line (db.go:10..11) must trip check stagnation, got %+v", h)
		}
	})

	t.Run("check_phase_regex_churn", func(t *testing.T) {
		repo := initTempGitRepo(t)
		msgFile := filepath.Join(t.TempDir(), "msg.txt")
		probePath := filepath.Join(repo, ".waypoint", "verify")
		_ = os.MkdirAll(filepath.Dir(probePath), 0o755)
		probe := fmt.Sprintf("#!/bin/sh\ncat %q >&2\nexit 1\n", msgFile)
		_ = os.WriteFile(probePath, []byte(probe), 0o755)
		commitFile(t, repo, ".waypoint/verify", probe, "add regex probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-5847-3-re")
		_ = cmdLoopStart(c, []string{"Parse dates cleanly"})

		pats := []struct {
			code, errMsg string
		}{
			{"package x\nimport \"regexp\"\nvar pat = regexp.MustCompile(`[0-9]{4}-[0-9]{2}`)\n", "month name mismatch\n"},
			{"package x\nimport \"regexp\"\nvar pat = regexp.MustCompile(`([0-9]{4}-[0-9]{2}|Jan [0-9]{4})`)\n", "abbreviated month mismatch\n"},
			{"package x\nimport \"regexp\"\nvar pat = regexp.MustCompile(`([0-9]{4}-[0-9]{2}|(Jan|Feb)\\.? [0-9]{4})`)\n", "march format mismatch\n"},
		}
		for i, p := range pats {
			_ = os.WriteFile(msgFile, []byte(p.errMsg), 0o644)
			commitFile(t, repo, "internal/dates.go", p.code, fmt.Sprintf("regex %d", i+1))
			_ = cmdLoopCheck(c, nil)
		}
		h := analyzeLoopHealth(c.state.Loops["sess-5847-3-re"], repo, gitCurrentHead(repo))
		if !h.hasCheckBlocking() || !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigHeuristicChurn)) {
			t.Fatalf("mutating same regex across failing checks must trip check heuristic-churn, got %+v", h)
		}
	})

	t.Run("sequential_distinct_checks_not_capped", func(t *testing.T) {
		repo := initTempGitRepo(t)
		msgFile := filepath.Join(t.TempDir(), "msg.txt")
		probePath := filepath.Join(repo, ".waypoint", "verify")
		_ = os.MkdirAll(filepath.Dir(probePath), 0o755)
		probe := fmt.Sprintf("#!/bin/sh\ncat %q >&2\nexit 1\n", msgFile)
		_ = os.WriteFile(probePath, []byte(probe), 0o755)
		commitFile(t, repo, ".waypoint/verify", probe, "add sequential probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-5847-3-seq")
		_ = cmdLoopStart(c, []string{"Fix all 8 sequential subsystems"})
		stopIn := hookEventInput{SessionID: "sess-5847-3-seq", Cwd: repo, HookEventName: harness.EventStop}

		steps := []struct {
			file, msg string
		}{
			{"auth.go", "step 1: auth cookie missing\n"},
			{"billing.go", "step 2: tax rounding off\n"},
			{"cart.go", "step 3: negative quantity allowed\n"},
			{"delivery.go", "step 4: zip validation failed\n"},
			{"email.go", "step 5: missing unsubscribe header\n"},
			{"filters.go", "step 6: date filter inclusive bound wrong\n"},
			{"groups.go", "step 7: empty group crashes\n"},
			{"health.go", "step 8: metrics timeout\n"},
		}
		for i, st := range steps {
			_ = os.WriteFile(msgFile, []byte(st.msg), 0o644)
			commitFile(t, repo, st.file, fmt.Sprintf("package p\n// fix %d\n", i+1), fmt.Sprintf("fix %s", st.file))
			_ = cmdLoopCheck(c, nil)
			rep := c.evalLoopStop(stopIn)
			if strings.Contains(rep.Reason, "Do NOT claim the goal is complete") || strings.Contains(rep.Reason, "Ground & Refocus") {
				t.Fatalf("distinct sequential step %d (%s) must not trip hardcoded cap, got %+v", i+1, st.file, rep)
			}
		}
	})
}

// TestLoopAudit5847StaleHeadSignalsClearOnNewCommit proves 5847.4 and its
// sibling stale-HEAD signals (same-HEAD check stagnation, tree-cycle revert,
// and dirty-gate stagnation) all clear immediately when HEAD advances cleanly.
func TestLoopAudit5847StaleHeadSignalsClearOnNewCommit(t *testing.T) {
	repo := initTempGitRepo(t)
	probePath := filepath.Join(repo, ".waypoint", "verify")
	_ = os.MkdirAll(filepath.Dir(probePath), 0o755)
	msgFile := filepath.Join(t.TempDir(), "msg.txt")
	probe := fmt.Sprintf("#!/bin/sh\ncat %q >&2\nexit 1\n", msgFile)
	_ = os.WriteFile(probePath, []byte(probe), 0o755)
	commitFile(t, repo, ".waypoint/verify", probe, "add probe")

	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-5847-4")
	_ = cmdLoopStart(c, []string{"Fix check cleanly"})

	commitFile(t, repo, "a.go", "package p\nconst v = 1\n", "commit A")
	headA := gitCurrentHead(repo)
	for i, m := range []string{"err alpha\n", "err beta\n", "err gamma\n"} {
		_ = os.WriteFile(msgFile, []byte(m), 0o644)
		_ = cmdLoopCheck(c, nil)
		_ = i
	}
	hA := analyzeLoopHealth(c.state.Loops["sess-5847-4"], repo, headA)
	if !hA.hasCheckBlocking() || !strings.Contains(strings.Join(hA.summaryLines(4), "\n"), short7(headA)) {
		t.Fatalf("expected same-HEAD check stagnation citing %s, got %+v", short7(headA), hA)
	}

	// Commit fix B without re-running check yet: same-HEAD check stagnation must clear!
	commitFile(t, repo, "a.go", "package p\nconst v = 2\n", "commit B")
	headB := gitCurrentHead(repo)
	hB := analyzeLoopHealth(c.state.Loops["sess-5847-4"], repo, headB)
	if hB.hasCheckBlocking() {
		t.Fatalf("same-HEAD check stagnation must clear once HEAD advances to %s, got %+v", short7(headB), hB)
	}
	if strings.Contains(strings.Join(hB.summaryLines(4), "\n"), short7(headB)) {
		t.Fatalf("stale check stagnation must never blame new HEAD %s: %+v", short7(headB), hB)
	}

	// Sibling 1: tree-cycle oscillation clears once a brand-new non-reverting tree C is committed.
	if cyc := detectTreeCycle([]treeEntry{
		{label: "round 1", headSHA: "1111111", treeSHA: "treeA"},
		{label: "round 2", headSHA: "2222222", treeSHA: "treeB"},
		{label: "round 3", headSHA: "3333333", treeSHA: "treeA"},
	}, "4444444", "treeC"); cyc != "" {
		t.Fatalf("brand-new treeC must clear prior tree-cycle oscillation, got %q", cyc)
	}

	// Sibling 2: dirty-gate stagnation clears in analyzeLoopHealth once HEAD advances past IgnoredStageHead.
	lDirty := &sessionLoop{IgnoredStage: "dirty", IgnoredStageHead: headA, IgnoredStageStreak: 3}
	if h := analyzeLoopHealth(lDirty, repo, headB); h.Tripped {
		t.Fatalf("stale dirty-gate signal from %s must clear after advancing to %s, got %+v", short7(headA), short7(headB), h)
	}
}

// TestLoopAudit5847ReassessAdvancesLadderAndResistsGaming proves 5847.5:
// Running `wp loop reassess` at Level 0 or Level 1 advances InterventionLevel to 2
// and sets LastIntervened baselines, while calling it again at Level 2 after new
// blocking evidence cannot evade Level 3 fail-closed.
func TestLoopAudit5847ReassessAdvancesLadderAndResistsGaming(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-5847-5")
	_ = cmdLoopStart(c, []string{"Fix parser architecture"})
	stopIn := hookEventInput{SessionID: "sess-5847-5", Cwd: repo, HookEventName: harness.EventStop}

	// Drive to Level 1 via 2 same-HEAD verify FAILs.
	commitFile(t, repo, "p.go", "package p\nvar x = 1\n", "c1")
	_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Fails", "--gaps", "p.go:2 broken"})
	_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Still fails", "--gaps", "p.go:2 broken"})
	if got := c.state.Loops["sess-5847-5"].VerifyLadder.Level; got != loopInterventionGround {
		t.Fatalf("expected Level 1 before reassess, got %d", got)
	}

	// Run wp loop reassess -> must advance VerifyLadder from 1 to 2 and update baselines.
	if err := cmdLoopReassess(c, []string{"--summary", "Re-architecting parser from regex to state machine", "--handoff-model", "gemini-4-neon"}); err != nil {
		t.Fatalf("cmdLoopReassess: %v", err)
	}
	l := c.state.Loops["sess-5847-5"]
	if l.VerifyLadder.Level != loopInterventionReassess {
		t.Fatalf("reassess at Level 1 must advance VerifyLadder to 2, got %d", l.VerifyLadder.Level)
	}
	if l.VerifyLadder.LastEvidence != l.Round {
		t.Fatalf("reassess must record VerifyLadder.LastEvidence=%d, got %d", l.Round, l.VerifyLadder.LastEvidence)
	}

	// Next blocking FAIL (same HEAD again -> stagnation) + Stop must escalate straight to Level 3 fail-closed!
	_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "gemini-4-neon", "--summary", "Still same HEAD", "--gaps", "p.go:2 still broken"})
	// Anti-gaming: calling reassess AGAIN at Level 2 after the new failure must NOT evade Level 3!
	if err := cmdLoopReassess(c, []string{"--summary", "Attempting second pivot after post-reassess failure"}); err != nil {
		t.Fatalf("second cmdLoopReassess: %v", err)
	}
	rep := c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
		t.Fatalf("blocking failure after Level 2 reassess must escalate to Level 3 fail-closed even if reassess is called again, got %+v", rep)
	}

	// Also verify proactive reassess from Level 0 advances VerifyLadder to Level 2.
	t.Setenv("WAYPOINT_SESSION", "sess-5847-5-l0")
	_ = cmdLoopStart(c, []string{"Proactive reassess from Level 0"})
	if err := cmdLoopReassess(c, []string{"--summary", "Pivoting design before churn starts"}); err != nil {
		t.Fatalf("proactive reassess: %v", err)
	}
	l0 := c.state.Loops["sess-5847-5-l0"]
	if l0.VerifyLadder.Level != loopInterventionReassess {
		t.Fatalf("expected VerifyLadder Level 2 from Level 0, got %+v", l0.VerifyLadder)
	}
}

// TestLoopAudit5847VerifyFailsDoNotDecayCheckOrGateIntervention proves 5847.6:
// Two clean-looking verify FAILs while a check-sourced or gate-sourced
// intervention is still active MUST NOT decay CheckLadder or StageLadder to 0.
func TestLoopAudit5847VerifyFailsDoNotDecayCheckOrGateIntervention(t *testing.T) {
	repo := initTempGitRepo(t)
	probePath := filepath.Join(repo, ".waypoint", "verify")
	_ = os.MkdirAll(filepath.Dir(probePath), 0o755)
	probe := "#!/bin/sh\necho 'ECONNREFUSED 127.0.0.1:5432' >&2\nexit 1\n"
	_ = os.WriteFile(probePath, []byte(probe), 0o755)
	commitFile(t, repo, ".waypoint/verify", probe, "add failing probe")

	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-5847-6")
	_ = cmdLoopStart(c, []string{"Fix check failure"})
	stopIn := hookEventInput{SessionID: "sess-5847-6", Cwd: repo, HookEventName: harness.EventStop}

	// Trip check same-error Level 1.
	for i := 1; i <= 3; i++ {
		commitFile(t, repo, fmt.Sprintf("c%d.go", i), fmt.Sprintf("package p\nvar c%d = %d\n", i, i), fmt.Sprintf("c%d", i))
		_ = cmdLoopCheck(c, nil)
	}
	_ = c.evalLoopStop(stopIn)
	l := c.state.Loops["sess-5847-6"]
	if l.CheckLadder.Level != loopInterventionGround {
		t.Fatalf("expected CheckLadder Level 1, got %+v", l.CheckLadder)
	}

	// Record 2 unrelated clean verify FAILs WITHOUT fixing/passing check.
	commitFile(t, repo, "u1.go", "package p\nvar u1 = 1\n", "u1")
	_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Unrelated doc nit", "--gaps", "Update README heading"})
	commitFile(t, repo, "u2.go", "package p\nvar u2 = 2\n", "u2")
	_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Another nit", "--gaps", "Rename helper comment"})

	l = c.state.Loops["sess-5847-6"]
	if l.CheckLadder.Level != loopInterventionGround {
		t.Fatalf("verify FAILs must NOT decay active CheckLadder, got %+v", l.CheckLadder)
	}
	if l.CheckSameErrStreak < loopCheckSameErrThreshold {
		t.Fatalf("CheckSameErrStreak must stay elevated, got %d", l.CheckSameErrStreak)
	}

	// Next failing check + Stop must escalate to Level 2 (not restart at Level 1!).
	_ = cmdLoopCheck(c, nil)
	rep := c.evalLoopStop(stopIn)
	if !strings.Contains(rep.Reason, "Architectural Reassessment & Handoff") || c.state.Loops["sess-5847-6"].CheckLadder.Level != loopInterventionReassess {
		t.Fatalf("next failing check after verify FAILs must escalate CheckLadder to Level 2, got ladder=%+v rep=%+v", c.state.Loops["sess-5847-6"].CheckLadder, rep)
	}

	// Also verify a gate-sourced intervention (IgnoredStage=="check") is not decayed by verify FAILs.
	_ = c.updateState(func(s *State) {
		cur := s.Loops["sess-5847-6"]
		cur.StageLadder = loopLadder{Level: loopInterventionGround, LastEvidence: loopIgnoredStageThreshold}
		cur.IgnoredStage = "check"
		cur.IgnoredStageStreak = loopIgnoredStageThreshold
	})
	commitFile(t, repo, "u3.go", "package p\nvar u3 = 3\n", "u3")
	_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nit 3", "--gaps", "Fix comment A"})
	commitFile(t, repo, "u4.go", "package p\nvar u4 = 4\n", "u4")
	_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nit 4", "--gaps", "Fix comment B"})
	if cur := c.state.Loops["sess-5847-6"]; cur.StageLadder.Level != loopInterventionGround {
		t.Fatalf("verify FAILs must NOT decay check-gate StageLadder, got %+v", cur.StageLadder)
	}
}

// TestLoopAudit5847RecurringGapMatchesRewordedCloseLineWithoutLexicalOverlap
// proves 5847.7: Reworded verifier reports citing the same file and close line
// (±10 lines) trip recurring_gap even with ZERO shared content tokens (including
// short filenames like db.go and stopword filenames like file.go, bare vs full
// paths, and file:line placed only in --summary).
func TestLoopAudit5847RecurringGapMatchesRewordedCloseLineWithoutLexicalOverlap(t *testing.T) {
	cases := []struct {
		name    string
		history []loopRoundRecord
	}{
		{
			name: "reworded_parser_go",
			history: []loopRoundRecord{
				{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "Fail 1", Gaps: "Handle nil slice in parser.go:10"},
				{Round: 2, HeadSHA: "2222222", Verdict: "fail", Summary: "Fail 2", Gaps: "parser.go:10 panics on empty input"},
				{Round: 3, HeadSHA: "3333333", Verdict: "fail", Summary: "Fail 3", Gaps: "parser.go:11 still crashes for missing tokens"},
			},
		},
		{
			name: "short_filename_zero_shared_tokens",
			history: []loopRoundRecord{
				{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "Fail 1", Gaps: "Handle nil slice in db.go:10"},
				{Round: 2, HeadSHA: "2222222", Verdict: "fail", Summary: "Fail 2", Gaps: "internal/db.go:10 panics on empty input"},
				{Round: 3, HeadSHA: "3333333", Verdict: "fail", Summary: "Fail 3", Gaps: "db.go:11 crashes for absent entries"},
			},
		},
		{
			name: "stopword_filename_and_summary_ref",
			history: []loopRoundRecord{
				{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "file.go:10 nil deref", Gaps: "Handle empty input"},
				{Round: 2, HeadSHA: "2222222", Verdict: "fail", Summary: "file.go:12 boom", Gaps: "Avoid panic on blank payload"},
				{Round: 3, HeadSHA: "3333333", Verdict: "fail", Summary: "file.go:11 still broken", Gaps: "Guard against zero elements"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &sessionLoop{
				OriginalGoal: "Fix defect cleanly",
				History:      tc.history,
			}
			h := analyzeLoopHealth(l, "", "3333333")
			if !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigRecurringGap)) {
				t.Fatalf("expected recurring_gap for reworded close-line repeats (%s), got %+v", tc.name, h)
			}
		})
	}
}

// TestLoopAudit5925LargeShrinkingCountsNotStagnation proves 5925.1 + 5939.2:
// Bare 7+ digit volatile numbers (epoch ms, large PIDs, inodes) normalize
// identically so stuck checks trip same-error stagnation, while shrinking
// 7-digit error counts ("1000002 errors" -> "1000001 errors" -> "1000000 errors")
// are tracked directly via ErrorCount so converging checks never trip
// stagnation, stuck/worsening 7-digit counts still trip, English words like
// "defaced" are preserved, and output >4096 bytes normalizes before truncation.
func TestLoopAudit5925LargeShrinkingCountsNotStagnation(t *testing.T) {
	// 5939.2: Bare 7+ digit volatile numbers (epoch ms, inodes, large PIDs) normalize identically.
	if a, b := normalizeCheckErrorDigest("FAIL at 1735000000001"), normalizeCheckErrorDigest("FAIL at 1735000000002"); a != b {
		t.Fatalf("7+ digit volatile epoch numbers must normalize identically, got %q vs %q", a, b)
	}
	// Genuine hex hashes (mixed hex digits/letters or 0x-prefixed) normalize identically.
	if a, b := normalizeCheckErrorDigest("commit a42c866 failed at 0x7fff1234"), normalizeCheckErrorDigest("commit 30e953daf failed at 0xdeadbeef"); a != b {
		t.Fatalf("hex hashes and 0x addresses must still normalize identically, got %q vs %q", a, b)
	}
	// Pure-letter words and short numbers (<7 digits) remain distinct.
	if a, b := normalizeCheckErrorDigest("error in defaced"), normalizeCheckErrorDigest("error in decafed"); a == b {
		t.Fatalf("pure-letter words must not collide, got %q", a)
	}
	if a, b := normalizeCheckErrorDigest("FAIL TestFoo2"), normalizeCheckErrorDigest("FAIL TestFoo3"); a == b {
		t.Fatalf("short numbers like TestFoo2 vs TestFoo3 must not collide, got %q", a)
	}

	// End-to-end shrinking 7-digit counts through cmdLoopCheck must NOT trip stagnation.
	repo := initTempGitRepo(t)
	countFile := filepath.Join(t.TempDir(), "bigcnt.txt")
	probePath := filepath.Join(repo, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := fmt.Sprintf("#!/bin/sh\necho \"$(cat %q) errors\" >&2\nexit 1\n", countFile)
	if err := os.WriteFile(probePath, []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, ".waypoint/verify", probe, "add large-count probe")

	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-5925-1")
	if err := cmdLoopStart(c, []string{"Fix large migration errors"}); err != nil {
		t.Fatal(err)
	}
	for i, n := range []int{1000002, 1000001, 1000000} {
		if err := os.WriteFile(countFile, []byte(fmt.Sprintf("%d", n)), 0o644); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "work.go", fmt.Sprintf("package p\n// %d\n", n), fmt.Sprintf("fix %d", i+1))
		_ = cmdLoopCheck(c, nil)
	}
	h := analyzeLoopHealth(c.state.Loops["sess-5925-1"], repo, gitCurrentHead(repo))
	if h.hasCheckBlocking() {
		t.Fatalf("shrinking 7-digit counts (1000002->1000001->1000000) must not trip check stagnation, got %+v", h)
	}

	// Worsening 7-digit counts must still trip non-shrinking count stagnation.
	for i, n := range []int{1000001, 1000002} {
		if err := os.WriteFile(countFile, []byte(fmt.Sprintf("%d", n)), 0o644); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "work.go", fmt.Sprintf("package p\n// reg %d\n", n), fmt.Sprintf("reg %d", i+1))
		_ = cmdLoopCheck(c, nil)
	}
	h2 := analyzeLoopHealth(c.state.Loops["sess-5925-1"], repo, gitCurrentHead(repo))
	if !h2.hasCheckBlocking() || !strings.Contains(strings.Join(h2.summaryLines(4), "\n"), "error count did not shrink") {
		t.Fatalf("worsening 7-digit counts (1000000->1000001->1000002) must trip non-shrinking count stagnation, got %+v", h2)
	}

	// 5939.2 end-to-end: stuck check with varying epoch milliseconds and >4KiB output trips same-error stagnation.
	repo2 := initTempGitRepo(t)
	epochFile := filepath.Join(t.TempDir(), "epoch.txt")
	probePath2 := filepath.Join(repo2, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath2), 0o755); err != nil {
		t.Fatal(err)
	}
	probe2 := fmt.Sprintf("#!/bin/sh\necho \"FAIL at $(cat %q) (${1:-12ms})\" >&2\nexit 1\n", epochFile)
	if err := os.WriteFile(probePath2, []byte(probe2), 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo2, ".waypoint/verify", probe2, "add epoch probe")
	c2, _, _ := newLoopTestCLI(t)
	t.Chdir(repo2)
	t.Setenv("WAYPOINT_SESSION", "sess-5939-2")
	if err := cmdLoopStart(c2, []string{"Fix stuck epoch check"}); err != nil {
		t.Fatal(err)
	}
	for i, ts := range []string{"1735000000001", "1735000000002", "1735000000003"} {
		if err := os.WriteFile(epochFile, []byte(ts), 0o644); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo2, "work.go", fmt.Sprintf("package p\n// %d\n", i+1), fmt.Sprintf("try %d", i+1))
		_ = cmdLoopCheck(c2, nil)
	}
	h3 := analyzeLoopHealth(c2.state.Loops["sess-5939-2"], repo2, gitCurrentHead(repo2))
	if !h3.hasCheckBlocking() || !strings.Contains(strings.Join(h3.summaryLines(4), "\n"), "same error output") {
		t.Fatalf("stuck check with varying epoch ms must trip same-error stagnation, got %+v", h3)
	}
}

// TestLoopAudit5925IgnoredGateSecondStageGetsGroundStep proves 5925.2 + 5939.1:
// StageLadder, UnverifiedLadder, CheckLadder, and VerifyLadder are completely
// orthogonal:
//   - Switching from one ignored-gate stage (dirty) to another (check) ALWAYS
//     resets StageLadder unconditionally — even when UnverifiedStopStreak >= 6.
//   - When VerifyLadder is already at Reassess, an ignored gate gets its own
//     Ground step and clearing the gate preserves VerifyLadder.
func TestLoopAudit5925IgnoredGateSecondStageGetsGroundStep(t *testing.T) {
	t.Run("dirty_to_check_stage_switch", func(t *testing.T) {
		repo := initTempGitRepo(t)
		probePath := filepath.Join(repo, ".waypoint", "verify")
		if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(probePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, ".waypoint/verify", "#!/bin/sh\nexit 0\n", "add passing probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-5925-2a")
		if err := cmdLoopStart(c, []string{"Complete task cleanly"}); err != nil {
			t.Fatal(err)
		}
		stopIn := hookEventInput{SessionID: "sess-5925-2a", Cwd: repo, HookEventName: harness.EventStop}

		// Drive dirty gate to Level 1 Ground (3 dirty Stops).
		if err := os.WriteFile(filepath.Join(repo, "wip.go"), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = c.evalLoopStop(stopIn)
		_ = c.evalLoopStop(stopIn)
		repDirty3 := c.evalLoopStop(stopIn)
		if !strings.Contains(repDirty3.Reason, "Ground & Refocus") {
			t.Fatalf("expected Ground banner on 3rd dirty Stop, got %+v", repDirty3)
		}

		// Commit cleanly so we move to the check gate, then ignore check across 3 commits.
		commitFile(t, repo, "wip.go", "package p\n// c1\n", "c1")
		_ = c.evalLoopStop(stopIn)
		if got := c.state.Loops["sess-5925-2a"].StageLadder.Level; got != loopInterventionNone {
			t.Fatalf("stage switch dirty->check must reset StageLadder to 0, got %d", got)
		}
		commitFile(t, repo, "wip.go", "package p\n// c2\n", "c2")
		_ = c.evalLoopStop(stopIn)
		commitFile(t, repo, "wip.go", "package p\n// c3\n", "c3")
		repCheck3 := c.evalLoopStop(stopIn)
		if !strings.Contains(repCheck3.Reason, "Ground & Refocus") || strings.Contains(repCheck3.Reason, "Architectural Reassessment") {
			t.Fatalf("second ignored-gate stage (check) must get Ground banner on first threshold hit, got %+v", repCheck3)
		}

		// Continuing to ignore check must still escalate Ground -> Reassess -> Fail-Closed.
		commitFile(t, repo, "wip.go", "package p\n// c4\n", "c4")
		repCheck4 := c.evalLoopStop(stopIn)
		if !strings.Contains(repCheck4.Reason, "Architectural Reassessment") {
			t.Fatalf("4th ignored check Stop must escalate to Reassess, got %+v", repCheck4)
		}
		commitFile(t, repo, "wip.go", "package p\n// c5\n", "c5")
		repCheck5 := c.evalLoopStop(stopIn)
		if !strings.Contains(repCheck5.Reason, "Do NOT claim the goal is complete") {
			t.Fatalf("5th ignored check Stop must fail closed, got %+v", repCheck5)
		}
	})

	t.Run("stage_switch_resets_stage_ladder_even_when_unverified_at_threshold", func(t *testing.T) {
		// 5939.1: Even when UnverifiedStopStreak is already >= 6 (UnverifiedLadder >= Ground),
		// switching ignored stage resets StageLadder unconditionally so StageLadder never
		// inherits UnverifiedLadder's level.
		repo := initTempGitRepo(t)
		probePath := filepath.Join(repo, ".waypoint", "verify")
		if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(probePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, ".waypoint/verify", "#!/bin/sh\nexit 0\n", "add passing probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-5939-1")
		if err := cmdLoopStart(c, []string{"Complete task cleanly"}); err != nil {
			t.Fatal(err)
		}
		stopIn := hookEventInput{SessionID: "sess-5939-1", Cwd: repo, HookEventName: harness.EventStop}

		// Accumulate 6 dirty Stops across commits so UnverifiedStopStreak == 6 (UnverifiedLadder = Ground).
		for i := 1; i <= 6; i++ {
			commitFile(t, repo, "wip.go", fmt.Sprintf("package p\n// d%d\n", i), fmt.Sprintf("d%d", i))
			if err := os.WriteFile(filepath.Join(repo, "dirty.tmp"), []byte(fmt.Sprintf("%d", i)), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = c.evalLoopStop(stopIn)
		}
		// Simulate StageLadder also having been elevated on dirty.
		_ = c.updateState(func(s *State) {
			s.Loops["sess-5939-1"].StageLadder = loopLadder{Level: loopInterventionGround, LastEvidence: loopIgnoredStageThreshold}
		})

		// Clean working tree and switch to check gate: StageLadder MUST reset to 0 even with UnverifiedStopStreak >= 6!
		_ = os.Remove(filepath.Join(repo, "dirty.tmp"))
		_ = c.evalLoopStop(stopIn)
		l := c.state.Loops["sess-5939-1"]
		if l.IgnoredStage != "check" || l.StageLadder.Level != loopInterventionNone {
			t.Fatalf("switching to check with UnverifiedStopStreak=%d must unconditionally reset StageLadder, got stage=%q StageLadder=%+v UnverifiedLadder=%+v",
				l.UnverifiedStopStreak, l.IgnoredStage, l.StageLadder, l.UnverifiedLadder)
		}
		if l.UnverifiedLadder.Level != loopInterventionReassess {
			t.Fatalf("UnverifiedLadder must track cross-stage unverified Stops independently (Stop 7 -> Reassess), got %+v", l.UnverifiedLadder)
		}
	})

	t.Run("other_source_at_reassess_still_grounds_gate", func(t *testing.T) {
		repo := initTempGitRepo(t)
		probePath := filepath.Join(repo, ".waypoint", "verify")
		if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(probePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, ".waypoint/verify", "#!/bin/sh\nexit 0\n", "add passing probe")

		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("WAYPOINT_SESSION", "sess-5925-2b")
		if err := cmdLoopStart(c, []string{"Fix parser cleanly"}); err != nil {
			t.Fatal(err)
		}
		// Put VerifyLadder at Level 2 Reassess.
		for i := 1; i <= 4; i++ {
			commitFile(t, repo, "p.go", fmt.Sprintf("package p\nvar x = %d\n", i), fmt.Sprintf("try %d", i))
			_ = cmdLoopCheck(c, nil)
			_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nil slice fails", "--gaps", "Handle nil slice in p.go:2"})
		}
		if got := c.state.Loops["sess-5925-2b"].VerifyLadder.Level; got != loopInterventionReassess {
			t.Fatalf("expected VerifyLadder=2, got %d", got)
		}

		// Now ignore check gate across 3 commits -> first threshold hit must Ground, NOT jump to fail-closed!
		stopIn := hookEventInput{SessionID: "sess-5925-2b", Cwd: repo, HookEventName: harness.EventStop}
		for i := 1; i <= 2; i++ {
			commitFile(t, repo, "p.go", fmt.Sprintf("package p\nvar x = %d\n", 10+i), fmt.Sprintf("skip check %d", i))
			_ = c.evalLoopStop(stopIn)
		}
		commitFile(t, repo, "p.go", "package p\nvar x = 13\n", "skip check 3")
		rep := c.evalLoopStop(stopIn)
		if !strings.Contains(rep.Reason, "Ground & Refocus") || strings.Contains(rep.Reason, "Do NOT claim the goal is complete") {
			t.Fatalf("ignored check gate with verify at Reassess must Ground first instead of failing closed, got %+v", rep)
		}

		// Executing wp loop check clears StageLadder without erasing VerifyLadder's Level 2.
		if err := cmdLoopCheck(c, nil); err != nil {
			t.Fatalf("cmdLoopCheck: %v", err)
		}
		l := c.state.Loops["sess-5925-2b"]
		if l.StageLadder.Level != loopInterventionNone || l.UnverifiedLadder.Level != loopInterventionNone {
			t.Fatalf("running check must clear gate ladders, got stage=%+v unverified=%+v", l.StageLadder, l.UnverifiedLadder)
		}
		if l.VerifyLadder.Level != loopInterventionReassess {
			t.Fatalf("clearing gate must preserve VerifyLadder=2, got %+v", l.VerifyLadder)
		}
	})
}

// TestLoopScopeDriftUsesStructuredFlagAndGitDiffOnly proves that scope_drift
// never regex-parses verifier prose or goal wording (eliminating negation
// whack-a-mole): only the structured `--drift` flag produces a blocking
// scope_drift signal, while deterministic git-diff AddedSkips produces an
// advisory signal for the independent verifier to judge against OriginalGoal.
func TestLoopScopeDriftUsesStructuredFlagAndGitDiffOnly(t *testing.T) {
	proseCases := []string{
		"Fixed the parser without introducing unrelated changes",
		"Fixed the parser and did not introduce unrelated changes",
		"No scope drift; unrelated changes: none",
		"Checked for scope drift (clean)",
		"Mentions unrelated changes in prose without --drift flag",
	}
	for _, text := range proseCases {
		l := &sessionLoop{
			OriginalGoal: "Fix parser cleanly",
			History: []loopRoundRecord{
				{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: text, Gaps: "Handle edge case"},
			},
		}
		if h := analyzeLoopHealth(l, "", "1111111"); strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigScopeDrift)) {
			t.Fatalf("prose-only summary %q without --drift must not trip scope_drift, got %+v", text, h)
		}
	}

	// Structured --drift flag produces a blocking scope_drift signal.
	lDrift := &sessionLoop{
		OriginalGoal: "Fix parser cleanly",
		History: []loopRoundRecord{
			{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "Neutral summary", Gaps: "Clean up diff", DriftFlagged: true},
		},
	}
	if h := analyzeLoopHealth(lDrift, "", "1111111"); !h.hasVerifyBlocking() || !strings.Contains(strings.Join(h.signalKinds(), ","), string(loopSigScopeDrift)) {
		t.Fatalf("explicit DriftFlagged must emit blocking scope_drift, got %+v", h)
	}

	// Deterministic AddedSkips emits advisory scope_drift without blocking on goal wording.
	lSkip := &sessionLoop{
		OriginalGoal: "Skip the flaky external test while fixing parser",
		History: []loopRoundRecord{
			{Round: 1, HeadSHA: "1111111", Verdict: "fail", Summary: "Parser still fails", AddedSkips: []string{"ext_test.go"}},
		},
	}
	hSkip := analyzeLoopHealth(lSkip, "", "1111111")
	if !hSkip.Tripped || !strings.Contains(strings.Join(hSkip.signalKinds(), ","), string(loopSigScopeDrift)) {
		t.Fatalf("AddedSkips must surface scope_drift signal, got %+v", hSkip)
	}
	if hSkip.hasVerifyBlocking() {
		t.Fatalf("AddedSkips alone without --drift must be advisory so the independent verifier judges against OriginalGoal, got %+v", hSkip)
	}
}
