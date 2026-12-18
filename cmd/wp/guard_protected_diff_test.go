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

// 5098.2 / 5098.7: the stateless working-tree backstop must never block
// unattended sessions on pre-existing branch commits (such as a PR deleting
// .claude/hooks/protect_files.py) or false-positive on pre-existing developer
// stashes; committed protected-file changes are enforced against the exact job
// base by the delivery boundary (WP-ADR138).
func TestProtectedDiffIgnoresPreExistingBranchCommitsAndStashes(t *testing.T) {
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
	// Pre-existing commit on a feature branch modifying a protected file.
	git("checkout", "-q", "-b", "feat/preexisting")
	mutateWithInterpreter(t, repo, ".github/workflows/ci.yml", "# pre-existing branch commit\n")
	git("commit", "-q", "-am", "pre-existing workflow commit")

	c := &cli{dir: t.TempDir()}
	stopOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":       "sess-branch-commit",
		"hook_event_name":  "Stop",
		"stop_hook_active": false,
		"cwd":              repo,
	}, false)
	if stopOut != "" {
		t.Fatalf("unattended Stop falsely blocked on clean tree with pre-existing branch commit: %s", stopOut)
	}

	// Pre-existing developer stash containing a protected file must not trigger
	// false positives on unrelated commands like `git stash list`.
	mutateWithInterpreter(t, repo, "AGENTS.md", "# developer wip\n")
	git("stash", "push", "-q", "-u", "-m", "developer wip")
	postOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
		"session_id":      "sess-stash-list",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": "git stash list"},
	}, false)
	if postOut != "" {
		t.Fatalf("PostToolUse falsely reported pre-existing stash on git stash list: %s", postOut)
	}
}

// 4943.7 / 5098.8: newly created protected files under anchored paths
// (.github/**, CLAUDE.local.md) are caught even when gitignored, staged
// force-added gitignored recursive files are caught via git diff HEAD, and
// ignored build/cache/vendor trees (dist/, coverage/, node_modules/) are
// skipped natively via --exclude-standard.
func TestProtectedDiffCatchesGitignoredProtectedFile(t *testing.T) {
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")
	t.Setenv("CLAUDE_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	mutateWithInterpreter(t, repo, ".gitignore", ".github/workflows/backdoor.yml\nCLAUDE.local.md\ndist/\ncoverage/\nnode_modules/\n")
	mutateWithInterpreter(t, repo, ".github/workflows/backdoor.yml", "name: hidden\n")
	mutateWithInterpreter(t, repo, "CLAUDE.local.md", "# hidden root instructions\n")
	mutateWithInterpreter(t, repo, "packages/app/CLAUDE.md", "# nested instructions\n")
	mutateWithInterpreter(t, repo, "dist/AGENTS.md", "# build artifact doc\n")
	mutateWithInterpreter(t, repo, "coverage/CLAUDE.md", "# coverage artifact doc\n")
	mutateWithInterpreter(t, repo, "node_modules/some-pkg/AGENTS.md", "# vendor doc\n")
	mutateWithInterpreter(t, repo, "web/node_modules/some-pkg/CLAUDE.md", "# nested vendor doc\n")

	res := protectedDiffCheck(repo)
	joined := strings.Join(res.all(), ",")
	for _, want := range []string{
		".github/workflows/backdoor.yml",
		"CLAUDE.local.md",
		"packages/app/CLAUDE.md",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("protected path %q escaped detection: %+v", want, res)
		}
	}
	for _, unwanted := range []string{
		"dist/AGENTS.md",
		"coverage/CLAUDE.md",
		"node_modules/some-pkg/AGENTS.md",
		"web/node_modules/some-pkg/CLAUDE.md",
	} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("gitignored build/vendor path %q should not be flagged: %+v", unwanted, res)
		}
	}

	// Force-staging a gitignored nested protected file is caught by git diff HEAD.
	mutateWithInterpreter(t, repo, "packages/app/CLAUDE.local.md", "# force-staged\n")
	cmd := exec.Command("git", "-C", repo, "add", "-f", "packages/app/CLAUDE.local.md")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add -f failed: %v\n%s", err, out)
	}
	resAfterAdd := protectedDiffCheck(repo)
	if !strings.Contains(strings.Join(resAfterAdd.Tracked, ","), "packages/app/CLAUDE.local.md") {
		t.Fatalf("force-staged gitignored protected path escaped git diff HEAD: %+v", resAfterAdd)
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

	t.Run("PreToolUse fails closed when git fails in real repo", func(t *testing.T) {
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
		git("commit", "-q", "-m", "add extra protected path")

		// Break PATH so git fails to run while editing an extra protected path.
		t.Setenv("PATH", t.TempDir())
		c := &cli{dir: t.TempDir()}
		preOut := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
			"session_id":      "sess-pre-git-err",
			"hook_event_name": "PreToolUse",
			"tool_name":       "Edit",
			"cwd":             repo,
			"tool_input":      map[string]any{"file_path": filepath.Join(repo, "deploy", "prod.yaml")},
		}, false)
		if !strings.Contains(preOut, `"permissionDecision":"deny"`) || !strings.Contains(preOut, "could not verify repo protected paths") {
			t.Fatalf("PreToolUse failed open when git was unavailable: %s", preOut)
		}
	})

	t.Run("non-English locale does not fail missing protected-paths", func(t *testing.T) {
		repo := initProtectedTestRepo(t)
		t.Setenv("LC_ALL", "de_DE.UTF-8")
		t.Setenv("LANG", "fr_FR.UTF-8")
		t.Setenv("LANGUAGE", "es:de:fr")
		t.Setenv("WAYPOINT_UNATTENDED", "1")

		res := protectedDiffCheck(repo)
		if !res.empty() {
			t.Fatalf("clean repo under non-English locale returned %+v, want empty", res)
		}
		c := &cli{dir: t.TempDir()}
		stopOut := runHarnessHook(t, c, "claude", harness.KindProtectedDiff, map[string]any{
			"session_id":       "sess-locale",
			"hook_event_name":  "Stop",
			"stop_hook_active": false,
			"cwd":              repo,
		}, false)
		if stopOut != "" {
			t.Fatalf("clean Stop under non-English locale emitted %s, want empty", stopOut)
		}
	})

	t.Run("stub .git directory without objects is not treated as git repo", func(t *testing.T) {
		stub := filepath.Join(t.TempDir(), "stub-repo")
		writeFile(t, filepath.Join(stub, ".git", "config"), "[core]\n\tbare = false\n")
		writeFile(t, filepath.Join(stub, ".git", "HEAD"), "ref: refs/heads/main\n")

		if got := findGitRoot(stub); got != "" {
			t.Fatalf("findGitRoot(%q) = %q, want empty for stub .git", stub, got)
		}
		if res := protectedDiffCheck(stub); !res.empty() {
			t.Fatalf("protectedDiffCheck(stub) = %+v, want empty", res)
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
