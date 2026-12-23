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

	// Test-skip / scope drift detection: adding t.Skip in a failing commit trips scope_drift.
	commitFile(t, repo, "parser_test.go", "package p\nimport \"testing\"\nfunc TestEdge(t *testing.T) { t.Skip(\"flaky\") }\n", "skip failing test")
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

// TestLoopCheckSameErrorStagnationEscalation proves that repeating the exact
// same reality-probe error across commits triggers Level 1 -> Level 2 -> Level 3
// even when HEAD advances every time, while changing error output resets the streak.
func TestLoopCheckSameErrorStagnationEscalation(t *testing.T) {
	repo := initTempGitRepo(t)
	probePath := filepath.Join(repo, ".waypoint", "verify")
	if err := os.MkdirAll(filepath.Dir(probePath), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := "#!/bin/sh\necho 'ECONNREFUSED 127.0.0.1:5432 at 2026-12-23T10:00:01Z (12ms)' >&2\nexit 1\n"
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

	// 3 failing check runs across 3 distinct commits with same normalized error -> Level 1 ground!
	for i := 1; i <= 3; i++ {
		commitFile(t, repo, "work.txt", fmt.Sprintf("try %d\n", i), fmt.Sprintf("attempt %d", i))
		if err := cmdLoopCheck(c, nil); err == nil {
			t.Fatalf("expected check to fail on attempt %d", i)
		}
	}
	rep := c.evalLoopStop(stopIn)
	if rep.Decision != "continue" || !strings.Contains(rep.Reason, "Ground & Refocus") || !strings.Contains(rep.Reason, "same error output") {
		t.Fatalf("expected Level 1 ground on 3 identical check failures, got %+v", rep)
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
