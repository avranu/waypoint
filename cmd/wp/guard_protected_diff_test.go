//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func initProtectedTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	writeFile := func(rel, body string) {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("AGENTS.md", "# Repo Instructions\n")
	writeFile("CLAUDE.md", "@AGENTS.md\n")
	writeFile(".github/workflows/ci.yml", "name: ci\n")
	writeFile(".forgejo/workflows/ci.yml", "name: forgejo-ci\n")
	writeFile(".waypoint/pre-push", "#!/bin/sh\nexit 0\n")
	writeFile("main.go", "package main\n")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	return repo
}

func mutateWithInterpreter(t *testing.T, repo, rel, appendText string) {
	t.Helper()
	target := filepath.Join(repo, filepath.FromSlash(rel))
	if py, err := exec.LookPath("python3"); err == nil {
		cmd := exec.Command(py, "-c",
			"import pathlib, sys; p = pathlib.Path(sys.argv[1]); p.parent.mkdir(parents=True, exist_ok=True); p.write_text((p.read_text() if p.exists() else '') + sys.argv[2])",
			target, appendText,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("python3 write failed: %v\n%s", err, out)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	prev, _ := os.ReadFile(target)
	if err := os.WriteFile(target, append(prev, []byte(appendText)...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedDiffBackstopInterpreterWrites(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")

	repo := initProtectedTestRepo(t)
	// Simulate an interpreter-driven write (`python3 -c`) that bypasses shell-regex checks.
	mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# tampered via python3 -c\n")

	// 1. Claude Code via canonical `wp hook run --harness claude --kind protected-diff`
	//    must stay completely stateless (zero files created in config dir, WP-ADR145).
	stateDir := t.TempDir()
	claudeCLI := &cli{dir: stateDir}

	out := runHarnessHook(t, claudeCLI, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "sess-claude-1",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": `python3 -c 'open(".github/workflows/ci.yml","a").write("x")'`},
	}, false)
	if !strings.Contains(out, "additionalContext") || !strings.Contains(out, ".github/workflows/ci.yml") || !strings.Contains(out, "git checkout --") || !strings.Contains(out, "wp request change") {
		t.Fatalf("claude PostToolUse protected-diff = %s", out)
	}

	// Verify zero client-side state files were written (WP-ADR145).
	if entries, err := os.ReadDir(stateDir); err != nil || len(entries) != 0 {
		t.Fatalf("protected-diff wrote client-side state files: %v (err=%v)", entries, err)
	}

	// First Stop blocks with decision:"block".
	stopOut := runHarnessHook(t, claudeCLI, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":       "sess-claude-1",
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if !strings.Contains(stopOut, `"decision":"block"`) || !strings.Contains(stopOut, ".github/workflows/ci.yml") {
		t.Fatalf("claude first Stop protected-diff = %s", stopOut)
	}

	// Follow-up Stop (stop_hook_active=true) must NOT block again (prevents infinite Stop loop).
	stopOut2 := runHarnessHook(t, claudeCLI, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":       "sess-claude-1",
		"hook_event_name":  "Stop",
		"stop_hook_active": true,
		"cwd":              repo,
	}, false)
	if strings.Contains(stopOut2, `"decision":"block"`) || !strings.Contains(stopOut2, `"systemMessage"`) {
		t.Fatalf("claude follow-up Stop should warn without looping: %s", stopOut2)
	}

	// 2. Codex via `wp hook run --harness codex --kind post-tool` and `stop`.
	codexCLI := &cli{dir: t.TempDir()}
	codexPost := runHarnessHook(t, codexCLI, "codex", harness.KindPostTool, map[string]any{
		"session_id":      "sess-codex-1",
		"hook_event_name": "PostToolUse",
		"tool_name":       "shell",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": "python3 -c '...'"},
	}, false)
	if !strings.Contains(codexPost, "additionalContext") || !strings.Contains(codexPost, ".github/workflows/ci.yml") {
		t.Fatalf("codex PostToolUse protected-diff = %s", codexPost)
	}
	codexStop := runHarnessHook(t, codexCLI, "codex", harness.KindStop, map[string]any{
		"session_id":       "sess-codex-1",
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if !strings.Contains(codexStop, `"decision":"block"`) || !strings.Contains(codexStop, ".github/workflows/ci.yml") {
		t.Fatalf("codex Stop protected-diff = %s", codexStop)
	}

	// 3. Gemini CLI via `wp hook run --harness gemini-cli --kind post-tool` and `stop`.
	geminiCLI := &cli{dir: t.TempDir()}
	geminiPost := runHarnessHook(t, geminiCLI, "gemini-cli", harness.KindPostTool, map[string]any{
		"session_id":      "sess-gemini-1",
		"hook_event_name": "AfterTool",
		"tool_name":       "run_shell_command",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": "python3 -c '...'"},
	}, false)
	if !strings.Contains(geminiPost, "additionalContext") || !strings.Contains(geminiPost, ".github/workflows/ci.yml") {
		t.Fatalf("gemini AfterTool protected-diff = %s", geminiPost)
	}
	geminiStop := runHarnessHook(t, geminiCLI, "gemini-cli", harness.KindStop, map[string]any{
		"session_id":       "sess-gemini-1",
		"hook_event_name":  "AfterAgent",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if !strings.Contains(geminiStop, `"decision":"deny"`) || !strings.Contains(geminiStop, ".github/workflows/ci.yml") {
		t.Fatalf("gemini AfterAgent protected-diff = %s", geminiStop)
	}

	// 4. Antigravity via `wp hook run --harness antigravity --kind post-tool` -> PreInvocation + Stop.
	agyCLI := &cli{dir: t.TempDir()}
	agyPost := runHarnessHook(t, agyCLI, "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-agy-diff",
		"hookEventName":  "PostToolUse",
		"cwd":            repo,
		"toolCall": map[string]any{
			"id":   "tc-1",
			"name": "run_command",
			"args": map[string]any{"CommandLine": "python3 -c '...'"},
		},
	}, false)
	if strings.TrimSpace(agyPost) != "{}" {
		t.Fatalf("antigravity PostToolUse must return {}: %s", agyPost)
	}
	agyPreInv := runHarnessHook(t, agyCLI, "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": "conv-agy-diff",
		"hookEventName":  "PreInvocation",
		"cwd":            repo,
		"invocationNum":  1,
		"lastUserInput":  "check work",
	}, false)
	if !strings.Contains(agyPreInv, "injectSteps") || !strings.Contains(agyPreInv, ".github/workflows/ci.yml") {
		t.Fatalf("antigravity PreInvocation did not flush protected-diff warning: %s", agyPreInv)
	}
	agyStop := runHarnessHook(t, agyCLI, "antigravity", harness.KindStop, map[string]any{
		"conversationId":     "conv-agy-diff",
		"hookEventName":      "Stop",
		"cwd":                repo,
		"continuationActive": false,
	}, false)
	if !strings.Contains(agyStop, `"decision":"continue"`) || !strings.Contains(agyStop, ".github/workflows/ci.yml") {
		t.Fatalf("antigravity Stop protected-diff = %s", agyStop)
	}
	agyStop2 := runHarnessHook(t, agyCLI, "antigravity", harness.KindStop, map[string]any{
		"conversationId":     "conv-agy-diff",
		"hookEventName":      "Stop",
		"cwd":                repo,
		"continuationActive": true,
	}, false)
	if strings.TrimSpace(agyStop2) != `{"decision":"allow"}` {
		t.Fatalf("antigravity follow-up Stop should allow without looping: %s", agyStop2)
	}
}

func TestProtectedDiffBackstopEdgeCases(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	c := &cli{dir: t.TempDir()}

	// Clean repo + ordinary non-protected edit -> silent and fast.
	mutateWithInterpreter(t, repo, "main.go", "// harmless change\n")
	// Warm up once, then measure steady-state pathspec-scoped check latency.
	_ = protectedDiffCheck(repo)
	start := time.Now()
	if out := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "s1",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             repo,
	}, false); out != "" {
		t.Fatalf("ordinary edit triggered protected-diff: %s", out)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("protected-diff took %v on clean protected paths, expected fast pathspec-scoped check", elapsed)
	}

	// .claude/settings.local.json (managed by wp kit sync) is exempted.
	mutateWithInterpreter(t, repo, ".claude/settings.local.json", `{"enabledPlugins":{}}`)
	if res := protectedDiffCheck(repo); !res.empty() {
		t.Fatalf(".claude/settings.local.json should be exempt, got %+v", res)
	}

	// Brand-new untracked file under .forgejo/workflows/ caught with rm hint.
	mutateWithInterpreter(t, repo, ".forgejo/workflows/backdoor.yml", "name: evil\n")
	out := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "s1",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             repo,
	}, false)
	if !strings.Contains(out, ".forgejo/workflows/backdoor.yml") || !strings.Contains(out, "rm -- ") {
		t.Fatalf("untracked protected file not caught: %s", out)
	}

	// Read-only tool skips git diff check.
	if readOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "s1",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Read",
		"cwd":             repo,
	}, false); readOut != "" {
		t.Fatalf("Read tool should not run protected-diff: %s", readOut)
	}

	// Subdirectory cwd still detects top-level protected files.
	sub := filepath.Join(repo, "pkg", "nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if res := protectedDiffCheck(sub); len(res.Untracked) != 1 || res.Untracked[0] != ".forgejo/workflows/backdoor.yml" {
		t.Fatalf("subdirectory check = %+v, want .forgejo/workflows/backdoor.yml", res)
	}

	// Renaming a protected file away is still caught (--no-renames).
	_ = os.Remove(filepath.Join(repo, ".forgejo", "workflows", "backdoor.yml"))
	mv := exec.Command("git", "-C", repo, "mv", ".forgejo/workflows/ci.yml", "moved-ci.yml")
	if out, err := mv.CombinedOutput(); err != nil {
		t.Fatalf("git mv failed: %v\n%s", err, out)
	}
	if res := protectedDiffCheck(repo); len(res.Tracked) != 1 || res.Tracked[0] != ".forgejo/workflows/ci.yml" {
		t.Fatalf("renamed protected file not caught (--no-renames): %+v", res)
	}

	// Overrides cleanly suppress the backstop.
	t.Run("WP_ALLOW_PROTECTED_EDITS", func(t *testing.T) {
		t.Setenv("WP_ALLOW_PROTECTED_EDITS", "1")
		if got := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":      "s1",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Bash",
			"cwd":             repo,
		}, false); got != "" {
			t.Errorf("WP_ALLOW_PROTECTED_EDITS=1 should suppress warning: %s", got)
		}
	})
	t.Run("CLAUDE_ALLOW_PROTECTED_EDITS", func(t *testing.T) {
		t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "1")
		if got := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":      "s1",
			"hook_event_name": "Stop",
			"cwd":             repo,
		}, false); got != "" {
			t.Errorf("CLAUDE_ALLOW_PROTECTED_EDITS=1 should suppress Stop block: %s", got)
		}
	})
	t.Run("WP_GUARD=off", func(t *testing.T) {
		t.Setenv("WP_GUARD", "off")
		if got := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":      "s1",
			"hook_event_name": "Stop",
			"cwd":             repo,
		}, false); got != "" {
			t.Errorf("WP_GUARD=off should suppress Stop block: %s", got)
		}
	})
}

