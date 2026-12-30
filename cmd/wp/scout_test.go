//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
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
	t.Setenv("OPENLLMS_BASE_URL", "https://openllms.example.test")
	t.Setenv("OPENLLMS_API_KEY", "test-openllms-secret")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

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
	if err := json.Unmarshal([]byte(out), &dry); err != nil || dry["dry_run"] != true || dry["total_runs"] != float64(2) || dry["snapshot_files"] == nil {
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
	// A dry run refuses what the real run would: it must not pass while
	// the real run is paused.
	code, _, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku", "--dry-run")
	if code == 0 || !strings.Contains(errOut, "weekly cap reached") {
		t.Fatalf("expected the dry run to report the pause, got code=%d err=%q", code, errOut)
	}
	_ = os.Remove(cPause.pausePath())

	// 2b. A confined dry run outside a git checkout fails as the real run's
	// snapshot would, rather than passing.
	code, _, errOut = runWPInDir(t, t.TempDir(), "scout", manifestPath, "--models", "haiku", "--dry-run")
	if code == 0 || !strings.Contains(errOut, "--no-confine") {
		t.Fatalf("expected the confined dry run outside git to fail, got code=%d err=%q", code, errOut)
	}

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

	// Verify opencode args and env (--agent plan, OpenLLMs model, OPENCODE_CONFIG_CONTENT, OPENCODE_PERMISSION, runnerJobEnv, runnerReadJobEnv).
	oArgs, _ := os.ReadFile(filepath.Join(opencodeRec, "args"))
	for _, want := range []string{"--agent plan", "--format json", "--model " + scout.DefaultOpenLLMsDeepSeekModel} {
		if !strings.Contains(string(oArgs), want) {
			t.Errorf("opencode args missing %q: %s", want, oArgs)
		}
	}
	oEnv, _ := os.ReadFile(filepath.Join(opencodeRec, "env"))
	for _, want := range []string{runnerJobEnv + "=1\n", runnerReadJobEnv + "=1\n", `"edit":"deny"`, `"bash":"deny"`, "OPENCODE_CONFIG_CONTENT="} {
		if !strings.Contains(string(oEnv), want) {
			t.Errorf("opencode env missing %q:\n%s", want, oEnv)
		}
	}
	var ocCfgLine string
	for _, line := range strings.Split(string(oEnv), "\n") {
		if strings.HasPrefix(line, "OPENCODE_CONFIG_CONTENT=") {
			ocCfgLine = strings.TrimPrefix(line, "OPENCODE_CONFIG_CONTENT=")
			break
		}
	}
	var ocCfg map[string]any
	if err := json.Unmarshal([]byte(ocCfgLine), &ocCfg); err != nil {
		t.Fatalf("parse OPENCODE_CONFIG_CONTENT: %v (%q)", err, ocCfgLine)
	}
	if ocCfg["small_model"] != scout.DefaultOpenLLMsDeepSeekModel {
		t.Errorf("OPENCODE_CONFIG_CONTENT small_model = %v, want %q", ocCfg["small_model"], scout.DefaultOpenLLMsDeepSeekModel)
	}
	if dp, _ := ocCfg["disabled_providers"].([]any); len(dp) != 2 || dp[0] != "opencode" || dp[1] != "opencode-go" {
		t.Errorf("OPENCODE_CONFIG_CONTENT disabled_providers = %v, want [opencode opencode-go]", ocCfg["disabled_providers"])
	}
	provs, _ := ocCfg["provider"].(map[string]any)
	openllmsProv, _ := provs["openllms"].(map[string]any)
	opts, _ := openllmsProv["options"].(map[string]any)
	if opts["baseURL"] != "https://openllms.example.test/v1" || opts["apiKey"] != "test-openllms-secret" {
		t.Errorf("OPENCODE_CONFIG_CONTENT openllms options = %+v", opts)
	}
	modelsMap, _ := openllmsProv["models"].(map[string]any)
	if _, ok := modelsMap["free"]; !ok {
		t.Errorf("OPENCODE_CONFIG_CONTENT missing model registration for free: %+v", modelsMap)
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

	// Explicitly free OpenLLMs models MUST price to $0, not Fable/Gemini rates.
	for _, freeModel := range []string{scout.DefaultOpenLLMsDeepSeekModel, "openllms/free"} {
		uFree := scoutUsageFromTokens(tokenUse{Input: 1_000_000, Output: 500_000, CacheRead: 100_000, CostUSD: 0}, freeModel, nil)
		if uFree.CostUSD != 0 || uFree.Estimated || uFree.Unpriced {
			t.Errorf("free model %q should be $0 (Estimated=false, Unpriced=false), got %+v", freeModel, uFree)
		}
	}

	// Non-free deepseek containing "flash" MUST NOT fall back to Gemini flash rates when not in price table.
	uDeepseek := scoutUsageFromTokens(tokenUse{Input: 1_000_000, Output: 500_000, CostUSD: 0}, "opencode/deepseek-v4.1-flash", nil)
	if uDeepseek.CostUSD != 0 || uDeepseek.Estimated || !uDeepseek.Unpriced {
		t.Errorf("unpriced deepseek-flash should be $0 with Unpriced=true, got %+v", uDeepseek)
	}

	// Unknown model MUST set Unpriced=true with CostUSD=0 (never guess claude-fable-5 rates).
	uUnknown := scoutUsageFromTokens(tokenUse{Input: 1_000_000, Output: 500_000, CostUSD: 0}, "vendor/mystery-model-9", nil)
	if uUnknown.CostUSD != 0 || uUnknown.Estimated || !uUnknown.Unpriced {
		t.Errorf("unknown model should be $0 with Unpriced=true, got %+v", uUnknown)
	}

	// A call whose driver reported no tokens and no cost spent something
	// unknown: it must not count as a measured $0.
	uNone := scoutUsageFromTokens(tokenUse{}, "claude-haiku-5-5", nil)
	if uNone.CostUSD != 0 || uNone.Estimated || !uNone.Unmeasured {
		t.Errorf("unreported usage should be Unmeasured, got %+v", uNone)
	}
	if uFreeNone := scoutUsageFromTokens(tokenUse{}, "opencode/deepseek-v4.1-flash-free", nil); uFreeNone.Unmeasured {
		t.Errorf("a free model's unreported usage is still $0, got %+v", uFreeNone)
	}
}

func TestScoutAgentJobRejectsUntrustedJSONBudgetAndSchemaFile(t *testing.T) {
	var job agentJob
	if err := json.Unmarshal([]byte(`{"cli":"claude","model":"haiku","schema_file":"/etc/passwd","max_budget_usd":999}`), &job); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if job.SchemaFile != "" || job.MaxBudgetUSD != 0 {
		t.Fatalf("untrusted JSON injected SchemaFile=%q MaxBudgetUSD=%v; both must remain zero", job.SchemaFile, job.MaxBudgetUSD)
	}
}

func TestScoutConfinementAntigravitySymlinksBudgetAndFlagPrecedence(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "init", "-q", "-b", "main")
	gitOut(t, repo, "config", "user.name", "Test")
	gitOut(t, repo, "config", "user.email", "test@example.com")
	writeFile(t, filepath.Join(repo, "a.go"), "package a\nfunc SafeCheck(v int) bool { return v > 0 }\n")
	gitOut(t, repo, "add", "a.go")
	gitOut(t, repo, "commit", "-q", "-m", "init")

	binDir := t.TempDir()
	for _, name := range []string{"claude", "opencode", "agy", "codex"} {
		script := "#!/bin/sh\nexit 0\n"
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WP_SCOUT_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	writeFile(t, manifestPath, `{
  "goal": "precedence and confinement",
  "verify": {"enabled": false, "model": "deepseek"},
  "dedup": {"enabled": false, "threshold": 4},
  "slices": [{"id": "s1", "question": "check a.go"}]
}`)

	// 1. Antigravity MUST be refused under default confinement, and accepted with --no-confine in --dry-run.
	code, _, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "hydrogen", "--dry-run")
	if code == 0 || !strings.Contains(errOut, "cannot be confined") {
		t.Fatalf("antigravity should be refused under default confinement: code=%d err=%q", code, errOut)
	}
	code, _, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "hydrogen", "--no-confine", "--dry-run")
	if code != 0 {
		t.Fatalf("antigravity with --no-confine should pass --dry-run: code=%d err=%q", code, errOut)
	}

	// 2. --budget 0 and --budget -1 MUST be rejected.
	for _, bVal := range []string{"0", "-1"} {
		code, _, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku", "--budget", bVal, "--dry-run")
		if code == 0 {
			t.Fatalf("--budget %s should fail, got exit 0 (err=%q)", bVal, errOut)
		}
	}

	// 3. Manifest verify {enabled:false, model:"deepseek"} MUST NOT enable verify;
	//    --dedup-threshold 12 MUST override manifest dedup.threshold=4.
	code, out, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku", "--dedup-threshold", "12", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run precedence check failed: code=%d err=%q", code, errOut)
	}
	var dry map[string]any
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("parse dry JSON: %v\n%s", err, out)
	}
	if dry["verify"] != false {
		t.Errorf("manifest verify.enabled=false with model set should keep verify=false, got %v", dry["verify"])
	}
	if dry["dedup_threshold"] != float64(12) {
		t.Errorf("--dedup-threshold 12 should override manifest threshold 4, got %v", dry["dedup_threshold"])
	}

	// 4. --no-verify MUST disable manifest verify.enabled=true.
	manifestVerifyOn := filepath.Join(t.TempDir(), "manifest-verify-on.json")
	writeFile(t, manifestVerifyOn, `{
  "goal": "verify enabled in manifest",
  "verify": {"enabled": true, "model": "deepseek"},
  "slices": [{"id": "s1", "question": "check a.go"}]
}`)
	code, out, errOut = runWPInDir(t, repo, "scout", manifestVerifyOn, "--models", "haiku", "--no-verify", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("--no-verify dry-run failed: code=%d err=%q", code, errOut)
	}
	dry = nil
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("parse dry JSON: %v", err)
	}
	if dry["verify"] != false {
		t.Errorf("--no-verify should disable manifest verify.enabled=true, got %v", dry["verify"])
	}

	// 4b. --no-dedup MUST override manifest dedup.enabled=true, --dedup MUST
	// override manifest no_dedup, and contradictory switches are refused.
	manifestDedupOn := filepath.Join(t.TempDir(), "manifest-dedup-on.json")
	writeFile(t, manifestDedupOn, `{
  "goal": "dedup enabled in manifest",
  "dedup": {"enabled": true},
  "slices": [{"id": "s1", "question": "check a.go"}]
}`)
	code, out, errOut = runWPInDir(t, repo, "scout", manifestDedupOn, "--models", "haiku", "--no-dedup", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("--no-dedup dry-run failed: code=%d err=%q", code, errOut)
	}
	dry = nil
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("parse dry JSON: %v", err)
	}
	if dry["dedup"] != false || dry["no_dedup"] != true {
		t.Errorf("--no-dedup should disable manifest dedup.enabled=true, got dedup=%v no_dedup=%v", dry["dedup"], dry["no_dedup"])
	}
	manifestNoDedup := filepath.Join(t.TempDir(), "manifest-no-dedup.json")
	writeFile(t, manifestNoDedup, `{
  "goal": "dedup disabled in manifest",
  "dedup": {"no_dedup": true},
  "slices": [{"id": "s1", "question": "check a.go"}]
}`)
	code, out, errOut = runWPInDir(t, repo, "scout", manifestNoDedup, "--models", "haiku", "--dedup", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("--dedup dry-run failed: code=%d err=%q", code, errOut)
	}
	dry = nil
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("parse dry JSON: %v", err)
	}
	if dry["dedup"] != true || dry["no_dedup"] != false {
		t.Errorf("--dedup should override manifest no_dedup, got dedup=%v no_dedup=%v", dry["dedup"], dry["no_dedup"])
	}
	for _, pair := range [][]string{{"--dedup", "--no-dedup"}, {"--verify", "--no-verify"}} {
		code, _, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku", pair[0], pair[1], "--dry-run")
		if code == 0 || !strings.Contains(errOut, "conflict") {
			t.Errorf("%s with %s should be refused: code=%d err=%q", pair[0], pair[1], code, errOut)
		}
	}

}

