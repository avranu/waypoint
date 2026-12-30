//go:build !windows

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Both spellings of a doctor are one tool, so a guess at either costs no
// error (WP-797), and a doctor added under any command joins by itself.
func TestDoctorBothWays(t *testing.T) {
	oldCLIs, oldClaude, oldAgy, oldHarness, oldSvc := detectCLIsFn, claudeInstalled, antigravityInstalled, harnessInstalledFn, runnerServiceFn
	detectCLIsFn = func(context.Context) []runnerCLI { return nil }
	claudeInstalled = func() bool { return false }
	antigravityInstalled = func() bool { return false }
	harnessInstalledFn = func(harness.Adapter) bool { return false }
	runnerServiceFn = func() (bool, bool, string) { return false, false, "" }
	t.Cleanup(func() {
		detectCLIsFn, claudeInstalled, antigravityInstalled, harnessInstalledFn, runnerServiceFn = oldCLIs, oldClaude, oldAgy, oldHarness, oldSvc
	})
	e := newEnv(t)
	e.login()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	linkCommands()

	found := 0
	for _, top := range commands {
		if top.sub("doctor") == nil {
			continue
		}
		found++
		t.Run(top.name, func(t *testing.T) {
			if doctorCmd.sub(top.name) == nil {
				t.Fatalf("no wp doctor %s", top.name)
			}
			if top.name == "sandbox" && runtime.GOOS != "linux" {
				t.Skip("the sandbox helper runs on Linux only")
			}
			a, codeA := e.run("doctor", top.name)
			b, codeB := e.run(top.name, "doctor")
			if a != b || codeA != codeB {
				t.Errorf("wp doctor %s (exit %d):\n%s\nwp %s doctor (exit %d):\n%s", top.name, codeA, a, top.name, codeB, b)
			}
		})
	}
	if found < 4 {
		t.Errorf("found only %d doctors", found)
	}

	first, codeFirst := e.run("doctor", "--json", "ci")
	last, codeLast := e.run("ci", "doctor", "--json")
	if first != last || codeFirst != codeLast {
		t.Errorf("wp doctor --json ci (exit %d):\n%s\nwp ci doctor --json (exit %d):\n%s", codeFirst, first, codeLast, last)
	}

	out, code := e.run("doctor", "bogus")
	if code != 2 || !strings.Contains(out, `no doctor tool "bogus"`) || !strings.Contains(out, "wp doctor ci") {
		t.Errorf("wp doctor bogus: exit %d\n%s", code, out)
	}
	if help := e.wp("doctor", "ci", "-h"); !strings.Contains(help, "The same as wp ci doctor") || !strings.Contains(help, "wp doctor ci --repo") {
		t.Errorf("wp doctor ci -h:\n%s", help)
	}
}

