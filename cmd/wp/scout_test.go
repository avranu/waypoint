//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/scout"
)

func runWPInDir(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	t.Chdir(dir)
	var out, errBuf bytes.Buffer
	code := run(args, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func TestScoutCLIEndToEndWithClaudeAndOpencode(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "auth.go"), "package demo\nfunc ValidateSessionToken(tok string) bool { return len(tok) >= 32 }\n")
	gitOut(t, repo, "add", "auth.go")
	gitOut(t, repo, "commit", "-q", "-m", "add auth")

	scoutDir := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("WP_SCOUT_DIR", scoutDir)
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)

	claudeRec := t.TempDir()
	opencodeRec := t.TempDir()
	t.Setenv("FAKE_CLAUDE_OUT", claudeRec)
	t.Setenv("FAKE_OPENCODE_OUT", opencodeRec)
	passTestEnv(t, "FAKE_CLAUDE_OUT", "FAKE_OPENCODE_OUT")

	binDir := t.TempDir()
	claudeScript := `#!/bin/sh
echo "$@" > "$FAKE_CLAUDE_OUT/args"
env > "$FAKE_CLAUDE_OUT/env"
cat > "$FAKE_CLAUDE_OUT/stdin"
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"auth.go"}}]}}'
echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1"}]}}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"done","structured_output":{"verdict":"FINDING","summary":"token check only checks length","checked":[{"path":"auth.go","start_line":2,"end_line":2,"quote":"func ValidateSessionToken(tok string) bool { return len(tok) >= 32 }"}],"claims":[{"statement":"ValidateSessionToken skips cryptographic verification","severity":"high","scenario":"forged 32-byte token","evidence":[{"path":"auth.go","start_line":2,"end_line":2,"quote":"func ValidateSessionToken(tok string) bool { return len(tok) >= 32 }"}]}],"leads":["check callers of ValidateSessionToken"],"not_checked":[]},"total_cost_usd":0,"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":500,"cache_creation_input_tokens":0}}'
`
	opencodeScript := `#!/bin/sh
case "$*" in *"--help"*) echo "  --print-logs  print logs"; echo "  --format  format json"; exit 0;; esac
echo "$@" > "$FAKE_OPENCODE_OUT/args"
env > "$FAKE_OPENCODE_OUT/env"
cat > "$FAKE_OPENCODE_OUT/stdin"
echo '{"type":"text","part":{"text":"{\"verdict\":\"CLEAN\",\"summary\":\"length check inspected\",\"checked\":[{\"path\":\"auth.go\",\"start_line\":2,\"end_line\":2,\"quote\":\"func ValidateSessionToken(tok string) bool { return len(tok) >= 32 }\"}],\"claims\":[],\"leads\":[],\"not_checked\":[]}"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":800,"output":120,"cache":{"read":100}},"cost":0}}'
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claudeScript), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "opencode"), []byte(opencodeScript), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	writeFile(t, manifestPath, `{
  "goal": "verify session auth",
  "slices": [
    {"id": "auth", "kind": "probe", "question": "Does ValidateSessionToken verify a signature?", "paths": ["auth.go"]}
  ]
}`)

	// 1. Dry-run succeeds without executing models.
	code, out, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku,deepseek", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run exit %d: out=%s err=%s", code, out, errOut)
	}
	var dry map[string]any
	if err := json.Unmarshal([]byte(out), &dry); err != nil || dry["dry_run"] != true || dry["total_runs"] != float64(2) {
		t.Fatalf("unexpected dry-run JSON: %s (%v)", out, err)
	}
	if _, err := os.Stat(filepath.Join(claudeRec, "args")); err == nil {
		t.Fatalf("dry-run should not have invoked claude")
	}

	// 2. Active pause blocks execution before launching any CLI.
	cPause := &cli{dir: cfgDir}
	cPause.writePause(pauseCopy{
		Pause:   &sessionPause{ID: 9, Spec: "quota", Note: "weekly cap reached"},
		Checked: time.Now(),
	})
	code, _, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku")
	if code == 0 || !strings.Contains(errOut, "weekly cap reached") {
		t.Fatalf("expected activePause refusal, got code=%d err=%q", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(claudeRec, "args")); err == nil {
		t.Fatalf("activePause should have prevented claude invocation")
	}
	_ = os.Remove(cPause.pausePath())

	// 3. Unconfined CLI (codex) refused by default confinement.
	code, _, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "codex/gpt-5-mini", "--dry-run")
	if code == 0 || !strings.Contains(errOut, "cannot be confined") {
		t.Fatalf("expected confinement refusal for codex, got code=%d err=%q", code, errOut)
	}

	// 4. Real E2E run across fake claude + fake opencode with --json.
	code, out, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku,deepseek", "--budget", "1.50", "--no-dedup", "--json")
	if code != 0 {
		t.Fatalf("scout run exit %d: err=%s\nout=%s", code, errOut, out)
	}
	var bundle scout.Bundle
	if err := json.Unmarshal([]byte(out), &bundle); err != nil {
		t.Fatalf("parse bundle JSON: %v\n%s", err, out)
	}
	if bundle.Meta.ID == "" {
		t.Fatalf("missing bundle id")
	}
	if len(bundle.Slices) != 2 {
		t.Fatalf("expected 2 slice results, got %d", len(bundle.Slices))
	}
	if len(bundle.Conflicts) != 1 || bundle.Conflicts[0].Kind != "same_slice_disagreement" {
		t.Errorf("expected same-slice conflict between FINDING and CLEAN, got %+v", bundle.Conflicts)
	}
	// Verify burnPriceFor fallback cost estimation kicked in because CostUSD was 0 with non-zero tokens.
	if !bundle.Meta.TotalUsage.Estimated || bundle.Meta.TotalUsage.CostUSD <= 0 {
		t.Errorf("expected burnPriceFor estimated cost > 0, got %+v", bundle.Meta.TotalUsage)
	}

	// Verify claude args and env (read-only tools, dontAsk, --max-budget-usd, runnerJobEnv, runnerReadJobEnv).
	cArgs, _ := os.ReadFile(filepath.Join(claudeRec, "args"))
	for _, want := range []string{"--tools Read,Grep,Glob", "--permission-mode dontAsk", "--max-budget-usd", "--json-schema"} {
		if !strings.Contains(string(cArgs), want) {
			t.Errorf("claude args missing %q:\n%s", want, cArgs)
		}
	}
	cEnv, _ := os.ReadFile(filepath.Join(claudeRec, "env"))
	for _, want := range []string{runnerJobEnv + "=1\n", runnerReadJobEnv + "=1\n"} {
		if !strings.Contains(string(cEnv), want) {
			t.Errorf("claude env missing %q:\n%s", want, cEnv)
		}
	}

	// Verify opencode args and env (--agent plan, OPENCODE_PERMISSION, runnerJobEnv, runnerReadJobEnv).
	oArgs, _ := os.ReadFile(filepath.Join(opencodeRec, "args"))
	if !strings.Contains(string(oArgs), "--agent plan") || !strings.Contains(string(oArgs), "--format json") {
		t.Errorf("opencode args = %s", oArgs)
	}
	oEnv, _ := os.ReadFile(filepath.Join(opencodeRec, "env"))
	for _, want := range []string{runnerJobEnv + "=1\n", runnerReadJobEnv + "=1\n", `"edit":"deny"`, `"bash":"deny"`} {
		if !strings.Contains(string(oEnv), want) {
			t.Errorf("opencode env missing %q:\n%s", want, oEnv)
		}
	}

	// 5. `wp scout ls`, `wp scout show`, `wp scout show --slice`, `wp scout check`.
	code, out, errOut = runWPInDir(t, repo, "scout", "ls", "--json")
	if code != 0 || !strings.Contains(out, bundle.Meta.ID) {
		t.Fatalf("scout ls exit %d: out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runWPInDir(t, repo, "scout", "show", bundle.Meta.ID)
	if code != 0 || !strings.Contains(out, "## FINDINGS") || !strings.Contains(out, "## CONFLICTS") {
		t.Fatalf("scout show exit %d: out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runWPInDir(t, repo, "scout", "show", bundle.Meta.ID, "--slice", "auth")
	if code != 0 || !strings.Contains(out, "Slice: auth") {
		t.Fatalf("scout show --slice exit %d: out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runWPInDir(t, repo, "scout", "check", bundle.Meta.ID, "--json")
	if code != 0 {
		t.Fatalf("scout check exit %d: out=%s err=%s", code, out, errOut)
	}
	var checkRep scout.StalenessReport
	if err := json.Unmarshal([]byte(out), &checkRep); err != nil || checkRep.Stale {
		t.Fatalf("expected fresh check report, got %+v (%v)", checkRep, err)
	}

	// Edit cited file -> `wp scout check` reports stale.
	writeFile(t, filepath.Join(repo, "auth.go"), "package demo\nfunc ValidateSessionToken(tok string) bool { return verifySig(tok) }\n")
	code, out, errOut = runWPInDir(t, repo, "scout", "check", bundle.Meta.ID, "--json")
	if code != 0 {
		t.Fatalf("scout check after edit exit %d: out=%s err=%s", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &checkRep); err != nil || !checkRep.Stale || len(checkRep.ChangedFiles) != 1 {
		t.Fatalf("expected stale report with 1 changed file, got %+v (%v)", checkRep, err)
	}
}

func TestScoutCostEstimationFallback(t *testing.T) {
	u := scoutUsageFromTokens(tokenUse{Input: 1_000_000, Output: 500_000, CacheRead: 2_000_000, CostUSD: 0}, "claude-haiku-5-5", nil)
	if !u.Estimated {
		t.Fatalf("expected Estimated=true when CostUSD==0")
	}
	// claude-haiku-5-5 fallback: input 0.1/M, output 0.5/M, cache_read 0.01/M => 0.1 + 0.25 + 0.02 = 0.37
	if u.CostUSD < 0.369 || u.CostUSD > 0.371 {
		t.Errorf("estimated cost = %f, want ~0.37", u.CostUSD)
	}

	// Explicit CostUSD from CLI is preserved without marking Estimated.
	u2 := scoutUsageFromTokens(tokenUse{Input: 1000, Output: 100, CostUSD: 0.0123}, "claude-haiku-5-5", nil)
	if u2.Estimated || u2.CostUSD != 0.0123 {
		t.Errorf("explicit cost altered: %+v", u2)
	}
}