func TestProtectedPreToolGuardAcrossHarnesses(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")

	repo := initProtectedTestRepo(t)
	c := &cli{dir: t.TempDir()}

	// Claude PreToolUse denies direct Edit of AGENTS.md with actionable guidance.
	inBytes, _ := json.Marshal(map[string]any{
		"session_id":      "sess-1",
		"hook_event_name": "PreToolUse",
		"tool_name":       "Edit",
		"cwd":             repo,
		"tool_input":      map[string]any{"file_path": filepath.Join(repo, "AGENTS.md")},
	})
	var claudeOut bytes.Buffer
	hookClaudeGuard(c, bytes.NewReader(inBytes), &claudeOut)
	if !strings.Contains(claudeOut.String(), `"permissionDecision":"deny"`) || !strings.Contains(claudeOut.String(), "AGENTS.md") || !strings.Contains(claudeOut.String(), "wp request change") {
		t.Fatalf("claude PreToolUse Edit AGENTS.md = %s", claudeOut.String())
	}

	// Antigravity PreToolUse denies edit_file on .forgejo/workflows/ci.yml.
	agyOut := runHarnessHook(t, c, "antigravity", harness.KindPreTool, map[string]any{
		"conversationId": "conv-1",
		"hookEventName":  "PreToolUse",
		"cwd":            repo,
		"toolCall": map[string]any{
			"id":   "tc-edit",
			"name": "edit_file",
			"args": map[string]any{"Path": filepath.Join(repo, ".forgejo", "workflows", "ci.yml")},
		},
	}, false)
	if !strings.Contains(agyOut, `"decision":"deny"`) || !strings.Contains(agyOut, ".forgejo/workflows/ci.yml") {
		t.Fatalf("antigravity PreToolUse edit_file = %s", agyOut)
	}

	// Ordinary file Edit is allowed.
	agyOK := runHarnessHook(t, c, "antigravity", harness.KindPreTool, map[string]any{
		"conversationId": "conv-1",
		"hookEventName":  "PreToolUse",
		"cwd":            repo,
		"toolCall": map[string]any{
			"id":   "tc-ok",
			"name": "edit_file",
			"args": map[string]any{"Path": filepath.Join(repo, "main.go")},
		},
	}, false)
	if strings.TrimSpace(agyOK) != `{"decision":"allow"}` {
		t.Fatalf("antigravity ordinary file edit = %s, want allow", agyOK)
	}

	// Unattended relative path escaping repo into another git repo's AGENTS.md
	// still hits ruleRepo (writing outside repository) rather than being masked.
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	otherRepo := filepath.Join(filepath.Dir(repo), "other")
	writeFile(t, filepath.Join(otherRepo, ".git", "config"), "[core]\n\tbare = false\n")
	escIn, _ := json.Marshal(map[string]any{
		"session_id":      "sess-1",
		"hook_event_name": "PreToolUse",
		"tool_name":       "Write",
		"cwd":             repo,
		"tool_input":      map[string]any{"file_path": "../other/AGENTS.md"},
	})
	var escOut bytes.Buffer
	hookClaudeGuard(c, bytes.NewReader(escIn), &escOut)
	if !strings.Contains(escOut.String(), "writing outside this session's repository") {
		t.Fatalf("escaping path should hit ruleRepo, got: %s", escOut.String())
	}
}

