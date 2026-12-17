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
	protectedDiffTimeout = 500 * time.Millisecond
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

// loadRepoProtectedGlobs returns base plus any additional positive globs
// configured in the committed HEAD:.waypoint/protected-paths file. Reading
// from HEAD (never the working tree) and ignoring "!" lines ensures an agent
// cannot self-whitelist protected paths or the config file itself.
func loadRepoProtectedGlobs(repoRoot string, base []string) []string {
	globs := slices.Clone(base)
	if repoRoot == "" {
		return globs
	}
	// Fast path: skip spawning git show when the repo has no .waypoint/protected-paths.
	if _, err := os.Stat(filepath.Join(repoRoot, ".waypoint", "protected-paths")); err != nil {
		return globs
	}
	ctx, cancel := context.WithTimeout(context.Background(), protectedDiffTimeout)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "git", "-C", repoRoot, "show", "HEAD:.waypoint/protected-paths").Output() // #nosec G204 -- fixed git arguments
	if err != nil || len(raw) == 0 {
		return globs
	}
	if len(raw) > maxProtectedPathsFile {
		raw = raw[:maxProtectedPathsFile]
	}
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "!") {
			continue
		}
		globs = append(globs, s)
	}
	return globs
}

// protectedGitPathspecs converts positive globs into top-anchored git glob
// pathspecs, returning root-anchored specs separately from recursive "**/"
// specs so root-anchored paths can be checked without --exclude-standard
// (preventing .gitignore hiding) while recursive globs never scan node_modules.
func protectedGitPathspecs(globs []string) (allSpecs, rootSpecs, recursiveSpecs []string) {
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
		if seen[spec] {
			continue
		}
		seen[spec] = true
		allSpecs = append(allSpecs, spec)
		if strings.HasPrefix(clean, "**/") {
			recursiveSpecs = append(recursiveSpecs, spec)
		} else {
			rootSpecs = append(rootSpecs, spec)
		}
	}
	return allSpecs, rootSpecs, recursiveSpecs
}

// protectedDiffResult lists protected repository paths with uncommitted
// modifications/deletions, newly created untracked files, or unpushed/branch
// committed changes.
type protectedDiffResult struct {
	Tracked   []string
	Untracked []string
	Committed []string
	BaseRef   string
}

func (r protectedDiffResult) empty() bool {
	return len(r.Tracked) == 0 && len(r.Untracked) == 0 && len(r.Committed) == 0
}

func (r protectedDiffResult) all() []string {
	out := make([]string, 0, len(r.Tracked)+len(r.Untracked)+len(r.Committed))
	out = append(out, r.Tracked...)
	out = append(out, r.Untracked...)
	out = append(out, r.Committed...)
	sort.Strings(out)
	return slices.Compact(out)
}

// protectedDiffCheck runs a stateless, bounded, pathspec-scoped git check for
// unauthorized edits to protected paths under cwd (WP-ADR145: zero client-side
// state files).
func protectedDiffCheck(cwd string) protectedDiffResult {
	return protectedDiffCheckOpts(cwd, false)
}

