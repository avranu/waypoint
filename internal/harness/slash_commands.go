package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type managedFile struct {
	relPath string
	body    string
	marker  string
}

const (
	geminiCommandMarker = "installed by wp hook gemini"
	codexCommandMarker  = "installed by wp hook codex"
)

// geminiSlashFiles are the custom slash command TOML files installed into
// ~/.gemini/commands/ by `wp hook gemini` so Gemini CLI accepts /wp, /keep,
// /do, and /ralph and forwards them to the BeforeAgent hook (WP-2795).
var geminiSlashFiles = []managedFile{
	{
		relPath: filepath.Join("commands", "wp.toml"),
		marker:  geminiCommandMarker,
		body: `# ` + geminiCommandMarker + `
description = "Waypoint session commands, answered by its hooks"
prompt = "/wp {{args}}"
`,
	},
	{
		relPath: filepath.Join("commands", "keep.toml"),
		marker:  geminiCommandMarker,
		body: `# ` + geminiCommandMarker + `
description = "Keep this session from Waypoint autopilot"
prompt = "/keep"
`,
	},
	{
		relPath: filepath.Join("commands", "do.toml"),
		marker:  geminiCommandMarker,
		body: `# ` + geminiCommandMarker + `
description = "Claim a Waypoint task, implement, independently verify, and ship end-to-end"
prompt = "/do {{args}}"
`,
	},
	{
		relPath: filepath.Join("commands", "ralph.toml"),
		marker:  geminiCommandMarker,
		body: `# ` + geminiCommandMarker + `
description = "Run a progressive-disclosure self-verifying loop until genuinely done"
prompt = "/ralph {{args}}"
`,
	},
}

// codexSlashFiles are the custom prompt files (~/.codex/prompts/) and fallback
// skills (~/.codex/skills/) installed by `wp hook codex` so /prompts:wp,
// /prompts:keep, /prompts:do, /prompts:ralph, $do, and $ralph work out of the
// box in Codex CLI and T3 Code (WP-2795).
var codexSlashFiles = []managedFile{
	{
		relPath: filepath.Join("prompts", "wp.md"),
		marker:  codexCommandMarker,
		body: `---
description: Waypoint session commands, answered by its hooks (` + codexCommandMarker + `)
argument-hint: next | stop | continue | status | review [KEY] | keep | btw MESSAGE | exe "COMMAND" | help
---
/wp $ARGUMENTS
`,
	},
	{
		relPath: filepath.Join("prompts", "keep.md"),
		marker:  codexCommandMarker,
		body: `---
description: Keep this session from Waypoint autopilot (` + codexCommandMarker + `)
---
/keep
`,
	},
	{
		relPath: filepath.Join("prompts", "do.md"),
		marker:  codexCommandMarker,
		body: `---
description: Claim a Waypoint task, implement, independently verify, and ship end-to-end (` + codexCommandMarker + `)
argument-hint: "TASK-KEY [extra guidance] | status | stop"
---
/do $ARGUMENTS
`,
	},
	{
		relPath: filepath.Join("prompts", "ralph.md"),
		marker:  codexCommandMarker,
		body: `---
description: Run a progressive-disclosure self-verifying loop until genuinely done (` + codexCommandMarker + `)
argument-hint: "[--max-rounds N] [--check CMD] [--deploy-url URL] <PROMPT> | status | stop"
---
/ralph $ARGUMENTS
`,
	},
	{
		relPath: filepath.Join("skills", "do", "SKILL.md"),
		marker:  codexCommandMarker,
		body: `---
name: do
description: >-
  Claim a Waypoint task (/do KEY or $do KEY), implement, independently verify
  against the literal task spec, and ship cleanly.
---
<!-- ` + codexCommandMarker + ` -->
# Do Task End-to-End

The user explicitly instructed you to claim and complete this task:
1. Immediately run ` + "`wp next <KEY> --no-worktree`" + ` (if already in a worktree) or ` + "`wp next <KEY>`" + ` as your first action — do not stop to debate whether to claim it (if ` + "`wp next`" + ` refuses due to a safety hold, report the hold and stop).
2. If hook context did not already confirm ` + "`Loop active`" + `, arm the loop with ` + "`wp loop start --task <KEY> --require-ship`" + `.
3. Own the full problem end-to-end, prove fixes with behavioral tests and real verification, and finish only when the task author would genuinely be satisfied.
Waypoint's Stop hook progressively discloses deterministic checks, fresh-context independent verification, and ` + "`wp ship`" + `.
`,
	},
	{
		relPath: filepath.Join("skills", "ralph", "SKILL.md"),
		marker:  codexCommandMarker,
		body: `---
name: ralph
description: >-
  Run a progressive-disclosure self-verifying loop (/ralph or $ralph) until
  genuinely done with independent verification on current HEAD.
---
<!-- ` + codexCommandMarker + ` -->
# Ralph Loop (Progressive Disclosure)

If hook context did not already confirm ` + "`Loop active`" + `, start one with ` + "`wp loop start \"<PROMPT>\"`" + `.
Own the goal end-to-end: reproduce the real problem, fix root causes directly, verify the actual end-user journey (not just unit tests or synthetic mocks), and finish only when the requester would genuinely be satisfied.
Waypoint's Stop hook progressively discloses deterministic checks (` + "`wp loop check`" + `) and fresh-context independent verification (` + "`wp loop verify-prompt`" + ` + ` + "`wp loop record`" + `) when you finish.
`,
	},
}