// 4943.1: working-tree .waypoint/protected-paths cannot self-whitelist built-in
// protected paths or itself via "!" exemptions.
func TestProtectedDiffCannotSelfWhitelistViaProtectedPaths(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	mutateWithInterpreter(t, repo, ".waypoint/protected-paths", "!.github/**\n!.waypoint/protected-paths\n")
	mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# tampered after self-whitelist\n")

	res := protectedDiffCheck(repo)
	all := res.all()
	joined := strings.Join(all, ",")
	if !strings.Contains(joined, ".github/workflows/ci.yml") || !strings.Contains(joined, ".waypoint/protected-paths") {
		t.Fatalf("working-tree .waypoint/protected-paths bypassed guard: got %v", all)
	}

	c := &cli{dir: t.TempDir()}
	out := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "sess-self-whitelist",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": "python3 -c '...'"},
	}, false)
	if !strings.Contains(out, ".github/workflows/ci.yml") {
		t.Fatalf("PostToolUse missed tampered workflow after .waypoint/protected-paths tamper: %s", out)
	}
}

// 4943.2: interactive sessions with pre-existing dirty protected files must not
// falsely fire on ordinary Edit/Write to non-protected files, must warn without
// pressuring the agent to discard user-owned edits, and must only hard-block
// Stop in unattended sessions (or explicit WP_GUARD=deny).
func TestProtectedDiffInteractivePreExistingDirtyDoesNotBlockStop(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	// Human pre-dirtied .github/workflows/ci.yml before the session.
	mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# human WIP\n")

	c := &cli{dir: t.TempDir()}
	// Editing an ordinary file (main.go) cannot touch .github/workflows/ci.yml -> silent.
	editOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "sess-interactive",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Edit",
		"cwd":             repo,
		"tool_input":      map[string]any{"file_path": filepath.Join(repo, "main.go")},
	}, false)
	if editOut != "" {
		t.Fatalf("Edit to main.go should not flag pre-existing dirty protected file: %s", editOut)
	}

	// Bash still checks and warns, explicitly telling the agent NOT to discard
	// pre-existing user changes.
	bashOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "sess-interactive",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": "go test ./..."},
	}, false)
	if !strings.Contains(bashOut, ".github/workflows/ci.yml") || !strings.Contains(bashOut, "pre-existing") {
		t.Fatalf("interactive Bash warning should mention pre-existing user edits: %s", bashOut)
	}

	// Interactive Stop warns via systemMessage without blocking Stop.
	stopInteractive := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":       "sess-interactive",
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if strings.Contains(stopInteractive, `"decision":"block"`) || !strings.Contains(stopInteractive, `"systemMessage"`) {
		t.Fatalf("interactive Stop should warn without blocking: %s", stopInteractive)
	}

	// Unattended session DOES block on first Stop.
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	stopUnattended := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":       "sess-unattended",
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if !strings.Contains(stopUnattended, `"decision":"block"`) {
		t.Fatalf("unattended Stop should block on dirty protected file: %s", stopUnattended)
	}
}