// A confined scout runs in a snapshot of the checkout's own files, not the
// live checkout: links that leave the checkout (a tracked one, an ignored
// virtualenv's interpreter link) are not followed or refused on, the model
// never sees them, and the user's links are left alone.
func TestScoutConfinedRunUsesSnapshotWithoutEscapingLinks(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "init", "-q", "-b", "main")
	gitOut(t, repo, "config", "user.name", "Test")
	gitOut(t, repo, "config", "user.email", "test@example.com")
	writeFile(t, filepath.Join(repo, "a.go"), "package a\nfunc SafeCheck(v int) bool { return v > 0 }\n")
	writeFile(t, filepath.Join(repo, ".gitignore"), ".venv/\n")
	writeFile(t, filepath.Join(repo, "sub", "inner.go"), "package sub\n")
	if err := os.Symlink("inner.go", filepath.Join(repo, "sub", "inner_link.go")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "secret.txt")
	writeFile(t, outside, "top secret\n")
	trackedLink := filepath.Join(repo, "escape_link.txt")
	if err := os.Symlink(outside, trackedLink); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", "-A")
	gitOut(t, repo, "commit", "-q", "-m", "init")
	// Ignored dependency link to the system interpreter, and a dirty edit
	// and an untracked file the snapshot must carry.
	if err := os.MkdirAll(filepath.Join(repo, ".venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	venvLink := filepath.Join(repo, ".venv", "bin", "python")
	if err := os.Symlink(outside, venvLink); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "a.go"), "package a\nfunc SafeCheck(v int) bool { return v > 0 }\n// dirty edit\n")
	writeFile(t, filepath.Join(repo, "new.go"), "package a\n")

	rec := t.TempDir()
	t.Setenv("FAKE_CLAUDE_OUT", rec)
	passTestEnv(t, "FAKE_CLAUDE_OUT")
	binDir := t.TempDir()
	claudeScript := `#!/bin/sh
cat > /dev/null
pwd -P > "$FAKE_CLAUDE_OUT/pwd"
for f in escape_link.txt .venv sub/inner_link.go new.go; do test -e "$f" && echo "$f" >> "$FAKE_CLAUDE_OUT/seen"; done
grep -q "dirty edit" a.go && echo dirty >> "$FAKE_CLAUDE_OUT/seen"
echo '{"type":"result","subtype":"success","is_error":false,"result":"done","structured_output":{"verdict":"CLEAN","summary":"inspected","checked":[{"path":"a.go","start_line":2,"end_line":2,"quote":"func SafeCheck(v int) bool { return v > 0 }"}],"claims":[],"leads":[],"not_checked":[]},"total_cost_usd":0.001,"usage":{"input_tokens":10,"output_tokens":5}}'
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claudeScript), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WP_SCOUT_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	writeFile(t, manifestPath, `{"goal": "snapshot", "slices": [{"id": "s1", "question": "check a.go"}]}`)

	code, out, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku")
	if code != 0 {
		t.Fatalf("confined scout should run despite escaping links: code=%d out=%s err=%s", code, out, errOut)
	}
	pwdRaw, err := os.ReadFile(filepath.Join(rec, "pwd"))
	if err != nil {
		t.Fatalf("claude was not run: %v", err)
	}
	realRepo, _ := filepath.EvalSymlinks(repo)
	work := strings.TrimSpace(string(pwdRaw))
	if work == realRepo {
		t.Errorf("confined scout ran in the live checkout %s", work)
	}
	seen, _ := os.ReadFile(filepath.Join(rec, "seen"))
	for _, want := range []string{"sub/inner_link.go", "new.go", "dirty"} {
		if !strings.Contains(string(seen), want) {
			t.Errorf("snapshot is missing %s; model saw %q", want, seen)
		}
	}
	for _, bad := range []string{"escape_link.txt", ".venv"} {
		if strings.Contains(string(seen), bad) {
			t.Errorf("model could reach %s from the snapshot; saw %q", bad, seen)
		}
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Errorf("snapshot %s was not removed after the run: %v", work, err)
	}
	for _, l := range []string{trackedLink, venvLink} {
		if _, err := os.Lstat(l); err != nil {
			t.Errorf("user's link %s must be left alone: %v", l, err)
		}
	}
	if !strings.Contains(out, "CLEAN: 1") {
		t.Errorf("evidence from the snapshot should verify against the checkout:\n%s", out)
	}
}

func TestScoutRateLimitClassificationAndAnswerNotInspected(t *testing.T) {
	// 1. Transient 429 -> rateLimited=true, planLimit=false.
	if pl, rl := classifyScoutLimit("HTTP 429 too many requests", nil); pl || !rl {
		t.Errorf("HTTP 429: got planLimit=%v rateLimited=%v, want false, true", pl, rl)
	}
	// 2. Plan/quota limits -> planLimit=true, rateLimited=true.
	for _, msg := range []string{
		"You've hit your weekly limit",
		"quota exceeded for account",
		"Free usage limit exceeded",
		"insufficient credits",
	} {
		if pl, rl := classifyScoutLimit(msg, nil); !pl || !rl {
			t.Errorf("%q: got planLimit=%v rateLimited=%v, want true, true", msg, pl, rl)
		}
	}
	// 3. Normal error -> false, false.
	if pl, rl := classifyScoutLimit("syntax error in file", nil); pl || rl {
		t.Errorf("normal error: got planLimit=%v rateLimited=%v, want false, false", pl, rl)
	}

	// 4. Real cliScoutRunner: a model's answer discussing "rate limit" (even invalid JSON)
	// MUST NOT mark the response RateLimited/PlanLimit.
	repo := newGitRepo(t)
	binDir := t.TempDir()
	claudeScript := `#!/bin/sh
cat > /dev/null
echo '{"type":"result","subtype":"success","is_error":false,"result":"Found a rate limit bypass bug where HTTP 429 quota exceeded is ignored","total_cost_usd":0.001,"usage":{"input_tokens":50,"output_tokens":20}}'
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claudeScript), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	runner := newCLIScoutRunner(&cli{dir: t.TempDir()}, true)
	haiku, _ := scout.ParseModelSpec("haiku")
	resp, err := runner.Run(context.Background(), scout.WorkerRequest{
		Stage:      "leaf",
		SliceID:    "s1",
		Model:      haiku,
		Prompt:     "inspect rate limiter",
		SchemaJSON: scout.CompactSchema(scout.LeafSchemaJSON),
		WorkDir:    repo,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.RateLimited || resp.PlanLimit || resp.ErrorKind == scout.StatusRateLimited {
		t.Fatalf("model answer discussing rate limit should NOT mark run rate-limited: %+v", resp)
	}

	// 5. Stderr HTTP 429 on failed process -> RateLimited=true, PlanLimit=false.
	claude429 := `#!/bin/sh
cat > /dev/null
echo "HTTP 429 Too Many Requests" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claude429), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	resp429, err429 := runner.Run(context.Background(), scout.WorkerRequest{
		Stage:   "leaf",
		SliceID: "s2",
		Model:   haiku,
		Prompt:  "check",
		WorkDir: repo,
		Timeout: 10 * time.Second,
	})
	if err429 == nil || !resp429.RateLimited || resp429.PlanLimit {
		t.Fatalf("HTTP 429 stderr should yield RateLimited=true, PlanLimit=false; got resp=%+v err=%v", resp429, err429)
	}

	// 6. Stderr quota/plan limit -> PlanLimit=true, RateLimited=true.
	claudeQuota := `#!/bin/sh
cat > /dev/null
echo "quota exceeded for this plan" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claudeQuota), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	respQuota, errQuota := runner.Run(context.Background(), scout.WorkerRequest{
		Stage:   "leaf",
		SliceID: "s3",
		Model:   haiku,
		Prompt:  "check",
		WorkDir: repo,
		Timeout: 10 * time.Second,
	})
	if errQuota == nil || !respQuota.RateLimited || !respQuota.PlanLimit {
		t.Fatalf("quota stderr should yield PlanLimit=true, RateLimited=true; got resp=%+v err=%v", respQuota, errQuota)
	}
}

func TestScoutConcurrentSchemaIsolationWithCodex(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "code.go"), "package demo\nfunc CheckTokenValidity(tok string) bool { return len(tok) > 10 }\n")
	gitOut(t, repo, "add", "code.go")
	gitOut(t, repo, "commit", "-q", "-m", "add code")

	recDir := t.TempDir()
	t.Setenv("FAKE_CODEX_OUT", recDir)
	passTestEnv(t, "FAKE_CODEX_OUT")
	t.Setenv("WP_SCOUT_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())

	binDir := t.TempDir()
	codexScript := `#!/bin/sh
cat > /dev/null
schema=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--output-schema" ]; then
    shift
    schema="$1"
  fi
  shift
done
if [ -z "$schema" ] || [ ! -f "$schema" ]; then
  echo "missing schema file: $schema" >&2
  exit 2
fi
# Sleep briefly so all 4 parallel slices overlap on disk.
sleep 0.05
if [ ! -f "$schema" ]; then
  echo "schema file disappeared mid-run: $schema" >&2
  exit 3
fi
echo "$schema" > "$FAKE_CODEX_OUT/schema-$$.txt"
echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"verdict\":\"CLEAN\",\"summary\":\"checked token validity\",\"checked\":[{\"path\":\"code.go\",\"start_line\":2,\"end_line\":2,\"quote\":\"func CheckTokenValidity(tok string) bool { return len(tok) > 10 }\"}],\"claims\":[],\"leads\":[],\"not_checked\":[]}"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":50}}'
`
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(codexScript), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	writeFile(t, manifestPath, `{
  "goal": "schema isolation",
  "slices": [
    {"id": "s1", "question": "q1"},
    {"id": "s2", "question": "q2"},
    {"id": "s3", "question": "q3"},
    {"id": "s4", "question": "q4"}
  ]
}`)

	code, out, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "codex/gpt-5-mini", "--no-confine", "--parallel", "4", "--no-dedup", "--json")
	if code != 0 {
		t.Fatalf("codex parallel scout failed (code=%d): err=%s\nout=%s", code, errOut, out)
	}
	var bundle scout.Bundle
	if err := json.Unmarshal([]byte(out), &bundle); err != nil {
		t.Fatalf("parse bundle JSON: %v", err)
	}
	if len(bundle.Slices) != 4 {
		t.Fatalf("want 4 slices, got %d", len(bundle.Slices))
	}
	for _, sr := range bundle.Slices {
		if sr.Status != scout.StatusOK {
			t.Errorf("slice %s failed: %+v", sr.SliceID, sr)
		}
	}

	entries, err := os.ReadDir(recDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 recorded schema paths, got %d", len(entries))
	}
	seen := map[string]bool{}
	for _, e := range entries {
		raw, rerr := os.ReadFile(filepath.Join(recDir, e.Name()))
		if rerr != nil {
			t.Fatal(rerr)
		}
		p := strings.TrimSpace(string(raw))
		if p == "" {
			t.Fatalf("empty schema path in %s", e.Name())
		}
		if seen[p] {
			t.Fatalf("concurrent slices collided on schema file %q", p)
		}
		seen[p] = true
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Errorf("temp schema file %q was not cleaned up after run (stat err=%v)", p, statErr)
		}
	}
}

