package main

import (
	"database/sql"
	"encoding/json"
	"os"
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

	// Commit files containing all 6 mechanical hazards + a clean doc/test file that must NOT trigger false positives.
	commitFile(t, repo, "setup.sh", "#!/usr/bin/env bash\nset -euo pipefail\ntmp=$(mktemp)\ngrep -v '^TOK=' env > \"$tmp.2\"\ncurl -s -H \"Authorization: Bearer $TOK\" https://example.com\ndocker logs app 2>/dev/null | gzip > out.gz\nif echo UNCHANGED | grep -q CHANGED; then echo bounce; fi\n", "bad shell script")
	commitFile(t, repo, "Dockerfile", "FROM debian:bookworm-slim\nRUN for b in ssh scp; do ! command -v $b; done; echo ok\n", "bad dockerfile")
	commitFile(t, repo, "parse.py", "def parse(data: bytes):\n    return data.decode('utf-8').splitlines()\n", "bad jsonl parser")
	commitFile(t, repo, "tests/test_fixture.py", "# Test fixture mentioning .decode('utf-8').splitlines()\nSAMPLE = 'curl -H \"Authorization: Bearer $TOK\"'\n", "test fixture")
	commitFile(t, repo, "README.md", "Avoid `grep -q CHANGED` and `docker logs x 2>/dev/null`.\n", "doc note")

	if err := cmdLoopGround(c, []string{
		"--summary", "Verified setup and parser files",
		"--contracts", "setup.sh:1 checked setup script; parse.py:1 checked parser",
	}); err != nil {
		t.Fatalf("cmdLoopGround: %v", err)
	}

	// Stage A2a MUST mechanically block Stop with every concrete hazard and ZERO false positives on tests/README.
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
	if strings.Contains(stopRep.Reason, "test_fixture.py") || strings.Contains(stopRep.Reason, "README.md") {
		t.Fatalf("false positive on test/doc file in hygiene output:\n%s", stopRep.Reason)
	}

	// Syntax error in Python/bash is also caught deterministically by `wp loop check`.
	commitFile(t, repo, "parse.py", "def broken(:\n", "broken python syntax")
	if err := cmdLoopCheck(c, nil); err == nil || !strings.Contains(err.Error(), "diff-hygiene") {
		t.Fatalf("expected wp loop check to fail on syntax/hygiene errors, got: %v", err)
	}

	// Fix every hazard cleanly -> `wp loop check` passes and Stop advances cleanly to Stage B!
	commitFile(t, repo, "setup.sh", "#!/usr/bin/env bash\nset -euo pipefail\numask 077\ntmp=$(mktemp)\ngrep -v '^TOK=' env > \"$tmp\"\nprintf 'header = \"Authorization: Bearer %s\"\\n' \"$TOK\" | curl -s -K - https://example.com\ndocker logs app 2>&1 | gzip > out.gz\nif [[ $out == CHANGED ]]; then echo bounce; fi\n", "clean shell script")
	commitFile(t, repo, "Dockerfile", "FROM debian:bookworm-slim\nRUN set -e; for b in ssh scp; do ! command -v $b; done && echo ok\n", "clean dockerfile")
	commitFile(t, repo, "parse.py", "def parse(data: bytes):\n    return [raw.decode('utf-8') for raw in data.split(b'\\n')]\n", "clean jsonl parser")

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
	if cur == nil || cur.LastVerifyProof != "opencode_db" {
		t.Fatalf("expected LastVerifyProof=opencode_db, got: %+v", cur)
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
		t.Fatalf("expected clean Stop after PASS, got: %+v", stopDone)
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
		t.Fatalf("unexpected metrics summary: %+v", m)
	}

	// Also verify llm-task call log proof path.
	llmLog := filepath.Join(t.TempDir(), "calls.jsonl")
	t.Setenv("WP_LLM_TASK_LOG", llmLog)
	logLine, _ := json.Marshal(map[string]any{
		"ts":    time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339),
		"model": "opencode-go/deepseek-v4.1-flash",
		"ok":    true,
	})
	if err := os.WriteFile(llmLog, append(logLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	proof, perr := verifyCrossFamilyRef("opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash", "llm-task", repo, gitCurrentHead(repo))
	if perr != nil || proof != "llm_task_log" {
		t.Fatalf("verifyCrossFamilyRef(llm-task) = (%q, %v), want (llm_task_log, nil)", proof, perr)
	}
}

func TestEmptyPromptModelSyncArmsAndUpgradesGoal(t *testing.T) {
	ws := t.TempDir()
	childRepo := filepath.Join(ws, "anansi")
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