func TestSetupDoctor(t *testing.T) {
	oldCLIs, oldClaude, oldAgy, oldHarness := detectCLIsFn, claudeInstalled, antigravityInstalled, harnessInstalledFn
	detectCLIsFn = func(context.Context) []runnerCLI {
		return []runnerCLI{{Name: "claude", SignedIn: boolp(true)}, {Name: "codex", SignedIn: boolp(false)}, {Name: "cursor", Detail: probeUnfinished}}
	}
	claudeInstalled = func() bool { return false }
	antigravityInstalled = func() bool { return false }
	harnessInstalledFn = func(harness.Adapter) bool { return false }
	t.Cleanup(func() {
		detectCLIsFn, claudeInstalled, antigravityInstalled, harnessInstalledFn = oldCLIs, oldClaude, oldAgy, oldHarness
	})
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	t.Run("signed in", func(t *testing.T) {
		e := newEnv(t)
		e.login()
		out := e.wp("doctor")
		for _, want := range []string{"sign-in", "Claude Code", "Codex is signed out: codex login", "Cursor: the sign-in check didn't finish", "not in a git repo", "none on this machine", "More: wp doctor ci"} {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in\n%s", want, out)
			}
		}
		if strings.Contains(e.wp("doctor", "setup"), "More:") {
			t.Error("wp doctor setup names the other tools; only bare wp doctor should")
		}
		if js := e.wp("doctor", "--json"); strings.Contains(js, "More:") || !strings.Contains(js, `"state"`) {
			t.Errorf("--json:\n%s", js)
		}
	})

	t.Run("token open to others", func(t *testing.T) {
		e := newEnv(t)
		if err := os.WriteFile(filepath.Join(e.dir, "config.json"), []byte(`{"token":"wpt_x"}`), 0o644); err != nil { // #nosec G306 -- the case under test
			t.Fatal(err)
		}
		out, _ := e.run("doctor", "setup")
		if !strings.Contains(out, "others can read it: chmod 600") {
			t.Errorf("no permission warning in\n%s", out)
		}
	})

	t.Run("refused token", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("WAYPOINT_TOKEN", "wpt_not_a_token")
		out, code := e.run("doctor", "setup")
		if code != 1 || !strings.Contains(out, "refuses this token: wp auth login") {
			t.Errorf("exit %d\n%s", code, out)
		}
	})

	t.Run("server stalls", func(t *testing.T) {
		old := doctorCallTimeout
		doctorCallTimeout = 200 * time.Millisecond
		t.Cleanup(func() { doctorCallTimeout = old })
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				_, _ = w.Write([]byte(`{"version":"v1.0.0"}`))
				return
			}
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "wpt_x")
		start := time.Now()
		e := &env{t: t}
		out, code := e.run("doctor", "setup")
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("took %v", took)
		}
		if code != 0 || !strings.Contains(out, "warn  sign-in") {
			t.Errorf("exit %d\n%s", code, out)
		}
	})

	t.Run("no server", func(t *testing.T) {
		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Setenv("WAYPOINT_SERVER", "")
		e := &env{t: t}
		out, code := e.run("config", "doctor")
		if code != 1 || !strings.Contains(out, "none set: wp setup") {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
}

func TestCheckVersion(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	for _, tc := range []struct{ wp, server, state, want string }{
		{"v0.9.0", "v0.9.0", checkOK, "the same as the server"},
		{"v0.9.0", "v0.10.0", checkWarn, "the server runs v0.10.0: wp upgrade"},
		{"v0.10.0", "v0.9.0", checkInfo, "newer than the server's v0.9.0"},
		{"dev", "v0.9.0", checkInfo, "a development build"},
		{"v0.9.0", "", checkInfo, "doesn't say its version"},
	} {
		version = tc.wp
		var got []doctorCheck
		checkVersion(func(state, name, format string, a ...any) {
			got = append(got, doctorCheck{state, name, fmt.Sprintf(format, a...)})
		}, tc.server)
		if len(got) != 1 || got[0].State != tc.state || !strings.Contains(got[0].Detail, tc.want) {
			t.Errorf("wp %s, server %q: %+v", tc.wp, tc.server, got)
		}
	}
}

func TestDoctorCrossHarnessHookDrift(t *testing.T) {
	oldCLIs, oldClaude, oldAgy, oldHarness, oldSvc := detectCLIsFn, claudeInstalled, antigravityInstalled, harnessInstalledFn, runnerServiceFn
	detectCLIsFn = func(context.Context) []runnerCLI { return nil }
	claudeInstalled = func() bool { return true }
	antigravityInstalled = func() bool { return true }
	harnessInstalledFn = func(harness.Adapter) bool { return true }
	runnerServiceFn = func() (bool, bool, string) { return false, false, "" }
	t.Cleanup(func() {
		detectCLIsFn, claudeInstalled, antigravityInstalled, harnessInstalledFn, runnerServiceFn = oldCLIs, oldClaude, oldAgy, oldHarness, oldSvc
	})

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("WP_CLAUDE_SETTINGS", filepath.Join(home, ".claude", "settings.json"))
	t.Setenv("WP_ANTIGRAVITY_HOOKS", filepath.Join(home, ".gemini", "config", "hooks.json"))
	t.Setenv("WP_GEMINI_SETTINGS", filepath.Join(home, ".gemini", "settings.json"))
	t.Setenv("WP_CODEX_HOOKS", filepath.Join(home, ".codex", "hooks.json"))
	t.Setenv("WP_OPENCODE_PLUGIN", filepath.Join(home, ".config", "opencode", "plugins", "waypoint", "index.js"))
	swapHookExe(t, "/opt/wp/bin/wp")

	repo := initProtectedTestRepo(t)
	t.Chdir(repo)

	e := newEnv(t)
	e.login()

	// 1. Missing hooks across all harnesses -> doctor warns on each.
	out := e.wp("doctor", "setup")
	for _, want := range []string{
		"warn  hooks",
		"warn  antigravity hooks",
		"warn  gemini-cli hooks",
		"warn  codex hooks",
		"warn  opencode hooks",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in doctor output:\n%s", want, out)
		}
	}

	// 2. Seed drifted legacy protect_files.py hooks in every harness config + repo.
	writeJSONFile := func(p, body string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSONFile(filepath.Join(home, ".claude", "settings.json"),
		`{"hooks":{"PreToolUse":[{"matcher":"Edit|Write|Bash","hooks":[{"type":"command","command":"python3 ~/.claude/hooks/protect_files.py"},{"type":"command","command":"my-custom-hook"}]}]}}`)
	writeJSONFile(filepath.Join(home, ".claude", "hooks", "protect_files.py"), "#!/usr/bin/env python3\n")
	writeJSONFile(filepath.Join(home, ".gemini", "config", "hooks.json"),
		`{"legacy":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"python3 /home/u/.claude/hooks/protect_files.py"}]}]},"user":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"pre_tool_guard.py"}]}]}}`)
	writeJSONFile(filepath.Join(home, ".gemini", "settings.json"),
		`{"hooks":{"BeforeTool":[{"hooks":[{"type":"command","command":"python3 .claude/hooks/protect_files.py"}]}]}}`)
	writeJSONFile(filepath.Join(home, ".codex", "hooks.json"),
		`{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"python3 .claude/hooks/protect_files.py"}]}]}}`)
	writeJSONFile(filepath.Join(repo, ".claude", "hooks", "protect_files.py"), "#!/usr/bin/env python3\n")
	writeJSONFile(filepath.Join(repo, ".claude", "settings.json"),
		`{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"python3 .claude/hooks/protect_files.py"}]}]}}`)

	driftOut := e.wp("doctor", "setup")
	for _, want := range []string{
		"drifted legacy protect_files.py hook in " + filepath.Join(home, ".claude", "settings.json"),
		"warn  legacy hook",
		"drifted legacy protect_files.py hook in " + filepath.Join(home, ".gemini", "config", "hooks.json"),
		"drifted legacy protect_files.py hook in " + filepath.Join(home, ".gemini", "settings.json"),
		"drifted legacy protect_files.py hook in " + filepath.Join(home, ".codex", "hooks.json"),
		"retired " + filepath.Join(repo, ".claude", "hooks", "protect_files.py"),
		"drifted legacy protect_files.py hook registered in " + filepath.Join(repo, ".claude", "settings.json"),
	} {
		if !strings.Contains(driftOut, want) {
			t.Errorf("drift check missing %q in:\n%s", want, driftOut)
		}
	}

	// 3. Running `wp hook all` installs canonical `wp hook run` across all harnesses
	//    and strips legacy protect_files.py entries while keeping user hooks.
	e.wp("hook", "all")
	_ = os.Remove(filepath.Join(home, ".claude", "hooks", "protect_files.py"))
	_ = os.Remove(filepath.Join(repo, ".claude", "hooks", "protect_files.py"))
	_ = os.Remove(filepath.Join(repo, ".claude", "settings.json"))

	claudeSettings := readSettings(t, filepath.Join(home, ".claude", "settings.json"))
	if strings.Contains(claudeSettings, "protect_files.py") || !strings.Contains(claudeSettings, "hook run --harness claude --kind protected-diff") || !strings.Contains(claudeSettings, "my-custom-hook") {
		t.Fatalf("claude settings after wp hook all:\n%s", claudeSettings)
	}
	agyHooks := readSettings(t, filepath.Join(home, ".gemini", "config", "hooks.json"))
	if strings.Contains(agyHooks, "protect_files.py") || !strings.Contains(agyHooks, "hook run --harness antigravity") || !strings.Contains(agyHooks, "pre_tool_guard.py") {
		t.Fatalf("antigravity hooks after wp hook all:\n%s", agyHooks)
	}

	cleanOut := e.wp("doctor", "setup")
	for _, want := range []string{
		"ok    hooks",
		"ok    antigravity hooks",
		"ok    gemini-cli hooks",
		"ok    codex hooks",
		"ok    opencode hooks",
		"(wp hook run",
	} {
		if !strings.Contains(cleanOut, want) {
			t.Errorf("clean doctor missing %q in:\n%s", want, cleanOut)
		}
	}
	if strings.Contains(cleanOut, "protect_files.py") {
		t.Errorf("clean doctor still mentions protect_files.py:\n%s", cleanOut)
	}

	// 4. Uninstalling Claude hooks also strips legacy protect_files.py entries
	//    while preserving unrelated user hooks that mention protect_files.py
	//    (4945.8, 4945.9), so doctor does not report LegacyDrift after uninstall.
	claudePath := filepath.Join(home, ".claude", "settings.json")
	if err := os.WriteFile(claudePath, []byte(`{"hooks":{"PreToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"python3 ~/.claude/hooks/protect_files.py"},{"type":"command","command":"grep -n protect_files.py /tmp/hooks.log"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := installClaudeHooks(claudePath, hookInstallOpts{exe: "/usr/local/bin/wp", uninstall: true})
	if err != nil || !res.changed {
		t.Fatalf("claude uninstall = %+v (%v), want changed=true", res, err)
	}
	afterUninstall := readSettings(t, claudePath)
	if strings.Contains(afterUninstall, "python3 ~/.claude/hooks/protect_files.py") {
		t.Fatalf("legacy protect_files.py remained after claude uninstall:\n%s", afterUninstall)
	}
	if !strings.Contains(afterUninstall, "grep -n protect_files.py /tmp/hooks.log") {
		t.Fatalf("unrelated user hook was stripped by claude uninstall:\n%s", afterUninstall)
	}
	dryAfterUninstall, err := installClaudeHooks(claudePath, hookInstallOpts{exe: "/usr/local/bin/wp", keepNoPrompts: true, dryRun: true})
	if err != nil || dryAfterUninstall.legacyDrift {
		t.Fatalf("claude dry-run after uninstall should have legacyDrift=false: %+v (%v)", dryAfterUninstall, err)
	}

	// 5. WP-2795: doctor explicitly flags hooks pointing at a deleted temporary
	//    or worktree wp binary instead of quietly treating them as normal drift.
	deadTmp := "/home/claude/.t3/userdata/antigravity-tmp/ac0a3dfd6ddd/run-oM3fDX/mw-r6-repro-y8cu5bb8/wp"
	if err := os.WriteFile(claudePath, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"`+deadTmp+` hook claude-slash"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	agyPath := filepath.Join(home, ".gemini", "config", "hooks.json")
	if err := os.WriteFile(agyPath, []byte(`{"waypoint":{"enabled":true,"PreInvocation":[{"type":"command","command":"`+deadTmp+` hook run --harness antigravity --kind pre-invocation"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenOut := e.wp("doctor", "setup")
	for _, want := range []string{
		"broken hook binary (deleted temporary build " + deadTmp + ") in " + claudePath,
		"broken hook binary (deleted temporary build " + deadTmp + ") in " + agyPath,
	} {
		if !strings.Contains(brokenOut, want) {
			t.Errorf("broken-binary doctor missing %q in:\n%s", want, brokenOut)
		}
	}

	// 6. WP-2795: bare PATH-resolved "wp" hooks resolve via PATH instead of
	//    being misclassified as deleted temporary builds; relative "./wp" and
	//    Waypoint runner/work worktree binaries are caught accurately.
	oldLookPath := hookLookPath
	t.Cleanup(func() { hookLookPath = oldLookPath })

	if err := os.WriteFile(claudePath, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"wp hook claude-slash"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hookLookPath = func(file string) (string, error) { return "/usr/local/bin/wp", nil }
	if got := brokenHookBinary(claudePath, isOurClaudeHookCommand, "/opt/wp/bin/wp"); got != "" {
		t.Errorf("bare wp resolved on PATH falsely flagged: %q", got)
	}
	hookLookPath = func(file string) (string, error) { return "", exec.ErrNotFound }
	if got := brokenHookBinary(claudePath, isOurClaudeHookCommand, "/opt/wp/bin/wp"); !strings.Contains(got, "missing hook binary (wp not found on PATH)") {
		t.Errorf("missing bare wp = %q, want missing on PATH warning", got)
	}
	hookLookPath = func(file string) (string, error) { return "/tmp/repro/wp", nil }
	if got := brokenHookBinary(claudePath, isOurClaudeHookCommand, "/opt/wp/bin/wp"); !strings.Contains(got, "temporary/worktree hook binary (wp -> /tmp/repro/wp)") {
		t.Errorf("ephemeral bare wp = %q, want temporary/worktree warning", got)
	}

	runnerWorkExe := "/home/claude/.cache/waypoint/runner/work/job1-abc/wp"
	if err := os.WriteFile(claudePath, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"`+runnerWorkExe+` hook claude-slash"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := brokenHookBinary(claudePath, isOurClaudeHookCommand, "/opt/wp/bin/wp"); !strings.Contains(got, "deleted temporary build "+runnerWorkExe) {
		t.Errorf("runner worktree exe = %q, want deleted temporary build warning", got)
	}

	relDir := t.TempDir()
	t.Chdir(relDir)
	if err := os.WriteFile(filepath.Join(relDir, "wp"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudePath, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"./wp hook claude-slash"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := brokenHookBinary(claudePath, isOurClaudeHookCommand, "/opt/wp/bin/wp"); !strings.Contains(got, "temporary/worktree hook binary (./wp)") {
		t.Errorf("relative ./wp inside temp dir = %q, want temporary/worktree warning", got)
	}

	// Non-ephemeral symlink pointing into a temp directory must be flagged via
	// hookEvalSymlinks / filepath.EvalSymlinks, both via PATH and directly.
	symTarget := filepath.Join(t.TempDir(), "wp")
	if err := os.WriteFile(symTarget, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	realSymLink := filepath.Join(t.TempDir(), "wp-link")
	if err := os.Symlink(symTarget, realSymLink); err != nil {
		t.Fatal(err)
	}
	const nonEphemeralSym = "/opt/wp/bin/wp-link"
	oldEval := hookEvalSymlinks
	hookEvalSymlinks = func(p string) (string, error) {
		if p == nonEphemeralSym {
			return filepath.EvalSymlinks(realSymLink)
		}
		return filepath.EvalSymlinks(p)
	}
	t.Cleanup(func() { hookEvalSymlinks = oldEval })

	if err := os.WriteFile(claudePath, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"wp hook claude-slash"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hookLookPath = func(file string) (string, error) { return nonEphemeralSym, nil }
	if got := brokenHookBinary(claudePath, isOurClaudeHookCommand, "/opt/wp/bin/wp"); !strings.Contains(got, "temporary/worktree hook binary (wp -> "+nonEphemeralSym+")") {
		t.Errorf("bare wp resolving to symlinked temp binary = %q, want temporary/worktree warning", got)
	}
}