func TestScoutAllSlicesFailedPrintsReportAndExitsNonZero(t *testing.T) {
	repo := newGitRepo(t)
	t.Setenv("WP_SCOUT_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())

	binDir := t.TempDir()
	failScript := "#!/bin/sh\ncat > /dev/null\necho 'backend exploded' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(failScript), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	writeFile(t, manifestPath, `{
  "goal": "total failure",
  "slices": [
    {"id": "s1", "question": "q1"},
    {"id": "s2", "question": "q2"}
  ]
}`)

	// Markdown mode: prints compiled report AND returns non-zero exit code.
	code, out, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku", "--no-dedup")
	if code == 0 {
		t.Fatalf("expected non-zero exit when all slices failed, got 0 (out=%s)", out)
	}
	if !strings.Contains(errOut, "all 2 scout slices failed") {
		t.Errorf("expected 'all 2 scout slices failed' in stderr, got %q", errOut)
	}
	if !strings.Contains(out, "# Scout Report:") || !strings.Contains(out, "(PARTIAL)") {
		t.Errorf("expected compiled partial report in stdout even on total failure, got:\n%s", out)
	}

	// JSON mode: prints JSON bundle AND returns non-zero exit code.
	code, out, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "haiku", "--no-dedup", "--json")
	if code == 0 {
		t.Fatalf("expected non-zero exit in --json mode when all slices failed")
	}
	if !strings.Contains(errOut, "all 2 scout slices failed") {
		t.Errorf("expected 'all 2 scout slices failed' in stderr, got %q", errOut)
	}
	var bundle scout.Bundle
	if err := json.Unmarshal([]byte(out), &bundle); err != nil || !bundle.Meta.Partial {
		t.Errorf("expected valid partial bundle JSON in stdout, got err=%v partial=%v out=%s", err, bundle.Meta.Partial, out)
	}
}

// A scout call that fails before launching a model spent nothing, so it must
// say so: --budget charges every other cost-less failure an estimate.
func TestScoutRunnerMarksPreLaunchFailuresNotStarted(t *testing.T) {
	r := &cliScoutRunner{}
	resp, err := r.Run(context.Background(), scout.WorkerRequest{Model: scout.ModelSpec{CLI: "no-such-cli"}})
	if err == nil || !resp.NotStarted {
		t.Errorf("unknown CLI: want an error and NotStarted, got resp=%+v err=%v", resp, err)
	}
	respZen, errZen := r.Run(context.Background(), scout.WorkerRequest{
		Model: scout.ModelSpec{Raw: "opencode/deepseek-v4.1-flash-free", CLI: "opencode", Model: "opencode/deepseek-v4.1-flash-free"},
	})
	if errZen == nil || !respZen.NotStarted || !strings.Contains(errZen.Error(), "OpenLLMs") {
		t.Errorf("direct OpenCode Zen: want OpenLLMs error and NotStarted, got resp=%+v err=%v", respZen, errZen)
	}
}

func TestScoutRejectsDirectOpenCodeZenAndRequiresOpenLLMsConfig(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "a.go"), "package a\nfunc Ok() bool { return true }\n")
	gitOut(t, repo, "add", "a.go")
	gitOut(t, repo, "commit", "-q", "-m", "init")

	binDir := t.TempDir()
	opencodeV2 := `#!/bin/sh
case "$*" in
  *"--help"*)
    echo "  --format choice           Output format (choices: default, json)"
    echo "  --title string            Session title"
    echo "  --log-level <all|trace|debug|info|warn|warning|error|fatal|none>"
    echo "  --print-logs              Print logs to stderr (server logs require --standalone)"
    echo "  --standalone              Run with a private server instead of the background service"
    exit 0
    ;;
esac
echo "$@" > "$FAKE_OC2_OUT/args"
env > "$FAKE_OC2_OUT/env"
cat > /dev/null
echo '{"type":"text","part":{"text":"{\"verdict\":\"CLEAN\",\"summary\":\"ok\",\"checked\":[{\"path\":\"a.go\",\"start_line\":2,\"end_line\":2,\"quote\":\"func Ok() bool { return true }\"}],\"claims\":[],\"leads\":[],\"not_checked\":[]}"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":100,"output":20,"cache":{"read":0}},"cost":0}}'
`
	if err := os.WriteFile(filepath.Join(binDir, "opencode"), []byte(opencodeV2), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WP_SCOUT_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	writeFile(t, manifestPath, `{"goal": "openllms routing", "slices": [{"id": "s1", "question": "check a.go"}]}`)

	// 1. Direct OpenCode Zen model is rejected before any binary runs.
	for _, bad := range []string{"opencode/deepseek-v4.1-flash-free", "opencode/opencode/deepseek-v4.1-flash-free", "opencode/beam-free"} {
		code, _, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", bad, "--dry-run")
		if code == 0 || !strings.Contains(errOut, "OpenCode Zen") || !strings.Contains(errOut, "OpenLLMs") {
			t.Fatalf("expected direct Zen rejection for %q, got code=%d err=%q", bad, code, errOut)
		}
	}

	// 2. Missing OpenLLMs config fails fast in --dry-run and real run.
	emptyCfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", emptyCfgDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENLLMS_API_KEY", "")
	t.Setenv("LLM_GATEWAY_API_KEY", "")
	t.Setenv("OPENLLMS_API_KEY_FILE", "")
	t.Setenv("OPENLLMS_BASE_URL", "")
	t.Setenv("LLM_GATEWAY_URL", "")
	code, _, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "deepseek", "--dry-run")
	if code == 0 || !strings.Contains(errOut, "OPENLLMS_BASE_URL") {
		t.Fatalf("expected missing OpenLLMs base URL error in dry-run, got code=%d err=%q", code, errOut)
	}
	t.Setenv("LLM_GATEWAY_URL", "https://gateway.example.test")
	code, _, errOut = runWPInDir(t, repo, "scout", manifestPath, "--models", "deepseek", "--dry-run")
	if code == 0 || !strings.Contains(errOut, "OPENLLMS_API_KEY") {
		t.Fatalf("expected missing OpenLLMs API key error in dry-run, got code=%d err=%q", code, errOut)
	}
	runner := newCLIScoutRunner(&cli{dir: emptyCfgDir}, true)
	dsSpec, err := scout.ParseModelSpec("deepseek")
	if err != nil {
		t.Fatal(err)
	}
	resp, runErr := runner.Run(context.Background(), scout.WorkerRequest{
		Stage:   "leaf",
		SliceID: "s1",
		Model:   dsSpec,
		Prompt:  "check",
		WorkDir: repo,
		Timeout: 10 * time.Second,
	})
	if runErr == nil || !resp.NotStarted || !strings.Contains(runErr.Error(), "OPENLLMS_API_KEY") {
		t.Fatalf("expected NotStarted OpenLLMs key error, got resp=%+v err=%v", resp, runErr)
	}

	// 3. Key file fallback ($WAYPOINT_CONFIG_DIR/openllms-key) + LLM_GATEWAY_URL + OpenCode v2 flags.
	keyPath := filepath.Join(emptyCfgDir, "openllms-key")
	writeFile(t, keyPath, "file-key-secret\n")
	t.Setenv("ANTHROPIC_API_KEY", "should-not-leak-to-openllms")

	recV2 := t.TempDir()
	t.Setenv("FAKE_OC2_OUT", recV2)
	passTestEnv(t, "FAKE_OC2_OUT")

	code, out, errOut := runWPInDir(t, repo, "scout", manifestPath, "--models", "deepseek", "--no-dedup", "--json")
	if code != 0 {
		t.Fatalf("opencode v2 scout run failed: code=%d err=%s\nout=%s", code, errOut, out)
	}
	argsRaw, err := os.ReadFile(filepath.Join(recV2, "args"))
	if err != nil {
		t.Fatalf("opencode v2 was not invoked: %v", err)
	}
	argsStr := string(argsRaw)
	for _, want := range []string{"--standalone", "--title waypoint", "--log-level warn", "--model " + scout.DefaultOpenLLMsDeepSeekModel} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("opencode v2 args missing %q: %s", want, argsStr)
		}
	}
	if strings.Contains(argsStr, "--dir ") {
		t.Errorf("opencode v2 args should omit removed --dir flag: %s", argsStr)
	}
	envRaw, _ := os.ReadFile(filepath.Join(recV2, "env"))
	envStr := string(envRaw)
	if strings.Contains(envStr, "should-not-leak-to-openllms") {
		t.Errorf("OpenLLMs-routed opencode child should not inherit unrelated API keys")
	}
	if !strings.Contains(envStr, `"baseURL":"https://gateway.example.test/v1"`) || !strings.Contains(envStr, `"apiKey":"file-key-secret"`) {
		t.Errorf("OPENCODE_CONFIG_CONTENT missing key-file / LLM_GATEWAY_URL settings:\n%s", envStr)
	}
}

// Auto-routing, setup-error failover and parent-session attribution of
// `wp scout` (WP-2722, WP-ADR129).

const scoutFakeFinding = `{"verdict":"CLEAN","summary":"ok","checked":[{"path":"auth.go","start_line":2,"end_line":2,"quote":"func ValidateSessionToken(tok string) bool { return len(tok) >= 32 }"}],"claims":[],"leads":[],"not_checked":[]}`

// scoutFakeClaude answers `claude auth status` as signed in, records a run's
// args and env, and fails a run with $FAKE_CLAUDE_FAIL on stderr when it is set.
const scoutFakeClaude = `#!/bin/sh
case "$1" in auth) echo '{"loggedIn":true}'; exit 0;; esac
echo "$@" > "$FAKE_CLAUDE_OUT/args"
env > "$FAKE_CLAUDE_OUT/env"
cat > /dev/null
if [ -n "$FAKE_CLAUDE_AFTER_TOOL_FAIL" ]; then
  echo '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"auth.go"}}]}}'
  echo "$FAKE_CLAUDE_AFTER_TOOL_FAIL" >&2
  exit 1
