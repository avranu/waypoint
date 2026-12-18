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
	// protectedDiffTimeout bounds the pathspec-scoped git queries in a single
	// hook invocation so a stalled filesystem cannot hold a coding-agent hook
	// open while giving normal repositories ample headroom (well under the 5s
	// hook timeout).
	protectedDiffTimeout = 2 * time.Second
	// maxProtectedPathsFile bounds an optional repo .waypoint/protected-paths file.
	maxProtectedPathsFile = 64 << 10
)

// protectedUntrackedExcludes prevents untracked recursive globs (**/AGENTS.md,
// **/CLAUDE.md, **/CLAUDE.local.md) from scanning dependency/cache directories
// while avoiding --exclude-standard so gitignored protected files are still
// detected.
var protectedUntrackedExcludes = []string{
	":(top,glob,exclude)node_modules/**",
	":(top,glob,exclude)**/node_modules/**",
	":(top,glob,exclude)vendor/**",
	":(top,glob,exclude)**/vendor/**",
	":(top,glob,exclude).venv/**",
	":(top,glob,exclude)**/.venv/**",
	":(top,glob,exclude)venv/**",
	":(top,glob,exclude)**/venv/**",
	":(top,glob,exclude)target/**",
	":(top,glob,exclude)**/target/**",
	":(top,glob,exclude).next/**",
	":(top,glob,exclude)**/.next/**",
	":(top,glob,exclude).nuxt/**",
	":(top,glob,exclude)**/.nuxt/**",
	":(top,glob,exclude)__pycache__/**",
	":(top,glob,exclude)**/__pycache__/**",
	":(top,glob,exclude).tox/**",
	":(top,glob,exclude)**/.tox/**",
	":(top,glob,exclude).cache/**",
	":(top,glob,exclude)**/.cache/**",
}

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
// cannot self-whitelist protected paths or disable them by deleting/editing
// the working-tree file.
func loadRepoProtectedGlobs(repoRoot string, base []string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), protectedDiffTimeout)
	defer cancel()
	globs, _ := loadRepoProtectedGlobsCtx(ctx, repoRoot, base)
	return globs
}

func loadRepoProtectedGlobsCtx(ctx context.Context, repoRoot string, base []string) ([]string, error) {
	globs := slices.Clone(base)
	if repoRoot == "" {
		return globs, nil
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "show", "HEAD:.waypoint/protected-paths") // #nosec G204 -- fixed git arguments
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return globs, fmt.Errorf("reading HEAD:.waypoint/protected-paths: %w", ctx.Err())
		}
		if isGitMissingPathInHead(stderr.String()) {
			return globs, nil
		}
		return globs, fmt.Errorf("reading HEAD:.waypoint/protected-paths: %s", formatGitErr(err, stderr.String()))
	}
	if len(raw) == 0 {
		return globs, nil
	}
	if len(raw) > maxProtectedPathsFile {
		raw = raw[:maxProtectedPathsFile]
	}
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "!") || hasControlByte(s) {
			continue
		}
		globs = append(globs, s)
	}
	return globs, nil
}

func isGitMissingPathInHead(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "does not exist in 'head'") ||
		strings.Contains(s, "exists on disk, but not in 'head'") ||
		strings.Contains(s, "invalid object name 'head'") ||
		strings.Contains(s, "not a valid object name head") ||
		strings.Contains(s, "bad revision 'head'")
}

func hasControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func formatGitErr(err error, stderr string) string {
	if msg := strings.TrimSpace(stderr); msg != "" {
		if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
			msg = strings.TrimSpace(msg[:nl])
		}
		return msg
	}
	return err.Error()
}

// protectedGitPathspecs converts positive globs into top-anchored git glob
// pathspecs.
func protectedGitPathspecs(globs []string) []string {
	seen := map[string]bool{}
	var allSpecs []string
	for _, g := range globs {
		if strings.HasPrefix(g, "!") {
			continue
		}
		clean := strings.TrimPrefix(strings.TrimSpace(g), "/")
		if clean == "" || hasControlByte(clean) {
			continue
		}
		spec := ":(top,glob)" + clean
		if seen[spec] {
			continue
		}
		seen[spec] = true
		allSpecs = append(allSpecs, spec)
	}
	return allSpecs
}

type protectedDiffOpts struct {
	includeLastCommit bool
	includeLastStash  bool
}

