package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

const (
	// protectedDiffTimeout bounds each pathspec-scoped git query so a stalled
	// filesystem can never hold a coding-agent hook open.
	protectedDiffTimeout = 2 * time.Second
	// maxProtectedPathsFile bounds an optional repo .waypoint/protected-paths file.
	maxProtectedPathsFile = 64 << 10
)

// devProtectedGlobs are the repository paths guarded at dev-time by the
// stateless PostToolUse/Stop git-diff backstop (WP-2517 / WP-ADR175).
// They cover CI/pipeline definitions, pre-push hooks, core agent instruction
// files (replacing the retired .claude/hooks/protect_files.py), and repo-level
// harness hook/config files. Lockfiles are intentionally excluded so normal
// development (go mod tidy, npm install) is never disrupted.
var devProtectedGlobs = []string{
	".github/**",
	".forgejo/**",
	".gitea/**",
	".gitlab/**",
	".circleci/**",
	".woodpecker/**",
	".gitlab-ci.yml",
	".woodpecker.yml",
	".drone.yml",
	"Jenkinsfile",
	"azure-pipelines.yml",
	".waypoint/pre-push",
	".waypoint/protected-paths",
	"AGENTS.md",
	"**/AGENTS.md",
	"CLAUDE.md",
	"**/CLAUDE.md",
	"CLAUDE.local.md",
	"**/CLAUDE.local.md",
	".claude/settings.json",
	".claude/settings.*.json",
	"!.claude/settings.local.json",
	".claude/hooks/**",
	".agents/hooks.json",
	".agents/plugins/**/hooks.json",
	".agent/hooks.json",
	".codex/hooks.json",
	".codex/config.toml",
	".gemini/settings.json",
	".gemini/settings.*.json",
	".cursor/hooks.json",
	".cursor/cli.json",
}

// devPreToolProtectedGlobs are checked on PreToolUse direct file-edit tools
// across all sessions (replacing retired .claude/hooks/protect_files.py).
// Harness settings files remain owned by guard.go's loosensGuard in unattended
// sessions while still being backstopped by PostToolUse/Stop git-diff checks.
var devPreToolProtectedGlobs = []string{
	".github/**",
	".forgejo/**",
	".gitea/**",
	".gitlab/**",
	".circleci/**",
	".woodpecker/**",
	".gitlab-ci.yml",
	".woodpecker.yml",
	".drone.yml",
	"Jenkinsfile",
	"azure-pipelines.yml",
	".waypoint/pre-push",
	".waypoint/protected-paths",
	"AGENTS.md",
	"**/AGENTS.md",
	"CLAUDE.md",
	"**/CLAUDE.md",
	"CLAUDE.local.md",
	"**/CLAUDE.local.md",
	".claude/hooks/**",
}

// protectedEditsAllowed reports whether the human explicitly launched this
// session with protected-file edits allowed.
func protectedEditsAllowed() bool {
	return os.Getenv("WP_ALLOW_PROTECTED_EDITS") == "1" || os.Getenv("CLAUDE_ALLOW_PROTECTED_EDITS") == "1"
}

// isProtectedDiffTool reports whether a canonical tool name can modify files
// on disk (so read-only tools like Read/Grep/Glob skip git diff entirely).
func isProtectedDiffTool(toolName string) bool {
	switch toolName {
	case harness.ToolBash, harness.ToolWrite, harness.ToolEdit, harness.ToolMultiEdit, harness.ToolNotebookEdit:
		return true
	}
	return false
}

// findGitRoot walks up from dir looking for a .git directory or gitdir file
// (supporting linked worktrees) without spawning a git subprocess. Returns ""
// outside any git work tree.
func findGitRoot(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	d := filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// loadRepoProtectedGlobs returns base plus any additional globs or "!"
// exemptions configured in <repoRoot>/.waypoint/protected-paths.
func loadRepoProtectedGlobs(repoRoot string, base []string) []string {
	globs := slices.Clone(base)
	if repoRoot == "" {
		return globs
	}
	p := filepath.Join(repoRoot, ".waypoint", "protected-paths")
	raw, err := os.ReadFile(p) // #nosec G304 -- fixed repo-relative config path
	if err != nil || len(raw) == 0 {
		return globs
	}
	if len(raw) > maxProtectedPathsFile {
		raw = raw[:maxProtectedPathsFile]
	}
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		globs = append(globs, s)
	}
	return globs
}