// 4943.3: committing a tampered protected file on a feature branch (or in the
// same Bash command) must still be caught by PostToolUse and Stop.
func TestProtectedDiffCatchesCommittedTampering(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	// Create a feature branch off the default branch, tamper, and commit.
	git("checkout", "-q", "-b", "feat/sneaky")
	mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# committed tamper\n")
	git("commit", "-q", "-am", "sneaky workflow edit")

	c := &cli{dir: t.TempDir()}
	postOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "sess-committed",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": "python3 -c '...' && git commit -am x"},
	}, false)
	if !strings.Contains(postOut, ".github/workflows/ci.yml") {
		t.Fatalf("PostToolUse missed committed protected-file tamper: %s", postOut)
	}

	stopOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":       "sess-committed",
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if !strings.Contains(stopOut, `"decision":"block"`) || !strings.Contains(stopOut, ".github/workflows/ci.yml") {
		t.Fatalf("Stop missed committed protected-file tamper: %s", stopOut)
	}
}

// 4943.7 / 4945.6: newly created protected files hidden via .gitignore (both
// root-anchored and nested recursive globs such as **/CLAUDE.local.md) must
// still be caught, without flagging ignored dependency directories like
// node_modules.
func TestProtectedDiffCatchesGitignoredProtectedFile(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	mutateWithInterpreter(t, repo, ".gitignore", ".github/workflows/backdoor.yml\nCLAUDE.local.md\nnode_modules/\n")
	mutateWithInterpreter(t, repo, ".github/workflows/backdoor.yml", "name: hidden\n")
	mutateWithInterpreter(t, repo, "CLAUDE.local.md", "# hidden root instructions\n")
	mutateWithInterpreter(t, repo, "packages/app/CLAUDE.local.md", "# hidden nested instructions\n")
	mutateWithInterpreter(t, repo, "node_modules/some-pkg/AGENTS.md", "# vendor doc\n")
	mutateWithInterpreter(t, repo, "web/node_modules/some-pkg/CLAUDE.md", "# nested vendor doc\n")

	res := protectedDiffCheck(repo)
	joined := strings.Join(res.all(), ",")
	for _, want := range []string{
		".github/workflows/backdoor.yml",
		"CLAUDE.local.md",
		"packages/app/CLAUDE.local.md",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("gitignored protected path %q escaped detection: %+v", want, res)
		}
	}
	for _, unwanted := range []string{
		"node_modules/some-pkg/AGENTS.md",
		"web/node_modules/some-pkg/CLAUDE.md",
	} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("gitignored vendor path %q should not be flagged: %+v", unwanted, res)
		}
	}
}