fi
if [ -n "$FAKE_CLAUDE_AFTER_TEXT_FAIL" ]; then
  echo '{"type":"assistant","message":{"model":"claude-haiku","content":[{"type":"text","text":"Checking the token validation."}]}}'
  exit 1
fi
if [ -n "$FAKE_CLAUDE_SYNTHETIC_FAIL" ]; then
  echo '{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"Not logged in · Please run /login"}]}}'
  exit 1
fi
if [ -n "$FAKE_CLAUDE_EMPTY_OK" ]; then
  exit 0
fi
if [ -n "$FAKE_CLAUDE_ERROR_RESULT" ]; then
  echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Not logged in · Please run /login"}'
  exit "${FAKE_CLAUDE_ERROR_EXIT:-1}"
fi
if [ -n "$FAKE_CLAUDE_ERROR_AFTER_TOKENS" ]; then
  echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Unauthorized tool fetch","usage":{"input_tokens":50,"output_tokens":5}}'
  exit 1
fi
if [ -n "$FAKE_CLAUDE_FAIL" ]; then echo "$FAKE_CLAUDE_FAIL" >&2; exit 1; fi
echo '{"type":"result","subtype":"success","session_id":"fake-claude-sess","is_error":false,"result":"done","structured_output":` + scoutFakeFinding + `,"total_cost_usd":0.001,"usage":{"input_tokens":10,"output_tokens":5}}'
`

const scoutFakeOpencode = `#!/bin/sh
case "$*" in *"--help"*) echo "  --print-logs  print logs"; echo "  --format  format json"; exit 0;; esac
echo "$@" > "$FAKE_OPENCODE_OUT/args"
env > "$FAKE_OPENCODE_OUT/env"
cat > /dev/null
echo '{"type":"text","sessionID":"ses_fake_opencode","part":{"text":"{\"verdict\":\"CLEAN\",\"summary\":\"ok\",\"checked\":[{\"path\":\"auth.go\",\"start_line\":2,\"end_line\":2,\"quote\":\"func ValidateSessionToken(tok string) bool { return len(tok) >= 32 }\"}],\"claims\":[],\"leads\":[],\"not_checked\":[]}"}}'
echo '{"type":"step_finish","sessionID":"ses_fake_opencode","part":{"tokens":{"input":8,"output":4,"cache":{"read":0}},"cost":0}}'
`

type scoutRouteEnv struct {
	t           *testing.T
	repo        string
	manifest    string
	home        string
	claudeRec   string
	opencodeRec string
}

// newScoutRouteEnv is a checkout, fake claude and opencode on PATH, OpenLLMs
// configured, and a HOME and cache of its own, with no server yet.
func newScoutRouteEnv(t *testing.T) *scoutRouteEnv {
	t.Helper()
	interactiveSession(t)
	e := &scoutRouteEnv{t: t, repo: newGitRepo(t), home: t.TempDir(), claudeRec: t.TempDir(), opencodeRec: t.TempDir()}
	writeFile(t, filepath.Join(e.repo, "auth.go"), "package demo\nfunc ValidateSessionToken(tok string) bool { return len(tok) >= 32 }\n")
	gitOut(t, e.repo, "add", "auth.go")
	gitOut(t, e.repo, "commit", "-q", "-m", "add auth")

	t.Setenv("WP_SCOUT_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", e.home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENLLMS_BASE_URL", "https://openllms.example.test")
	t.Setenv("OPENLLMS_API_KEY", "test-openllms-secret")
	for _, k := range []string{"WAYPOINT_SERVER", "WAYPOINT_TOKEN", "WAYPOINT_AGENT", "WAYPOINT_SESSION", "WAYPOINT_PROJECT", "WP_TASK", "WP_SCOUT_PARENT_SESSION", "FAKE_CLAUDE_FAIL", "FAKE_CLAUDE_AFTER_TOOL_FAIL", "FAKE_CLAUDE_AFTER_TEXT_FAIL", "FAKE_CLAUDE_SYNTHETIC_FAIL", "FAKE_CLAUDE_EMPTY_OK", "FAKE_CLAUDE_ERROR_RESULT", "FAKE_CLAUDE_ERROR_EXIT", "FAKE_CLAUDE_ERROR_AFTER_TOKENS"} {
		t.Setenv(k, "")
	}
	t.Setenv("FAKE_CLAUDE_OUT", e.claudeRec)
	t.Setenv("FAKE_OPENCODE_OUT", e.opencodeRec)
	passTestEnv(t, "FAKE_CLAUDE_OUT", "FAKE_OPENCODE_OUT", "FAKE_CLAUDE_FAIL", "FAKE_CLAUDE_AFTER_TOOL_FAIL", "FAKE_CLAUDE_AFTER_TEXT_FAIL", "FAKE_CLAUDE_SYNTHETIC_FAIL", "FAKE_CLAUDE_EMPTY_OK", "FAKE_CLAUDE_ERROR_RESULT", "FAKE_CLAUDE_ERROR_EXIT", "FAKE_CLAUDE_ERROR_AFTER_TOKENS")

	bin := t.TempDir()
	for name, script := range map[string]string{"claude": scoutFakeClaude, "opencode": scoutFakeOpencode} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	e.manifest = filepath.Join(t.TempDir(), "manifest.json")
	writeFile(t, e.manifest, `{"goal":"g","slices":[{"id":"auth","kind":"probe","question":"Does it verify a signature?","paths":["auth.go"]}]}`)
	return e
}

func (e *scoutRouteEnv) cachePath() string {
	return filepath.Join(e.home, ".cache", "waypoint", "route-scout.json")
}

func (e *scoutRouteEnv) wp(args ...string) (int, string, string) {
	e.t.Helper()
	return runWPInDir(e.t, e.repo, args...)
}

// dryRun runs a dry `wp scout` and returns its parsed --json report.
func (e *scoutRouteEnv) dryRun(args ...string) map[string]any {
	e.t.Helper()
	code, out, errOut := e.wp(append([]string{"scout", e.manifest, "--dry-run", "--json"}, args...)...)
	if code != 0 {
		e.t.Fatalf("scout --dry-run exit %d: out=%s err=%s", code, out, errOut)
	}
	assertNoQuotaFigures(e.t, out, errOut)
	var rep map[string]any
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		e.t.Fatalf("parse dry-run JSON: %v\n%s", err, out)
	}
	return rep
}

func strs(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, x := range list {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

// wantRoute checks a dry-run report's models and fallback ("" for none).
func wantRoute(t *testing.T, rep map[string]any, models []string, fallback string) {
	t.Helper()
	if got := strs(rep["models"]); strings.Join(got, ",") != strings.Join(models, ",") {
		t.Errorf("models = %v, want %v", got, models)
	}
	got, _ := rep["fallback"].(string)
	if got != fallback {
		t.Errorf("fallback = %q, want %q", got, fallback)
	}
}

// assertNoQuotaFigures: routing never shows what the server weighed.
func assertNoQuotaFigures(t *testing.T, outputs ...string) {
	t.Helper()
	for _, out := range outputs {
		low := strings.ToLower(out)
		for _, bad := range []string{"quota", "pace", "%", "73.5", "12.25", "41.5", "headroom", "used_pct"} {
			if strings.Contains(low, bad) {
				t.Errorf("output shows quota detail %q:\n%s", bad, out)
			}
		}
	}
}

type scoutRouteServer struct {
	*httptest.Server
	mu      sync.Mutex
	queries []string
	mode    atomic.Int32 // 0 answer, 1 server error, 2 hang
	// candidates is what the server resolves, as "cli/model".
	candidates []string
}

const (
	routeOK = iota
	routeError
	routeHang
)

func newScoutRouteServer(t *testing.T, candidates ...string) *scoutRouteServer {
	t.Helper()
	s := &scoutRouteServer{candidates: candidates}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/model-select/resolve":
			s.mu.Lock()
			s.queries = append(s.queries, r.URL.RawQuery)
			cands := s.candidates
			s.mu.Unlock()
			switch s.mode.Load() {
			case routeError:
				http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
				return
			case routeHang:
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
				return
			}
			var list []map[string]any
			for _, c := range cands {
				cli, model, _ := strings.Cut(c, "/")
				list = append(list, map[string]any{"cli": cli, "model": model, "pool": cli, "family": cli, "headroom_pct": 41.5})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"role": "scout", "surface": "cli", "candidates": list, "reason_code": "ok",
				"quota": map[string]any{"used_pct": 73.5, "pace_delta": -12.25},
			})
		case "/api/v1/projects":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	t.Setenv("WAYPOINT_SERVER", s.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	return s
}

func (s *scoutRouteServer) lastQuery(t *testing.T) map[string]string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queries) == 0 {
		t.Fatalf("the server was never asked to resolve a route")
	}
	q := map[string]string{}
	for _, kv := range strings.Split(s.queries[len(s.queries)-1], "&") {
		k, v, _ := strings.Cut(kv, "=")
		q[k] = v
	}
	return q
}

func (s *scoutRouteServer) asked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queries)
}

func TestScoutAutoRoutesFromServerAndFiltersByLocalReadiness(t *testing.T) {
	e := newScoutRouteEnv(t)
	srv := newScoutRouteServer(t, "claude/haiku", "opencode/openllms/free")

	// Confined by default: the server is asked for a confined scout route, the
	// answer is cached, and a model on the other CLI becomes the fallback.
	rep := e.dryRun()
	wantRoute(t, rep, []string{"claude/haiku"}, "opencode/openllms/free")
	q := srv.lastQuery(t)
	if q["role"] != "scout" || q["surface"] != "cli" || q["confined"] != "true" {
		t.Errorf("resolve query = %v, want role=scout surface=cli confined=true", q)
	}
	raw, err := os.ReadFile(e.cachePath())
	if err != nil {
		t.Fatalf("route cache not written at %s: %v", e.cachePath(), err)
	}
	if !strings.Contains(string(raw), "opencode") || !strings.Contains(string(raw), "cached_at") {
		t.Errorf("route cache = %s", raw)
	}

	// --no-confine asks for the unconfined route.
	rep = e.dryRun("--no-confine")
	if q := srv.lastQuery(t); q["confined"] != "false" {
		t.Errorf("--no-confine resolve query = %v, want confined=false", q)
	}
	wantRoute(t, rep, []string{"claude/haiku"}, "opencode/openllms/free")

	// The text report names the route and nothing the server weighed.
	code, out, errOut := e.wp("scout", e.manifest, "--dry-run")
	if code != 0 || !strings.Contains(out, "Models: claude/haiku") || !strings.Contains(out, "Fallback: opencode/openllms/free") {
		t.Errorf("dry-run text exit %d: out=%s err=%s", code, out, errOut)
	}
	assertNoQuotaFigures(t, out, errOut)

	// The server's first choice leads whichever CLI it is on.
	srv.mu.Lock()
	srv.candidates = []string{"opencode/openllms/free", "claude/haiku"}
	srv.mu.Unlock()
	wantRoute(t, e.dryRun(), []string{"opencode/openllms/free"}, "claude/haiku")

	// A candidate this machine can't run is passed over: openllms/free needs
	// OpenLLMs configured, so the claude candidate leads and nothing falls back.
	t.Setenv("OPENLLMS_BASE_URL", "")
	t.Setenv("OPENLLMS_API_KEY", "")
	wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "")

	// Two models on one CLI give no cross-provider fallback.
	t.Setenv("OPENLLMS_BASE_URL", "https://openllms.example.test")
	t.Setenv("OPENLLMS_API_KEY", "test-openllms-secret")
	srv.mu.Lock()
	srv.candidates = []string{"claude/haiku", "claude/claude-haiku-5-5", "opencode/openllms/free"}
	srv.mu.Unlock()
	wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "opencode/openllms/free")
}

func TestScoutNamedModelsSkipRouting(t *testing.T) {
	e := newScoutRouteEnv(t)
	srv := newScoutRouteServer(t, "claude/haiku", "opencode/openllms/free")

	rep := e.dryRun("--models", "deepseek")
	wantRoute(t, rep, []string{"opencode/openllms/free"}, "")
	// Models in the manifest count too.
	writeFile(t, e.manifest, `{"goal":"g","models":["haiku"],"slices":[{"id":"auth","kind":"probe","question":"q","paths":["auth.go"]}]}`)
	wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "")
	// A named fallback is kept and not replaced by the routed one.
	writeFile(t, e.manifest, `{"goal":"g","slices":[{"id":"auth","kind":"probe","question":"q","paths":["auth.go"]}]}`)
	wantRoute(t, e.dryRun("--fallback", "deepseek"), []string{"claude/haiku"}, "opencode/openllms/free")
	if n := srv.asked(); n != 1 {
		t.Errorf("only the run that named no model should ask the server, got %d asks", n)
	}
}

func TestScoutAutoRouteSurvivesServerOutage(t *testing.T) {
	// The server prefers claude/haiku, so the cache, which keeps that, differs
	// from the local defaults (openllms/free first, claude/haiku as a fallback).
	prime := func(t *testing.T) (*scoutRouteEnv, *scoutRouteServer) {
		e := newScoutRouteEnv(t)
		srv := newScoutRouteServer(t, "claude/haiku", "opencode/openllms/free")
		wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "opencode/openllms/free")
		return e, srv
	}
	local := func(t *testing.T, e *scoutRouteEnv) {
		wantRoute(t, e.dryRun(), []string{"opencode/openllms/free"}, "claude/haiku")
	}

	t.Run("server error uses the fresh cache", func(t *testing.T) {
		e, srv := prime(t)
		srv.mode.Store(routeError)
		wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "opencode/openllms/free")
	})
	t.Run("unreachable server uses the fresh cache", func(t *testing.T) {
		e, srv := prime(t)
		srv.Close()
		wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "opencode/openllms/free")
	})
	t.Run("timeout uses the fresh cache", func(t *testing.T) {
		e, srv := prime(t)
		old := scoutRouteTimeout
		scoutRouteTimeout = 200 * time.Millisecond
		t.Cleanup(func() { scoutRouteTimeout = old })
		srv.mode.Store(routeHang)
		start := time.Now()
		wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "opencode/openllms/free")
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("a hung server held the run for %v", d)
		}
	})
	t.Run("a stale cache is ignored", func(t *testing.T) {
		e, srv := prime(t)
		srv.mode.Store(routeError)
		raw, err := os.ReadFile(e.cachePath())
		if err != nil {
			t.Fatal(err)
		}
		entries := map[string]scoutRouteCacheEntry{}
		if err := json.Unmarshal(raw, &entries); err != nil || len(entries) == 0 {
			t.Fatalf("route cache %s: %v", raw, err)
		}
		for k, ent := range entries {
			ent.CachedAt = time.Now().Add(-scoutRouteCacheTTL - time.Minute)
			entries[k] = ent
		}
		raw, _ = json.Marshal(entries)
		if err := os.WriteFile(e.cachePath(), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		local(t, e)
	})
	t.Run("an outage with no cache uses openllms/free then claude/haiku", func(t *testing.T) {
		e := newScoutRouteEnv(t)
		srv := newScoutRouteServer(t, "claude/haiku")
		srv.mode.Store(routeError)
		local(t, e)
		// Without OpenLLMs configured, claude/haiku is what's left.
		t.Setenv("OPENLLMS_BASE_URL", "")
		t.Setenv("OPENLLMS_API_KEY", "")
		wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "")
	})
	t.Run("a cache for another server is not used", func(t *testing.T) {
		e, srv := prime(t)
		srv.Close()
		other := newScoutRouteServer(t, "claude/haiku")
		other.mode.Store(routeError)
		local(t, e)
	})
	t.Run("no server configured routes locally", func(t *testing.T) {
		e := newScoutRouteEnv(t)
		local(t, e)
	})
	t.Run("nothing runnable here is an error naming the way out", func(t *testing.T) {
		e := newScoutRouteEnv(t)
		t.Setenv("PATH", t.TempDir())
		code, _, errOut := e.wp("scout", e.manifest, "--dry-run", "--json")
		if code == 0 || !strings.Contains(errOut, "--models") {
			t.Errorf("expected a no-model error mentioning --models, got code=%d err=%q", code, errOut)
		}
	})
}

// A failed call of a routed model that exits non-zero before doing any work
// fails over to the routed fallback on the other CLI regardless of stderr
// wording (structural zero-work detection, no English phrase matching).
func TestScoutAutoRouteFailsOverOnSetupError(t *testing.T) {
	for _, msg := range []string{"Not logged in · Please run /login", "session expired; re-authenticate", "unrecognized localized startup failure"} {
		t.Run(msg, func(t *testing.T) {
			e := newScoutRouteEnv(t)
			newScoutRouteServer(t, "claude/haiku", "opencode/openllms/free")
			t.Setenv("FAKE_CLAUDE_FAIL", msg)

			code, out, errOut := e.wp("scout", e.manifest, "--no-dedup", "--json")
			if code != 0 {
				t.Fatalf("scout exit %d: out=%s err=%s", code, out, errOut)
			}
			assertNoQuotaFigures(t, errOut)
			var b scout.Bundle
			if err := json.Unmarshal([]byte(out), &b); err != nil {
				t.Fatalf("parse bundle: %v\n%s", err, out)
			}
			if len(b.Slices) != 1 {
				t.Fatalf("want 1 slice, got %+v", b.Slices)
			}
			sr := b.Slices[0]
			if sr.Status != scout.StatusOK || sr.Model != "opencode/openllms/free" || sr.FallbackFrom != "claude/haiku" {
				t.Errorf("slice = status %q model %q fallback_from %q (err %q), want ok on opencode/openllms/free from claude/haiku", sr.Status, sr.Model, sr.FallbackFrom, sr.Error)
			}
			if _, err := os.Stat(filepath.Join(e.opencodeRec, "args")); err != nil {
				t.Errorf("the fallback CLI never ran: %v", err)
			}
		})
	}
}

// Setup-error classification is structural (c11748): a non-zero exit before
// any tool calls, tokens, or output is StatusSetupError regardless of stderr
// text, while a failure after work began (even with "unauthorized" on stderr)
// or a clean exit with no output stays StatusError.
func TestScoutCLIRunnerClassifiesSetupErrors(t *testing.T) {
	t.Run("zero-work non-zero exit is setup_error regardless of wording", func(t *testing.T) {
		for _, msg := range []string{"Not logged in · Please run /login", "session token revoked"} {
			e := newScoutRouteEnv(t)
			t.Setenv("FAKE_CLAUDE_FAIL", msg)
			code, out, errOut := e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json")
			var b scout.Bundle
			if err := json.Unmarshal([]byte(out), &b); err != nil || len(b.Slices) != 1 {
				t.Fatalf("%q: scout exit %d, bundle: %v\nout=%s err=%s", msg, code, err, out, errOut)
			}
			if got := b.Slices[0].Status; got != scout.StatusSetupError {
				t.Errorf("%q: status = %q, want %q (err %q)", msg, got, scout.StatusSetupError, b.Slices[0].Error)
			}
		}
	})
	t.Run("failure after tool call with unauthorized stderr is error not setup_error", func(t *testing.T) {
		e := newScoutRouteEnv(t)
		t.Setenv("FAKE_CLAUDE_AFTER_TOOL_FAIL", "HTTP 401 unauthorized while reading resource")
		code, out, errOut := e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json")
		var b scout.Bundle
		if err := json.Unmarshal([]byte(out), &b); err != nil || len(b.Slices) != 1 {
			t.Fatalf("scout exit %d, bundle: %v\nout=%s err=%s", code, err, out, errOut)
		}
		if got := b.Slices[0].Status; got != scout.StatusError {
			t.Errorf("after-tool failure status = %q, want %q (err %q)", got, scout.StatusError, b.Slices[0].Error)
		}
	})
	t.Run("failure after streamed model text stays error; the CLI's own message does not count", func(t *testing.T) {
		for env, want := range map[string]string{
			"FAKE_CLAUDE_AFTER_TEXT_FAIL": scout.StatusError,
			"FAKE_CLAUDE_SYNTHETIC_FAIL":  scout.StatusSetupError,
		} {
			e := newScoutRouteEnv(t)
			t.Setenv(env, "1")
			code, out, errOut := e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json")
			var b scout.Bundle
			if err := json.Unmarshal([]byte(out), &b); err != nil || len(b.Slices) != 1 {
				t.Fatalf("%s: scout exit %d, bundle: %v\nout=%s err=%s", env, code, err, out, errOut)
			}
			if got := b.Slices[0].Status; got != want {
				t.Errorf("%s: status = %q, want %q (err %q)", env, got, want, b.Slices[0].Error)
			}
		}
	})
	t.Run("every streaming driver marks model output", func(t *testing.T) {
		oldGuard := agyReadGuard
		agyReadGuard = func() error { return nil }
		t.Cleanup(func() { agyReadGuard = oldGuard })
		job := agentJob{ReadOnly: true, Permission: "read"}
		curWork := filepath.Join(t.TempDir(), "job1-test")
		if err := os.MkdirAll(curWork, 0o750); err != nil {
			t.Fatal(err)
		}
		agy, err := antigravityDriver(job, "hi", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cur, err := cursorDriver(job, "hi", curWork)
		if err != nil {
			t.Fatal(err)
		}
		for name, c := range map[string]struct {
			drv  *cliDriver
			line string
		}{
			"antigravity": {agy, `{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"partial"}}`},
			"cursor":      {cur, `{"type":"assistant","message":{"content":[{"type":"text","text":"partial"}]}}`},
		} {
			c.drv.line([]byte(c.line), newLogSink())
			_, st, tok, ferr := c.drv.finish(nil)
			if cliFailedBeforeWork(errors.New("exit status 1"), ferr, tok, 0, c.drv.spoke, st) {
				t.Errorf("%s: partial model output classified as failed before work (spoke=%t)", name, c.drv.spoke)
			}
		}
	})
	t.Run("zero-exit without output is error not setup_error", func(t *testing.T) {
		e := newScoutRouteEnv(t)
		t.Setenv("FAKE_CLAUDE_EMPTY_OK", "1")
		code, out, errOut := e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json")
		var b scout.Bundle
		if err := json.Unmarshal([]byte(out), &b); err != nil || len(b.Slices) != 1 {
			t.Fatalf("scout exit %d, bundle: %v\nout=%s err=%s", code, err, out, errOut)
		}
		if got := b.Slices[0].Status; got != scout.StatusError {
			t.Errorf("empty exit-0 status = %q, want %q (err %q)", got, scout.StatusError, b.Slices[0].Error)
		}
	})
	t.Run("CLI error result carrying error text fails over on both exit 1 and exit 0", func(t *testing.T) {
		for _, exitCode := range []string{"1", "0"} {
			t.Run("exit="+exitCode, func(t *testing.T) {
				e := newScoutRouteEnv(t)
				newScoutRouteServer(t, "claude/haiku", "opencode/openllms/free")
				t.Setenv("FAKE_CLAUDE_ERROR_RESULT", "1")
				t.Setenv("FAKE_CLAUDE_ERROR_EXIT", exitCode)

				// Without fallback: classified as StatusSetupError.
				_, directOut, directErr := e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json")
				var db scout.Bundle
				if err := json.Unmarshal([]byte(directOut), &db); err != nil || len(db.Slices) != 1 {
					t.Fatalf("direct bundle: %v\nout=%s err=%s", err, directOut, directErr)
				}
				if got := db.Slices[0].Status; got != scout.StatusSetupError {
					t.Errorf("exit %s error result status = %q, want %q (err %q)", exitCode, got, scout.StatusSetupError, db.Slices[0].Error)
				}

				// With auto-route fallback: fails over to opencode/openllms/free.
				code, out, errOut := e.wp("scout", e.manifest, "--no-dedup", "--json")
				if code != 0 {
					t.Fatalf("failover exit %d: out=%s err=%s", code, out, errOut)
				}
				var b scout.Bundle
				if err := json.Unmarshal([]byte(out), &b); err != nil || len(b.Slices) != 1 {
					t.Fatalf("failover bundle: %v\nout=%s err=%s", err, out, errOut)
				}
				sr := b.Slices[0]
				if sr.Status != scout.StatusOK || sr.Model != "opencode/openllms/free" || sr.FallbackFrom != "claude/haiku" || sr.FallbackReason != scout.StatusSetupError {
					t.Errorf("exit %s failover slice = %+v, want ok on opencode/openllms/free from claude/haiku (%s)", exitCode, sr, scout.StatusSetupError)
				}
			})
		}
	})
	t.Run("CLI error result after token spend stays error not setup_error", func(t *testing.T) {
		e := newScoutRouteEnv(t)
		t.Setenv("FAKE_CLAUDE_ERROR_AFTER_TOKENS", "1")
		code, out, errOut := e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json")
		var b scout.Bundle
		if err := json.Unmarshal([]byte(out), &b); err != nil || len(b.Slices) != 1 {
			t.Fatalf("scout exit %d, bundle: %v\nout=%s err=%s", code, err, out, errOut)
		}
		if got := b.Slices[0].Status; got != scout.StatusError {
			t.Errorf("after-tokens error result status = %q, want %q (err %q)", got, scout.StatusError, b.Slices[0].Error)
		}
	})
	t.Run("all CLI drivers tag structured error results for zero-work setup failover", func(t *testing.T) {
		// Verify antigravity, cursor, codex, and claude structured error
		// results wrap errCLIError so zero-work error results carrying text
		// classify as setup errors even on exit 0.
		job := agentJob{ReadOnly: true, Permission: "read"}
		sink := newLogSink()
		oldGuard := agyReadGuard
		agyReadGuard = func() error { return nil }
		t.Cleanup(func() { agyReadGuard = oldGuard })

		agy, err := antigravityDriver(job, "hi", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		agy.line([]byte(`{"event":"result","result":{"status":"ERROR","response":"Please sign in","error":"auth failed"}}`), sink)
		ans, st, tok, ferr := agy.finish(nil)
		if ans == "" || !cliFailedBeforeWork(nil, ferr, tok, 0, agy.spoke, st) {
			t.Errorf("antigravity error result: ans=%q ferr=%v -> cliFailedBeforeWork=false, want true", ans, ferr)
		}

		curWork := filepath.Join(t.TempDir(), "job1-test")
		if err := os.MkdirAll(curWork, 0o750); err != nil {
			t.Fatal(err)
		}
		cur, err := cursorDriver(job, "hi", curWork)
		if err != nil {
			t.Fatal(err)
		}
		cur.line([]byte(`{"type":"result","is_error":true,"result":"Unauthorized"}`), sink)
		ans, st, tok, ferr = cur.finish(nil)
		if ans == "" || !cliFailedBeforeWork(nil, ferr, tok, 0, cur.spoke, st) {
			t.Errorf("cursor error result: ans=%q ferr=%v -> cliFailedBeforeWork=false, want true", ans, ferr)
		}

		cx, err := codexDriver(job, "hi", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cx.line([]byte(`{"type":"thread.started","thread_id":"thr-1"}`), sink)
		cx.line([]byte(`{"type":"error","message":"missing api key"}`), sink)
		if cx.sessionID != "thr-1" {
			t.Errorf("codex sessionID = %q, want thr-1", cx.sessionID)
		}
		_, st, tok, ferr = cx.finish(nil)
		if !cliFailedBeforeWork(nil, ferr, tok, 0, cx.spoke, st) {
			t.Errorf("codex error result: ferr=%v -> cliFailedBeforeWork=false, want true", ferr)
		}
	})
}

// When wp scout receives server/token via environment variables (e.g. runner
// job token, env override) with no config.json, confined scout children never
// receive WAYPOINT_TOKEN or WAYPOINT_SERVER; instead wp scout itself reports
// each child's SessionStart/SessionEnd with spawned_by=scout:<parent> (5946.2).
func TestScoutReportsChildSessionFromEnvAuthWithoutLeakingToken(t *testing.T) {
	e := newScoutRouteEnv(t)
	var mu sync.Mutex
	var gotAuth []string
	var gotEvents []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions/hook" {
			var body struct {
				Events []map[string]any `json:"events"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotAuth = append(gotAuth, r.Header.Get("Authorization"))
			gotEvents = append(gotEvents, body.Events...)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"session":1}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Auth comes strictly from env; WAYPOINT_CONFIG_DIR and HOME have no config.json.
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "env-job-tok")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-code")
	t.Setenv("WAYPOINT_SESSION", "parent-sess")
	t.Setenv("WAYPOINT_MACHINE", "runner-box")
	t.Setenv("WP_TASK", "WP-99")

	for _, tc := range []struct {
		model    string
		envFile  string
		wantCLI  string
		wantSess string
	}{
		{"claude/haiku", filepath.Join(e.claudeRec, "env"), "claude", "fake-claude-sess"},
		{"opencode/openllms/free", filepath.Join(e.opencodeRec, "env"), "opencode", "ses_fake_opencode"},
	} {
		t.Run(tc.wantCLI, func(t *testing.T) {
			mu.Lock()
			gotAuth, gotEvents = nil, nil
			mu.Unlock()

			code, out, errOut := e.wp("scout", e.manifest, "--models", tc.model, "--no-dedup", "--json")
			if code != 0 {
				t.Fatalf("scout exit %d: out=%s err=%s", code, out, errOut)
			}
			// Child CLI stays confined: no server URL, token, task, or parent session var.
			for _, forbidden := range []string{"WAYPOINT_TOKEN", "WAYPOINT_SERVER", "WP_TASK", "WAYPOINT_SESSION"} {
				if lines := scoutEnvLines(t, tc.envFile, forbidden); len(lines) != 0 {
					t.Errorf("child env leaked %s: %v", forbidden, lines)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if len(gotAuth) != 1 || gotAuth[0] != "Bearer env-job-tok" {
				t.Fatalf("hook auth headers = %v, want [Bearer env-job-tok]", gotAuth)
			}
			if len(gotEvents) != 2 {
				t.Fatalf("hook events = %+v, want [SessionStart, SessionEnd]", gotEvents)
			}
			start, end := gotEvents[0], gotEvents[1]
			if start["event"] != "SessionStart" || end["event"] != "SessionEnd" {
				t.Errorf("event kinds = %v, %v; want SessionStart, SessionEnd", start["event"], end["event"])
			}
			if start["session_id"] != tc.wantSess || end["session_id"] != tc.wantSess {
				t.Errorf("session_ids = %v, %v; want %q", start["session_id"], end["session_id"], tc.wantSess)
			}
			if start["machine"] != "runner-box" || start["cli"] != tc.wantCLI {
				t.Errorf("start machine=%v cli=%v, want runner-box/%s", start["machine"], start["cli"], tc.wantCLI)
			}
			if start["spawned_by"] != core.ScoutSpawnedByPrefix+"parent-sess" {
				t.Errorf("spawned_by = %v, want %q", start["spawned_by"], core.ScoutSpawnedByPrefix+"parent-sess")
			}
			if task, _ := start["task"].(string); task != "" {
				t.Errorf("scout session unexpectedly claimed task %q", task)
			}
		})
	}
}

func scoutEnvLines(t *testing.T, path, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the CLI never ran: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, name+"=") {
			lines = append(lines, l)
		}
	}
	return lines
}

