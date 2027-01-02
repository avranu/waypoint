package verifyloop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClearStaleOutput(t *testing.T) {
	dir := t.TempDir()

	// Removes regular file.
	reg := filepath.Join(dir, "out.json")
	if err := os.WriteFile(reg, []byte(`{"final":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ClearStaleOutput(reg); err != nil {
		t.Fatalf("ClearStaleOutput regular file: %v", err)
	}
	if _, err := os.Lstat(reg); !os.IsNotExist(err) {
		t.Fatalf("expected file removed, got err=%v", err)
	}

	// Missing file is a no-op.
	if err := ClearStaleOutput(reg); err != nil {
		t.Fatalf("ClearStaleOutput missing file: %v", err)
	}

	// Removes dangling symlink without following it.
	dangling := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "does-not-exist"), dangling); err != nil {
		t.Fatal(err)
	}
	if err := ClearStaleOutput(dangling); err != nil {
		t.Fatalf("ClearStaleOutput dangling symlink: %v", err)
	}
	if _, err := os.Lstat(dangling); !os.IsNotExist(err) {
		t.Fatalf("expected dangling symlink removed, got err=%v", err)
	}

	// Non-empty directory cannot be removed by os.Remove -> returns error.
	nonEmptyDir := filepath.Join(dir, "stuck-dir")
	if err := os.MkdirAll(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "child"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ClearStaleOutput(nonEmptyDir); err == nil {
		t.Fatal("expected error when stale output path cannot be removed")
	}
}

func TestReadRegularFileNoFollow(t *testing.T) {
	dir := t.TempDir()

	// Symlink refused.
	target := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(target, []byte(`{"final":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "out-link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, exists, err := ReadRegularFileNoFollow(link)
	if !exists || err == nil || !strings.Contains(strings.ToLower(err.Error()), "symlink") {
		t.Fatalf("expected symlink refusal, got exists=%v err=%v", exists, err)
	}

	// Directory refused as non-regular file.
	subDir := filepath.Join(dir, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, exists, err = ReadRegularFileNoFollow(subDir)
	if !exists || err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected non-regular file error, got exists=%v err=%v", exists, err)
	}

	// Oversized (>16 MiB) file refused.
	big := filepath.Join(dir, "oversized.json")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxOutputFileBytes + 1024); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	_, exists, err = ReadRegularFileNoFollow(big)
	if !exists || err == nil || !strings.Contains(err.Error(), "maximum size") {
		t.Fatalf("expected size cap error, got exists=%v err=%v", exists, err)
	}

	// Regular file succeeds.
	okFile := filepath.Join(dir, "ok.json")
	if err := os.WriteFile(okFile, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, exists, err := ReadRegularFileNoFollow(okFile)
	if !exists || err != nil || string(data) != `{"ok":true}` {
		t.Fatalf("expected valid read, got data=%q exists=%v err=%v", string(data), exists, err)
	}
}

func TestExtractJSONObjectPrecedenceAndAdversarialBounds(t *testing.T) {
	dir := t.TempDir()

	// File is preferred over stdout.
	filePath := filepath.Join(dir, "stage.json")
	if err := os.WriteFile(filePath, []byte(`{"final":true,"verdict":"from_file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, src, err := ExtractJSONObject(filePath, "```json\n{\"final\":true,\"verdict\":\"from_stdout\"}\n```")
	if err != nil || src != "file" || !strings.Contains(string(raw), "from_file") {
		t.Fatalf("expected file precedence, got src=%q raw=%s err=%v", src, string(raw), err)
	}

	// Symlink output file fails closed (does not fall back to stdout).
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(filePath, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ExtractJSONObject(link, `{"final":true}`); err == nil {
		t.Fatal("expected symlink output file to fail closed")
	}

	// Fenced block extraction picks last valid object.
	stdout := "notes\n```json\n[1,2,3]\n```\nmore\n```json\n{\"final\":true,\"verdict\":\"PASS\"}\n```\n"
	raw, src, err = ExtractJSONObject(filepath.Join(dir, "missing.json"), stdout)
	if err != nil || src != "stdout_fence" || !strings.Contains(string(raw), "PASS") {
		t.Fatalf("expected stdout_fence PASS, got src=%q raw=%s err=%v", src, string(raw), err)
	}

	// Balanced scan handles stray prose quote before JSON object.
	prose := `Here is an unclosed { and stray "quote in prose before {"final":true,"verdict":"FOUND"}`
	raw, src, err = ExtractJSONObject("", prose)
	if err != nil || src != "stdout_scan" || !strings.Contains(string(raw), "FOUND") {
		t.Fatalf("expected stdout_scan FOUND, got src=%q raw=%s err=%v", src, string(raw), err)
	}

	// Rejects top-level JSON array.
	if _, _, err := ExtractJSONObject("", `[1, 2, 3]`); err == nil {
		t.Fatal("expected JSON array to be rejected")
	}

	// Adversarial brace soup completes quickly in O(n) time.
	soup := strings.Repeat("{", 50_000) + `{"final":true,"verdict":"FAST"}` + strings.Repeat("}", 50_000)
	start := time.Now()
	raw, src, err = ExtractJSONObject("", soup)
	elapsed := time.Since(start)
	if err != nil || src != "stdout_scan" || !strings.Contains(string(raw), "FAST") {
		t.Fatalf("expected FAST extraction on brace soup, got src=%q raw=%s err=%v", src, string(raw), err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("brace soup scan took too long: %v", elapsed)
	}
}

func TestValidateEnvelopeFailClosedAndDowngrade(t *testing.T) {
	rules := EnvelopeRules{
		StageLabel:             "Review",
		AllowedVerdicts:        []string{"APPROVE", "REJECT", "ESCALATE"},
		UppercaseVerdict:       true,
		MinSummaryLength:       20,
		RequireEvidence:        true,
		LowConfidenceDowngrade: map[string]string{"APPROVE": "ESCALATE"},
	}

	// Reject final != true.
	if _, err := ValidateEnvelope(json.RawMessage(`{"final":false,"verdict":"APPROVE","confidence":"high","summary":"Long enough explanation for validation.","evidence":["file.go:10 verified behavior"]}`), rules); err == nil {
		t.Fatal("expected error for final=false")
	}

	// Reject missing verdict.
	if _, err := ValidateEnvelope(json.RawMessage(`{"final":true,"confidence":"high","summary":"Long enough explanation for validation.","evidence":["file.go:10 verified behavior"]}`), rules); err == nil {
		t.Fatal("expected error for missing verdict")
	}

	// Low confidence downgrades APPROVE -> ESCALATE, supports structured evidence objects, and captures adapter extra keys.
	payload := json.RawMessage(`{
		"final": true,
		"verdict": "approve",
		"confidence": "low",
		"summary": "Evidence is partial so confidence remains low here.",
		"evidence": [{"source": "runner.go:42", "detail": "checked timeout branch"}],
		"findings": [{"id": "F1", "severity": "medium", "file": "runner.go", "line": 42, "message": "edge case"}],
		"unmet_expectations": ["missing benchmark"],
		"custom_adapter_id": 1000000
	}`)
	env, err := ValidateEnvelope(payload, rules)
	if err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
	if env.Verdict != "ESCALATE" || env.OriginalVerdict != "APPROVE" || !env.Downgraded {
		t.Fatalf("expected low-confidence downgrade APPROVE->ESCALATE, got %+v", env)
	}
	if !strings.HasPrefix(env.Summary, "[Auto-downgraded from low-confidence APPROVE]") {
		t.Fatalf("expected downgrade prefix in summary, got %q", env.Summary)
	}
	if len(env.Evidence) != 1 || env.Evidence[0] != "runner.go:42: checked timeout branch" {
		t.Fatalf("unexpected normalized evidence: %+v", env.Evidence)
	}
	if len(env.Findings) != 1 || env.Findings[0].Line != 42 {
		t.Fatalf("unexpected findings: %+v", env.Findings)
	}
	if !strings.Contains(string(env.Extra), `"custom_adapter_id":1000000`) {
		t.Fatalf("expected adapter extra key preserved verbatim without scientific notation, got %s", string(env.Extra))
	}
}

func TestDetectRateLimitAndRecoveryPrompt(t *testing.T) {
	positives := []string{
		"Error: Free usage limit reached for this model",
		"Please switch to an OpenCode Go model to continue",
		"HTTP 429 Too Many Requests from upstream",
		"API error: rate_limit_exceeded",
		"insufficient_quota on provider",
	}
	for _, s := range positives {
		limited, match := DetectRateLimit(s)
		if !limited || match == "" {
			t.Errorf("expected rate limit detected for %q", s)
		}
	}

	negatives := []string{
		"We investigated PR #429 and verified the rate limit middleware.",
		"The test suite ran 429 assertions with zero failures.",
		"All checks passed cleanly.",
	}
	for _, s := range negatives {
		if limited, match := DetectRateLimit(s); limited {
			t.Errorf("unexpected false positive %q for %q", match, s)
		}
	}

	roPrompt := BuildRecoveryPrompt("/tmp/out.json", "missing final", true)
	if !strings.Contains(roPrompt, "Do not modify any repository files") {
		t.Fatalf("expected read-only instruction in recovery prompt: %s", roPrompt)
	}
	rwPrompt := BuildRecoveryPrompt("/tmp/out.json", "missing final", false)
	if strings.Contains(rwPrompt, "Do not modify any repository files") {
		t.Fatalf("unexpected read-only instruction in rw recovery prompt: %s", rwPrompt)
	}
}