// protectedGitPathspecs converts positive globs into top-anchored git glob
// pathspecs so git diff / git ls-files only inspects protected paths regardless
// of which subdirectory cwd sits in.
func protectedGitPathspecs(globs []string) []string {
	var specs []string
	seen := map[string]bool{}
	for _, g := range globs {
		if strings.HasPrefix(g, "!") {
			continue
		}
		clean := strings.TrimPrefix(strings.TrimSpace(g), "/")
		if clean == "" {
			continue
		}
		spec := ":(top,glob)" + clean
		if !seen[spec] {
			seen[spec] = true
			specs = append(specs, spec)
		}
	}
	return specs
}

// protectedDiffResult lists protected repository paths with uncommitted
// modifications, deletions, staged changes, or newly created untracked files.
type protectedDiffResult struct {
	Tracked   []string
	Untracked []string
}

func (r protectedDiffResult) empty() bool {
	return len(r.Tracked) == 0 && len(r.Untracked) == 0
}

func (r protectedDiffResult) all() []string {
	out := make([]string, 0, len(r.Tracked)+len(r.Untracked))
	out = append(out, r.Tracked...)
	out = append(out, r.Untracked...)
	sort.Strings(out)
	return slices.Compact(out)
}

// protectedDiffCheck runs a stateless, bounded, pathspec-scoped git check for
// unauthorized uncommitted edits to protected paths under cwd (WP-ADR145: zero
// client-side state files).
func protectedDiffCheck(cwd string) protectedDiffResult {
	root := findGitRoot(cwd)
	if root == "" {
		return protectedDiffResult{}
	}
	globs := loadRepoProtectedGlobs(root, devProtectedGlobs)
	specs := protectedGitPathspecs(globs)
	if len(specs) == 0 {
		return protectedDiffResult{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), protectedDiffTimeout)
	defer cancel()

	// Compare HEAD against the working tree (catches unstaged edits, staged
	// edits, deletions, and renames because of --no-renames).
	diffArgs := append([]string{"-C", root, "diff", "HEAD", "--name-only", "--no-renames", "-z", "--"}, specs...)
	out, err := exec.CommandContext(ctx, "git", diffArgs...).Output() // #nosec G204 -- fixed git subcommand and pathspecs
	var trackedRaw []string
	if err == nil {
		trackedRaw = splitNUL(out)
	} else if !gitHasHead(ctx, root) {
		// Unborn HEAD (freshly initialized repo with no commits yet): check
		// staged and unstaged changes separately.
		cachedArgs := append([]string{"-C", root, "diff", "--cached", "--name-only", "--no-renames", "-z", "--"}, specs...)
		if co, cerr := exec.CommandContext(ctx, "git", cachedArgs...).Output(); cerr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
			trackedRaw = append(trackedRaw, splitNUL(co)...)
		}
		wtArgs := append([]string{"-C", root, "diff", "--name-only", "--no-renames", "-z", "--"}, specs...)
		if wo, werr := exec.CommandContext(ctx, "git", wtArgs...).Output(); werr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
			trackedRaw = append(trackedRaw, splitNUL(wo)...)
		}
	}

	// Also catch brand-new untracked files created under protected paths
	// (e.g. python3 -c writing .github/workflows/new.yml).
	lsArgs := append([]string{"-C", root, "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--"}, specs...)
	var untrackedRaw []string
	if lo, lerr := exec.CommandContext(ctx, "git", lsArgs...).Output(); lerr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
		untrackedRaw = splitNUL(lo)
	}

	tracked := protectedFiles(globs, normalizeGitPaths(trackedRaw))
	untracked := protectedFiles(globs, normalizeGitPaths(untrackedRaw))
	sort.Strings(tracked)
	tracked = slices.Compact(tracked)
	sort.Strings(untracked)
	untracked = slices.Compact(untracked)
	// Do not double-report a path if it appeared in both lists.
	if len(tracked) > 0 && len(untracked) > 0 {
		seen := make(map[string]bool, len(tracked))
		for _, f := range tracked {
			seen[f] = true
		}
		untracked = slices.DeleteFunc(untracked, func(f string) bool { return seen[f] })
	}
	return protectedDiffResult{Tracked: tracked, Untracked: untracked}
}