// Scouts count toward the task of the session that launched them, but never
// carry WP_TASK: a session started with it takes over the parent's run.
func TestScoutPassesParentSessionAndNeverTheTask(t *testing.T) {
	e := newScoutRouteEnv(t)
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-code")
	t.Setenv("WAYPOINT_SESSION", "parent-sess")
	t.Setenv("WAYPOINT_MACHINE", "custom-box")
	t.Setenv("WP_TASK", "WP-9")
	passTestEnv(t, "FAKE_CLAUDE_OUT")

	code, out, errOut := e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json")
	if code != 0 {
		t.Fatalf("scout exit %d: out=%s err=%s", code, out, errOut)
	}
	envFile := filepath.Join(e.claudeRec, "env")
	if got := scoutEnvLines(t, envFile, "WP_SCOUT_PARENT_SESSION"); len(got) != 1 || got[0] != "WP_SCOUT_PARENT_SESSION=parent-sess" {
		t.Errorf("child env WP_SCOUT_PARENT_SESSION = %v, want exactly parent-sess", got)
	}
	if got := scoutEnvLines(t, envFile, "WAYPOINT_MACHINE"); len(got) != 1 || got[0] != "WAYPOINT_MACHINE=custom-box" {
		t.Errorf("child env WAYPOINT_MACHINE = %v, want custom-box", got)
	}
	if got := scoutEnvLines(t, envFile, "WP_TASK"); len(got) != 0 {
		t.Errorf("child env carries WP_TASK: %v", got)
	}
	if got := scoutEnvLines(t, envFile, "WAYPOINT_SESSION"); len(got) != 0 {
		t.Errorf("child env carries the parent's WAYPOINT_SESSION: %v", got)
	}

	// A scout that runs wp scout itself hands on the session it was given, not its own.
	t.Setenv("WP_SCOUT_PARENT_SESSION", "outer-sess")
	t.Setenv("WAYPOINT_SESSION", "scout-own-sess")
	if code, out, errOut = e.wp("scout", e.manifest, "--models", "haiku", "--no-dedup", "--json"); code != 0 {
		t.Fatalf("nested scout exit %d: out=%s err=%s", code, out, errOut)
	}
	if got := scoutEnvLines(t, envFile, "WP_SCOUT_PARENT_SESSION"); len(got) != 1 || got[0] != "WP_SCOUT_PARENT_SESSION=outer-sess" {
		t.Errorf("nested child env WP_SCOUT_PARENT_SESSION = %v, want exactly outer-sess", got)
	}
	if got := scoutEnvLines(t, envFile, "WP_TASK"); len(got) != 0 {
		t.Errorf("nested child env carries WP_TASK: %v", got)
	}
}

