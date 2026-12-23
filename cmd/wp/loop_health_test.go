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
	if l == nil || l.MaxRounds != 0 || l.MaxRoundsExplicit {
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
	if c.state.Loops["sess-churn"].InterventionLevel != loopInterventionNone {
		t.Fatalf("first normal failure must stay at Level 0, got %d", c.state.Loops["sess-churn"].InterventionLevel)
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
	if c.state.Loops["sess-churn"].InterventionLevel != loopInterventionGround {
		t.Fatalf("heuristic-churn on round 2 must trigger Level 1 (ground), got level %d\nout=%s", c.state.Loops["sess-churn"].InterventionLevel, out.String())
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
	if c.state.Loops["sess-churn"].InterventionLevel != loopInterventionGround {
		t.Fatalf("must not jump to Level 2 before a new round fails, got %d", c.state.Loops["sess-churn"].InterventionLevel)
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
	if c.state.Loops["sess-churn"].InterventionLevel != loopInterventionReassess {
		t.Fatalf("persistent churn after Level 1 must escalate to Level 2 (reassess), got %d", c.state.Loops["sess-churn"].InterventionLevel)
	}
	if !strings.Contains(out.String(), "Architectural Reassessment & Handoff") || !strings.Contains(out.String(), "already used: [claude]") {
		t.Fatalf("expected Level 2 architectural reassessment + cross-family hint:\n%s", out.String())
	}

	// Recording an architectural reassessment checkpoint surfaces in status & verify-prompt
	// without resetting the intervention level (anti-gaming).
	if err := cmdLoopReassess(c, []string{"--summary", "Switching from regex to structured date parser", "--handoff-model", "gemini-4-neon"}); err != nil {
		t.Fatalf("cmdLoopReassess: %v", err)
	}
	if c.state.Loops["sess-churn"].InterventionLevel != loopInterventionReassess {
		t.Fatalf("wp loop reassess must not bypass intervention level, got %d", c.state.Loops["sess-churn"].InterventionLevel)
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

	// Recovery: fixing the real issue and recording PASS resets InterventionLevel to 0!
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
	if c.state.Loops["sess-osc"].InterventionLevel != loopInterventionNone {
		t.Fatalf("PASS must reset InterventionLevel to 0, got %d", c.state.Loops["sess-osc"].InterventionLevel)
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
	if got := c.state.Loops["sess-recgap"].InterventionLevel; got != loopInterventionNone {
		t.Fatalf("2 advancing commits on one gap must stay at Level 0, got level %d", got)
	}

	// Round 3: still same gap -> Level 1 (ground).
	commitFile(t, repo, "parser.go", "package p\nvar step = 3\n", "partial fix 3")
	if err := cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "claude-sonnet-5-5", "--summary", "Nil slice still fails", "--gaps", "Handle nil slice in parser.go:10"}); err != nil {
		t.Fatal(err)
	}
	if got := c.state.Loops["sess-recgap"].InterventionLevel; got != loopInterventionGround {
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
	if c.state.Loops["sess-clear"].InterventionLevel != loopInterventionGround {
		t.Fatalf("expected Level 1 on A->B->A revert, got %d", c.state.Loops["sess-clear"].InterventionLevel)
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
	if c.state.Loops["sess-clear"].InterventionLevel != loopInterventionNone {
		t.Fatalf("2 consecutive clean rounds must decay InterventionLevel back to 0, got %d", c.state.Loops["sess-clear"].InterventionLevel)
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
	if c2.state.Loops["sess-l2chk"].InterventionLevel != loopInterventionReassess {
		t.Fatalf("expected Level 2 before single failed check, got %d", c2.state.Loops["sess-l2chk"].InterventionLevel)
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
