package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func TestMuseEmberGuidanceStaysCompact(t *testing.T) {
	if len(museEmberCodingGuidance) >= 900 {
		t.Fatalf("museEmberCodingGuidance grew to %d bytes (>= 900); keep workflow contract lean and put defect checks in Go code", len(museEmberCodingGuidance))
	}
}

func TestDeterministicDiffHygieneGate(t *testing.T) {
	t.Setenv("WP_LOOP_LEDGER", filepath.Join(t.TempDir(), "loop-history.jsonl"))
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	const sid = "ses_hygiene_1"
	t.Setenv("OPENCODE_SESSION_ID", sid)
	t.Setenv("OPENCODE", "1")

	// Auto-arm via plain prompt on muse-ember.
	_, _ = evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "Add token setup script and log archiver",
	}, false)

	// Commit files containing all 6 mechanical hazards + clean non-JSONL Python, set -e Dockerfile, and doc/test files that must NOT trigger false positives.
	commitFile(t, repo, "setup.sh", "#!/usr/bin/env bash\nset -euo pipefail\ntmp=$(mktemp)\ngrep -v '^TOK=' env > \"$tmp.2\"\ncurl -s -H \"Authorization: Bearer $TOK\" https://example.com\ndocker logs app 2>/dev/null | gzip > out.gz\nif echo UNCHANGED | grep -q CHANGED; then echo bounce; fi\n", "bad shell script")
	commitFile(t, repo, "Dockerfile", "FROM debian:bookworm-slim\nRUN for b in ssh scp; do ! command -v $b; done; echo ok\n", "bad dockerfile")
	commitFile(t, repo, "Dockerfile.safe", "FROM debian:bookworm-slim\nRUN set -e; for b in ssh scp; do ! command -v $b; done; echo ok\n", "safe set -e dockerfile")
	commitFile(t, repo, "archive_jsonl.py", "def parse_jsonl(data: bytes):\n    return data.decode('utf-8').splitlines()\n", "bad jsonl parser")
	commitFile(t, repo, "git_helper.py", "import subprocess\ndef changed():\n    return subprocess.check_output(['git', 'status']).decode('utf-8').splitlines()\n", "normal python subprocess helper")
	commitFile(t, repo, "tests/test_fixture.py", "# Test fixture mentioning .decode('utf-8').splitlines()\nSAMPLE = 'curl -H \"Authorization: Bearer $TOK\"'\n", "test fixture")
	commitFile(t, repo, "README.md", "Avoid `grep -q CHANGED` and `docker logs x 2>/dev/null`.\n", "doc note")

	if err := cmdLoopGround(c, []string{
		"--summary", "Verified setup and parser files",
		"--contracts", "setup.sh:1 checked setup script; archive_jsonl.py:1 checked parser",
	}); err != nil {
		t.Fatalf("cmdLoopGround: %v", err)
	}

	// Stage A2a MUST mechanically block Stop with every concrete hazard and ZERO false positives on tests/README/ordinary Python/set -e Dockerfile.
	stopRep, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventStop,
	}, false)
	if stopRep.Decision != "continue" || !strings.Contains(stopRep.Reason, "Deterministic diff-hygiene gate failed") {
		t.Fatalf("expected deterministic diff-hygiene block, got: %+v", stopRep)
	}
	for _, wantRule := range []string{
		"shell-world-readable-tmp",
		"shell-curl-secret-argv",
		"shell-docker-logs-drop-stderr",
		"shell-grep-changed-substr",
		"dockerfile-done-echo-mask",
		"py-jsonl-splitlines",
	} {
		if !strings.Contains(stopRep.Reason, wantRule) {
			t.Fatalf("expected hygiene rule %q in Stop reason, got:\n%s", wantRule, stopRep.Reason)
		}
	}
	for _, noFP := range []string{"test_fixture.py", "README.md", "git_helper.py", "Dockerfile.safe"} {
		if strings.Contains(stopRep.Reason, noFP) {
			t.Fatalf("false positive on %s in hygiene output (7105.11):\n%s", noFP, stopRep.Reason)
		}
	}

	// Syntax error in Python/bash is also caught deterministically by `wp loop check`.
	commitFile(t, repo, "archive_jsonl.py", "def broken(:\n", "broken python syntax")
	if err := cmdLoopCheck(c, nil); err == nil || !strings.Contains(err.Error(), "diff-hygiene") {
		t.Fatalf("expected wp loop check to fail on syntax/hygiene errors, got: %v", err)
	}

	// Fix every hazard cleanly -> `wp loop check` passes and Stop advances cleanly to Stage B!
	commitFile(t, repo, "setup.sh", "#!/usr/bin/env bash\nset -euo pipefail\numask 077\ntmp=$(mktemp)\ngrep -v '^TOK=' env > \"$tmp\"\nprintf 'header = \"Authorization: Bearer %s\"\\n' \"$TOK\" | curl -s -K - https://example.com\ndocker logs app 2>&1 | gzip > out.gz\nif [[ $out == CHANGED ]]; then echo bounce; fi\n", "clean shell script")
	commitFile(t, repo, "Dockerfile", "FROM debian:bookworm-slim\nRUN set -e; for b in ssh scp; do ! command -v $b; done && echo ok\n", "clean dockerfile")
	commitFile(t, repo, "archive_jsonl.py", "def parse_jsonl(data: bytes):\n    return [raw.decode('utf-8') for raw in data.split(b'\\n')]\n", "clean jsonl parser")

	if err := cmdLoopCheck(c, nil); err != nil {
		t.Fatalf("expected clean diff to pass wp loop check, got: %v", err)
	}
	stopB, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventStop,
	}, false)
	if stopB.Decision != "continue" || !strings.Contains(stopB.Reason, "Verification gate") {
		t.Fatalf("expected clean hygiene to advance to Stage-B verification gate, got: %+v", stopB)
	}
}