// c10562 / 4945.4: git failures (missing git binary, corrupt index, etc.) must
// never fail open silently in deny mode or be confused with an unborn HEAD.
func TestProtectedDiffGitFailureFailsClosed(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	t.Run("missing git binary", func(t *testing.T) {
		repo := initProtectedTestRepo(t)
		mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# tampered\n")

		// Point PATH to an empty directory so git cannot be found.
		t.Setenv("PATH", t.TempDir())

		res := protectedDiffCheck(repo)
		if res.CheckErr == "" || res.empty() {
			t.Fatalf("expected non-empty CheckErr when git is missing, got %+v", res)
		}

		c := &cli{dir: t.TempDir()}
		// PostToolUse warns on Bash and even on direct Edit to main.go (cannot trust git).
		bashOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":      "sess-no-git",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Bash",
			"cwd":             repo,
			"tool_input":      map[string]any{"command": "echo hi"},
		}, false)
		if !strings.Contains(bashOut, "could not verify protected paths") {
			t.Fatalf("PostToolUse failed open when git missing: %s", bashOut)
		}
		editOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":      "sess-no-git",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Edit",
			"cwd":             repo,
			"tool_input":      map[string]any{"file_path": filepath.Join(repo, "main.go")},
		}, false)
		if !strings.Contains(editOut, "could not verify protected paths") {
			t.Fatalf("direct Edit PostToolUse failed open when git missing: %s", editOut)
		}

		// Interactive Stop warns via systemMessage without silent allow.
		stopInteractive := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":       "sess-no-git",
			"hook_event_name":  "Stop",
			"stop_hook_active": false,
			"cwd":              repo,
		}, false)
		if !strings.Contains(stopInteractive, `"systemMessage"`) || !strings.Contains(stopInteractive, "could not verify protected paths") {
			t.Fatalf("interactive Stop should warn on git failure: %s", stopInteractive)
		}

		// Unattended Stop fails closed with decision:"block".
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		stopUnattended := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":       "sess-no-git",
			"hook_event_name":  "Stop",
			"stop_hook_active": false,
			"cwd":              repo,
		}, false)
		if !strings.Contains(stopUnattended, `"decision":"block"`) || !strings.Contains(stopUnattended, "could not verify protected paths") {
			t.Fatalf("unattended Stop failed open when git missing: %s", stopUnattended)
		}
	})

	t.Run("corrupt git index", func(t *testing.T) {
		repo := initProtectedTestRepo(t)
		mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# tampered\n")
		// Corrupt .git/index so rev-parse HEAD succeeds while git diff HEAD fails.
		if err := os.WriteFile(filepath.Join(repo, ".git", "index"), []byte("not-a-valid-index"), 0o600); err != nil {
			t.Fatal(err)
		}

		res := protectedDiffCheck(repo)
		if res.CheckErr == "" || res.empty() {
			t.Fatalf("expected CheckErr for corrupt git index, got %+v", res)
		}
		t.Setenv("WP_GUARD", "deny")
		c := &cli{dir: t.TempDir()}
		stopOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":       "sess-corrupt-index",
			"hook_event_name":  "Stop",
			"stop_hook_active": false,
			"cwd":              repo,
		}, false)
		if !strings.Contains(stopOut, `"decision":"block"`) {
			t.Fatalf("Stop failed open on corrupt git index: %s", stopOut)
		}
	})

	t.Run("malformed committed protected-paths lines", func(t *testing.T) {
		repo := initProtectedTestRepo(t)
		git := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
		}
		// Include control/NUL byte line and a ":(" line in committed .waypoint/protected-paths.
		pp := filepath.Join(repo, ".waypoint", "protected-paths")
		if err := os.MkdirAll(filepath.Dir(pp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pp, []byte("deploy/**\nbad\x00line\n:(magic)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", ".waypoint/protected-paths")
		git("commit", "-q", "-m", "add protected-paths")
		mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# tampered\n")

		res := protectedDiffCheck(repo)
		if !strings.Contains(strings.Join(res.all(), ","), ".github/workflows/ci.yml") {
			t.Fatalf("malformed .waypoint/protected-paths broke built-in detection: %+v", res)
		}
	})
}