// protectedDiffResult lists protected repository paths with uncommitted
// modifications/deletions, newly created untracked files, unpushed/branch
// committed changes, stashed changes, or a git verification error.
type protectedDiffResult struct {
	Tracked   []string
	Untracked []string
	Committed []string
	Stashed   []string
	BaseRef   string
	CheckErr  string
}

func (r protectedDiffResult) empty() bool {
	return len(r.Tracked) == 0 && len(r.Untracked) == 0 && len(r.Committed) == 0 && len(r.Stashed) == 0 && r.CheckErr == ""
}

func (r protectedDiffResult) all() []string {
	out := make([]string, 0, len(r.Tracked)+len(r.Untracked)+len(r.Committed)+len(r.Stashed))
	out = append(out, r.Tracked...)
	out = append(out, r.Untracked...)
	out = append(out, r.Committed...)
	out = append(out, r.Stashed...)
	sort.Strings(out)
	return slices.Compact(out)
}

// protectedDiffCheck runs a stateless, bounded, pathspec-scoped git check for
// unauthorized edits to protected paths under cwd (WP-ADR145: zero client-side
// state files).
func protectedDiffCheck(cwd string) protectedDiffResult {
	return protectedDiffCheckOpts(cwd, protectedDiffOpts{})
}

func gitOutputWithStderr(ctx context.Context, root string, args ...string) ([]byte, string, error) {
	cmdArgs := append([]string{"-C", root}, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...) // #nosec G204 -- fixed git subcommands and pathspecs
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return out, stderr.String(), err
}