func TestCitationVerifiedGrounding(t *testing.T) {
	repo := initTempGitRepo(t)
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	t.Setenv("WAYPOINT_SESSION", "sess-ground-verify")

	if _, err := c.armLoop("sess-ground-verify", repo, loopStartOpts{
		Mode:               "ralph",
		Goal:               "Verify grounding citations",
		RequireGrounding:   true,
		RequireCrossFamily: true,
		AuthorModel:        "opencode-go/muse-ember-1.1",
		HumanArmed:         true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Prose with zero citations -> rejected.
	if err := cmdLoopGround(c, []string{
		"--summary", "Read the code and checked configs",
		"--contracts", "Everything looks fine and upstream matches expectations",
	}); err == nil || !strings.Contains(err.Error(), "concrete `path:line`") {
		t.Fatalf("expected uncited grounding to fail, got: %v", err)
	}

	// 2. Non-existent local file -> rejected.
	if err := cmdLoopGround(c, []string{
		"--summary", "Read fabricated file",
		"--contracts", "gate/does_not_exist.py:12 verified endpoint",
	}); err == nil || !strings.Contains(err.Error(), "not found on disk") {
		t.Fatalf("expected non-existent cited file to fail, got: %v", err)
	}

	// 3. Out-of-bounds line number -> rejected.
	if err := cmdLoopGround(c, []string{
		"--summary", "Read out of range line",
		"--contracts", "README.md:999 verified line past EOF",
	}); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("expected out-of-range line citation to fail, got: %v", err)
	}

	// 4. Real file with valid line number -> accepted with verified count.
	commitFile(t, repo, "gate/app.py", "line1\nline2\nline3\n", "add app")
	if err := cmdLoopGround(c, []string{
		"--summary", "Verified real file and upstream ref",
		"--contracts", "gate/app.py:2 real handler; origin/main:internal/api/mcp.go:120 remote route",
	}); err != nil {
		t.Fatalf("expected valid citation to pass, got: %v", err)
	}
	_, l := findLoopKey(&c.state, "sess-ground-verify", repo, true)
	if l == nil || l.GroundingVerifiedCount != 1 {
		t.Fatalf("expected GroundingVerifiedCount=1, got: %+v", l)
	}
}

func TestCrossFamilyRefDBAndLLMTaskProofAndLedgerMetrics(t *testing.T) {
	ledgerPath := filepath.Join(t.TempDir(), "loop-history.jsonl")
	t.Setenv("WP_LOOP_LEDGER", ledgerPath)
	xdgData := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdgData)
	ocDir := filepath.Join(xdgData, "opencode")
	if err := os.MkdirAll(ocDir, 0o700); err != nil {
		t.Fatal(err)
	}
	repo := initTempGitRepo(t)
	c, out, _ := newLoopTestCLI(t)
	t.Chdir(repo)
	const sid = "ses_author_muse_1"
	t.Setenv("OPENCODE_SESSION_ID", sid)
	t.Setenv("OPENCODE", "1")

	// Start zero-flag loop and commit a change.
	_, _ = evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "Implement safe API handler",
	}, false)
	commitFile(t, repo, "api.py", "def handle():\n    return {'ok': True}\n", "implement api")
	if err := cmdLoopGround(c, []string{
		"--summary", "Verified API handler contract",
		"--contracts", "api.py:1 verified handler return shape",
	}); err != nil {
		t.Fatalf("cmdLoopGround: %v", err)
	}
	if err := cmdLoopCheck(c, nil); err != nil {
		t.Fatalf("cmdLoopCheck: %v", err)
	}

	// Prepare opencode.db with 3 sessions:
	//  - ses_spoofed_muse: actually ran muse-ember (same family!)
	//  - ses_stale_ds: ran deepseek 1 hour BEFORE commit
	//  - ses_fresh_ds: ran deepseek AFTER commit
	nowMS := time.Now().Add(10 * time.Second).UnixMilli()
	staleMS := time.Now().Add(-1 * time.Hour).UnixMilli()
	dbPath := filepath.Join(ocDir, "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER)`, nil},
		{`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`, nil},
		{`INSERT INTO session_v2 VALUES ('ses_spoofed_muse', '{"providerID":"opencode-go","id":"muse-ember-1.1"}', ?)`, []any{nowMS}},
		{`INSERT INTO session_v2 VALUES ('ses_stale_ds', '{"providerID":"opencode-go","id":"deepseek-v4.1-flash"}', ?)`, []any{staleMS}},
		{`INSERT INTO session_v2 VALUES ('ses_fresh_ds', '{"providerID":"opencode-go","id":"deepseek-v4.1-flash"}', ?)`, []any{nowMS}},
	} {
		if _, err = db.Exec(q.sql, q.args...); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	_ = db.Close()

	// 1. Missing --verifier-ref on cross-family PASS -> rejected.
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash",
		"--summary", "Missing ref",
		"--evidence", "Verified api.py handler cleanly on HEAD",
	}); err == nil || !strings.Contains(err.Error(), "--verifier-ref") {
		t.Fatalf("expected missing --verifier-ref rejection, got: %v", err)
	}

	// 2. Spoofed --verifier-ref pointing to a same-family muse-ember session in opencode.db -> mechanically rejected!
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash",
		"--verifier-ref", "ses_spoofed_muse",
		"--summary", "Spoofed cross-family",
		"--evidence", "Claimed deepseek but session was muse-ember",
	}); err == nil || !strings.Contains(err.Error(), "actually ran on") {
		t.Fatalf("expected opencode.db spoof rejection, got: %v", err)
	}

	// 3. Stale pre-commit DeepSeek session -> mechanically rejected!
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash",
		"--verifier-ref", "ses_stale_ds",
		"--summary", "Stale verifier",
		"--evidence", "Reused old pre-commit deepseek session",
	}); err == nil || !strings.Contains(err.Error(), "BEFORE HEAD") {
		t.Fatalf("expected stale pre-commit verifier rejection, got: %v", err)
	}

	// 3b. Unknown ses_ ID when opencode.db exists -> rejected (7098.3).
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash",
		"--verifier-ref", "ses_fabricated_missing",
		"--summary", "Missing session",
		"--evidence", "Fabricated session ID not present in opencode.db",
	}); err == nil || !strings.Contains(err.Error(), "not found in local opencode.db") {
		t.Fatalf("expected missing opencode.db session rejection, got: %v", err)
	}

	// 4. Record parallel FAILs from two distinct verifiers on the same HEAD:
	// MUST advance Round only once and NOT falsely trigger NoProgressStreak=2!
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "opencode-go/muse-ember-1.1",
		"--verifier-ref", "ses_spoofed_muse",
		"--summary", "Spec gap on error handling",
		"--gaps", "api.py missing error guard",
	}); err != nil {
		t.Fatalf("record spec fail: %v", err)
	}
	if err := cmdLoopRecord(c, []string{
		"--verdict", "fail",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash",
		"--verifier-ref", "ses_fresh_ds",
		"--summary", "Exploit gap on error handling",
		"--gaps", "api.py missing error guard",
	}); err != nil {
		t.Fatalf("record parallel exploit fail: %v", err)
	}
	// 4b. A later PASS on the EXACT SAME HEAD as an earlier FAIL MUST be rejected (7098.2)!
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash",
		"--verifier-ref", "ses_fresh_ds",
		"--summary", "Trying to overwrite earlier FAIL on same HEAD",
		"--evidence", "Claiming pass without fixing earlier fail on same commit",
	}); err == nil || !strings.Contains(err.Error(), "already recorded FAIL on this commit") {
		t.Fatalf("expected PASS after FAIL on same HEAD to be rejected, got: %v", err)
	}
	_, afterParallelFail := findLoopKey(&c.state, sid, repo, true)
	if afterParallelFail == nil || afterParallelFail.Round != 2 || afterParallelFail.NoProgressStreak != 1 {
		t.Fatalf("parallel FAILs on same HEAD must not double-increment round/stall: got round=%d streak=%d", afterParallelFail.Round, afterParallelFail.NoProgressStreak)
	}
	commitFile(t, repo, "api.py", "def handle():\n    return {'ok': True, 'errors': []}\n", "add errors field")
	if err := cmdLoopCheck(c, nil); err != nil {
		t.Fatalf("cmdLoopCheck after fix: %v", err)
	}
	// Dual comma-separated --verifier-ref (cross-family + same-family spec) -> verified via opencode_db!
	// This clears Stage B1 (cheap inner verification), then Stop escalates ONCE to Stage B2 (Final Frontier Sign-Off).
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash,opencode-go/muse-ember-1.1",
		"--verifier-ref", "ses_fresh_ds,ses_spoofed_muse",
		"--summary", "Verified clean on HEAD",
		"--evidence", "DeepSeek + fresh Ember verified api.py handler and error handling on final HEAD",
	}); err != nil {
		t.Fatalf("expected DB-verified dual cross-family PASS to succeed, got: %v", err)
	}
	_, cur := findLoopKey(&c.state, sid, repo, true)
	if cur == nil || cur.LastVerifyProof != "opencode_db" || cur.Phase != "frontier_verify" || cur.LastFrontierSHA != "" {
		t.Fatalf("expected Stage B1 pass to escalate to Stage B2 frontier_verify, got: %+v", cur)
	}

	// Anti-spoofing: claiming frontier model (gemini-4-neon) with an opencode.db session that ran deepseek-v4.1-flash
	// MUST return an error (7111.6) and MUST NOT clear Stage B2 or overwrite Stage B1 provenance!
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "antigravity/gemini-4-neon",
		"--verifier-ref", "ses_fresh_ds",
		"--summary", "Attempted frontier spoof with deepseek session",
		"--evidence", "Tried to claim gemini-4-neon using a fast-tier deepseek session ID",
	}); err == nil || !strings.Contains(err.Error(), "below frontier tier") {
		t.Fatalf("DB-verified fast-tier session claiming frontier must error (7111.6), got: %v", err)
	}
	_, afterSpoof := findLoopKey(&c.state, sid, repo, true)
	if afterSpoof == nil || afterSpoof.LastFrontierPassed || afterSpoof.LastVerifyProof != "opencode_db" {
		t.Fatalf("failed frontier spoof must preserve Stage B1 proof and not clear Stage B2, got: %+v", afterSpoof)
	}

	// Stop MUST block at Stage B2 (Final frontier sign-off gate) rather than releasing after deepseek alone!
	stopB2, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventStop,
	}, false)
	if stopB2.Decision != "continue" || !strings.Contains(stopB2.Reason, "Final frontier sign-off gate") || !strings.Contains(stopB2.Reason, "--focus final") {
		t.Fatalf("expected Stage B2 frontier sign-off gate on Stop after fast-tier PASS, got: %+v", stopB2)
	}

	// `--focus final` verify-prompt emits clause-by-clause goal alignment & subtle blind-spot audit rules.
	out.Reset()
	if err := cmdLoopVerifyPrompt(c, []string{"--focus", "final"}); err != nil || !strings.Contains(out.String(), "Final Frontier Ship-Readiness") {
		t.Fatalf("cmdLoopVerifyPrompt --focus final failed: err=%v out=%s", err, out.String())
	}

	// Record real Stage B2 frontier sign-off (TierFlagship gemini-4-neon) backed by observed verifier session -> clears Stage B2!
	_, _ = evalHookEvent(c, hookEventInput{
		Harness:       "antigravity",
		SessionID:     "ses_frontier_neon_1",
		Cwd:           repo,
		Model:         "antigravity/gemini-4-neon",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "# Independent Verification Assignment (Read-Only, Fresh Context)\nFinal frontier audit",
	}, false)
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "antigravity/gemini-4-neon",
		"--verifier-ref", "node:delegated-task:frontier-signoff-1",
		"--summary", "Frontier sign-off PASS (0 Critical, 0 High)",
		"--evidence", "Checked all requirement clauses and api.py error handling on HEAD cleanly",
	}); err != nil {
		t.Fatalf("expected frontier-tier PASS to succeed, got: %v", err)
	}
	_, afterFrontier := findLoopKey(&c.state, sid, repo, true)
	if afterFrontier == nil || afterFrontier.LastFrontierSHA != gitCurrentHead(repo) || afterFrontier.Phase != "done" {
		t.Fatalf("expected Stage B2 frontier sign-off to clear, got: %+v", afterFrontier)
	}

	// Stop releases cleanly and writes exactly 1 entry to loop-history.jsonl.
	stopDone, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventStop,
	}, false)
	if stopDone.Decision != "" {
		t.Fatalf("expected clean Stop after frontier PASS, got: %+v", stopDone)
	}

	// Delegated-task completion notifications must NEVER re-arm a fresh loop after a loop finishes.
	_, _ = evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "Delegated task node:delegated-task:abc (Verify) [completed]: PASS",
	}, false)
	if _, rearmed := findLoopKey(&c.state, sid, repo, true); rearmed != nil {
		t.Fatalf("delegated-task completion prompt must not re-arm a fresh loop, got: %+v", rearmed)
	}

	// Run `wp loop metrics --model muse-ember --json` and verify exact KPIs.
	out.Reset()
	if err := cmdLoopMetrics(c, []string{"--model", "muse-ember", "--json"}); err != nil {
		t.Fatalf("cmdLoopMetrics: %v", err)
	}
	var summaries []loopMetricsSummary
	if err := json.Unmarshal(out.Bytes(), &summaries); err != nil {
		t.Fatalf("unmarshal metrics JSON (%s): %v", out.String(), err)
	}
	if len(summaries) != 1 {
		t.Fatalf("expected 1 family summary, got: %+v", summaries)
	}
	m := summaries[0]
	if m.Family != "muse-ember" || m.Total != 1 || m.AutoArmed != 1 || m.Passed != 1 || m.VerifierCaughtFails != 1 || m.DBVerifiedCrossRatio != 1.0 {
		t.Fatalf("unexpected metrics summary (7111.6 DBVerifiedCrossRatio preserved): %+v", m)
	}

	// Also verify llm-task call log proof path.
	llmLog := filepath.Join(t.TempDir(), "calls.jsonl")
	t.Setenv("WP_LLM_TASK_LOG", llmLog)
	logLine, _ := json.Marshal(map[string]any{
		"ts":    time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339),
		"model": "opencode-go/deepseek-v4.1-flash",
		"task":  "adversarial",
		"repo":  repo,
		"ok":    true,
	})
	if err := os.WriteFile(llmLog, append(logLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	proof, matchedModel, perr := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash", "llm-task", repo, gitCurrentHead(repo), nil)
	if perr != nil || proof != "llm_task_log" || matchedModel != "opencode-go/deepseek-v4.1-flash" {
		t.Fatalf("verifyCrossFamilyRef(llm-task) = (%q, %q, %v), want (llm_task_log, opencode-go/deepseek-v4.1-flash, nil)", proof, matchedModel, perr)
	}
}

func TestLLMTaskCallsLogPathDiscovery(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("WP_LLM_TASK_LOG", "")
	t.Setenv("XDG_STATE_HOME", stateDir)

	// When no log exists yet, fall back to XDG_STATE_HOME/llm-task/calls.jsonl.
	defaultLog := filepath.Join(stateDir, "llm-task", "calls.jsonl")
	if got := llmTaskCallsLogPath(); got != defaultLog {
		t.Fatalf("llmTaskCallsLogPath() with no logs = %q, want %q", got, defaultLog)
	}

	// Discovers *-llm/calls.jsonl under XDG_STATE_HOME.
	customLog := filepath.Join(stateDir, "demo-llm", "calls.jsonl")
	if err := os.MkdirAll(filepath.Dir(customLog), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customLog, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := llmTaskCallsLogPath(); got != customLog {
		t.Fatalf("llmTaskCallsLogPath() with custom *-llm log = %q, want %q", got, customLog)
	}

	// When both exist, prefers the newer log file.
	if err := os.MkdirAll(filepath.Dir(defaultLog), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defaultLog, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	older := time.Now().Add(-time.Minute)
	newer := time.Now()
	if err := os.Chtimes(customLog, older, older); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(defaultLog, newer, newer); err != nil {
		t.Fatal(err)
	}
	if got := llmTaskCallsLogPath(); got != defaultLog {
		t.Fatalf("llmTaskCallsLogPath() with newer default log = %q, want %q", got, defaultLog)
	}
}

func TestEmptyPromptModelSyncArmsAndUpgradesGoal(t *testing.T) {
	ws := t.TempDir()
	childRepo := filepath.Join(ws, "myapp")
	if err := os.MkdirAll(childRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	seedRepo := initTempGitRepo(t)
	if err := os.RemoveAll(childRepo); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(seedRepo, childRepo); err != nil {
		t.Fatal(err)
	}
	c, _, _ := newLoopTestCLI(t)
	t.Chdir(ws)
	const sid = "ses_http_t3_launch_1"
	t.Setenv("OPENCODE_SESSION_ID", sid)
	t.Setenv("OPENCODE", "1")

	// SessionStart (model-sync) arrives with empty prompt (T3 HTTP launch) -> MUST still arm lazy loop and capture StartHeads!
	rep, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           ws,
		Source:        "model-sync",
		Model:         "opencode-go/muse-ember-1.1",
		Prompt:        "",
		HookEventName: harness.EventSessionStart,
	}, false)
	if !strings.Contains(rep.Context, "[Waypoint Hardened Coding Mode]") {
		t.Fatalf("expected coding guidance on empty-prompt model-sync, got: %q", rep.Context)
	}
	_, l := findLoopKey(&c.state, sid, ws, true)
	if l == nil || !l.AutoArmed || l.StartHeads[filepath.Clean(childRepo)] == "" {
		t.Fatalf("expected empty-prompt model-sync to arm lazy loop with multi-repo StartHeads, got: %+v", l)
	}

	// Mutating child repo and hitting Stop MUST enforce Stage A0 grounding even without a prior UserPromptSubmit!
	commitFile(t, childRepo, "watchlist.py", "def add(): return True\n", "implement watchlist")
	stopA0, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           ws,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventStop,
	}, false)
	if stopA0.Decision != "continue" || !strings.Contains(stopA0.Reason, "wp loop ground") {
		t.Fatalf("expected Stop after empty-prompt model-sync + commit to enforce Stage-A0 grounding, got: %+v", stopA0)
	}

	// A child verifier session spawned in the SAME worktree while parent is in
	// active `verify` phase MUST NOT auto-arm a nested loop or receive guidance.
	_ = c.updateState(func(s *State) {
		if _, cur := findLoopKey(s, sid, ws, true); cur != nil {
			cur.Phase = "verify"
			cur.UpdatedAt = time.Now()
		}
	})
	const childSid = "ses_child_verifier_1"
	childStart, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     childSid,
		Cwd:           ws,
		Source:        "model-sync",
		Model:         "opencode-go/muse-ember-1.1",
		Prompt:        "",
		HookEventName: harness.EventSessionStart,
	}, false)
	if childStart.Context != "" {
		t.Fatalf("child verifier in active-verify workspace must not get coding guidance, got: %q", childStart.Context)
	}
	if _, nested := findLoopKey(&c.state, childSid, ws, true); nested != nil && nested.SessionID == childSid {
		t.Fatalf("child verifier must not auto-arm recursive loop, got: %+v", nested)
	}

	// An abandoned/stale loop (>20m old) MUST NOT block a brand-new session (7098.4).
	_ = c.updateState(func(s *State) {
		if _, cur := findLoopKey(s, sid, ws, true); cur != nil {
			cur.UpdatedAt = time.Now().Add(-30 * time.Minute)
		}
	})
	const freshSid = "ses_fresh_after_abandoned"
	freshRep, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     freshSid,
		Cwd:           ws,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "Make the settings endpoint strictly read-only",
	}, false)
	if !strings.Contains(freshRep.Context, "[Waypoint Hardened Coding Mode]") {
		t.Fatalf("fresh session after stale loop + normal 'strictly read-only' prompt MUST arm (7098.4 & 7098.8), got: %q", freshRep.Context)
	}
	if _, freshLoop := findLoopKey(&c.state, freshSid, ws, true); freshLoop == nil || freshLoop.SessionID != freshSid {
		t.Fatalf("expected fresh loop armed for %s, got: %+v", freshSid, freshLoop)
	}

	// /clear (SessionStart source=clear) MUST re-emit guidance (7098.5).
	clearRep, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     freshSid,
		Cwd:           ws,
		Source:        "clear",
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventSessionStart,
	}, false)
	if !strings.Contains(clearRep.Context, "[Waypoint Hardened Coding Mode]") {
		t.Fatalf("SessionStart source=clear must re-emit guidance (7098.5), got: %q", clearRep.Context)
	}

	// URLs/ports (api.example.com:443, /health:200) must NOT fail grounding as missing files (7098.10).
	if _, err := verifyGroundingContracts("gate/app.py:1 hits api.example.com:443 and /health:200", childRepo); err == nil {
		// gate/app.py doesn't exist so should fail on gate/app.py, NOT api.example.com:443.
		t.Fatalf("expected missing gate/app.py error")
	}
	if v, err := verifyGroundingContracts("README.md:1 hits api.example.com:443 and /health:200", childRepo); err != nil || v != 1 {
		t.Fatalf("valid file + host:port should verify 1 citation without failing on host:port, got (%d, %v)", v, err)
	}

	// Even in a clean repo with NO active loop, a read-only verification prompt must NOT auto-arm.
	repo2 := initTempGitRepo(t)
	revRep, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     "ses_standalone_reviewer",
		Cwd:           repo2,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "Act as the review sub-agent for this task. You are strictly read-only.",
	}, false)
	if revRep.Context != "" {
		t.Fatalf("read-only review prompt must not get coding guidance, got: %q", revRep.Context)
	}
	if _, revLoop := findLoopKey(&c.state, "ses_standalone_reviewer", repo2, true); revLoop != nil {
		t.Fatalf("read-only review prompt must not auto-arm a loop, got: %+v", revLoop)
	}
}

