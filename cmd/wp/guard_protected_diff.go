package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	// hook invocation so a stalled filesystem can never hold a coding-agent
	// hook open while giving normal repositories ample headroom (well under
	// the 5s hook timeout). Normal pathspec-scoped queries finish in <50ms.
	protectedDiffTimeout = 2 * time.Second
	// maxProtectedPathsFile bounds an optional repo .waypoint/protected-paths file.
	maxProtectedPathsFile = 64 << 10
)

// devProtectedGlobs are the repository paths guarded at dev-time by the
// stateless PostToolUse/Stop working-tree git-diff backstop (WP-2517 / WP-ADR175).
// They cover CI/pipeline definitions, pre-push hooks, core agent instruction
// files (replacing the retired .claude/hooks/protect_files.py), and repo-level
// harness hook/config files. Lockfiles are intentionally excluded so normal
// development (go mod tidy, npm install) is never disrupted.
//
// Defense-in-depth boundary:
//   - PreToolUse (evalProtectedPreTool): immediate feedback/deny on direct
//     Write/Edit/MultiEdit/NotebookEdit calls targeting protected paths.
//   - PostToolUse / Stop (protectedDiffCheck): stateless working-tree, index,
//     and untracked backstop (zero client-side state files, WP-ADR145) catching
//     arbitrary shell/interpreter writes (python3 -c, perl -pi, sed -i, etc.).
//   - Delivery boundary (WP-ADR138: runner_agent, runner_push, babysit_protected):
//     unbypassable enforcement for committed changes relative to the exact
//     job/PR base commit.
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