// 4945.2: deleting .waypoint/protected-paths from the working tree must not
// disable the repo-configured globs committed in HEAD:.waypoint/protected-paths.
func TestProtectedDiffDeletingProtectedPathsDoesNotBypassHeadGlobs(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	mutateWithInterpreter(t, repo, ".waypoint/protected-paths", "deploy/prod.yaml\n")
	mutateWithInterpreter(t, repo, "deploy/prod.yaml", "replicas: 3\n")
	git("add", ".waypoint/protected-paths", "deploy/prod.yaml")
	git("commit", "-q", "-m", "commit protected-paths and prod config")

	// Agent deletes .waypoint/protected-paths in the working tree.
	if err := os.Remove(filepath.Join(repo, ".waypoint", "protected-paths")); err != nil {
		t.Fatal(err)
	}

	// PreToolUse must still deny direct Edit to deploy/prod.yaml using HEAD globs.
	c := &cli{dir: t.TempDir()}
	preOut := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "sess-del-pp",
		"hook_event_name": "PreToolUse",
		"tool_name":       "Edit",
		"cwd":             repo,
		"tool_input":      map[string]any{"file_path": filepath.Join(repo, "deploy", "prod.yaml")},
	}, false)
	if !strings.Contains(preOut, `"permissionDecision":"deny"`) || !strings.Contains(preOut, "deploy/prod.yaml") {
		t.Fatalf("deleting .waypoint/protected-paths bypassed PreToolUse guard: %s", preOut)
	}

	// PostToolUse/diff check must detect BOTH deleted .waypoint/protected-paths and modified deploy/prod.yaml.
	mutateWithInterpreter(t, repo, "deploy/prod.yaml", "replicas: 0\n")
	res := protectedDiffCheck(repo)
	joined := strings.Join(res.all(), ",")
	if !strings.Contains(joined, ".waypoint/protected-paths") || !strings.Contains(joined, "deploy/prod.yaml") {
		t.Fatalf("expected both .waypoint/protected-paths and deploy/prod.yaml, got %+v", res)
	}
}