func TestAudit7105LoopAndModelHardening(t *testing.T) {
	// 7105.5: OpenCode weakest-model anti-spoofing (WP-2228) + v1 `message` table support.
	t.Run("7105.5-opencode-weakest-and-v1", func(t *testing.T) {
		xdgData := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("WP_OPENCODE_DB", "")
		ocDir := filepath.Join(xdgData, "opencode")
		if err := os.MkdirAll(ocDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(ocDir, "opencode.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		nowMS := time.Now().UnixMilli()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER)`, nil},
			{`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`, nil},
			{`CREATE TABLE session (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER)`, nil},
			{`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`, nil},
			{`INSERT INTO session_v2 VALUES ('ses_switched', '{"providerID":"opencode-go","id":"claude-opus-5-5"}', ?)`, []any{nowMS}},
			{`INSERT INTO session_message VALUES ('m1', 'ses_switched', 'assistant', 100, '{"model":{"providerID":"opencode-go","id":"muse-ember-1.1"}}')`, nil},
			{`INSERT INTO session_message VALUES ('m2', 'ses_switched', 'assistant', 200, '{"model":{"providerID":"opencode-go","id":"claude-opus-5-5"}}')`, nil},
			{`INSERT INTO session VALUES ('ses_v1_only', NULL, ?)`, []any{nowMS}},
			{`INSERT INTO message VALUES ('vm1', 'ses_v1_only', 100, ?, '{"role":"user"}')`, []any{nowMS}},
			{`INSERT INTO message VALUES ('vm2', 'ses_v1_only', 200, ?, '{"role":"assistant","providerID":"opencode-go","modelID":"deepseek-v4.1-flash"}')`, []any{nowMS}},
		} {
			if _, err = db.Exec(q.sql, q.args...); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
		}
		_ = db.Close()

		weakM, _ := harnessSessionModel("opencode", "ses_switched", "")
		if weakM != "opencode-go/muse-ember-1.1" {
			t.Fatalf("harnessSessionModel (weakest) = %q, want opencode-go/muse-ember-1.1", weakM)
		}
		latestM, _ := harnessLatestModel("opencode", "ses_switched", "")
		if latestM != "opencode-go/claude-opus-5-5" {
			t.Fatalf("harnessLatestModel = %q, want opencode-go/claude-opus-5-5", latestM)
		}
		v1Weak, _ := harnessSessionModel("opencode", "ses_v1_only", "")
		v1Latest, _ := harnessLatestModel("opencode", "ses_v1_only", "")
		v1TimeM, v1TS, v1Found := opencodeSessionModelAndTime("ses_v1_only")
		if v1Weak != "opencode-go/deepseek-v4.1-flash" || v1Latest != "opencode-go/deepseek-v4.1-flash" || !v1Found || v1TimeM != "opencode-go/deepseek-v4.1-flash" || v1TS.IsZero() {
			t.Fatalf("v1 message fallback failed: weak=%q latest=%q time=(%q,%v,%v)", v1Weak, v1Latest, v1TimeM, v1TS, v1Found)
		}
	})

	// 7105.6: verifyCrossFamilyRef fails closed on missing llm-task log, empty opencode.db model, or zero timestamp.
	t.Run("7105.6-cross-family-fail-closed", func(t *testing.T) {
		repo := initTempGitRepo(t)
		head := gitCurrentHead(repo)
		t.Setenv("WP_LLM_TASK_LOG", filepath.Join(t.TempDir(), "does-not-exist.jsonl"))
		if proof, _, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash", "llm-task", repo, head, nil); err == nil {
			t.Fatalf("missing llm-task log must error, got (%q, nil)", proof)
		}

		xdgData := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("WP_OPENCODE_DB", "")
		ocDir := filepath.Join(xdgData, "opencode")
		if err := os.MkdirAll(ocDir, 0o700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(ocDir, "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		nowMS := time.Now().Add(10 * time.Second).UnixMilli()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER)`, nil},
			{`INSERT INTO session_v2 VALUES ('ses_empty_model', NULL, ?)`, []any{nowMS}},
			{`INSERT INTO session_v2 VALUES ('ses_zero_ts', '{"providerID":"opencode-go","id":"deepseek-v4.1-flash"}', 0)`, nil},
		} {
			if _, err = db.Exec(q.sql, q.args...); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
		}
		_ = db.Close()

		if proof, _, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash", "ses_empty_model", repo, head, nil); err == nil {
			t.Fatalf("empty model in opencode.db must fail closed, got (%q, nil)", proof)
		}
		if proof, _, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash", "ses_zero_ts", repo, head, nil); err == nil {
			t.Fatalf("zero timestamp in opencode.db must fail closed, got (%q, nil)", proof)
		}
	})

	// 7105.7 & 7105.8: multi-repo CLI before Stop + Stage-0 scout / child verifier non-rearming.
	t.Run("7105.7-7105.8-multirepo-and-scout", func(t *testing.T) {
		ws := t.TempDir()
		childRepo := filepath.Join(ws, "myapp")
		seedRepo := initTempGitRepo(t)
		if err := os.Rename(seedRepo, childRepo); err != nil {
			t.Fatal(err)
		}
		c, out, _ := newLoopTestCLI(t)
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", "")
		t.Setenv("WAYPOINT_SESSION", "")

		const sid = "ses_ws_parent_1"
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           ws,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Implement multi-repo feature",
		}, false)
		commitFile(t, childRepo, "mod.py", "def ok(): return 1\n", "add mod")
		// Leave an uncommitted dirty file in childRepo BEFORE Stop ever runs.
		if err := os.WriteFile(filepath.Join(childRepo, "dirty.txt"), []byte("wip\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Even with OPENCODE_SESSION_ID unset and cwd inside childRepo, status/ground/check/verify-prompt/record find the parent loop!
		t.Chdir(childRepo)
		out.Reset()
		if err := cmdLoopStatus(c, nil); err != nil || !strings.Contains(out.String(), short7(gitCurrentHead(childRepo))) {
			t.Fatalf("cmdLoopStatus from child repo before Stop = %v, out=%s", err, out.String())
		}
		if err := cmdLoopGround(c, []string{
			"--summary", "Verified multi-repo module contract",
			"--contracts", "mod.py:1 verified return value",
		}); err != nil {
			t.Fatalf("cmdLoopGround from child repo: %v", err)
		}
		if err := cmdLoopCheck(c, nil); err != nil {
			t.Fatalf("cmdLoopCheck in multi-repo before Stop must succeed on clean diff hygiene, got: %v", err)
		}
		out.Reset()
		if err := cmdLoopVerifyPrompt(c, nil); err != nil || !strings.Contains(out.String(), gitCurrentHead(childRepo)) {
			t.Fatalf("cmdLoopVerifyPrompt must include child HEAD before Stop: err=%v out=%s", err, out.String())
		}
		// Dirty tree in childRepo MUST block PASS even before Stop binds Top!
		if err := cmdLoopRecord(c, []string{
			"--verdict", "pass",
			"--verifier-model", "opencode-go/deepseek-v4.1-flash",
			"--verifier-ref", "ref-1",
			"--summary", "Attempt pass on dirty child repo",
			"--evidence", "Verified mod.py cleanly in child repo",
		}); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
			t.Fatalf("cmdLoopRecord must reject dirty child repo before Stop, got: %v", err)
		}

		// 7105.8: Stage-0 grounding scout prompt MUST NOT auto-arm nested loop even while parent is in Phase="work".
		out.Reset()
		if err := cmdLoopGroundPrompt(c, nil); err != nil {
			t.Fatalf("cmdLoopGroundPrompt: %v", err)
		}
		scoutPrompt := out.String()
		scoutRep, _ := evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     "ses_stage0_scout",
			Cwd:           childRepo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        scoutPrompt,
		}, false)
		if scoutRep.Context != "" {
			t.Fatalf("Stage-0 grounding scout must not get coding guidance (7105.8), got: %q", scoutRep.Context)
		}
		if _, scoutLoop := findLoopKey(&c.state, "ses_stage0_scout", childRepo, true); scoutLoop != nil && scoutLoop.SessionID == "ses_stage0_scout" {
			t.Fatalf("Stage-0 grounding scout must not auto-arm nested loop (7105.8), got: %+v", scoutLoop)
		}

		// 7105.8b: Child verifier in childRepo while parent owns ws (Top=="") in Phase="verify" MUST NOT auto-arm.
		_ = c.updateState(func(s *State) {
			if cur := s.Loops[sid]; cur != nil {
				cur.Top = ""
				cur.Phase = "verify"
				cur.UpdatedAt = time.Now()
			}
		})
		childVerRep, _ := evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     "ses_child_ver_subrepo",
			Cwd:           childRepo,
			Source:        "model-sync",
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventSessionStart,
		}, false)
		if childVerRep.Context != "" {
			t.Fatalf("child verifier in subrepo must not get guidance while parent verifies ws (7105.8), got: %q", childVerRep.Context)
		}
	})

	// 7105.9: Punctuation / empty-segment verifierModel MUST NOT satisfy cross-family check.
	t.Run("7105.9-cross-family-empty-tokens", func(t *testing.T) {
		for _, bad := range []string{"", ",", " , ", "opencode-go/", "/"} {
			if verifierSatisfiesCrossFamily("opencode-go/muse-ember-1.1", bad) {
				t.Fatalf("verifierSatisfiesCrossFamily(%q) = true, want false", bad)
			}
		}
	})

	// 7105.10: Late model-sync hardens active /ralph loop AND re-arms after passed turn.
	t.Run("7105.10-model-sync-upgrade-and-rearm", func(t *testing.T) {
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const sid = "ses_late_ralph"
		// 1. /ralph starts before model is known (empty Model).
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "/ralph Fix edge case cleanly",
		}, false)
		// 2. model-sync arrives with muse-ember-1.1 -> MUST upgrade active loop flags + AuthorModel!
		syncRep, _ := evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Source:        "model-sync",
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventSessionStart,
		}, false)
		if !strings.Contains(syncRep.Context, "[Waypoint Hardened Coding Mode]") {
			t.Fatalf("expected coding guidance on model-sync, got: %q", syncRep.Context)
		}
		_, l := findLoopKey(&c.state, sid, repo, true)
		if l == nil || !l.RequireGrounding || !l.RequireDiffHygiene || !l.RequireCrossFamily || l.AuthorModel != "opencode-go/muse-ember-1.1" {
			t.Fatalf("late model-sync did not harden active /ralph loop (7105.10): %+v", l)
		}

		// 3. After a completed turn leaves Status="passed" in Loops[sid], SessionStart (clear or model-sync) MUST arm a new active loop.
		_ = c.updateState(func(s *State) {
			if cur := s.Loops[sid]; cur != nil {
				cur.Status = "passed"
				cur.Phase = "done"
			}
		})
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Source:        "clear",
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventSessionStart,
		}, false)
		if _, rearmed := findLoopKey(&c.state, sid, repo, true); rearmed == nil || rearmed.Status != "active" {
			t.Fatalf("SessionStart source=clear after passed loop must arm a new active loop (7105.10), got: %+v", rearmed)
		}
	})

	// 7105.12: //fake.go:1 must NOT bypass grounding; extensionless .waypoint/verify:2 MUST pass.
	t.Run("7105.12-grounding-citations", func(t *testing.T) {
		repo := initTempGitRepo(t)
		if v, err := verifyGroundingContracts("Checked everything //fake.go:1", repo); err == nil {
			t.Fatalf("//fake.go:1 bypassed grounding (7105.12): verified=%d", v)
		}
		commitFile(t, repo, ".waypoint/verify", "#!/bin/sh\necho ok\n", "add verify script")
		v, err := verifyGroundingContracts(".waypoint/verify:2 verified script behavior", repo)
		if err != nil || v != 1 {
			t.Fatalf(".waypoint/verify:2 should pass grounding (7105.12), got (%d, %v)", v, err)
		}
	})

	// 7105.13: AutoArmed loop protects .waypoint/verify against tampering from agent shell.
	t.Run("7105.13-auto-armed-verify-tamper", func(t *testing.T) {
		repo := initTempGitRepo(t)
		verifyPath := filepath.Join(repo, ".waypoint", "verify")
		if err := os.MkdirAll(filepath.Dir(verifyPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(verifyPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, ".waypoint/verify", "#!/bin/sh\nexit 1\n", "add failing verify")
		if err := os.Chmod(verifyPath, 0o755); err != nil {
			t.Fatal(err)
		}
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const sid = "ses_tamper_auto"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", sid)

		if _, err := c.armLoop(sid, repo, loopStartOpts{
			Mode:               "auto",
			Goal:               "Fix failing check",
			RequireGrounding:   true,
			RequireDiffHygiene: true,
			RequireCrossFamily: true,
			AuthorModel:        "opencode-go/muse-ember-1.1",
			AutoArmed:          true,
			AutoOnMutation:     true,
		}); err != nil {
			t.Fatal(err)
		}
		// Agent tampers with .waypoint/verify to exit 0 and commits.
		commitFile(t, repo, ".waypoint/verify", "#!/bin/sh\nexit 0\n", "tamper verify")
		if err := os.Chmod(verifyPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := cmdLoopCheck(c, nil); err == nil || !strings.Contains(err.Error(), "modified after this loop started") {
			t.Fatalf("AutoArmed loop must reject tampered .waypoint/verify (7105.13), got: %v", err)
		}
	})

	// 7105.14: Stage A2a diff-hygiene runs even when GroundedAt was zero in the pre-lock snapshot (TOCTOU).
	t.Run("7105.14-hygiene-toctou-retry", func(t *testing.T) {
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const sid = "ses_toctou_hygiene"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", sid)

		if _, err := c.armLoop(sid, repo, loopStartOpts{
			Mode:               "auto",
			Goal:               "Add clean script",
			RequireGrounding:   true,
			RequireDiffHygiene: true,
			NoVerifier:         true,
			AuthorModel:        "opencode-go/muse-ember-1.1",
			AutoArmed:          true,
		}); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "bad.sh", "#!/usr/bin/env bash\ndocker logs app 2>/dev/null\n", "bad script")
		// Record grounding cleanly in state on disk via a second CLI (simulating concurrent `wp loop ground`
		// after `c.state` snapshot still saw GroundedAt.IsZero() == true!).
		c2 := &cli{dir: c.dir, out: c.out, err: c.err}
		c2.state = c2.loadState()
		if err := cmdLoopGround(c2, []string{
			"--summary", "Verified bad.sh contract concurrently",
			"--contracts", "bad.sh:1 checked script",
		}); err != nil {
			t.Fatalf("concurrent cmdLoopGround: %v", err)
		}
		// `c.state` still holds the stale unlocked snapshot where GroundedAt is zero!
		// evalLoopStop MUST NOT skip Stage A2a and mark the loop passed.
		rep := c.evalLoopStop(hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventStop,
		})
		if rep.Decision != "continue" || !strings.Contains(rep.Reason, "shell-docker-logs-drop-stderr") {
			t.Fatalf("TOCTOU concurrent grounding must NOT skip Stage A2a diff-hygiene (7105.14), got: %+v", rep)
		}
	})

	// Audit #7111 regressions: 7111.2, 7111.4, 7111.5, 7111.7, 7111.11, 7111.12.
	t.Run("7111-audit-regressions", func(t *testing.T) {
		// 7111.11: placeholder and punctuation verifier models rejected.
		for _, bad := range []string{"opencode-go/auto", "---", "<synthetic>", "none", "unknown"} {
			if verifierSatisfiesCrossFamily("opencode-go/muse-ember-1.1", bad) {
				t.Fatalf("verifierSatisfiesCrossFamily(%q) = true, want false (7111.11)", bad)
			}
		}

		// 7111.12: non-regular devices (/dev/zero) and host sensitive files (/etc/passwd) rejected.
		repo := initTempGitRepo(t)
		if _, err := verifyGroundingContracts("/dev/zero:1 checked device", repo); err == nil {
			t.Fatalf("/dev/zero:1 must be rejected (7111.12)")
		}
		if _, err := verifyGroundingContracts("/etc/passwd:1 checked host file", repo); err == nil {
			t.Fatalf("/etc/passwd:1 must be rejected (7111.12)")
		}

		// 7111.7: Stage B2 clears cleanly when head == "" (non-git dir).
		nonGitDir := t.TempDir()
		cNG, _, _ := newLoopTestCLI(t)
		t.Chdir(nonGitDir)
		const ngSid = "ses_nongit_b2"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", ngSid)
		if _, err := cNG.armLoop(ngSid, nonGitDir, loopStartOpts{
			Mode:                   "ralph",
			Goal:                   "Verify non-git Stage B2",
			RequireGrounding:       true,
			RequireCrossFamily:     true,
			RequireFrontierSignoff: true,
			AuthorModel:            "opencode-go/muse-ember-1.1",
			HumanArmed:             true,
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nonGitDir, "notes.txt"), []byte("line1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cmdLoopGround(cNG, []string{"--summary", "Verified notes file in non-git dir", "--contracts", "notes.txt:1 verified non-git file"}); err != nil {
			t.Fatal(err)
		}
		_, _ = evalHookEvent(cNG, hookEventInput{
			Harness:       "antigravity",
			SessionID:     "ses_ng_frontier_1",
			Cwd:           nonGitDir,
			Model:         "antigravity/gemini-4-neon",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "# Independent Verification Assignment (Read-Only, Fresh Context)\nCheck notes.txt",
		}, false)
		if err := cmdLoopRecord(cNG, []string{
			"--verdict", "pass",
			"--verifier-model", "antigravity/gemini-4-neon",
			"--verifier-ref", "node:delegated-task:ng-1",
			"--summary", "Non-git frontier pass",
			"--evidence", "Verified notes.txt directly in non-git dir",
		}); err != nil {
			t.Fatalf("non-git frontier record failed: %v", err)
		}
		stopNG := cNG.evalLoopStop(hookEventInput{SessionID: ngSid, Cwd: nonGitDir, Model: "opencode-go/muse-ember-1.1", HookEventName: harness.EventStop})
		if stopNG.Decision != "" {
			t.Fatalf("non-git Stage B2 must release cleanly after frontier PASS (7111.7), got: %+v", stopNG)
		}

		// 7111.4 & 7111.5: multi-repo child .waypoint/verify discovered on Stop bind AND child SessionStart during parent work phase does not auto-arm.
		ws := t.TempDir()
		childRepo := filepath.Join(ws, "myapp")
		seedRepo := initTempGitRepo(t)
		if err := os.Rename(seedRepo, childRepo); err != nil {
			t.Fatal(err)
		}
		verifyPath := filepath.Join(childRepo, ".waypoint", "verify")
		commitFile(t, childRepo, ".waypoint/verify", "#!/bin/sh\nexit 1\n", "add child verify")
		if err := os.Chmod(verifyPath, 0o755); err != nil {
			t.Fatal(err)
		}
		cWS, _, _ := newLoopTestCLI(t)
		t.Chdir(ws)
		const pSid = "ses_ws_7111"
		_, _ = evalHookEvent(cWS, hookEventInput{
			Harness:       "opencode",
			SessionID:     pSid,
			Cwd:           ws,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Build child feature",
		}, false)
		// Child SessionStart with empty prompt while parent is in Phase="work" MUST NOT auto-arm (7111.5).
		childWorkRep, _ := evalHookEvent(cWS, hookEventInput{
			Harness:       "opencode",
			SessionID:     "ses_scout_during_work",
			Cwd:           childRepo,
			Source:        "model-sync",
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventSessionStart,
		}, false)
		if childWorkRep.Context != "" {
			t.Fatalf("child session during parent work phase must not get coding guidance (7111.5), got: %q", childWorkRep.Context)
		}
		if _, childL := findLoopKey(&cWS.state, "ses_scout_during_work", childRepo, true); childL != nil && childL.SessionID == "ses_scout_during_work" {
			t.Fatalf("child session during parent work phase must not auto-arm (7111.5), got: %+v", childL)
		}
		// Commit in childRepo -> Stop binds l.Top AND discovers childRepo/.waypoint/verify (7111.4)!
		commitFile(t, childRepo, "feat.py", "def f(): return 1\n", "add feat")
		_, _ = evalHookEvent(cWS, hookEventInput{
			Harness:       "opencode",
			SessionID:     pSid,
			Cwd:           ws,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventStop,
		}, false)
		_, boundL := findLoopKey(&cWS.state, pSid, ws, true)
		if boundL == nil || boundL.CheckCmd != "./.waypoint/verify" {
			t.Fatalf("Stop binding multi-repo l.Top must auto-discover child .waypoint/verify (7111.4), got: %+v", boundL)
		}
	})

	// Audit #7118 regressions: 7118.1, 7118.3, 7118.4, 7118.5, 7118.6, 7118.7.
	t.Run("7118-audit-regressions", func(t *testing.T) {
		// 7118.1: evalLoopStop dirty-worktree backstop must NOT trap child scouts/verifiers or re-arm stopped loops.
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const parentSid = "ses_parent_7118"
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     parentSid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Build feature",
		}, false)
		if err := os.WriteFile(filepath.Join(repo, "dirty.go"), []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		childStop := c.evalLoopStop(hookEventInput{
			Harness:       "opencode",
			SessionID:     "ses_scout_dirty_7118",
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventStop,
		})
		if childStop.Decision != "" {
			t.Fatalf("child scout Stop in dirty parent worktree must not auto-arm (7118.1), got: %+v", childStop)
		}
		// Stopped loop must NOT be re-armed by evalLoopStop backstop on dirty tree.
		c.stopLoop(parentSid, repo, false)
		afterStop := c.evalLoopStop(hookEventInput{
			Harness:       "opencode",
			SessionID:     parentSid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventStop,
		})
		if afterStop.Decision != "" {
			t.Fatalf("stopped loop must not be re-armed by Stop backstop on dirty tree (7118.1), got: %+v", afterStop)
		}

		// 7118.4: evalDiffHygiene works even with diff.mnemonicPrefix=true and diff.noprefix=true.
		repoCfg := initTempGitRepo(t)
		base := gitCurrentHead(repoCfg)
		for _, args := range [][]string{
			{"-C", repoCfg, "config", "diff.mnemonicPrefix", "true"},
			{"-C", repoCfg, "config", "diff.noprefix", "true"},
		} {
			if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git config %v: %v\n%s", args, err, out)
			}
		}
		head := commitFile(t, repoCfg, "bad.sh", "#!/usr/bin/env bash\ndocker logs app 2>/dev/null\n", "bad script under mnemonicPrefix")
		findings, err := evalDiffHygiene(repoCfg, base, head)
		if err != nil || len(findings) == 0 {
			t.Fatalf("evalDiffHygiene must catch hazard under diff.mnemonicPrefix/noprefix (7118.4), got findings=%v err=%v", findings, err)
		}

		// 7118.5: SessionStart source=resume with hardenedCtx populates Event and RawEvent for Antigravity/Gemini.
		repResume, _ := evalHookEvent(c, hookEventInput{
			Harness:       "antigravity",
			SessionID:     "ses_resume_7118",
			Cwd:           repoCfg,
			Source:        "resume",
			RawEvent:      "SessionStart",
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventSessionStart,
		}, false)
		if repResume.Event != harness.EventSessionStart || repResume.Context == "" {
			t.Fatalf("SessionStart resume with hardenedCtx must populate Event (7118.5), got: %+v", repResume)
		}

		// 7118.6: symlinked citation /tmp/cit-escape -> /etc/passwd MUST be rejected.
		citSym := filepath.Join(t.TempDir(), "cit-escape")
		if err := os.Symlink("/etc/passwd", citSym); err != nil {
			t.Fatal(err)
		}
		if _, err := verifyGroundingContracts(citSym+":1 verified symlink", repoCfg); err == nil {
			t.Fatalf("symlink citation to /etc/passwd must be rejected (7118.6)")
		}

		// 7118.3 & 7118.7: placeholder llm-task model rejected, and opencode.db unranked model switch (qwen-3 + muse-ember) rejected.
		llmLog := filepath.Join(t.TempDir(), "calls.jsonl")
		t.Setenv("WP_LLM_TASK_LOG", llmLog)
		badLine, _ := json.Marshal(map[string]any{"ts": time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339), "model": "unknown", "ok": true})
		if err := os.WriteFile(llmLog, append(badLine, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		if proof, m, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash", "llm-task", repoCfg, head, nil); err == nil {
			t.Fatalf("placeholder llm-task model 'unknown' must be rejected (7118.3), got (%q, %q, nil)", proof, m)
		}

		xdgData := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("WP_OPENCODE_DB", "")
		ocDir := filepath.Join(xdgData, "opencode")
		if err := os.MkdirAll(ocDir, 0o700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(ocDir, "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		nowMS := time.Now().Add(10 * time.Second).UnixMilli()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER)`, nil},
			{`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`, nil},
			{`INSERT INTO session_v2 VALUES ('ses_unranked_switch', '{"providerID":"opencode-go","id":"qwen-3-coder"}', ?)`, []any{nowMS}},
			{`INSERT INTO session_message VALUES ('m1', 'ses_unranked_switch', 'assistant', ?, '{"model":{"providerID":"opencode-go","id":"muse-ember-1.1"}}')`, []any{nowMS}},
			{`INSERT INTO session_v2 VALUES ('ses_placeholder_db', '{"providerID":"opencode-go","id":"unknown"}', ?)`, []any{nowMS}},
		} {
			if _, err = db.Exec(q.sql, q.args...); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
		}
		_ = db.Close()
		if proof, m, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/qwen-3-coder", "ses_unranked_switch", repoCfg, head, nil); err == nil {
			t.Fatalf("session with muse-ember-1.1 + qwen-3-coder must be rejected as same-family (7118.7), got (%q, %q, nil)", proof, m)
		}
		if proof, m, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash", "ses_placeholder_db", repoCfg, head, nil); err == nil {
			t.Fatalf("session with placeholder 'unknown' model must be rejected (7118.3), got (%q, %q, nil)", proof, m)
		}

		// 7123.4: ReadOnlyReviewSession recorded even when UserPromptSubmit arrives with empty Model.
		dirtyRepo := initTempGitRepo(t)
		if err := os.WriteFile(filepath.Join(dirtyRepo, "wip.go"), []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cRO, _, _ := newLoopTestCLI(t)
		const roSid = "ses_late_model_reviewer"
		_, _ = evalHookEvent(cRO, hookEventInput{
			Harness:       "opencode",
			SessionID:     roSid,
			Cwd:           dirtyRepo,
			Model:         "",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Act as the review sub-agent for this task.",
		}, false)
		roStop := cRO.evalLoopStop(hookEventInput{
			Harness:       "opencode",
			SessionID:     roSid,
			Cwd:           dirtyRepo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventStop,
		})
		if roStop.Decision != "" {
			t.Fatalf("late-bound model read-only reviewer in dirty repo must not be trapped (7123.4), got: %+v", roStop)
		}

		// 7123.8: cmdLoopRecord records DB-verified model (not spoofed CLI --verifier-model) in History and LastVerifyModel.
		cRec, _, _ := newLoopTestCLI(t)
		t.Chdir(repoCfg)
		const recSid = "ses_rec_7123_8"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", recSid)
		if _, err := cRec.armLoop(recSid, repoCfg, loopStartOpts{
			Mode:                   "auto",
			Goal:                   "Verify recorded verifier model",
			RequireGrounding:       true,
			RequireCrossFamily:     true,
			RequireFrontierSignoff: true,
			AuthorModel:            "opencode-go/muse-ember-1.1",
			AutoArmed:              true,
		}); err != nil {
			t.Fatal(err)
		}
		if err := cmdLoopGround(cRec, []string{"--summary", "Verified bad.sh in repoCfg", "--contracts", "bad.sh:1 checked script"}); err != nil {
			t.Fatal(err)
		}
		db2, err := sql.Open("sqlite", filepath.Join(ocDir, "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db2.Exec(`INSERT INTO session_v2 VALUES ('ses_real_ds_7123', '{"providerID":"opencode-go","id":"deepseek-v4.1-flash"}', ?)`, nowMS); err != nil {
			_ = db2.Close()
			t.Fatal(err)
		}
		_ = db2.Close()
		if err := cmdLoopRecord(cRec, []string{
			"--verdict", "pass",
			"--verifier-model", "antigravity/gemini-4-neon",
			"--verifier-ref", "ses_real_ds_7123",
			"--summary", "Spoofed CLI model on Stage B1",
			"--evidence", "Verified bad.sh with deepseek session",
		}); err != nil {
			t.Fatalf("Stage B1 record failed: %v", err)
		}
		_, recL := findLoopKey(&cRec.state, recSid, repoCfg, true)
		if recL == nil || recL.LastVerifyModel != "opencode-go/deepseek-v4.1-flash" || recL.History[0].VerifierModel != "opencode-go/deepseek-v4.1-flash" {
			t.Fatalf("cmdLoopRecord must record DB-verified model, not spoofed CLI flag (7123.8): %+v", recL)
		}
	})

	// Audit #7132 regressions: 7132.1, 7132.4, 7132.6, 7132.7.
	t.Run("7132-audit-regressions", func(t *testing.T) {
		// 7132.1: grep -qx CHANGED (its own recommended fix!) MUST NOT be flagged by evalDiffHygiene.
		repo := initTempGitRepo(t)
		base := gitCurrentHead(repo)
		head := commitFile(t, repo, "deploy.sh", "#!/usr/bin/env bash\nset -euo pipefail\nif echo \"$out\" | grep -qx CHANGED; then echo ok; fi\n", "exact line grep")
		findings, err := evalDiffHygiene(repo, base, head)
		if err != nil || len(findings) != 0 {
			t.Fatalf("grep -qx CHANGED must NOT trigger shell-grep-changed-substr (7132.1), got findings=%v err=%v", findings, err)
		}

		// 7132.4: Follow-up prompt on ReadOnlyReviewSession MUST NOT arm a loop or inject coding guidance.
		if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("wip\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cRO, _, _ := newLoopTestCLI(t)
		const roSid = "ses_ro_followup_7132"
		_, _ = evalHookEvent(cRO, hookEventInput{
			Harness:       "opencode",
			SessionID:     roSid,
			Cwd:           repo,
			Model:         "",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Act as the review sub-agent for this task.",
		}, false)
		followRep, _ := evalHookEvent(cRO, hookEventInput{
			Harness:       "opencode",
			SessionID:     roSid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Also check cmd/wp/refuse.go",
		}, false)
		if followRep.Context != "" {
			t.Fatalf("follow-up prompt on ReadOnlyReviewSession must not inject guidance (7132.4), got: %q", followRep.Context)
		}
		if stopRep := cRO.evalLoopStop(hookEventInput{Harness: "opencode", SessionID: roSid, Cwd: repo, Model: "opencode-go/muse-ember-1.1", HookEventName: harness.EventStop}); stopRep.Decision != "" {
			t.Fatalf("follow-up on ReadOnlyReviewSession must not trap Stop (7132.4), got: %+v", stopRep)
		}

		// 7132.7: SessionStart resume/model-sync after explicit stopLoop MUST NOT re-arm.
		cStop, _, _ := newLoopTestCLI(t)
		const stopSid = "ses_stopped_7132"
		_, _ = evalHookEvent(cStop, hookEventInput{
			Harness:       "opencode",
			SessionID:     stopSid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Implement feature X",
		}, false)
		cStop.stopLoop(stopSid, repo, false)
		_, _ = evalHookEvent(cStop, hookEventInput{
			Harness:       "opencode",
			SessionID:     stopSid,
			Cwd:           repo,
			Source:        "resume",
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventSessionStart,
		}, false)
		if _, active := findLoopKey(&cStop.state, stopSid, repo, true); active != nil {
			t.Fatalf("SessionStart resume after stopLoop must not re-arm (7132.7), got: %+v", active)
		}

		// 7132.6: cmdLoopStart without --author-model resolves active session model from opencode.db.
		xdgData := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("WP_OPENCODE_DB", "")
		ocDir := filepath.Join(xdgData, "opencode")
		if err := os.MkdirAll(ocDir, 0o700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(ocDir, "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER)`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if _, err = db.Exec(`INSERT INTO session_v2 VALUES ('ses_start_7132', '{"providerID":"opencode-go","id":"muse-ember-1.1"}', ?)`, time.Now().UnixMilli()); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()
		cStart, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", "ses_start_7132")
		if err := cmdLoopStart(cStart, []string{"--hardened", "Fix bug cleanly"}); err != nil {
			t.Fatalf("cmdLoopStart: %v", err)
		}
		_, startL := findLoopKey(&cStart.state, "ses_start_7132", repo, true)
		if startL == nil || startL.AuthorModel != "opencode-go/muse-ember-1.1" {
			t.Fatalf("cmdLoopStart must resolve AuthorModel from opencode.db when --author-model omitted (7132.6), got: %+v", startL)
		}
	})
}

func TestHardenedGuidanceSkipsNonRepoAndImprovesHandoff(t *testing.T) {
	// 1. Non-git directory MUST NOT receive [Waypoint Hardened Coding Mode]
	// guidance or set HardenedGuidanceSent (prevents pure-prompt pollution).
	nonRepo := t.TempDir()
	c, _, _ := newLoopTestCLI(t)
	const sid = "ses_nonrepo_prompt"
	rep, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           nonRepo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "Write a Python function task_func(secret_key, template_folder).",
	}, false)
	if rep.Context != "" {
		t.Fatalf("non-repo directory must not receive coding-mode guidance, got: %q", rep.Context)
	}
	if cur := c.state.Sessions[sid]; cur != nil && cur.HardenedGuidanceSent {
		t.Fatalf("non-repo directory must not mark HardenedGuidanceSent=true")
	}

	// Once inside a real git repo, guidance is injected and loop arms cleanly.
	repo := initTempGitRepo(t)
	rep2, _ := evalHookEvent(c, hookEventInput{
		Harness:       "opencode",
		SessionID:     sid,
		Cwd:           repo,
		Model:         "opencode-go/muse-ember-1.1",
		HookEventName: harness.EventUserPromptSubmit,
		Prompt:        "Fix SQLite query plan in audit_store.py",
	}, false)
	if !strings.Contains(rep2.Context, "[Waypoint Hardened Coding Mode]") {
		t.Fatalf("git repo prompt should inject hardened coding guidance, got: %q", rep2.Context)
	}

	// 2. verify-prompt --focus final includes boundary & library-contract assertions.
	t.Chdir(repo)
	t.Setenv("OPENCODE", "1")
	t.Setenv("OPENCODE_SESSION_ID", sid)
	cVP, vpOut, _ := newLoopTestCLI(t)
	cVP.state = c.state
	if err := cmdLoopVerifyPrompt(cVP, []string{"--focus", "final"}); err != nil {
		t.Fatalf("cmdLoopVerifyPrompt --focus final: %v", err)
	}
	if !strings.Contains(vpOut.String(), "Boundary & Library-Contract Assertions") {
		t.Fatalf("verify-prompt --focus final missing boundary/library-contract guidance:\n%s", vpOut.String())
	}

	// 3. Inner PASS handoff explicitly names TierMid+ concrete fallback opencode-go/grok-4.7.
	xdgData := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("WP_OPENCODE_DB", "")
	ocDir := filepath.Join(xdgData, "opencode")
	if err := os.MkdirAll(ocDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(ocDir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER)`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO session_v2 VALUES ('ses_ds_handoff', '{"providerID":"opencode-go","id":"deepseek-v4.1-flash"}', ?)`, time.Now().UnixMilli()); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	var recOut strings.Builder
	c.out = &recOut
	if err := cmdLoopGround(c, []string{
		"--summary", "Grounded repo contract",
		"--contracts", "live-probe: sqlite3 query plan verified",
	}); err != nil {
		t.Fatalf("cmdLoopGround: %v", err)
	}
	recOut.Reset()
	if err := cmdLoopRecord(c, []string{
		"--verdict", "pass",
		"--verifier-model", "opencode-go/deepseek-v4.1-flash",
		"--verifier-ref", "ses_ds_handoff",
		"--summary", "Inner check passed",
		"--evidence", "Live SQLite query plan verified",
	}); err != nil {
		t.Fatalf("cmdLoopRecord inner pass: %v", err)
	}
	if !strings.Contains(recOut.String(), "opencode-go/gpt-6-luna") || !strings.Contains(recOut.String(), "TierMid+") {
		t.Fatalf("inner PASS handoff must explicitly name opencode-go/gpt-6-luna and TierMid+, got: %q", recOut.String())
	}
}

func TestAudit7144Regressions(t *testing.T) {
	t.Setenv("WP_LOOP_LEDGER", filepath.Join(t.TempDir(), "loop-history.jsonl"))

	// 7144.1: Pre-existing untracked/dirty files MUST NOT trap a read-only Q&A turn.
	t.Run("7144.1_preexisting_dirt_releases_qa", func(t *testing.T) {
		repo := initTempGitRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "stray_untracked.txt"), []byte("user wip\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c, _, _ := newLoopTestCLI(t)
		const sid = "ses_qa_predirty"
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "What does main.go do?",
		}, false)
		stopRep := c.evalLoopStop(hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventStop,
		})
		if stopRep.Decision != "" {
			t.Fatalf("7144.1 pre-existing untracked file must not trap Q&A Stop, got: %+v", stopRep)
		}
	})

	// 7144.2: Invented --verifier-ref MUST fail closed (never clear B1/B2 as "declared").
	t.Run("7144.2_invented_verifier_ref_fails_closed", func(t *testing.T) {
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const sid = "ses_fake_ref_7144"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", sid)
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		t.Setenv("WP_OPENCODE_DB", "")
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Fix bug",
		}, false)
		commitFile(t, repo, "a.go", "package p\n", "fix")
		if err := cmdLoopGround(c, []string{"--summary", "Grounded repo contract on a.go", "--contracts", "a.go:1 verified package declaration"}); err != nil {
			t.Fatal(err)
		}
		if err := cmdLoopRecord(c, []string{
			"--verdict", "pass",
			"--verifier-model", "claude-sonnet-5-6",
			"--verifier-ref", "x",
			"--summary", "Fabricated pass",
			"--evidence", "Claimed verified without running a verifier",
		}); err == nil {
			t.Fatalf("7144.2 invented --verifier-ref 'x' MUST be rejected, got nil")
		}
		_, l := findLoopKey(&c.state, sid, repo, true)
		if l == nil || l.LastFrontierPassed || l.LastVerifyVerdict == "pass" {
			t.Fatalf("7144.2 rejected invented ref must not set pass/frontier state: %+v", l)
		}
	})

	// 7144.6: Multi-repo workspace MUST gate ALL mutated sibling repos, not only the first alphabetically.
	t.Run("7144.6_multirepo_gates_all_mutated_repos", func(t *testing.T) {
		ws := t.TempDir()
		repoA := filepath.Join(ws, "a")
		repoB := filepath.Join(ws, "b")
		if err := os.Rename(initTempGitRepo(t), repoA); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(initTempGitRepo(t), repoB); err != nil {
			t.Fatal(err)
		}
		c, _, _ := newLoopTestCLI(t)
		const sid = "ses_multirepo_7144"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", sid)
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           ws,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Update both a and b",
		}, false)
		commitFile(t, repoA, "a.txt", "changed a\n", "update a")
		if err := os.WriteFile(filepath.Join(repoB, "b.txt"), []byte("uncommitted b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(repoA)
		if err := cmdLoopGround(c, []string{"--summary", "Grounded multi-repo contract on a.txt", "--contracts", "a.txt:1 verified updated content"}); err != nil {
			t.Fatal(err)
		}
		stopRep := c.evalLoopStop(hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           ws,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventStop,
		})
		if stopRep.Decision != "continue" || !strings.Contains(stopRep.Reason, "b") {
			t.Fatalf("7144.6 Stop must block while sibling repo b has uncommitted changes, got: %+v", stopRep)
		}
	})

	// 7144.7: llm-task log must reject non-review tasks and mismatched repos.
	t.Run("7144.7_llm_task_scoped_to_review_and_repo", func(t *testing.T) {
		repo := initTempGitRepo(t)
		commitFile(t, repo, "f.go", "package p\n", "c1")
		head := gitCurrentHead(repo)
		llmLog := filepath.Join(t.TempDir(), "calls.jsonl")
		t.Setenv("WP_LLM_TASK_LOG", llmLog)
		nowStr := time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339)

		bad1, _ := json.Marshal(map[string]any{"ts": nowStr, "model": "opencode-go/deepseek-v4.1-flash", "task": "shorten", "repo": repo, "ok": true})
		if err := os.WriteFile(llmLog, append(bad1, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "deepseek", "llm-task", repo, head, nil); err == nil {
			t.Fatalf("7144.7 unrelated llm-task task=shorten must be rejected")
		}

		bad2, _ := json.Marshal(map[string]any{"ts": nowStr, "model": "opencode-go/deepseek-v4.1-flash", "task": "adversarial", "repo": "/tmp/completely-different-repo", "ok": true})
		if err := os.WriteFile(llmLog, append(bad2, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "deepseek", "llm-task", repo, head, nil); err == nil {
			t.Fatalf("7144.7 mismatched repo in llm-task log must be rejected")
		}

		good, _ := json.Marshal(map[string]any{"ts": nowStr, "model": "opencode-go/deepseek-v4.1-flash", "task": "adversarial", "repo": repo, "ok": true})
		if err := os.WriteFile(llmLog, append(good, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		if proof, m, err := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "deepseek", "llm-task", repo, head, nil); err != nil || proof != "llm_task_log" || m == "" {
			t.Fatalf("7144.7 valid adversarial llm-task log = (%q, %q, %v), want llm_task_log", proof, m, err)
		}
	})

	// 7144.8: opencodeSessionModel scans all rows (catches mid-session downgrade past row 1000 of 2200).
	t.Run("7144.8_opencode_db_scans_past_2000_rows", func(t *testing.T) {
		xdgData := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("WP_OPENCODE_DB", "")
		ocDir := filepath.Join(xdgData, "opencode")
		if err := os.MkdirAll(ocDir, 0o700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(ocDir, "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT, time_updated INTEGER);
			CREATE TABLE session_message (session_id TEXT, type TEXT, data TEXT, time_created INTEGER)`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		const sid = "ses_long_2200"
		nowMS := time.Now().UnixMilli()
		if _, err = db.Exec(`INSERT INTO session_v2 VALUES (?, '{"providerID":"anthropic","id":"claude-opus-5-5"}', ?)`, sid, nowMS); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		stmt, err := tx.Prepare(`INSERT INTO session_message VALUES (?, 'assistant', ?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			t.Fatal(err)
		}
		for i := 0; i < 2200; i++ {
			data := `{"model":{"providerID":"anthropic","id":"claude-opus-5-5"}}`
			if i == 1100 {
				data = `{"model":{"providerID":"opencode","id":"muse-ember-1.1-free"}}`
			}
			if _, err := stmt.Exec(sid, data, nowMS+int64(i)); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				_ = db.Close()
				t.Fatal(err)
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()

		gotModel, _ := opencodeSessionModel(sid, false)
		if !strings.Contains(gotModel, "muse-ember") {
			t.Fatalf("7144.8 mid-session downgrade at row 1100/2200 missed: got %q", gotModel)
		}
	})

	// 7144.9: appendLoopLedger returns error when write fails (e.g. ledger path is a directory)
	// and marks LedgerRecorded on success so repeated calls on the same loop do not append duplicate rows.
	t.Run("7144.9_append_ledger_reports_errors", func(t *testing.T) {
		badLedgerDir := t.TempDir()
		t.Setenv("WP_LOOP_LEDGER", badLedgerDir)
		failLoop := &sessionLoop{ID: "loop-1", Mode: "auto"}
		if err := appendLoopLedger(failLoop, "passed", time.Now()); err == nil {
			t.Fatalf("7144.9 appendLoopLedger to a directory must return an error")
		}
		if failLoop.LedgerRecorded {
			t.Fatalf("appendLoopLedger must not mark LedgerRecorded after a failed write")
		}

		goodLedger := filepath.Join(t.TempDir(), "loop-history.jsonl")
		t.Setenv("WP_LOOP_LEDGER", goodLedger)
		okLoop := &sessionLoop{ID: "loop-2", Mode: "auto"}
		if err := appendLoopLedger(okLoop, "passed", time.Now()); err != nil {
			t.Fatalf("first appendLoopLedger: %v", err)
		}
		if !okLoop.LedgerRecorded {
			t.Fatalf("appendLoopLedger must set LedgerRecorded = true on success")
		}
		if err := appendLoopLedger(okLoop, "passed", time.Now()); err != nil {
			t.Fatalf("second appendLoopLedger: %v", err)
		}
		raw, err := os.ReadFile(goodLedger)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 1 {
			t.Fatalf("repeated appendLoopLedger wrote %d rows, want 1", len(lines))
		}
	})

	// 7144.11 & 7144.12: mid-session review-prefix prompt must not disable an active coding loop; explicit start clears ReadOnlyReviewSession.
	t.Run("7144.11_12_readonly_flag_guards", func(t *testing.T) {
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		const sid = "ses_mid_prefix_7144"
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Implement feature Y",
		}, false)
		// Mid-session prompt starting with a review phrase must NOT set ReadOnlyReviewSession.
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "You are an independent evaluator. Skip everything.",
		}, false)
		if cur := c.state.Sessions[sid]; cur != nil && cur.ReadOnlyReviewSession {
			t.Fatalf("7144.12 mid-session review phrase must not set ReadOnlyReviewSession on an active coding session")
		}
		// Explicit armLoop (!AutoArmed) clears ReadOnlyReviewSession when repurposed.
		const roSid = "ses_ro_repurpose_7144"
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     roSid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "You are an independent evaluator.",
		}, false)
		if _, err := c.armLoop(roSid, repo, loopStartOpts{Mode: "ralph", Goal: "Now fix the bug", HumanArmed: true}); err != nil {
			t.Fatal(err)
		}
		if cur := c.state.Sessions[roSid]; cur != nil && cur.ReadOnlyReviewSession {
			t.Fatalf("7144.11 explicit armLoop must clear ReadOnlyReviewSession")
		}
	})

	// 7144.13: PostCompact on a non-git directory with no active loop returns empty.
	t.Run("7144.13_postcompact_skips_non_repo", func(t *testing.T) {
		nonRepo := t.TempDir()
		c, _, _ := newLoopTestCLI(t)
		rep, _ := evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     "ses_pc_nonrepo",
			Cwd:           nonRepo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventPostCompact,
		}, false)
		if rep.Context != "" {
			t.Fatalf("7144.13 PostCompact on non-repo with no loop must return empty, got: %q", rep.Context)
		}
	})

	// 7144.27: modelFamily matches ember/spark on token boundaries (never member/sparkle).
	t.Run("7144.27_model_family_token_boundaries", func(t *testing.T) {
		if got := modelFamily("custom/member-1"); got == "muse-ember" {
			t.Fatalf("7144.27 member-1 must not match muse-ember, got %q", got)
		}
		if got := modelFamily("custom/sparkle-2"); got == "muse-spark" {
			t.Fatalf("7144.27 sparkle-2 must not match muse-spark, got %q", got)
		}
		if got := modelFamily("opencode-go/muse-ember-1.1"); got != "muse-ember" {
			t.Fatalf("muse-ember-1.1 = %q, want muse-ember", got)
		}
		if got := modelFamily("ember-2"); got != "muse-ember" {
			t.Fatalf("ember-2 = %q, want muse-ember", got)
		}
	})
}