// SyncCodexSlashFiles installs or removes Codex's non-hook prompt and skill
// files beside hooksPath without touching hooks.json (so Codex's /hooks trust
// approval is preserved during background refresh; WP-2795).
func SyncCodexSlashFiles(hooksPath string, uninstall, dryRun bool) (bool, error) {
	if hooksPath == "" {
		return false, nil
	}
	return syncManagedFiles(filepath.Dir(hooksPath), codexSlashFiles, uninstall, dryRun)
}

// syncManagedFiles writes or removes Waypoint-managed slash command / skill
// files rooted under baseDir without touching user-authored files.
func syncManagedFiles(baseDir string, files []managedFile, uninstall, dryRun bool) (bool, error) {
	if baseDir == "" {
		return false, nil
	}
	changed := false
	for _, f := range files {
		full := filepath.Join(baseDir, f.relPath)
		old, err := os.ReadFile(full) // #nosec G304 -- user's own harness config directory
		ours := err == nil && strings.Contains(string(old), f.marker)
		switch {
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return changed, err
		case uninstall:
			if !ours {
				continue
			}
			changed = true
			if !dryRun {
				if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
					return changed, err
				}
				// Clean up empty skill subdir (e.g. skills/do) without touching
				// top-level prompts/commands/skills directories.
				if filepath.Base(full) == "SKILL.md" {
					_ = os.Remove(filepath.Dir(full))
				}
			}
		case err == nil && (!ours || string(old) == f.body):
			continue
		default:
			changed = true
			if !dryRun {
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					return changed, err
				}
				if err := os.WriteFile(full, []byte(f.body), 0o600); err != nil { // #nosec G703 -- user's own harness config directory
					return changed, err
				}
			}
		}
	}
	return changed, nil
}

// HookCommandExe extracts the executable path (first shell token) from a hook
// command string written by Waypoint (handling QuoteArg single/double quoting).
func HookCommandExe(cmd string) string {
	s := strings.TrimSpace(cmd)
	if s == "" {
		return ""
	}
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote == '\'':
			if ch == '\'' {
				quote = 0
			} else {
				b.WriteByte(ch)
			}
		case quote == '"':
			if ch == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
				i++
				b.WriteByte(s[i])
			} else if ch == '"' {
				quote = 0
			} else {
				b.WriteByte(ch)
			}
		case ch == '\\' && quote == 0 && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '"' || s[i+1] == '\\' || s[i+1] == ' ' || s[i+1] == '\t'):
			i++
			b.WriteByte(s[i])
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == ' ' || ch == '\t' || ch == '\n':
			return b.String()
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// InstalledHookExes scans a JSON hook config file (Claude settings.json,
// Antigravity hooks.json, Gemini settings.json, Codex hooks.json) and returns
// the deduplicated executable paths referenced by hook commands matching match.
func InstalledHookExes(path string, match func(cmd string) bool) []string {
	raw, err := os.ReadFile(configTarget(path)) // #nosec G304 -- user's own harness config file
	if err != nil {
		return nil
	}
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	seen := map[string]bool{}
	var exes []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if cmd, ok := x["command"].(string); ok && match(cmd) {
				if exe := HookCommandExe(cmd); exe != "" && !seen[exe] {
					seen[exe] = true
					exes = append(exes, exe)
				}
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(doc)
	return exes
}