func gitHasHead(ctx context.Context, root string) bool {
	return exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Run() == nil // #nosec G204 -- fixed git arguments
}

func splitNUL(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	parts := bytes.Split(b, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func normalizeGitPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimPrefix(filepath.ToSlash(p), "./")
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// protectedDiffMessage formats immediate, actionable feedback naming the
// changed protected files and the sanctioned remediation steps.
func protectedDiffMessage(res protectedDiffResult) string {
	all := res.all()
	if len(all) == 0 {
		return ""
	}
	const maxList = 8
	shown := all
	more := 0
	if len(shown) > maxList {
		more = len(shown) - maxList
		shown = shown[:maxList]
	}
	fileList := strings.Join(shown, ", ")
	if more > 0 {
		fileList += fmt.Sprintf(" (+%d more)", more)
	}

	var revertSteps []string
	if len(res.Tracked) > 0 {
		revertSteps = append(revertSteps, "`git checkout -- "+harness.QuoteArg(res.Tracked[0])+"`")
	}
	if len(res.Untracked) > 0 {
		revertSteps = append(revertSteps, "`rm -- "+harness.QuoteArg(res.Untracked[0])+"`")
	}
	revertHint := strings.Join(revertSteps, " or ")
	if revertHint == "" {
		revertHint = "`git checkout -- <file>`"
	}

	return fmt.Sprintf(
		"Waypoint protected-file guard: unauthorized change detected in protected path(s): %s. "+
			"If unintended, revert with %s (use `git restore --staged --worktree -- <file>` if staged). "+
			"If this change is genuinely needed, request maintainer approval with `wp request change` "+
			"(or launch with `WP_ALLOW_PROTECTED_EDITS=1` for a human-approved session).",
		fileList, revertHint,
	)
}

// evalProtectedDiffPostTool runs the stateless protected-path git-diff check
// after write or shell tool invocations.
func evalProtectedDiffPostTool(in hookEventInput) string {
	if guardMode() == "off" || protectedEditsAllowed() || !isProtectedDiffTool(in.ToolName) {
		return ""
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	res := protectedDiffCheck(cwd)
	if res.empty() {
		return ""
	}
	return protectedDiffMessage(res)
}

// applyProtectedDiffStop runs the stateless protected-path git-diff backstop
// on Stop. In deny mode on the first Stop (StopHookActive == false), it blocks
// stopping with Decision "continue" so the agent reverts or requests approval;
// in warn mode or on a follow-up Stop (StopHookActive == true), it emits only
// SystemMessage so a session can never enter an infinite Stop loop.
func applyProtectedDiffStop(rep *harness.Reply, in hookEventInput) {
	if rep == nil || rep.StopTurn || guardMode() == "off" || protectedEditsAllowed() {
		return
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	res := protectedDiffCheck(cwd)
	if res.empty() {
		return
	}
	msg := protectedDiffMessage(res)
	if rep.Event == "" {
		rep.Event = harness.EventStop
	}
	if rep.RawEvent == "" {
		rep.RawEvent = in.RawEvent
	}
	rep.SystemMessage = joinParts(rep.SystemMessage, msg)
	if guardMode() == "deny" && !in.StopHookActive {
		if rep.Decision == "continue" && rep.Reason != "" {
			rep.Reason = joinParts(rep.Reason, msg)
		} else {
			rep.Decision = "continue"
			rep.Reason = msg
		}
	}
}

// evalProtectedDiffHook handles `wp hook run --harness <name> --kind protected-diff`
// for harnesses (such as Claude Code) that register protected-diff as its own
// dedicated PostToolUse/Stop hook entry.
func evalProtectedDiffHook(in hookEventInput) harness.Reply {
	switch in.HookEventName {
	case harness.EventPostToolUse:
		if msg := evalProtectedDiffPostTool(in); msg != "" {
			return harness.Reply{
				Event:    harness.EventPostToolUse,
				RawEvent: in.RawEvent,
				Context:  msg,
			}
		}
	case harness.EventStop:
		var rep harness.Reply
		applyProtectedDiffStop(&rep, in)
		return rep
	}
	return harness.Reply{Event: in.HookEventName, RawEvent: in.RawEvent}
}

// evalProtectedPreTool gives immediate PreToolUse feedback when a direct file
// edit tool (Write, Edit, MultiEdit, NotebookEdit) targets a protected repo
// path (replacing the retired .claude/hooks/protect_files.py).
func evalProtectedPreTool(in hookEventInput) (harness.Reply, bool) {
	mode := guardMode()
	if mode == "off" || protectedEditsAllowed() {
		return harness.Reply{}, false
	}
	switch in.ToolName {
	case harness.ToolWrite, harness.ToolEdit, harness.ToolMultiEdit, harness.ToolNotebookEdit:
	default:
		return harness.Reply{}, false
	}
	var ti struct {
		FilePath     string   `json:"file_path"`
		FilePaths    []string `json:"file_paths"`
		NotebookPath string   `json:"notebook_path"`
	}
	if len(in.ToolInput) == 0 || json.Unmarshal(in.ToolInput, &ti) != nil {
		return harness.Reply{}, false
	}
	var targets []string
	raw := ti.FilePath
	if in.ToolName == harness.ToolNotebookEdit {
		raw = ti.NotebookPath
	}
	if raw != "" {
		targets = append(targets, raw)
	}
	for _, p := range ti.FilePaths {
		if p != "" && p != raw {
			targets = append(targets, p)
		}
	}
	if len(targets) == 0 {
		return harness.Reply{}, false
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	root := findGitRoot(cwd)
	realRoot := ""
	if root != "" {
		realRoot = realPath(root)
	}
	globs := loadRepoProtectedGlobs(root, devPreToolProtectedGlobs)

	for _, target := range targets {
		rel := protectedCandidatePath(cwd, root, realRoot, target)
		if rel == "" {
			continue
		}
		if matched := protectedFiles(globs, []string{rel}); len(matched) > 0 {
			msg := protectedPreToolMessage(matched[0])
			if mode == "deny" {
				return harness.Reply{
					Event:    harness.EventPreToolUse,
					RawEvent: in.RawEvent,
					Decision: "deny",
					Reason:   msg,
				}, true
			}
			return harness.Reply{
				Event:    harness.EventPreToolUse,
				RawEvent: in.RawEvent,
				Context:  msg,
			}, true
		}
	}
	return harness.Reply{}, false
}

func protectedCandidatePath(cwd, root, realRoot, target string) string {
	t := strings.TrimSpace(target)
	if t == "" {
		return ""
	}
	abs := t
	if !filepath.IsAbs(abs) {
		if cwd != "" {
			abs = filepath.Join(cwd, abs)
		} else {
			clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(t)), "./")
			if clean != ".." && !strings.HasPrefix(clean, "../") {
				return clean
			}
			return ""
		}
	}
	resolved := realPath(abs)
	if root != "" {
		if realRoot != "" {
			if rel, err := filepath.Rel(realRoot, resolved); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
				return filepath.ToSlash(rel)
			}
		}
		if rel, err := filepath.Rel(root, filepath.Clean(abs)); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
			return filepath.ToSlash(rel)
		}
		return ""
	}
	if cwd != "" {
		if rel, err := filepath.Rel(realPath(cwd), resolved); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
			return filepath.ToSlash(rel)
		}
	}
	if !filepath.IsAbs(t) {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(t)), "./")
		if clean != ".." && !strings.HasPrefix(clean, "../") {
			return clean
		}
	}
	return ""
}

func protectedPreToolMessage(relPath string) string {
	base := filepath.Base(relPath)
	switch base {
	case "AGENTS.md", "CLAUDE.md", "CLAUDE.local.md":
		return fmt.Sprintf(
			"Waypoint protected-file guard: %s is read by every session and protected from direct agent edits. "+
				"Record project knowledge in Waypoint instead (`wp new`, `wp design new decision`, `wp glossary add`), "+
				"or request maintainer approval with `wp request change %s --from <file> -m \"...\"` "+
				"(or launch with `WP_ALLOW_PROTECTED_EDITS=1` for a human-approved session).",
			relPath, relPath,
		)
	default:
		return fmt.Sprintf(
			"Waypoint protected-file guard: %s is a protected CI/governance path and cannot be edited directly by agents. "+
				"Request maintainer approval with `wp request change %s --from <file> -m \"...\"` "+
				"(or launch with `WP_ALLOW_PROTECTED_EDITS=1` for a human-approved session).",
			relPath, relPath,
		)
	}
}