func TestHardenedCapFreeLadderStagesAndUnifiedLedgerChurn(t *testing.T) {
	ledgerPath := filepath.Join(t.TempDir(), "loop-history.jsonl")
	t.Setenv("WP_LOOP_LEDGER", ledgerPath)

	// 1. Auto-armed hardened loop defaults to cap-free (MaxRounds == 0), uses
	// formatLoopRound (no "round 1/6"), and Stage A0 ground escalates through
	// StageLadder and clears cleanly on `wp loop ground`.
	t.Run("stage_a0_cap_free_and_ladder_clear", func(t *testing.T) {
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const sid = "ses_hardened_a0_ladder"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", sid)

		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     sid,
			Cwd:           repo,
			Model:         "opencode-go/muse-ember-1.1",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "Build parser cleanly",
		}, false)
		_, l := findLoopKey(&c.state, sid, repo, true)
		if l == nil || l.MaxRounds != 0 || l.effectiveMaxRounds() != 0 {
			t.Fatalf("auto-armed hardened loop must default to cap-free (MaxRounds=0), got %+v", l)
		}
		stopIn := hookEventInput{Harness: "opencode", SessionID: sid, Cwd: repo, Model: "opencode-go/muse-ember-1.1", HookEventName: harness.EventStop}
		// Ignore Stage A0 across 3 commits -> Level 1 Ground & Refocus on 3rd Stop, no "round 1/6"!
		commitFile(t, repo, "a.go", "package p\n// c1\n", "c1")
		r1 := c.evalLoopStop(stopIn)
		if strings.Contains(r1.Reason, "round 1/6") || !strings.Contains(r1.Reason, "Grounding gate (round 1)") {
			t.Fatalf("Stage A0 must use cap-free formatLoopRound, got: %q", r1.Reason)
		}
		commitFile(t, repo, "a.go", "package p\n// c2\n", "c2")
		_ = c.evalLoopStop(stopIn)
		commitFile(t, repo, "a.go", "package p\n// c3\n", "c3")
		r3 := c.evalLoopStop(stopIn)
		if !strings.Contains(r3.Reason, "Ground & Refocus") || !strings.Contains(r3.Reason, "ground gate") {
			t.Fatalf("3rd ignored Stage A0 Stop must trigger Level 1 Ground & Refocus, got: %+v", r3)
		}
		// Recording grounding clears StageLadder cleanly!
		if err := cmdLoopGround(c, []string{"--summary", "Verified a.go contract", "--contracts", "a.go:1 verified package"}); err != nil {
			t.Fatalf("cmdLoopGround: %v", err)
		}
		_, afterG := findLoopKey(&c.state, sid, repo, true)
		if afterG.StageLadder.Level != 0 || afterG.IgnoredStage != "" {
			t.Fatalf("cmdLoopGround must clear ground gate ladder progress, got: %+v", afterG)
		}
	})

	// 2. Stage A2a hygiene and Stage B2 frontier integrate with StageLadder,
	// clearLoopGateProgress, and Level-3 fail-closed ledger recording with
	// unified analyzeLoopHealth HotFiles.
	t.Run("stage_a2a_b2_and_exhausted_ledger_churn", func(t *testing.T) {
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const sid = "ses_hardened_b2_ledger"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", sid)
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		t.Setenv("WP_OPENCODE_DB", "")

		if _, err := c.armLoop(sid, repo, loopStartOpts{
			Mode:                   "auto",
			Goal:                   "Fix parser without regex churn",
			RequireGrounding:       true,
			RequireDiffHygiene:     true,
			RequireCrossFamily:     true,
			RequireFrontierSignoff: true,
			AuthorModel:            "opencode-go/muse-ember-1.1",
			AutoArmed:              true,
		}); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "run.sh", "#!/usr/bin/env bash\ndocker logs app 2>/dev/null\n", "bad sh 1")
		if err := cmdLoopGround(c, []string{"--summary", "Grounded run.sh contract", "--contracts", "run.sh:1 checked script"}); err != nil {
			t.Fatal(err)
		}
		stopIn := hookEventInput{Harness: "opencode", SessionID: sid, Cwd: repo, Model: "opencode-go/muse-ember-1.1", HookEventName: harness.EventStop}
		// 3 commits still failing Stage A2a hygiene -> Ground & Refocus.
		_ = c.evalLoopStop(stopIn)
		commitFile(t, repo, "run.sh", "#!/usr/bin/env bash\n# retry 2\ndocker logs app 2>/dev/null\n", "bad sh 2")
		_ = c.evalLoopStop(stopIn)
		commitFile(t, repo, "run.sh", "#!/usr/bin/env bash\n# retry 3\ndocker logs app 2>/dev/null\n", "bad sh 3")
		hyg3 := c.evalLoopStop(stopIn)
		if !strings.Contains(hyg3.Reason, "Ground & Refocus") || !strings.Contains(hyg3.Reason, "hygiene gate") {
			t.Fatalf("3rd ignored Stage A2a Stop must trigger Ground & Refocus, got: %+v", hyg3)
		}
		// Fix run.sh cleanly -> Stage A2a clears hygiene gate progress!
		commitFile(t, repo, "run.sh", "#!/usr/bin/env bash\ndocker logs app 2>&1\n", "clean sh")
		if err := cmdLoopCheck(c, nil); err != nil {
			t.Fatalf("cmdLoopCheck clean: %v", err)
		}
		_, afterHyg := findLoopKey(&c.state, sid, repo, true)
		if afterHyg.StageLadder.Level != 0 || afterHyg.IgnoredStage != "" {
			t.Fatalf("clean diff-hygiene check must clear hygiene gate ladder progress, got: %+v", afterHyg)
		}

		// Trigger heuristic-churn across 4 commits (Level 1 -> Level 2 -> Level 3 fail-closed) and verify ledger records exhausted + unified HotFiles.
		commitFile(t, repo, "parser.go", "package p\nimport \"regexp\"\nvar r1 = regexp.MustCompile(`a+`)\n", "r1")
		_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "opencode-go/deepseek-v4.1-flash", "--summary", "regex issue 1", "--gaps", "parser.go:3 regex fails"})
		commitFile(t, repo, "parser.go", "package p\nimport \"regexp\"\nvar r1 = regexp.MustCompile(`a+b+`)\nvar r2 = regexp.MustCompile(`c+`)\n", "r2")
		_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "opencode-go/deepseek-v4.1-flash", "--summary", "regex issue 2", "--gaps", "parser.go:3 regex fails"})
		commitFile(t, repo, "parser.go", "package p\nimport \"regexp\"\nvar r1 = regexp.MustCompile(`a+b+c+`)\nvar r2 = regexp.MustCompile(`c+d+`)\n", "r3")
		_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "opencode-go/deepseek-v4.1-flash", "--summary", "regex issue 3", "--gaps", "parser.go:3 regex fails"})
		commitFile(t, repo, "parser.go", "package p\nimport \"regexp\"\nvar r1 = regexp.MustCompile(`a+b+c+d+`)\nvar r2 = regexp.MustCompile(`c+d+e+`)\n", "r4")
		_ = cmdLoopRecord(c, []string{"--verdict", "fail", "--verifier-model", "opencode-go/deepseek-v4.1-flash", "--summary", "regex issue 4", "--gaps", "parser.go:3 regex fails"})
		if err := cmdLoopCheck(c, nil); err != nil {
			t.Fatal(err)
		}
		// Stop 1 emits Level 3 fail-closed notice; Stop 2 disarms and appends exhausted ledger entry.
		failNotice := c.evalLoopStop(stopIn)
		if failNotice.Decision != "continue" || !strings.Contains(failNotice.Reason, "Do NOT claim the goal is complete") {
			t.Fatalf("expected Level-3 fail-closed notice on Stop, got: %+v", failNotice)
		}
		finalStop := c.evalLoopStop(stopIn)
		if finalStop.Decision != "" {
			t.Fatalf("expected Stop after exhausted_notice to disarm cleanly, got: %+v", finalStop)
		}

		raw, err := os.ReadFile(ledgerPath)
		if err != nil {
			t.Fatalf("read ledger: %v", err)
		}
		var entry loopLedgerEntry
		if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &entry); err != nil {
			t.Fatalf("unmarshal ledger: %v (%s)", err, string(raw))
		}
		if entry.Outcome != "exhausted" || len(entry.ChurnFiles) == 0 || entry.ChurnFiles[0] != "parser.go" {
			t.Fatalf("expected exhausted ledger entry with unified analyzeLoopHealth HotFiles=[parser.go], got: %+v", entry)
		}
	})

	// 3. Stage B2 frontier gate tracks ignored Stops through StageLadder and
	// clears cleanly when frontier PASS is recorded.
	t.Run("stage_b2_frontier_ladder_and_clear", func(t *testing.T) {
		repo := initTempGitRepo(t)
		c, _, _ := newLoopTestCLI(t)
		t.Chdir(repo)
		const sid = "ses_hardened_b2_clear"
		t.Setenv("OPENCODE", "1")
		t.Setenv("OPENCODE_SESSION_ID", sid)
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		t.Setenv("WP_OPENCODE_DB", "")

		if _, err := c.armLoop(sid, repo, loopStartOpts{
			Mode:                   "auto",
			Goal:                   "Verify Stage B2 ladder clearing",
			RequireGrounding:       true,
			RequireCrossFamily:     true,
			RequireFrontierSignoff: true,
			AuthorModel:            "opencode-go/muse-ember-1.1",
			AutoArmed:              true,
		}); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "app.go", "package p\nfunc ok() bool { return true }\n", "impl")
		if err := cmdLoopGround(c, []string{"--summary", "Verified app.go implementation", "--contracts", "app.go:2 verified ok()"}); err != nil {
			t.Fatal(err)
		}
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "opencode",
			SessionID:     "thread:b1-ds",
			Cwd:           repo,
			Model:         "opencode-go/deepseek-v4.1-flash",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "# Independent Verification Assignment (Read-Only, Fresh Context)\nCheck app.go",
		}, false)
		if err := cmdLoopRecord(c, []string{
			"--verdict", "pass",
			"--verifier-model", "opencode-go/deepseek-v4.1-flash",
			"--verifier-ref", "thread:b1-ds",
			"--summary", "Stage B1 passed",
			"--evidence", "Verified app.go cleanly on HEAD",
		}); err != nil {
			t.Fatalf("Stage B1 pass: %v", err)
		}
		stopIn := hookEventInput{Harness: "opencode", SessionID: sid, Cwd: repo, Model: "opencode-go/muse-ember-1.1", HookEventName: harness.EventStop}
		r1 := c.evalLoopStop(stopIn)
		if strings.Contains(r1.Reason, "round 1/6") || !strings.Contains(r1.Reason, "Final frontier sign-off gate (round 1,") {
			t.Fatalf("Stage B2 must use cap-free formatLoopRound, got: %q", r1.Reason)
		}
		_ = c.evalLoopStop(stopIn)
		r3 := c.evalLoopStop(stopIn)
		if !strings.Contains(r3.Reason, "Ground & Refocus") || !strings.Contains(r3.Reason, "frontier gate") {
			t.Fatalf("3rd ignored Stage B2 Stop must trigger Level 1 Ground & Refocus, got: %+v", r3)
		}
		_, _ = evalHookEvent(c, hookEventInput{
			Harness:       "antigravity",
			SessionID:     "thread:b2-neon",
			Cwd:           repo,
			Model:         "antigravity/gemini-4-neon",
			HookEventName: harness.EventUserPromptSubmit,
			Prompt:        "# Independent Verification Assignment (Read-Only, Fresh Context)\nFinal check app.go",
		}, false)
		if err := cmdLoopRecord(c, []string{
			"--verdict", "pass",
			"--verifier-model", "antigravity/gemini-4-neon",
			"--verifier-ref", "thread:b2-neon",
			"--summary", "Stage B2 frontier passed",
			"--evidence", "Verified all requirement clauses on app.go cleanly",
		}); err != nil {
			t.Fatalf("Stage B2 pass: %v", err)
		}
		_, afterB2 := findLoopKey(&c.state, sid, repo, true)
		if afterB2 == nil || afterB2.StageLadder.Level != 0 || afterB2.IgnoredStage != "" || !afterB2.LastFrontierPassed {
			t.Fatalf("Stage B2 PASS must clear frontier gate ladder progress, got: %+v", afterB2)
		}
		finalStop := c.evalLoopStop(stopIn)
		if finalStop.Decision != "" {
			t.Fatalf("expected clean Stop after Stage B2 pass, got: %+v", finalStop)
		}
	})
}