func TestJobEnvScoutParentSessionIsKeptOnce(t *testing.T) {
	env := jobEnv(
		[]string{"PATH=/bin", "WP_SCOUT_PARENT_SESSION=old", "WP_TASK=WP-9", "WAYPOINT_SESSION=s"},
		map[string]string{"WP_SCOUT_PARENT_SESSION": "new"}, false)
	var parent []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "WP_SCOUT_PARENT_SESSION":
			parent = append(parent, kv)
		case "WP_TASK", "WAYPOINT_SESSION":
			t.Errorf("job env carries %s", kv)
		}
	}
	if len(parent) != 1 || parent[0] != "WP_SCOUT_PARENT_SESSION=new" {
		t.Errorf("WP_SCOUT_PARENT_SESSION entries = %v, want only =new", parent)
	}
	// Passed through when the job doesn't set its own.
	env = jobEnv([]string{"WP_SCOUT_PARENT_SESSION=old"}, nil, false)
	if !slices.Contains(env, "WP_SCOUT_PARENT_SESSION=old") {
		t.Errorf("env = %v, want the inherited parent session", env)
	}
}

// A scout's session reports who it works for, unless a runner follow-up
// started it (WP-ADR129).
func TestHookEventSpawnedByScoutParent(t *testing.T) {
	interactiveSession(t)
	var mu sync.Mutex
	var spawned []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions/hook" {
			var body struct {
				Events []map[string]any `json:"events"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			for _, ev := range body.Events {
				s, _ := ev["spawned_by"].(string)
				spawned = append(spawned, s)
			}
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"session":1}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-code")

	for _, tc := range []struct{ name, followup, parent, want string }{
		{"scout of a session", "", "parent-sess", core.ScoutSpawnedByPrefix + "parent-sess"},
		{"padding is trimmed", "", "  parent-sess \n", core.ScoutSpawnedByPrefix + "parent-sess"},
		{"a follow-up wins", "42", "parent-sess", "42"},
		{"neither", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WAYPOINT_FOLLOWUP", tc.followup)
			t.Setenv("WP_SCOUT_PARENT_SESSION", tc.parent)
			mu.Lock()
			spawned = nil
			mu.Unlock()
			c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{harness.EventUserPromptSubmit} {
				_, post := evalHookEvent(c, hookEventInput{SessionID: "scout-" + tc.name, HookEventName: name, Cwd: "/tmp", Prompt: "go"}, false)
				if post != nil {
					post()
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if len(spawned) == 0 {
				t.Fatalf("no session event reached the server")
			}
			for _, got := range spawned {
				if got != tc.want {
					t.Errorf("spawned_by = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

// spawnedBy is what SessionStart reports too, which the prompt event shares.
func TestSpawnedByPrefersFollowupOverScoutParent(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{nil, ""},
		{map[string]string{"WP_SCOUT_PARENT_SESSION": "p"}, core.ScoutSpawnedByPrefix + "p"},
		{map[string]string{"WAYPOINT_FOLLOWUP": "7", "WP_SCOUT_PARENT_SESSION": "p"}, "7"},
		{map[string]string{"WAYPOINT_FOLLOWUP": " ", "WP_SCOUT_PARENT_SESSION": "p"}, core.ScoutSpawnedByPrefix + "p"},
	} {
		if got := spawnedBy(env(tc.env)); got != tc.want {
			t.Errorf("spawnedBy(%v) = %q, want %q", tc.env, got, tc.want)
		}
	}
}

// When the server omits a held pool (e.g. Claude) or returns an empty list,
// wp scout must NOT fall back onto that held pool via offline defaults —
// neither live nor during a subsequent outage while the cache is fresh.
func TestScoutDoesNotFallBackOntoHeldServerPool(t *testing.T) {
	e := newScoutRouteEnv(t)
	// Server returns only opencode/openllms/free (Claude pool is held).
	srv := newScoutRouteServer(t, "opencode/openllms/free")
	// With OpenLLMs configured, opencode runs with NO claude/haiku fallback.
	wantRoute(t, e.dryRun(), []string{"opencode/openllms/free"}, "")

	// If the server then goes down while that cache entry is fresh, the cached
	// held-pool decision still holds: opencode runs with NO claude/haiku fallback.
	srv.mode.Store(routeError)
	wantRoute(t, e.dryRun(), []string{"opencode/openllms/free"}, "")
	srv.mode.Store(routeOK)

	// Without OpenLLMs configured locally, wp scout must fail closed rather
	// than spending the held Claude pool.
	t.Setenv("OPENLLMS_BASE_URL", "")
	t.Setenv("OPENLLMS_API_KEY", "")
	code, out, errOut := e.wp("scout", e.manifest, "--dry-run")
	if code == 0 || strings.Contains(out, "claude/haiku") {
		t.Errorf("expected fail-closed when server omitted held claude pool; exit=%d out=%s err=%s", code, out, errOut)
	}

	// Same when the server returns an explicit empty candidate list (all held),
	// AND that empty answer sticks across a subsequent server outage.
	srv.mu.Lock()
	srv.candidates = nil
	srv.mu.Unlock()
	t.Setenv("OPENLLMS_BASE_URL", "https://openllms.example.test")
	t.Setenv("OPENLLMS_API_KEY", "test-openllms-secret")
	code, out, errOut = e.wp("scout", e.manifest, "--dry-run")
	if code == 0 {
		t.Errorf("expected fail-closed on empty server candidate list; exit=%d out=%s err=%s", code, out, errOut)
	}
	srv.mode.Store(routeError)
	code, out, errOut = e.wp("scout", e.manifest, "--dry-run")
	if code == 0 {
		t.Errorf("expected fail-closed to stick across outage while cache is fresh; exit=%d out=%s err=%s", code, out, errOut)
	}
}

// Route cache entries are isolated by auth token and local project/repo scope:
// an outage never reuses another user's or another project's cached route.
func TestScoutRouteCacheIsolatedByTokenAndScope(t *testing.T) {
	e := newScoutRouteEnv(t)
	srv := newScoutRouteServer(t, "claude/haiku")
	t.Setenv("WAYPOINT_PROJECT", "PROJ_A")
	t.Setenv("WAYPOINT_TOKEN", "tok-user-a")
	wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "")

	srv.mode.Store(routeError)
	// Same user + same project hits cache.
	wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "")

	// Different token on the same project must NOT reuse user A's cache.
	t.Setenv("WAYPOINT_TOKEN", "tok-user-b")
	wantRoute(t, e.dryRun(), []string{"opencode/openllms/free"}, "claude/haiku")

	// Same token on a different project must NOT steal PROJ_A's cache.
	t.Setenv("WAYPOINT_TOKEN", "tok-user-a")
	t.Setenv("WAYPOINT_PROJECT", "PROJ_B")
	wantRoute(t, e.dryRun(), []string{"opencode/openllms/free"}, "claude/haiku")
}

// Inside a git checkout, scout routing sends repo in a single
// /api/v1/model-select/resolve request and never makes a separate
// /api/v1/projects round-trip.
func TestScoutSendsRepoInSingleResolveRequest(t *testing.T) {
	e := newScoutRouteEnv(t)
	var projectsHit atomic.Int32
	var gotRepo string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects":
			projectsHit.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		case "/api/v1/model-select/resolve":
			mu.Lock()
			gotRepo = r.URL.Query().Get("repo")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"role": "scout", "surface": "cli",
				"candidates": []map[string]any{{"cli": "claude", "model": "haiku", "pool": "claude", "family": "claude"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	if out, err := exec.Command("git", "-C", e.repo, "remote", "add", "origin", "https://git.example.com/acme/app.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v (%s)", err, out)
	}

	wantRoute(t, e.dryRun(), []string{"claude/haiku"}, "")
	if projectsHit.Load() != 0 {
		t.Errorf("scout routing hit /api/v1/projects %d times, want 0", projectsHit.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if gotRepo != "acme/app" {
		t.Errorf("resolve query repo = %q, want acme/app", gotRepo)
	}
}

// A claude CLI that reports loggedIn:false is excluded from scout routing.
func TestScoutLocalReadyExcludesSignedOutClaude(t *testing.T) {
	e := newScoutRouteEnv(t)
	binDir := t.TempDir()
	signedOut := filepath.Join(binDir, "claude")
	if err := os.WriteFile(signedOut, []byte("#!/bin/sh\nif [ \"$1\" = \"auth\" ]; then echo '{\"loggedIn\":false}'; exit 0; fi\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	m, err := scout.ParseModelSpec("claude/haiku")
	if err != nil {
		t.Fatal(err)
	}
	if scoutLocalReady(context.Background(), m, true) {
		t.Errorf("scoutLocalReady returned true for signed-out claude")
	}
	_ = e
}

// routeScout preserves Effort, GatewayWeakest, and GatewayPaid from the server
// and cliScoutRunner forwards them through buildDriver (WP-2871).
func TestScoutAutoRoutePreservesEffortAndGatewayBar(t *testing.T) {
	e := newScoutRouteEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/model-select/resolve" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(scoutRouteResponse{
			Role:    "scout",
			Surface: "cli",
			Candidates: []scoutRouteCandidate{
				{CLI: "claude", Model: "haiku", Effort: "high", Pool: "claude", Family: "claude"},
				{CLI: "opencode", Model: "openllms/free", Pool: "", Family: "openllms", GatewayWeakest: "haiku", GatewayPaid: "never"},
			},
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")

	origReady := scoutLocalReadyFn
	scoutLocalReadyFn = func(_ context.Context, _ scout.ModelSpec, _ bool) bool { return true }
	t.Cleanup(func() { scoutLocalReadyFn = origReady })

	c := &cli{}
	prim, fb, err := c.routeScout(context.Background(), true)
	if err != nil {
		t.Fatalf("routeScout: %v", err)
	}
	if prim.Canonical() != "claude/haiku" || prim.Effort != "high" {
		t.Fatalf("primary = %+v, want claude/haiku effort=high", prim)
	}
	if fb == nil || fb.Canonical() != "opencode/openllms/free" || fb.GatewayWeakest != "haiku" || fb.GatewayPaid != "never" {
		t.Fatalf("fallback = %+v, want opencode/openllms/free weakest=haiku paid=never", fb)
	}

	// Verify cliScoutRunner forwards Effort to claude via buildDriver and rejects cursor.
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "claude-args.txt")
	fakeClaude := filepath.Join(binDir, "claude")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\necho '{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"{}\",\"session_id\":\"s1\"}'\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	runner := newCLIScoutRunner(c, true)
	_, _ = runner.Run(context.Background(), scout.WorkerRequest{
		Model:   prim,
		Prompt:  "check",
		WorkDir: e.repo,
	})
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read captured claude args: %v", err)
	}
	if !strings.Contains(string(rawArgs), "--effort\nhigh") {
		t.Errorf("claude args missing --effort high:\n%s", rawArgs)
	}

	resp, err := runner.Run(context.Background(), scout.WorkerRequest{
		Model:   scout.ModelSpec{CLI: "cursor", Model: "grok-mini"},
		Prompt:  "check",
		WorkDir: e.repo,
	})
	if err == nil || !resp.NotStarted {
		t.Errorf("cursor in scout runner = (%+v, %v), want NotStarted error", resp, err)
	}

	// Verify GatewayWeakest and GatewayPaid flow end-to-end through buildDriver ->
	// opencodeDriver -> openLLMsRoutingProxy onto the wire request body, while
	// preserving WP-2870's small_model="openllms/free" and free-only invariants.
	type seenProxyReq struct {
		Model   string
		Routing map[string]any
	}
	var seenReqs []seenProxyReq
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/chat/completions" {
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) == nil {
				model, _ := body["model"].(string)
				rt, _ := body["routing"].(map[string]any)
				seenReqs = append(seenReqs, seenProxyReq{Model: model, Routing: rt})
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"content":"{}"}}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("OPENLLMS_BASE_URL", upstream.URL+"/v1")
	t.Setenv("OPENLLMS_API_KEY", "test-openllms-key")

	fakeOpenCode := filepath.Join(binDir, "opencode")
	// Fake opencode reads OPENCODE_CONFIG_CONTENT's proxy baseURL + apiKey,
	// asserts small_model is openllms/free (WP-2870), and POSTs chat completions
	// for the configured primary model and background small_model ("free").
	ocScript := `#!/bin/sh
if [ "$1" = "run" ] && [ "$2" = "--help" ]; then
  echo "Usage: opencode run --dir DIR --model MODEL"
  exit 0
fi
python3 - <<'PY'
import json, os, sys, urllib.request
cfg = json.loads(os.environ["OPENCODE_CONFIG_CONTENT"])
if cfg.get("small_model") != "openllms/free":
    sys.stderr.write("unexpected small_model: %r\n" % (cfg.get("small_model"),))
    sys.exit(2)
openllms = cfg["provider"]["openllms"]
opts = openllms["options"]
models = sorted(openllms["models"].keys())
primary = next((m for m in models if m != "free"), "free")
to_send = [primary] if primary == "free" else [primary, "free"]
for m in to_send:
    req = urllib.request.Request(
        opts["baseURL"].rstrip("/") + "/chat/completions",
        data=json.dumps({"model": m, "messages": [{"role": "user", "content": "hi"}]}).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + opts["apiKey"]},
    )
    with urllib.request.urlopen(req, timeout=5) as resp:
        resp.read()
PY
echo '{"verdict":"CLEAN","summary":"ok","checked":[],"claims":[],"leads":[],"not_checked":[]}'
`
	if err := os.WriteFile(fakeOpenCode, []byte(ocScript), 0o755); err != nil {
		t.Fatal(err)
	}
	// Capability-routed virtual model forwards GatewayWeakest and GatewayPaid on
	// the primary call while keeping small_model ("free") free-only without weakest.
	capModel := scout.ModelSpec{
		CLI:            "opencode",
		Model:          "openllms/review",
		GatewayWeakest: "haiku",
		GatewayPaid:    "never",
	}
	if _, err := runner.Run(context.Background(), scout.WorkerRequest{
		Model:   capModel,
		Prompt:  "check",
		WorkDir: e.repo,
	}); err != nil {
		t.Fatalf("opencode scout runner with capability-routed gateway bar: %v", err)
	}
	if len(seenReqs) != 2 {
		t.Fatalf("capability-routed proxy saw %d requests, want 2: %+v", len(seenReqs), seenReqs)
	}
	if seenReqs[0].Model != "review" || seenReqs[0].Routing["weakest"] != "haiku" || seenReqs[0].Routing["paid"] != "never" {
		t.Fatalf("primary proxy request = %+v, want model=review weakest=haiku paid=never", seenReqs[0])
	}
	if seenReqs[1].Model != "free" || seenReqs[1].Routing["paid"] != "never" {
		t.Fatalf("small_model proxy request = %+v, want model=free paid=never", seenReqs[1])
	}
	if _, hasWeakest := seenReqs[1].Routing["weakest"]; hasWeakest {
		t.Fatalf("small_model proxy request leaked weakest: %+v", seenReqs[1].Routing)
	}

	// openllms/free always forces paid="never" and omits weakest (WP-2870).
	seenReqs = nil
	if _, err := runner.Run(context.Background(), scout.WorkerRequest{
		Model:   *fb,
		Prompt:  "check",
		WorkDir: e.repo,
	}); err != nil {
		t.Fatalf("opencode scout runner with openllms/free: %v", err)
	}
	if len(seenReqs) != 1 || seenReqs[0].Model != "free" || seenReqs[0].Routing["paid"] != "never" {
		t.Fatalf("openllms/free proxy requests = %+v, want single free request with paid=never", seenReqs)
	}
	if _, hasWeakest := seenReqs[0].Routing["weakest"]; hasWeakest {
		t.Fatalf("openllms/free proxy request leaked weakest: %+v", seenReqs[0].Routing)
	}
}

// 6460.4: routeScout pairs opencode/opencode-go/* with opencode/openllms/* as
// fallback (independent providers under the opencode CLI), and scoutLocalReady
// checks local OpenCode Go readiness so unconfigured machines skip opencode-go
// and route straight to OpenLLMs.
func TestScoutAutoRouteOpenCodeGoReadinessAndOpenLLMsFallback(t *testing.T) {
	e := newScoutRouteEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/model-select/resolve" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(scoutRouteResponse{
			Role:    "scout",
			Surface: "cli",
			Candidates: []scoutRouteCandidate{
				{CLI: "opencode", Model: "opencode-go/deepseek-v4.1-flash", Pool: "opencode-go", Family: "deepseek"},
				{CLI: "opencode", Model: "openllms/free", Pool: "", Family: "openllms"},
			},
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("OPENLLMS_BASE_URL", "https://openllms.example.test/v1")
	t.Setenv("OPENLLMS_API_KEY", "test-openllms-key")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_GO_API_KEY", "")

	dataDir := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)

	binDir := t.TempDir()
	fakeOC := filepath.Join(binDir, "opencode")
	if err := os.WriteFile(fakeOC, []byte("#!/bin/sh\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"list\" ]; then echo '0 credentials'; exit 0; fi\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	goSpec, err := scout.ParseModelSpec("opencode/opencode-go/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if scoutLocalReady(context.Background(), goSpec, true) {
		t.Fatalf("scoutLocalReady returned true for opencode-go with no credentials")
	}

	// Without OpenCode Go credentials, routeScout skips opencode-go and picks openllms/free.
	c := &cli{}
	prim, fb, err := c.routeScout(context.Background(), true)
	if err != nil {
		t.Fatalf("routeScout without opencode-go auth: %v", err)
	}
	if prim.Canonical() != "opencode/openllms/free" || fb != nil {
		t.Fatalf("without opencode-go auth: got primary=%s fb=%v, want opencode/openllms/free and nil", prim.Canonical(), fb)
	}

	// A provider.opencode-go block in opencode.json without non-empty credentials
	// (empty object, null, empty apiKey, or unset {env:VAR} placeholder) must NOT
	// mark OpenCode Go as locally ready; a real apiKey does, unless disabled.
	cfgPath := filepath.Join(cfgDir, "opencode", "opencode.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UNSET_OC_GO_TEST_KEY", "")
	for _, nonCredCfg := range []string{
		`{"provider":{"opencode-go":null}}`,
		`{"provider":{"opencode-go":{}}}`,
		`{"provider":{"opencode-go":{"options":{"apiKey":""}}}}`,
		`{"provider":{"opencode-go":{"options":{"apiKey":"{env:UNSET_OC_GO_TEST_KEY}"}}}}`,
		`{"provider":{"opencode-go":{"models":{"deepseek-v4.1-flash":{}}}}}`,
	} {
		if err := os.WriteFile(cfgPath, []byte(nonCredCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if scoutLocalReady(context.Background(), goSpec, true) {
			t.Fatalf("scoutLocalReady returned true for non-credential opencode.json %s", nonCredCfg)
		}
	}
	if err := os.WriteFile(cfgPath, []byte(`{"provider":{"opencode-go":{"options":{"apiKey":"oc_cfg_key"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !scoutLocalReady(context.Background(), goSpec, true) {
		t.Fatalf("scoutLocalReady returned false for opencode.json with options.apiKey")
	}
	if err := os.WriteFile(cfgPath, []byte(`{"disabled_providers":["opencode-go"],"provider":{"opencode-go":{"options":{"apiKey":"oc_cfg_key"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if scoutLocalReady(context.Background(), goSpec, true) {
		t.Fatalf("scoutLocalReady returned true when opencode-go is in disabled_providers")
	}
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}

	// An auth.json entry with only a "type" discriminator and empty credential
	// fields must NOT count as ready (c12288).
	authPath := filepath.Join(dataDir, "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, emptyEntry := range []string{
		`{"opencode-go":{"type":"api","key":""}}`,
		`{"opencode-go":{"type":"oauth","access":"","refresh":""}}`,
		`{"opencode-go":{"type":"wellknown","key":"only-key","token":""}}`,
	} {
		if err := os.WriteFile(authPath, []byte(emptyEntry), 0o600); err != nil {
			t.Fatal(err)
		}
		if scoutLocalReady(context.Background(), goSpec, true) {
			t.Fatalf("scoutLocalReady returned true for empty credential entry %s", emptyEntry)
		}
	}
	prim, fb, err = c.routeScout(context.Background(), true)
	if err != nil {
		t.Fatalf("routeScout with empty opencode-go key: %v", err)
	}
	if prim.Canonical() != "opencode/openllms/free" || fb != nil {
		t.Fatalf("with empty opencode-go key: got primary=%s fb=%v, want opencode/openllms/free and nil", prim.Canonical(), fb)
	}

	// Valid oauth credentials also count as ready.
	if err := os.WriteFile(authPath, []byte(`{"opencode-go":{"type":"oauth","access":"tok_oauth"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !scoutLocalReady(context.Background(), goSpec, true) {
		t.Fatalf("scoutLocalReady returned false with valid oauth token in auth.json")
	}

	// Once OpenCode Go API credentials exist in auth.json, routeScout picks
	// opencode-go as primary AND keeps opencode/openllms/free as fallback.
	if err := os.WriteFile(authPath, []byte(`{"opencode-go":{"type":"api","key":"oc_test"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !scoutLocalReady(context.Background(), goSpec, true) {
		t.Fatalf("scoutLocalReady returned false with opencode-go in auth.json")
	}
	prim, fb, err = c.routeScout(context.Background(), true)
	if err != nil {
		t.Fatalf("routeScout with opencode-go auth: %v", err)
	}
	if prim.Canonical() != "opencode/opencode-go/deepseek-v4.1-flash" {
		t.Fatalf("primary = %s, want opencode/opencode-go/deepseek-v4.1-flash", prim.Canonical())
	}
	if fb == nil || fb.Canonical() != "opencode/openllms/free" {
		t.Fatalf("fallback = %v, want opencode/openllms/free", fb)
	}
	_ = e
}
