//go:build !windows

package main

import (
	"bytes"
	"context"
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
	if dp, _ := ocCfg["disabled_providers"].([]any); len(dp) != 1 || dp[0] != "opencode" {
		t.Errorf("OPENCODE_CONFIG_CONTENT disabled_providers = %v, want [opencode]", ocCfg["disabled_providers"])
	}
	provs, _ := ocCfg["provider"].(map[string]any)
	openllmsProv, _ := provs["openllms"].(map[string]any)
	opts, _ := openllmsProv["options"].(map[string]any)
	if opts["baseURL"] != "https://openllms.example.test/v1" || opts["apiKey"] != "test-openllms-secret" {
		t.Errorf("OPENCODE_CONFIG_CONTENT openllms options = %+v", opts)
	}
	modelsMap, _ := openllmsProv["models"].(map[string]any)
	if _, ok := modelsMap["orcarouter/deepseek/deepseek-v4.1-flash-free"]; !ok {
		t.Errorf("OPENCODE_CONFIG_CONTENT missing model registration for orcarouter/deepseek/deepseek-v4.1-flash-free: %+v", modelsMap)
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