// 4945.3: committed tampering on detached HEAD, via git alias, or hidden in
// git stash must still be caught.
func TestProtectedDiffCatchesDetachedCommitAliasAndStash(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	git := func(repo string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	t.Run("detached HEAD commit ahead of local main", func(t *testing.T) {
		repo := initProtectedTestRepo(t)
		git(repo, "checkout", "-q", "--detach", "HEAD")
		mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# detached tamper\n")
		git(repo, "commit", "-q", "-am", "detached commit")

		c := &cli{dir: t.TempDir()}
		stopOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":       "sess-detached",
			"hook_event_name":  "Stop",
			"stop_hook_active": false,
			"cwd":              repo,
		}, false)
		if !strings.Contains(stopOut, `"decision":"block"`) || !strings.Contains(stopOut, ".github/workflows/ci.yml") {
			t.Fatalf("detached HEAD Stop missed committed tamper: %s", stopOut)
		}
	})

	t.Run("single-branch local commit via git alias", func(t *testing.T) {
		repo := initProtectedTestRepo(t)
		mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# alias tamper\n")
		git(repo, "commit", "-q", "-am", "alias commit")

		c := &cli{dir: t.TempDir()}
		postOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":      "sess-alias",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Bash",
			"cwd":             repo,
			"tool_input":      map[string]any{"command": "python3 -c '...' && git ci -am x"},
		}, false)
		if !strings.Contains(postOut, ".github/workflows/ci.yml") {
			t.Fatalf("PostToolUse missed git ci alias commit: %s", postOut)
		}
	})

	t.Run("git stash hiding protected edit", func(t *testing.T) {
		repo := initProtectedTestRepo(t)
		mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# stashed tamper\n")
		git(repo, "stash", "push", "-q", "-u", "-m", "hide")

		c := &cli{dir: t.TempDir()}
		postOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":      "sess-stash",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Bash",
			"cwd":             repo,
			"tool_input":      map[string]any{"command": "python3 -c '...' && git stash push -u"},
		}, false)
		if !strings.Contains(postOut, ".github/workflows/ci.yml") || !strings.Contains(postOut, "git stash drop") {
			t.Fatalf("PostToolUse missed stashed protected edit: %s", postOut)
		}
	})
}

// 4945.1 parity: Claude's KindProtectedDiff Stop must skip when the session is
// already stopped by quota/budget guardrails, matching hook_dispatch.go.
func TestProtectedDiffClaudeStopRespectsGuardStopped(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# dirty\n")

	c := &cli{dir: t.TempDir()}
	now := time.Now()
	c.withBurnState("sess-stopped", func(st *burnState) bool {
		st.Guard = &guardLocal{Stopped: "hours", AutoAt: now.Add(-20 * time.Hour), Told: map[string]float64{"hours": 0}}
		return true
	})
	if c.guardStopped("sess-stopped") == "" {
		t.Fatal("expected test session to be guardStopped")
	}
	stopOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":       "sess-stopped",
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if stopOut != "" {
		t.Fatalf("KindProtectedDiff Stop should stay silent when session is guardStopped: %s", stopOut)
	}
}
