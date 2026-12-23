package core

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// depManifestLockfiles pairs dependency manifests with the lockfiles that
// package managers regenerate from them (WP-2219).
var depManifestLockfiles = map[string][]string{
	"pyproject.toml": {"uv.lock", "poetry.lock"},
	"package.json":   {"package-lock.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"},
	"go.mod":         {"go.sum"},
	"Cargo.toml":     {"Cargo.lock"},
}

// lockfileProtectedGlobs are the lockfile entries in protectedPaths. Used to
// build nonLockfileProtectedPaths so lockfile exemptions can never weaken CI
// configuration or secret protections.
var lockfileProtectedGlobs = map[string]bool{
	"**/package-lock.json": true,
	"**/yarn.lock":         true,
	"**/pnpm-lock.yaml":    true,
	"**/bun.lock":          true,
	"**/bun.lockb":         true,
	"**/go.sum":            true,
	"**/Cargo.lock":        true,
	"**/poetry.lock":       true,
	"**/uv.lock":           true,
	"**/Pipfile.lock":      true,
	"**/Gemfile.lock":      true,
	"**/composer.lock":     true,
}

var nonLockfileProtectedPaths = func() []string {
	var out []string
	for _, g := range protectedPaths {
		if !lockfileProtectedGlobs[g] {
			out = append(out, g)
		}
	}
	return out
}()

// isDependencyUpdateBranch reports whether ref is an automated dependency-update
// branch (Renovate or Dependabot; WP-2219).
func isDependencyUpdateBranch(ref string) bool {
	r := strings.ToLower(strings.TrimSpace(ref))
	return strings.HasPrefix(r, "renovate/") || strings.HasPrefix(r, "dependabot/")
}

// depUpdateExemptLockfiles returns the clean, repo-relative lockfile paths a
// babysitting round may regenerate on pr without a human push gate (WP-2219).
// Only applies to non-outside dependency-update branches (renovate/*,
// dependabot/*) whose diff files are known and already modify the matching
// manifest in the same directory (or in a subdirectory of a workspace whose
// ancestor lockfile the PR also modifies). Never exempts anything matching a
// non-lockfile protected path (CI workflows, secrets, .env, keys).
func depUpdateExemptLockfiles(pr *PullRequest) []string {
	if pr == nil || pr.Outside || pr.isMirrored() || !isDependencyUpdateBranch(pr.HeadRef) || !pr.filesKnown || pr.tooLarge || len(pr.files) == 0 {
		return nil
	}
	touched := make(map[string]bool, len(pr.files))
	for _, raw := range pr.files {
		if clean, ok := cleanRepoRelPath(raw); ok {
			touched[clean] = true
		}
	}
	seen := map[string]bool{}
	add := func(p string) {
		if !safeExemptLockfilePath(p) || seen[p] {
			return
		}
		seen[p] = true
	}
	for f := range touched {
		locks, ok := depManifestLockfiles[path.Base(f)]
		if !ok {
			continue
		}
		dir := path.Dir(f)
		for _, lf := range locks {
			add(joinRepoRel(dir, lf))
		}
		// Workspace manifests in subdirectories may drive a lockfile at an
		// ancestor directory (e.g. repo root) when the PR already touches it.
		for anc := dir; anc != "." && anc != ""; {
			next := path.Dir(anc)
			if next == anc {
				break
			}
			anc = next
			for _, lf := range locks {
				cand := joinRepoRel(anc, lf)
				if touched[cand] {
					add(cand)
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func cleanRepoRelPath(raw string) (string, bool) {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "\x00\r\n\\") {
		return "", false
	}
	c := path.Clean(raw)
	if c == "." || c == "" || c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, "/") {
		return "", false
	}
	return c, true
}

func joinRepoRel(dir, name string) string {
	if dir == "" || dir == "." {
		return name
	}
	return dir + "/" + name
}

// safeExemptLockfilePath checks that p is a plain literal repo-relative path
// (no glob metacharacters, traversal, or control characters) that fits
// checkRunnerInput's 200-char limit with its leading "!" and does not match
// any non-lockfile protected path (CI workflows, secrets, .env, keys).
func safeExemptLockfilePath(p string) bool {
	if p == "" || len(p) >= 200 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "*?[]{}\x00\r\n\\") {
		return false
	}
	if slices.Contains(strings.Split(p, "/"), "..") || slices.Contains(strings.Split(p, "/"), ".") {
		return false
	}
	return len(protectedTouched(nonLockfileProtectedPaths, []string{p})) == 0
}

// babysitProtectPaths returns the ProtectPaths slice for a babysitting round
// on pr, along with any dependency-update lockfiles exempted for this PR
// (WP-2219). Respects checkRunnerInput's 100-pattern limit.
func babysitProtectPaths(pr *PullRequest) (globs, exemptLocks []string) {
	globs = slices.Clone(protectedPaths)
	candidates := depUpdateExemptLockfiles(pr)
	if len(candidates) == 0 {
		return globs, nil
	}
	const maxProtectPaths = 100
	room := maxProtectPaths - len(globs)
	if room <= 0 {
		return globs, nil
	}
	if len(candidates) > room {
		candidates = candidates[:room]
	}
	for _, lock := range candidates {
		globs = append(globs, "!"+lock)
	}
	return globs, candidates
}

// babysitExemptLockfiles returns the exact capped lockfile exemption list used
// by babysitProtectPaths, so prompts and judgeHeld stay aligned with the
// runner's ProtectPaths cap.
func babysitExemptLockfiles(pr *PullRequest) []string {
	_, exempt := babysitProtectPaths(pr)
	return exempt
}

// depLockfilePromptRule describes lockfile and protected-file handling for a
// babysit round prompt (WP-2219, WP-ADR169).
func depLockfilePromptRule(exemptLocks []string, assessor bool) string {
	const protectedGuidance = "a merge conflict there settled by keeping both sides' lines is the merge's own and goes. Any other change there is checked independently against the repository and CI's logs, and rejected if this pull request's own change doesn't need it or it could weaken what CI checks or reach secrets. So edit those files only when this pull request's change needs it. Don't edit CI, workflows or runner scripts to work around a failure this pull request didn't cause: diagnose it and say what CI needs fixing, and Waypoint files that as a CI task of its own."
	if len(exemptLocks) == 0 {
		if assessor {
			return "Commits that change CI configuration, lockfiles or secrets are refused."
		}
		return "Changes to CI configuration, lockfiles or secrets are held back, not pushed with the rest: " + protectedGuidance
	}
	list := strings.Join(exemptLocks, ", ")
	if assessor {
		return fmt.Sprintf("On this dependency-update pull request, regenerating the matching lockfile(s) (%s) with the package manager is allowed (never hand-edit them; run the repo's lockfile check such as `uv lock --check`, `cargo metadata --locked`, `go mod tidy -diff`, or `pnpm install --frozen-lockfile` before committing; one the runner can't verify with its package manager's own check, a package-lock.json or pnpm-lock.yaml among them, is held for a check). Commits that change CI configuration, other lockfiles or secrets are refused.", list)
	}
	return fmt.Sprintf("On this dependency-update pull request, regenerating the matching lockfile(s) (%s) with the package manager is allowed (never hand-edit them; run the repo's lockfile check such as `uv lock --check`, `cargo metadata --locked`, `go mod tidy -diff`, or `pnpm install --frozen-lockfile` before committing; one the runner can't verify with its package manager's own check, a package-lock.json or pnpm-lock.yaml among them, is held for a check). Changes to CI configuration, other lockfiles or secrets are held back, not pushed with the rest: %s", list, protectedGuidance)
}