// findGitRoot walks up from dir looking for a valid .git directory (containing
// HEAD and objects/) or gitdir pointer file (linked worktree/submodule)
// without spawning a git subprocess. Returns "" outside any real git work tree.
func findGitRoot(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	d := filepath.Clean(dir)
	for {
		if isValidGitEntry(filepath.Join(d, ".git")) {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

func isValidGitEntry(gitPath string) bool {
	fi, err := os.Stat(gitPath)
	if err != nil {
		return false
	}
	if !fi.IsDir() {
		f, err := os.Open(gitPath) // #nosec G304 -- .git pointer file in workspace
		if err != nil {
			return false
		}
		defer func() { _ = f.Close() }()
		buf, err := io.ReadAll(io.LimitReader(f, 512))
		return err == nil && strings.HasPrefix(strings.TrimSpace(string(buf)), "gitdir:")
	}
	headInfo, err := os.Stat(filepath.Join(gitPath, "HEAD"))
	if err != nil || headInfo.IsDir() {
		return false
	}
	objInfo, err := os.Stat(filepath.Join(gitPath, "objects"))
	return err == nil && objInfo.IsDir()
}

func protectedGitCmd(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmdArgs := append([]string{"-C", root}, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...) // #nosec G204 -- fixed git subcommands and pathspecs
	// Force C locale, non-interactive mode, and no optional index locks so git
	// output and exit behavior are deterministic regardless of user locale.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANGUAGE=", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	return cmd
}

func gitOutputWithStderr(ctx context.Context, root string, args ...string) ([]byte, string, error) {
	cmd := protectedGitCmd(ctx, root, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return out, stderr.String(), err
}

// loadRepoProtectedGlobsCtx returns base plus any additional positive globs
// configured in the committed HEAD:.waypoint/protected-paths blob. Reading
// strictly from HEAD via exit-code-based git ls-tree + cat-file (never the
// working tree and never locale-dependent stderr matching) ensures an agent
// cannot self-whitelist protected paths or disable them by deleting/editing
// the working-tree file.
func loadRepoProtectedGlobsCtx(ctx context.Context, repoRoot string, base []string) ([]string, error) {
	globs := slices.Clone(base)
	if repoRoot == "" {
		return globs, nil
	}
	out, stderr, err := gitOutputWithStderr(ctx, repoRoot, "ls-tree", "-z", "HEAD", "--", ".waypoint/protected-paths")
	if err != nil {
		if ctx.Err() != nil {
			return globs, fmt.Errorf("reading HEAD:.waypoint/protected-paths: %w", ctx.Err())
		}
		if gitIsUnbornHead(ctx, repoRoot) {
			return globs, nil
		}
		return globs, fmt.Errorf("reading HEAD:.waypoint/protected-paths: %s", formatGitErr(err, stderr))
	}
	oid, ok := parseLsTreeBlobOID(out)
	if !ok {
		return globs, nil
	}
	raw, catStderr, catErr := gitOutputWithStderr(ctx, repoRoot, "cat-file", "blob", oid)
	if catErr != nil {
		if ctx.Err() != nil {
			return globs, fmt.Errorf("reading HEAD:.waypoint/protected-paths: %w", ctx.Err())
		}
		return globs, fmt.Errorf("reading HEAD:.waypoint/protected-paths: %s", formatGitErr(catErr, catStderr))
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

// parseLsTreeBlobOID extracts the blob object ID from `git ls-tree -z` output
// (`<mode> <type> <oid>\t<path>\x00`), ignoring non-regular entries (symlinks,
// trees, submodules).
func parseLsTreeBlobOID(out []byte) (string, bool) {
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, _, hasTab := bytes.Cut(rec, []byte{'\t'})
		if !hasTab {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) == 3 && fields[1] == "blob" && fields[0] != "120000" && fields[2] != "" {
			return fields[2], true
		}
	}
	return "", false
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
// pathspecs, splitting root-anchored specs (whose first path segment is a
// literal directory/file name, e.g. `.github/**`, `CLAUDE.local.md`) from
// tree-wide specs (whose first segment contains wildcards, e.g. `**/AGENTS.md`).
// Splitting lets untracked checks inspect anchored protected paths without
// `--exclude-standard` (catching gitignored root/protected-dir files in <10ms
// without walking ignored build trees) while tree-wide globs use git's native
// `--exclude-standard` so dist/, build/, coverage/, node_modules/, etc. are
// never traversed.
func protectedGitPathspecs(globs []string) (allSpecs, anchoredSpecs, treeWideSpecs []string) {
	seen := map[string]bool{}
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
		first, _, _ := strings.Cut(clean, "/")
		if strings.ContainsAny(first, "*?[") {
			treeWideSpecs = append(treeWideSpecs, spec)
		} else {
			anchoredSpecs = append(anchoredSpecs, spec)
		}
	}
	return allSpecs, anchoredSpecs, treeWideSpecs
}

// protectedDiffResult lists protected repository paths with uncommitted
// tracked/staged changes, newly created untracked files, or a git verification
// error.
type protectedDiffResult struct {
	Tracked   []string
	Untracked []string
	CheckErr  string
}

func (r protectedDiffResult) empty() bool {
	return len(r.Tracked) == 0 && len(r.Untracked) == 0 && r.CheckErr == ""
}

func (r protectedDiffResult) all() []string {
	out := make([]string, 0, len(r.Tracked)+len(r.Untracked))
	out = append(out, r.Tracked...)
	out = append(out, r.Untracked...)
	sort.Strings(out)
	return slices.Compact(out)
}

// protectedDiffCheck runs a stateless, bounded, pathspec-scoped git check for
// uncommitted/untracked edits to protected paths under cwd (WP-ADR145: zero
// client-side state files).
func protectedDiffCheck(cwd string) protectedDiffResult {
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
	allSpecs, anchoredSpecs, treeWideSpecs := protectedGitPathspecs(globs)
	if len(allSpecs) == 0 {
		return protectedDiffResult{CheckErr: checkErr}
	}

	// 1. Compare HEAD against the working tree and index (catches unstaged
	// edits, staged edits, deletions, and renames because of --no-renames).
	diffArgs := append([]string{"diff", "HEAD", "--name-only", "--no-renames", "-z", "--"}, allSpecs...)
	out, diffStderr, err := gitOutputWithStderr(ctx, root, diffArgs...)
	var trackedRaw []string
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

	// 2. Catch brand-new untracked files under anchored protected paths without
	// --exclude-standard (catches gitignored root files like CLAUDE.local.md
	// and files inside .github/**, .forgejo/**, .claude/hooks/** without
	// traversing unrelated ignored build trees).
	var untrackedRaw []string
	if len(anchoredSpecs) > 0 {
		if ctx.Err() == nil {
			lsArgs := make([]string, 0, 5+len(anchoredSpecs))
			lsArgs = append(lsArgs, "ls-files", "--others", "--full-name", "-z", "--")
			lsArgs = append(lsArgs, anchoredSpecs...)
			if lo, lstderr, lerr := gitOutputWithStderr(ctx, root, lsArgs...); lerr == nil {
				untrackedRaw = append(untrackedRaw, splitNUL(lo)...)
			} else {
				recordErr("git ls-files", lerr, lstderr)
			}
		} else {
			recordErr("git ls-files", ctx.Err(), "")
		}
	}

	// 3. Catch brand-new untracked files matching tree-wide globs (**/AGENTS.md,
	// **/CLAUDE.md, **/CLAUDE.local.md) with --exclude-standard so git skips
	// ignored trees (dist/, build/, coverage/, node_modules/, vendor/, etc.)
	// natively.
	if len(treeWideSpecs) > 0 {
		if ctx.Err() == nil {
			lsArgs := make([]string, 0, 6+len(treeWideSpecs))
			lsArgs = append(lsArgs, "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--")
			lsArgs = append(lsArgs, treeWideSpecs...)
			if lo, lstderr, lerr := gitOutputWithStderr(ctx, root, lsArgs...); lerr == nil {
				untrackedRaw = append(untrackedRaw, splitNUL(lo)...)
			} else {
				recordErr("git ls-files", lerr, lstderr)
			}
		} else {
			recordErr("git ls-files", ctx.Err(), "")
		}
	}

	tracked := protectedFiles(globs, normalizeGitPaths(trackedRaw))
	untracked := protectedFiles(globs, normalizeGitPaths(untrackedRaw))
	sort.Strings(tracked)
	tracked = slices.Compact(tracked)
	sort.Strings(untracked)
	untracked = slices.Compact(untracked)

	// Avoid duplicate reporting across buckets (prefer tracked > untracked).
	if len(tracked) > 0 && len(untracked) > 0 {
		seen := make(map[string]bool, len(tracked))
		for _, f := range tracked {
			seen[f] = true
		}
		untracked = slices.DeleteFunc(untracked, func(f string) bool { return seen[f] })
	}

	return protectedDiffResult{
		Tracked:   tracked,
		Untracked: untracked,
		CheckErr:  checkErr,
	}
}

// gitIsUnbornHead reports true only when git is working inside a valid repo
// whose HEAD is a symbolic ref pointing at an unborn branch (no commits yet).
// Timeouts, missing git, corrupt indexes, and dubious-ownership errors return
// false so callers fail closed instead of silently treating them as unborn.
func gitIsUnbornHead(ctx context.Context, root string) bool {
	if ctx.Err() != nil {
		return false
	}
	if protectedGitCmd(ctx, root, "rev-parse", "--git-dir").Run() != nil || ctx.Err() != nil {
		return false
	}
	if protectedGitCmd(ctx, root, "symbolic-ref", "-q", "HEAD").Run() != nil || ctx.Err() != nil {
		return false
	}
	return protectedGitCmd(ctx, root, "rev-parse", "--verify", "-q", "HEAD").Run() != nil && ctx.Err() == nil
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
	if in.ToolName != harness.ToolBash {
		// Direct file-edit tool (Write/Edit/MultiEdit/NotebookEdit): skip git
		// diff when every target path is known and non-protected.
		targets := extractEditTargets(in.ToolName, in.ToolInput)
		if len(targets) > 0 && !anyTargetProtected(cwd, targets, devProtectedGlobs) {
			return ""
		}
	}
	res := protectedDiffCheck(cwd)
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
// emits only SystemMessage (displayed by harnesses with Caps().StopSystemMessage)
// so a session neither coerces reverting pre-existing human WIP nor enters an
// infinite Stop loop.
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
		// Fail closed into protectedDiffCheck when git fails so errors are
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
func evalProtectedPreTool(in hookEventInput) (harness.Reply, *guardHit, bool) {
	mode := guardMode()
	if mode == "off" || protectedEditsAllowed() {
		return harness.Reply{}, nil, false
	}
	switch in.ToolName {
	case harness.ToolWrite, harness.ToolEdit, harness.ToolMultiEdit, harness.ToolNotebookEdit:
	default:
		return harness.Reply{}, nil, false
	}
	targets := extractEditTargets(in.ToolName, in.ToolInput)
	if len(targets) == 0 {
		return harness.Reply{}, nil, false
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
	ctx, cancel := context.WithTimeout(context.Background(), protectedDiffTimeout)
	defer cancel()
	globs, loadErr := loadRepoProtectedGlobsCtx(ctx, root, devPreToolProtectedGlobs)

	inRepo := false
	for _, target := range targets {
		rel := protectedCandidatePath(cwd, root, realRoot, target)
		if rel == "" {
			continue
		}
		inRepo = true
		if matched := protectedFiles(globs, []string{rel}); len(matched) > 0 {
			return protectedPreToolReply(mode, in.RawEvent, protectedPreToolMessage(matched[0])),
				hit(ruleProtected, "editing a protected file", matched[0]), true
		}
	}
	if loadErr != nil && inRepo {
		msg := fmt.Sprintf(
			"Waypoint protected-file guard: could not verify repo protected paths (%s). "+
				"Verify this file is not protected in HEAD:.waypoint/protected-paths before editing "+
				"(or launch with `WP_ALLOW_PROTECTED_EDITS=1` for a human-approved session).",
			loadErr.Error(),
		)
		return protectedPreToolReply(mode, in.RawEvent, msg),
			hit(ruleProtected, "could not verify repo protected paths", strings.Join(targets, ", ")), true
	}
	return harness.Reply{}, nil, false
}

func protectedPreToolReply(mode, rawEvent, msg string) harness.Reply {
	if mode == "deny" {
		return harness.Reply{
			Event:    harness.EventPreToolUse,
			RawEvent: rawEvent,
			Decision: "deny",
			Reason:   msg,
		}
	}
	return harness.Reply{
		Event:    harness.EventPreToolUse,
		RawEvent: rawEvent,
		Context:  msg,
	}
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
