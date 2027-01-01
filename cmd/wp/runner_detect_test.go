//go:build !windows

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectCLIs(t *testing.T) {
	bin := t.TempDir()
	write := func(name, script string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil { // #nosec G306 -- a test script
			t.Fatal(err)
		}
	}
	write("claude", `case "$1" in --version) echo "2.1.296 (Claude Code)";; auth) echo '{"loggedIn":true,"authMethod":"claude.ai"}';; esac`)
	write("codex", `case "$1" in --version) echo "codex-cli 0.5.1";; login) echo "Not logged in"; exit 1;; esac`)
	write("opencode", `case "$1" in --version) echo "1.18.32";; auth) printf '\033[90m└  0 credentials\033[0m\n';; esac`)
	write("cursor-agent", `case "$1" in --version) echo "2026.10.01";; status) echo "Not logged in";; esac`)
	write("agy", `case "$1" in --version) echo "1.5.18";; --help) printf 'Options:\n  --disable-slash-commands        Disable slash command and skill expansion\n';; models) printf 'gemini-4-neon-high  Gemini 4 Neon (High)\nclaude-sonnet-5-5-medium  Claude Sonnet 5.5 (Medium)\n';; esac`)
	t.Setenv("PATH", bin)
	got := detectCLIs(context.Background())
	if len(got) != 5 {
		t.Fatalf("found %+v", got)
	}
	by := map[string]runnerCLI{}
	for _, c := range got {
		by[c.Name] = c
	}
	if c := by["claude"]; c.Version != "2.1.296" || c.SignedIn == nil || !*c.SignedIn || c.Detail != "claude.ai" {
		t.Errorf("claude = %+v", c)
	}
	if c := by["codex"]; c.Version != "0.5.1" || c.SignedIn == nil || *c.SignedIn {
		t.Errorf("codex = %+v", c)
	}
	if c := by["opencode"]; c.SignedIn != nil || !strings.Contains(c.Detail, "free models") {
		t.Errorf("opencode (no credentials is not signed out) = %+v", c)
	}
	if c := by["cursor"]; c.SignedIn == nil || *c.SignedIn {
		t.Errorf("cursor = %+v", c)
	}
	if c := by["antigravity"]; c.Version != "1.5.18" || c.SignedIn == nil || !*c.SignedIn || c.Detail != "2 models available" || !c.disableSlashKnown || !c.disableSlash {
		t.Errorf("antigravity = %+v (want disableSlash=true, disableSlashKnown=true)", c)
	}
	write("agy", `case "$1" in --version) echo "1.5.18";; --help) printf 'Note: --disable-slash-commands was removed in 2.0.\n --disable-slash-commands is deprecated and ignored\n--disable-slash-commands is no longer supported\n';; models) echo "Not authenticated"; exit 1;; esac`)
	for _, c := range detectCLIs(context.Background()) {
		if c.Name == "antigravity" {
			if c.SignedIn == nil || *c.SignedIn || c.Detail != "Not authenticated" {
				t.Errorf("antigravity signed out = %+v", c)
			}
			// Audit 7051.3 & 7523.4: prose mentions (mid-line or line-start) must NOT set disableSlash=true.
			if c.disableSlash {
				t.Errorf("antigravity prose mention in --help falsely enabled disableSlash: %+v", c)
			}
		}
	}
	// Audit 7523.4: --help written to stderr is still captured by cliProbe for
	// both antigravity and claude, and claude prose mentions do not falsely set
	// excludeDynamic.
	write("agy", `case "$1" in --version) echo "1.5.18";; --help) printf '  --disable-slash-commands  Disable slash commands\n' >&2;; models) echo "Not authenticated"; exit 1;; esac`)
	write("claude", `case "$1" in --version) echo "2.1.296 (Claude Code)";; --help) printf ' --exclude-dynamic-system-prompt-sections is deprecated and ignored\n';; auth) echo '{"loggedIn":true,"authMethod":"claude.ai"}';; esac`)
	for _, c := range detectCLIs(context.Background()) {
		if c.Name == "antigravity" && (!c.disableSlashKnown || !c.disableSlash) {
			t.Errorf("antigravity stderr --help did not set disableSlash: %+v", c)
		}
		if c.Name == "claude" && c.excludeDynamic {
			t.Errorf("claude prose mention in --help falsely enabled excludeDynamic: %+v", c)
		}
	}
	write("claude", `case "$1" in --version) echo "2.1.296 (Claude Code)";; --help) printf '  --exclude-dynamic-system-prompt-sections  Move dynamic sections\n' >&2;; auth) echo '{"loggedIn":true,"authMethod":"claude.ai"}';; esac`)
	for _, c := range detectCLIs(context.Background()) {
		if c.Name == "claude" && (!c.excludeDynamicKnown || !c.excludeDynamic) {
			t.Errorf("claude stderr --help did not set excludeDynamic: %+v", c)
		}
	}
	write("cursor-agent", `case "$1 $2 $3" in
"status --format json") echo '{"status":"authenticated","isAuthenticated":true,"userInfo":{"email":"robin@example.com"}}';;
"about --format json") echo '{"cliVersion":"2026.10.22","subscriptionTier":"Pro+"}';;
esac`)
	for _, c := range detectCLIs(context.Background()) {
		if c.Name == "cursor" && (c.SignedIn == nil || !*c.SignedIn || c.Detail != "Pro+ plan, robin@example.com") {
			t.Errorf("cursor signed in = %+v", c)
		}
	}
	write("cursor-agent", `echo '{"status":"unauthenticated","isAuthenticated":false,"message":"Not logged in"}'`)
	for _, c := range detectCLIs(context.Background()) {
		if c.Name == "cursor" && (c.SignedIn == nil || *c.SignedIn || c.Detail != "Not logged in") {
			t.Errorf("cursor signed out = %+v", c)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if got := detectCLIs(context.Background()); len(got) != 0 {
		t.Errorf("found %+v", got)
	}
}

func TestHelpListsFlag(t *testing.T) {
	const flag = "--disable-slash-commands"
	cases := []struct {
		name string
		help string
		want bool
	}{
		{"agy two-space column", "  --disable-slash-commands        Disable slash command and skill expansion\n", true},
		{"tab separator", "  --disable-slash-commands\tDisable slash commands\n", true},
		{"flag alone on line", "  --disable-slash-commands\n    \tDisable slash commands\n", true},
		{"short alias prefix", "  -s, --disable-slash-commands  Disable slash commands\n", true},
		{"trailing alias", "  --disable-slash-commands, -s  Disable slash commands\n", true},
		{"equals value", "  --disable-slash-commands=<bool>  Disable slash commands\n", true},
		{"bracket placeholder", "  --disable-slash-commands [bool]  Disable slash commands\n", true},
		{"angle placeholder", "  --disable-slash-commands <mode>  Disable slash commands\n", true},
		{"uppercase metavar", "  --disable-slash-commands MODE  Disable slash commands\n", true},
		{"go flag type", "  --disable-slash-commands bool\n", true},
		{"crlf option line", "  --disable-slash-commands  Disable\r\n", true},
		{"prose leading space deprecation", " --disable-slash-commands is deprecated and ignored\n", false},
		{"prose flush left removal", "--disable-slash-commands is no longer supported\n", false},
		{"prose indented removal", "  --disable-slash-commands was removed in 2.0.\n", false},
		{"prose mid-line mention", "Note: --disable-slash-commands was removed in 2.0.\n", false},
		{"longer prefix flag", "  --disable-slash-commands-extra  Other option\n", false},
		{"prose with comma", "  --disable-slash-commands, which was removed, is ignored\n", false},
	}
	for _, tc := range cases {
		if got := helpListsFlag(tc.help, flag); got != tc.want {
			t.Errorf("%s: helpListsFlag(%q) = %v, want %v", tc.name, tc.help, got, tc.want)
		}
	}
}