func protectedDiffCheckOpts(cwd string, opts protectedDiffOpts) protectedDiffResult {
	root := findGitRoot(cwd)
	if root == "" {
		return protectedDiffResult{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), protectedDiffTimeout)
	defer cancel()

	var checkErr string
	recordErr := func(op string, err error, stderr string) {
		if err == nil || checkErr != "" {
			return
		}
		if ctx.Err() != nil {
			checkErr = fmt.Sprintf("%s: %v", op, ctx.Err())
			return
		}
		checkErr = fmt.Sprintf("%s: %s", op, formatGitErr(err, stderr))
	}

	globs, loadErr := loadRepoProtectedGlobsCtx(ctx, root, devProtectedGlobs)
	if loadErr != nil {
		recordErr("protected-paths", loadErr, "")
	}
	allSpecs := protectedGitPathspecs(globs)
	if len(allSpecs) == 0 {
		return protectedDiffResult{CheckErr: checkErr}
	}

	// 1. Compare HEAD against the working tree (catches unstaged edits, staged
	// edits, deletions, and renames because of --no-renames).
	diffArgs := append([]string{"diff", "HEAD", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
	out, diffStderr, err := gitOutputWithStderr(ctx, root, diffArgs...)
	var trackedRaw []string
	hasHead := err == nil
	if err == nil {
		trackedRaw = splitNUL(out)
	} else if ctx.Err() != nil {
		recordErr("git diff HEAD", ctx.Err(), diffStderr)
	} else if gitIsUnbornHead(ctx, root) {
		// Unborn HEAD (freshly initialized repo with no commits yet): check
		// staged and unstaged changes separately.
		cachedArgs := append([]string{"diff", "--cached", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
		if co, cstderr, cerr := gitOutputWithStderr(ctx, root, cachedArgs...); cerr == nil {
			trackedRaw = append(trackedRaw, splitNUL(co)...)
		} else {
			recordErr("git diff --cached", cerr, cstderr)
		}
		wtArgs := append([]string{"diff", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
		if wo, wstderr, werr := gitOutputWithStderr(ctx, root, wtArgs...); werr == nil {
			trackedRaw = append(trackedRaw, splitNUL(wo)...)
		} else {
			recordErr("git diff", werr, wstderr)
		}
	} else {
		recordErr("git diff HEAD", err, diffStderr)
	}

	// 2. Catch committed protected-file changes ahead of the branch's upstream
	// or default branch (e.g. `python3 -c ... && git commit -am tamper`).
	var committedRaw []string
	var baseRef string
	if hasHead && ctx.Err() == nil {
		if base, label := protectedBranchBase(ctx, root); base != "" {
			baseRef = label
			cArgs := append([]string{"diff", base, "HEAD", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
			if co, cstderr, cerr := gitOutputWithStderr(ctx, root, cArgs...); cerr == nil {
				committedRaw = splitNUL(co)
			} else {
				recordErr("git diff "+label+"..HEAD", cerr, cstderr)
			}
		} else if opts.includeLastCommit {
			// Single-branch local repo with no upstream/default ref: when the
			// just-finished Bash call ran a history-writing git command, inspect
			// HEAD~1..HEAD if HEAD has a parent.
			if _, _, perr := gitOutputWithStderr(ctx, root, "rev-parse", "--verify", "-q", "HEAD~1"); perr == nil {
				cArgs := append([]string{"diff", "HEAD~1", "HEAD", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
				if co, cstderr, cerr := gitOutputWithStderr(ctx, root, cArgs...); cerr == nil {
					baseRef = "HEAD~1"
					committedRaw = splitNUL(co)
				} else {
					recordErr("git diff HEAD~1..HEAD", cerr, cstderr)
				}
			} else if ctx.Err() != nil {
				recordErr("git rev-parse HEAD~1", ctx.Err(), "")
			}
		}
	}

	// 3. Catch protected edits tucked into git stash by the just-finished Bash
	// command (`python3 -c ... && git stash`). Scoped to stash commands so
	// unrelated pre-existing developer stashes never cause noise.
	var stashedRaw []string
	if opts.includeLastStash && ctx.Err() == nil {
		if _, _, serr := gitOutputWithStderr(ctx, root, "rev-parse", "--verify", "-q", "refs/stash"); serr == nil {
			if so, sstderr, showErr := gitOutputWithStderr(ctx, root, "stash", "show", "--include-untracked", "--name-only", "-z", "stash@{0}"); showErr == nil {
				stashedRaw = splitNUL(so)
			} else {
				recordErr("git stash show", showErr, sstderr)
			}
		} else if ctx.Err() != nil {
			recordErr("git rev-parse refs/stash", ctx.Err(), "")
		}
	}

	// 4. Catch brand-new untracked files under protected paths. Omit
	// --exclude-standard so gitignored protected files (e.g. CLAUDE.local.md,
	// sub/CLAUDE.local.md, .github/workflows/backdoor.yml) cannot hide behind
	// .gitignore, while explicit vendor/cache excludes skip node_modules etc.
	var untrackedRaw []string
	if ctx.Err() == nil {
		lsArgs := make([]string, 0, 5+len(allSpecs)+len(protectedUntrackedExcludes))
		lsArgs = append(lsArgs, "ls-files", "--others", "--full-name", "-z", "--")
		lsArgs = append(lsArgs, allSpecs...)
		lsArgs = append(lsArgs, protectedUntrackedExcludes...)
		if lo, lstderr, lerr := gitOutputWithStderr(ctx, root, lsArgs...); lerr == nil {
			untrackedRaw = splitNUL(lo)
		} else {
			recordErr("git ls-files", lerr, lstderr)
		}
	} else {
		recordErr("git ls-files", ctx.Err(), "")
	}

	tracked := protectedFiles(globs, normalizeGitPaths(trackedRaw))
	untracked := protectedFiles(globs, normalizeGitPaths(untrackedRaw))
	committed := protectedFiles(globs, normalizeGitPaths(committedRaw))
	stashed := protectedFiles(globs, normalizeGitPaths(stashedRaw))
	sort.Strings(tracked)
	tracked = slices.Compact(tracked)
	sort.Strings(untracked)
	untracked = slices.Compact(untracked)
	sort.Strings(committed)
	committed = slices.Compact(committed)
	sort.Strings(stashed)
	stashed = slices.Compact(stashed)

	// Avoid duplicate reporting across buckets (prefer tracked > untracked > committed > stashed).
	seen := make(map[string]bool, len(tracked)+len(untracked)+len(committed))
	for _, f := range tracked {
		seen[f] = true
	}
	untracked = slices.DeleteFunc(untracked, func(f string) bool { return seen[f] })
	for _, f := range untracked {
		seen[f] = true
	}
	committed = slices.DeleteFunc(committed, func(f string) bool { return seen[f] })
	for _, f := range committed {
		seen[f] = true
	}
	stashed = slices.DeleteFunc(stashed, func(f string) bool { return seen[f] })

	return protectedDiffResult{
		Tracked:   tracked,
		Untracked: untracked,
		Committed: committed,
		Stashed:   stashed,
		BaseRef:   baseRef,
		CheckErr:  checkErr,
	}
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
	// Local-only repo (no remote): compare feature branches and detached HEADs
	// against local main/master.
	branchOut, err := exec.CommandContext(ctx, "git", "-C", root, "symbolic-ref", "--short", "-q", "HEAD").Output() // #nosec G204 -- fixed git arguments
	curBranch := ""
	if err == nil {
		curBranch = strings.TrimSpace(string(branchOut))
	}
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
	return "", ""
}

// gitIsUnbornHead reports true only when git is working inside a valid repo
// whose HEAD is a symbolic ref pointing at an unborn branch (no commits yet).
// Timeouts, missing git, corrupt indexes, and dubious-ownership errors return
// false so callers fail closed instead of silently treating them as unborn.
func gitIsUnbornHead(ctx context.Context, root string) bool {
	if ctx.Err() != nil {
		return false
	}
	if exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--git-dir").Run() != nil || ctx.Err() != nil { // #nosec G204 -- fixed git arguments
		return false
	}
	if exec.CommandContext(ctx, "git", "-C", root, "symbolic-ref", "-q", "HEAD").Run() != nil || ctx.Err() != nil { // #nosec G204 -- fixed git arguments
		return false
	}
	return exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Run() != nil && ctx.Err() == nil // #nosec G204 -- fixed git arguments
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
		if res.CheckErr == "" {
			return ""
		}
		return fmt.Sprintf(
			"Waypoint protected-file guard: could not verify protected paths (%s). "+
				"Verify `git status` shows no unauthorized edits to protected files before continuing "+
				"(or launch with `WP_ALLOW_PROTECTED_EDITS=1` for a human-approved session).",
			res.CheckErr,
		)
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
	if len(res.Stashed) > 0 {
		revertSteps = append(revertSteps, "`git stash drop stash@{0}`")
	}
	revertHint := strings.Join(revertSteps, " or ")
	if revertHint == "" {
		revertHint = "`git checkout -- <file>`"
	}

	msg := fmt.Sprintf(
		"Waypoint protected-file guard: change detected in protected path(s): %s. "+
			"If this session made this edit unintentionally, revert with %s "+
			"(use `git restore --staged --worktree -- <file>` if staged; do NOT discard pre-existing user changes made before your session—confirm with the user instead). "+
			"If this change is genuinely needed, request maintainer approval with `wp request change` "+
			"(or launch with `WP_ALLOW_PROTECTED_EDITS=1` for a human-approved session).",
		fileList, revertHint,
	)
	if res.CheckErr != "" {
		msg += fmt.Sprintf(" (Note: protected-path verification was partial: %s.)", res.CheckErr)
	}
	return msg
}

func bashCommandTokens(cmd string) []string {
	return strings.FieldsFunc(strings.ToLower(cmd), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_'
	})
}

func bashMayWriteHistory(cmd string) bool {
	for _, tok := range bashCommandTokens(cmd) {
		switch tok {
		case "commit", "ci", "cherry-pick", "merge", "rebase", "am", "revert":
			return true
		}
	}
	return false
}

func bashMayStash(cmd string) bool {
	for _, tok := range bashCommandTokens(cmd) {
		if tok == "stash" {
			return true
		}
	}
	return false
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
	var opts protectedDiffOpts
	if in.ToolName == harness.ToolBash {
		var bi struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(in.ToolInput, &bi) == nil {
			opts.includeLastCommit = bashMayWriteHistory(bi.Command)
			opts.includeLastStash = bashMayStash(bi.Command)
		}
	} else {
		// Direct file-edit tool (Write/Edit/MultiEdit/NotebookEdit): skip git
		// diff when every target path is known and non-protected.
		targets := extractEditTargets(in.ToolName, in.ToolInput)
		if len(targets) > 0 && !anyTargetProtected(cwd, targets, devProtectedGlobs) {
			return ""
		}
	}
	res := protectedDiffCheckOpts(cwd, opts)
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
		if c == nil || c.guardStopped(in.SessionID) == "" {
			over := false
			if c != nil {
				over, _ = c.fanoutSessionOver(in.SessionID)
			}
			if !over {
				applyProtectedDiffStop(c, &rep, in)
			}
		}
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
	ctx, cancel := context.WithTimeout(context.Background(), protectedDiffTimeout)
	defer cancel()
	globs, err := loadRepoProtectedGlobsCtx(ctx, root, baseGlobs)
	if err != nil {
		// Fail closed into protectedDiffCheckOpts when git fails so errors are
		// surfaced rather than skipped on direct edit tools.
		return true
	}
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