func protectedDiffCheckOpts(cwd string, includeLastCommit bool) protectedDiffResult {
	root := findGitRoot(cwd)
	if root == "" {
		return protectedDiffResult{}
	}
	globs := loadRepoProtectedGlobs(root, devProtectedGlobs)
	allSpecs, rootSpecs, recursiveSpecs := protectedGitPathspecs(globs)
	if len(allSpecs) == 0 {
		return protectedDiffResult{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), protectedDiffTimeout)
	defer cancel()

	// 1. Compare HEAD against the working tree (catches unstaged edits, staged
	// edits, deletions, and renames because of --no-renames).
	diffArgs := append([]string{"-C", root, "diff", "HEAD", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
	out, err := exec.CommandContext(ctx, "git", diffArgs...).Output() // #nosec G204 -- fixed git subcommand and pathspecs
	var trackedRaw []string
	hasHead := err == nil
	if err == nil {
		trackedRaw = splitNUL(out)
	} else if !gitHasHead(ctx, root) {
		// Unborn HEAD (freshly initialized repo with no commits yet): check
		// staged and unstaged changes separately.
		cachedArgs := append([]string{"-C", root, "diff", "--cached", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
		if co, cerr := exec.CommandContext(ctx, "git", cachedArgs...).Output(); cerr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
			trackedRaw = append(trackedRaw, splitNUL(co)...)
		}
		wtArgs := append([]string{"-C", root, "diff", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
		if wo, werr := exec.CommandContext(ctx, "git", wtArgs...).Output(); werr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
			trackedRaw = append(trackedRaw, splitNUL(wo)...)
		}
	}

	// 2. Catch committed protected-file changes ahead of the branch's upstream
	// or default branch (e.g. `python3 -c ... && git commit -am tamper`).
	var committedRaw []string
	var baseRef string
	if hasHead {
		if base, label := protectedBranchBase(ctx, root); base != "" {
			baseRef = label
			cArgs := append([]string{"-C", root, "diff", base, "HEAD", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
			if co, cerr := exec.CommandContext(ctx, "git", cArgs...).Output(); cerr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
				committedRaw = splitNUL(co)
			}
		} else if includeLastCommit {
			// Single-branch local repo with no upstream/default ref: when the
			// just-finished Bash call ran git commit, inspect HEAD~1..HEAD.
			cArgs := append([]string{"-C", root, "diff", "HEAD~1", "HEAD", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
			if co, cerr := exec.CommandContext(ctx, "git", cArgs...).Output(); cerr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
				baseRef = "HEAD~1"
				committedRaw = splitNUL(co)
			}
		}
	}

	// 3. Catch brand-new untracked files under protected paths. Root-anchored
	// governance/CI paths intentionally omit --exclude-standard so an agent
	// cannot hide a new .github/workflows/backdoor.yml via .gitignore, while
	// recursive **/AGENTS.md globs keep --exclude-standard to skip node_modules.
	var untrackedRaw []string
	if len(rootSpecs) > 0 {
		lsRootArgs := append([]string{"-C", root, "ls-files", "--others", "--full-name", "-z", "--"}, rootSpecs...)
		if lo, lerr := exec.CommandContext(ctx, "git", lsRootArgs...).Output(); lerr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
			untrackedRaw = append(untrackedRaw, splitNUL(lo)...)
		}
	}
	if len(recursiveSpecs) > 0 {
		lsRecArgs := append([]string{"-C", root, "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--"}, recursiveSpecs...)
		if lo, lerr := exec.CommandContext(ctx, "git", lsRecArgs...).Output(); lerr == nil { // #nosec G204 -- fixed git subcommand and pathspecs
			untrackedRaw = append(untrackedRaw, splitNUL(lo)...)
		}
	}

	tracked := protectedFiles(globs, normalizeGitPaths(trackedRaw))
	untracked := protectedFiles(globs, normalizeGitPaths(untrackedRaw))
	committed := protectedFiles(globs, normalizeGitPaths(committedRaw))
	sort.Strings(tracked)
	tracked = slices.Compact(tracked)
	sort.Strings(untracked)
	untracked = slices.Compact(untracked)
	sort.Strings(committed)
	committed = slices.Compact(committed)

	// Avoid duplicate reporting across buckets (prefer tracked > untracked > committed).
	seen := make(map[string]bool, len(tracked)+len(untracked))
	for _, f := range tracked {
		seen[f] = true
	}
	untracked = slices.DeleteFunc(untracked, func(f string) bool { return seen[f] })
	for _, f := range untracked {
		seen[f] = true
	}
	committed = slices.DeleteFunc(committed, func(f string) bool { return seen[f] })

	return protectedDiffResult{Tracked: tracked, Untracked: untracked, Committed: committed, BaseRef: baseRef}
}

// protectedBranchBase returns the merge-base commit SHA (and display ref) for
// unpushed/feature-branch commits when HEAD is ahead of its upstream or
// default branch. Returns ("", "") when HEAD is already at the base or no
// comparison ref applies.
func protectedBranchBase(ctx context.Context, root string) (baseSHA, label string) {
	headOut, err := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Output() // #nosec G204 -- fixed git arguments
	if err != nil {
		return "", ""
	}
	head := strings.TrimSpace(string(headOut))
	if head == "" {
		return "", ""
	}
	tryRef := func(ref string) (string, bool) {
		out, err := exec.CommandContext(ctx, "git", "-C", root, "merge-base", "HEAD", ref).Output() // #nosec G204 -- fixed ref names
		if err != nil {
			return "", false
		}
		mb := strings.TrimSpace(string(out))
		return mb, mb != ""
	}
	// Prefer @{upstream} when present so already-pushed human-approved commits
	// on a branch do not fire repeatedly while unpushed commits are still caught.
	if mb, ok := tryRef("@{upstream}"); ok {
		if mb == head {
			return "", ""
		}
		return mb, "@{upstream}"
	}
	for _, ref := range []string{"origin/main", "origin/master"} {
		if mb, ok := tryRef(ref); ok {
			if mb == head {
				return "", ""
			}
			return mb, ref
		}
	}
	// Local-only repo (no remote): compare feature branches against local main/master.
	branchOut, err := exec.CommandContext(ctx, "git", "-C", root, "symbolic-ref", "--short", "-q", "HEAD").Output() // #nosec G204 -- fixed git arguments
	curBranch := strings.TrimSpace(string(branchOut))
	if err == nil && curBranch != "" {
		for _, ref := range []string{"main", "master"} {
			if curBranch == ref {
				continue
			}
			if mb, ok := tryRef(ref); ok {
				if mb == head {
					return "", ""
				}
				return mb, ref
			}
		}
	}
	return "", ""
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
	if len(res.Committed) > 0 {
		ref := res.BaseRef
		if ref == "" {
			ref = "HEAD~1"
		}
		revertSteps = append(revertSteps, "`git checkout "+ref+" -- "+harness.QuoteArg(res.Committed[0])+"`")
	}
	revertHint := strings.Join(revertSteps, " or ")
	if revertHint == "" {
		revertHint = "`git checkout -- <file>`"
	}

	return fmt.Sprintf(
		"Waypoint protected-file guard: change detected in protected path(s): %s. "+
			"If this session made this edit unintentionally, revert with %s "+
			"(use `git restore --staged --worktree -- <file>` if staged; do NOT discard pre-existing user changes made before your session—confirm with the user instead). "+
			"If this change is genuinely needed, request maintainer approval with `wp request change` "+
			"(or launch with `WP_ALLOW_PROTECTED_EDITS=1` for a human-approved session).",
		fileList, revertHint,
	)
}

// evalProtectedDiffPostTool runs the stateless protected-path git-diff check
// after write or shell tool invocations. For direct file-edit tools whose
// target path(s) are readable and non-protected, it returns immediately so
// pre-existing dirty protected files are never falsely attributed to unrelated
// edits and ordinary Write/Edit calls pay zero git overhead.
func evalProtectedDiffPostTool(in hookEventInput) string {
	if guardMode() == "off" || protectedEditsAllowed() || !isProtectedDiffTool(in.ToolName) {
		return ""
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	includeLastCommit := false
	if in.ToolName == harness.ToolBash {
		var bi struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(in.ToolInput, &bi) == nil && strings.Contains(bi.Command, "commit") {
			includeLastCommit = true
		}
	} else {
		// Direct file-edit tool (Write/Edit/MultiEdit/NotebookEdit): skip git
		// diff when every target path is known and non-protected.
		targets := extractEditTargets(in.ToolName, in.ToolInput)
		if len(targets) > 0 && !anyTargetProtected(cwd, targets, devProtectedGlobs) {
			return ""
		}
	}
	res := protectedDiffCheckOpts(cwd, includeLastCommit)
	if res.empty() {
		return ""
	}
	return protectedDiffMessage(res)
}

// applyProtectedDiffStop runs the stateless protected-path git-diff backstop
// on Stop. In unattended sessions (or when WP_GUARD=deny is explicitly set) on
// the first Stop (StopHookActive == false), it blocks stopping with Decision
// "continue" so the agent reverts or requests approval. In interactive sessions
// with default settings, or on a follow-up Stop (StopHookActive == true), it
// emits only SystemMessage so a session neither coerces reverting pre-existing
// human WIP nor enters an infinite Stop loop.
func applyProtectedDiffStop(c *cli, rep *harness.Reply, in hookEventInput) {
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
	explicitDeny := strings.EqualFold(os.Getenv("WP_GUARD"), "deny")
	unattended := c != nil && c.guardActive(in.SessionID)
	if guardMode() == "deny" && !in.StopHookActive && (unattended || explicitDeny) {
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
func evalProtectedDiffHook(c *cli, in hookEventInput) harness.Reply {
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
		applyProtectedDiffStop(c, &rep, in)
		return rep
	}
	return harness.Reply{Event: in.HookEventName, RawEvent: in.RawEvent}
}

func extractEditTargets(toolName string, toolInput json.RawMessage) []string {
	var ti struct {
		FilePath     string   `json:"file_path"`
		FilePaths    []string `json:"file_paths"`
		NotebookPath string   `json:"notebook_path"`
	}
	if len(toolInput) == 0 || json.Unmarshal(toolInput, &ti) != nil {
		return nil
	}
	var targets []string
	raw := ti.FilePath
	if toolName == harness.ToolNotebookEdit {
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
	return targets
}

func anyTargetProtected(cwd string, targets, baseGlobs []string) bool {
	root := findGitRoot(cwd)
	realRoot := ""
	if root != "" {
		realRoot = realPath(root)
	}
	globs := loadRepoProtectedGlobs(root, baseGlobs)
	for _, target := range targets {
		rel := protectedCandidatePath(cwd, root, realRoot, target)
		if rel != "" && len(protectedFiles(globs, []string{rel})) > 0 {
			return true
		}
	}
	return false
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
	targets := extractEditTargets(in.ToolName, in.ToolInput)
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
