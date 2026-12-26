package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	antigravitySkillMarker     = ".waypoint-managed"
	antigravityHookSkillMarker = "installed by wp hook antigravity"
)

// antigravityKitSkill tracks one skill directory synced into Antigravity's
// global skills directory by wp kit sync (WP-2537).
type antigravityKitSkill struct {
	Plugin string    `json:"plugin"`
	Commit string    `json:"commit,omitempty"`
	At     time.Time `json:"at"`
}

// antigravitySkillsDir returns the global skills directory Antigravity scans
// (~/.gemini/config/skills, or beside WP_ANTIGRAVITY_HOOKS when overridden in
// tests/custom setups, or WP_ANTIGRAVITY_SKILLS_DIR when set explicitly).
func antigravitySkillsDir() string {
	if p := strings.TrimSpace(os.Getenv("WP_ANTIGRAVITY_SKILLS_DIR")); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("WP_ANTIGRAVITY_HOOKS")); p != "" {
		return filepath.Join(filepath.Dir(p), "skills")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "config", "skills")
}

// antigravityHookSkills are fallback skills installed by `wp hook antigravity`
// so /skill:ralph and /skill:do work out of the box even before agent-kit is
// synced. If agent-kit later syncs fuller versions, those replace these cleanly.
var antigravityHookSkills = map[string]string{
	"ralph": `---
name: ralph
description: >-
  Run a progressive-disclosure self-verifying loop (/ralph) until genuinely
  done with independent verification on current HEAD.
---
<!-- installed by wp hook antigravity -->
# Ralph Loop (Progressive Disclosure)

If a Waypoint loop is not already active for this prompt, start one with ` + "`wp loop start \"<PROMPT>\"`" + `.
Own the goal end-to-end: reproduce the real problem, fix root causes directly, verify the actual end-user journey (not just unit tests or synthetic mocks), and finish only when the requester would genuinely be satisfied.
Waypoint's Stop hook progressively discloses deterministic checks (` + "`wp loop check`" + `) and fresh-context independent verification (` + "`wp loop verify-prompt`" + ` + ` + "`wp loop record`" + `) when you finish.
`,
	"do": `---
name: do
description: >-
  Claim a Waypoint task (/do KEY), implement, independently verify against the
  literal task spec, and ship cleanly.
---
<!-- installed by wp hook antigravity -->
# Do Task End-to-End

If a Waypoint loop is not already active for this task, start one with ` + "`wp loop start --task <KEY>`" + `.
Claim the task (` + "`wp next <KEY> --no-worktree`" + ` if already in a worktree, otherwise ` + "`wp next <KEY>`" + `), own the full problem end-to-end, prove fixes with behavioral tests and real verification, and finish only when the task author would genuinely be satisfied.
Waypoint's Stop hook progressively discloses deterministic checks, fresh-context independent verification, and ` + "`wp ship`" + `.
`,
	"wp": `---
name: wp
description: >-
  Run Waypoint session slash commands (/wp help, btw, exe, next, stop,
  continue, status, review, keep) handled directly by Waypoint's PreInvocation hook.
---
<!-- installed by wp hook antigravity -->
# Waypoint Session Commands (/wp)

` + wpHelp + `
`,
}

// syncAntigravityHookSkills installs (or uninstalls) fallback loop skills into
// ~/.gemini/config/skills/ without touching user-authored or kit-managed skills.
func syncAntigravityHookSkills(uninstall, dryRun bool) (bool, error) {
	dir := antigravitySkillsDir()
	if dir == "" {
		return false, nil
	}
	changed := false
	for name, body := range antigravityHookSkills {
		skillDir := filepath.Join(dir, name)
		skillFile := filepath.Join(skillDir, "SKILL.md")
		if _, err := os.Stat(filepath.Join(skillDir, antigravitySkillMarker)); err == nil {
			// Managed by wp kit sync; leave it to kit sync.
			continue
		}
		old, err := os.ReadFile(skillFile) // #nosec G304 -- user's Antigravity skills dir
		ours := err == nil && strings.Contains(string(old), antigravityHookSkillMarker)
		switch {
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return changed, err
		case uninstall:
			if !ours {
				continue
			}
			changed = true
			if !dryRun {
				_ = os.RemoveAll(skillDir)
			}
		case err == nil && (!ours || string(old) == body):
			continue
		default:
			changed = true
			if !dryRun {
				if err := os.MkdirAll(skillDir, 0o700); err != nil {
					return changed, err
				}
				if err := os.WriteFile(skillFile, []byte(body), 0o600); err != nil { // #nosec G703 -- user's Antigravity skills dir
					return changed, err
				}
			}
		}
	}
	return changed, nil
}

// marketplaceRoot finds a local directory containing the kit marketplace's
// plugins/ tree: first Claude Code's known_marketplaces.json installLocation,
// else a Waypoint-managed clone cache under <wp-config>/kits/<marketplace>.
func (c *cli) marketplaceRoot(ctx context.Context, want kitWant, ensureClone bool) (string, error) {
	if want.Marketplace == "" {
		return "", nil
	}
	if strings.HasPrefix(want.GitURL, "dir:") {
		p := strings.TrimPrefix(want.GitURL, "dir:")
		if st, err := os.Stat(filepath.Join(p, "plugins")); err == nil && st.IsDir() {
			return p, nil
		}
	}
	cfg := claudeConfigDir()
	var known map[string]struct {
		InstallLocation string `json:"installLocation"`
	}
	if b, err := os.ReadFile(filepath.Join(cfg, "plugins", "known_marketplaces.json")); err == nil && json.Unmarshal(b, &known) == nil { // #nosec G304 -- Claude Code marketplace registry
		if m, ok := known[want.Marketplace]; ok && m.InstallLocation != "" {
			if st, err := os.Stat(filepath.Join(m.InstallLocation, "plugins")); err == nil && st.IsDir() {
				return m.InstallLocation, nil
			}
		}
	}
	if strings.HasPrefix(want.GitURL, "dir:") {
		p := strings.TrimPrefix(want.GitURL, "dir:")
		if st, err := os.Stat(filepath.Join(p, "plugins")); err == nil && st.IsDir() {
			return p, nil
		}
	}
	base := c.dir
	if base == "" {
		var err error
		if base, err = configDir(); err != nil {
			return "", err
		}
	}
	cacheDir := filepath.Join(base, "kits", want.Marketplace)
	if st, err := os.Stat(filepath.Join(cacheDir, "plugins")); err == nil && st.IsDir() {
		if ensureClone && want.GitURL != "" && (want.Commit == "" || gitHead(cacheDir) != want.Commit) {
			_ = exec.CommandContext(ctx, "git", "-C", cacheDir, "pull", "--ff-only", "--quiet").Run() // #nosec G204 -- fixed git pull on cache
		}
		return cacheDir, nil
	}
	if !ensureClone || want.GitURL == "" {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(cacheDir), 0o700); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "clone", "--depth", "1", "--quiet", want.GitURL, cacheDir) // #nosec G204 -- configured kit git_url
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("clone kit for antigravity: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	return cacheDir, nil
}

// antigravityKitNeedsSync reports whether Antigravity is installed, a local
// marketplace tree has syncable non-user-owned skills, and any wanted skill is
// missing on disk or behind want.Commit.
func (c *cli) antigravityKitNeedsSync(want kitWant) bool {
	if !harnessInstalledFn(harness.ByName("antigravity")) {
		return false
	}
	destRoot := antigravitySkillsDir()
	if destRoot == "" || len(want.Plugins) == 0 {
		return false
	}
	kitRoot, err := c.marketplaceRoot(context.Background(), want, false)
	if err != nil || kitRoot == "" {
		return false
	}
	for _, plugin := range want.Plugins {
		skillsBase := filepath.Join(kitRoot, "plugins", plugin, "skills")
		entries, err := os.ReadDir(skillsBase)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if _, err := os.Stat(filepath.Join(skillsBase, e.Name(), "SKILL.md")); err != nil {
				continue
			}
			dstDir := filepath.Join(destRoot, e.Name())
			meta := c.state.AntigravityKitSkills[e.Name()]
			if _, err := os.Stat(dstDir); err == nil {
				_, hasMarker := os.Stat(filepath.Join(dstDir, antigravitySkillMarker))
				oldSkill, readErr := os.ReadFile(filepath.Join(dstDir, "SKILL.md")) // #nosec G304 -- user's Antigravity skills dir
				isHookStub := readErr == nil && strings.Contains(string(oldSkill), antigravityHookSkillMarker)
				if hasMarker != nil && !isHookStub {
					// User-authored skill (including one that replaced a previously
					// managed skill) — skip, never triggers re-sync.
					continue
				}
				if meta != nil && (want.Commit == "" || meta.Commit == want.Commit) && hasMarker == nil {
					continue
				}
				return true
			}
			// Skill missing on disk: needs sync.
			return true
		}
	}
	return false
}

// syncAntigravityKitSkills syncs skills from the kit plugins enabled for this
// checkout into Antigravity's global skills directory (~/.gemini/config/skills)
// when Antigravity is installed. User-authored skills are never overwritten.
// When allowClone is false (Claude Code manages the marketplace clone), only an
// already-present local marketplace directory is read.
func (c *cli) syncAntigravityKitSkills(ctx context.Context, want kitWant, checkOnly, allowClone bool) (synced []string, errs []error) {
	if !harnessInstalledFn(harness.ByName("antigravity")) {
		return nil, nil
	}
	destRoot := antigravitySkillsDir()
	if destRoot == "" || len(want.Plugins) == 0 {
		return nil, nil
	}
	kitRoot, err := c.marketplaceRoot(ctx, want, !checkOnly && allowClone)
	if err != nil {
		return nil, []error{err}
	}
	if kitRoot == "" {
		return nil, nil
	}

	type skillSrc struct {
		name   string
		plugin string
		dir    string
	}
	var sources []skillSrc
	seen := map[string]bool{}
	for _, plugin := range want.Plugins {
		skillsBase := filepath.Join(kitRoot, "plugins", plugin, "skills")
		entries, err := os.ReadDir(skillsBase)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			srcDir := filepath.Join(skillsBase, e.Name())
			if _, err := os.Stat(filepath.Join(srcDir, "SKILL.md")); err != nil {
				continue
			}
			if seen[e.Name()] {
				continue
			}
			seen[e.Name()] = true
			sources = append(sources, skillSrc{name: e.Name(), plugin: plugin, dir: srcDir})
		}
	}
	if len(sources) == 0 {
		return nil, nil
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].name < sources[j].name })

	if !checkOnly {
		if err := os.MkdirAll(destRoot, 0o700); err != nil {
			return nil, []error{err}
		}
	}
	commit := cmpStr(want.Commit, gitHead(kitRoot))
	updated := map[string]*antigravityKitSkill{}
	for _, s := range sources {
		dstDir := filepath.Join(destRoot, s.name)
		// Never overwrite a user-authored skill that lacks our marker (even if
		// previously tracked, e.g. user replaced a managed skill with their own).
		if !antigravitySkillReplaceable(dstDir) {
			continue
		}
		if checkOnly {
			if _, hasMarker := os.Stat(filepath.Join(dstDir, antigravitySkillMarker)); hasMarker == nil {
				meta := c.state.AntigravityKitSkills[s.name]
				if meta != nil && meta.Plugin == s.plugin && (commit == "" || meta.Commit == commit) {
					srcBody, sErr := os.ReadFile(filepath.Join(s.dir, "SKILL.md"))  // #nosec G304 -- local kit skill source
					dstBody, dErr := os.ReadFile(filepath.Join(dstDir, "SKILL.md")) // #nosec G304 -- user's Antigravity skills dir
					if sErr == nil && dErr == nil && string(srcBody) == string(dstBody) {
						continue
					}
				}
			}
			synced = append(synced, s.name)
			continue
		}
		synced = append(synced, s.name)
		if err := copySkillDir(s.dir, dstDir, s.plugin, commit); err != nil {
			errs = append(errs, fmt.Errorf("antigravity skill %s: %w", s.name, err))
			continue
		}
		updated[s.name] = &antigravityKitSkill{Plugin: s.plugin, Commit: commit, At: time.Now()}
	}

	// Prune previously managed skills whose plugin was removed from the kit
	// entirely (never pruning skills belonging to another repo's plugin).
	if !checkOnly && (len(updated) > 0 || len(want.All) > 0) {
		_ = c.updateState(func(st *State) {
			if st.AntigravityKitSkills == nil {
				st.AntigravityKitSkills = map[string]*antigravityKitSkill{}
			}
			for name, meta := range updated {
				st.AntigravityKitSkills[name] = meta
			}
			if len(want.All) > 0 {
				for name, meta := range st.AntigravityKitSkills {
					if meta == nil {
						delete(st.AntigravityKitSkills, name)
						continue
					}
					if !slices.Contains(want.All, meta.Plugin) {
						dst := filepath.Join(destRoot, name)
						// Only remove directories that still carry our ownership marker;
						// if the user replaced it with a hand-authored skill, leave it alone.
						if _, err := os.Stat(filepath.Join(dst, antigravitySkillMarker)); err == nil {
							if err := os.RemoveAll(dst); err != nil {
								errs = append(errs, fmt.Errorf("remove obsolete antigravity skill %s: %w", name, err))
								continue
							}
						}
						delete(st.AntigravityKitSkills, name)
					}
				}
			}
		})
	}
	return synced, errs
}

// antigravitySkillReplaceable reports whether dstDir may be replaced by a kit
// skill: it is absent, carries our ownership marker, or is a hook stub.
func antigravitySkillReplaceable(dstDir string) bool {
	if _, err := os.Stat(dstDir); err != nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dstDir, antigravitySkillMarker)); err == nil {
		return true
	}
	oldSkill, err := os.ReadFile(filepath.Join(dstDir, "SKILL.md")) // #nosec G304 -- user's Antigravity skills dir
	return err == nil && strings.Contains(string(oldSkill), antigravityHookSkillMarker)
}

func copySkillDir(srcDir, dstDir, plugin, commit string) error {
	parent := filepath.Dir(dstDir)
	tmp, err := os.MkdirTemp(parent, ".wp-skill-*")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmp)
		}
	}()
	// Enumerate and read through one os.Root so a symlink swapped in during the
	// walk cannot redirect a read outside srcDir (gosec G122, CWE-367) and the
	// listing and the opens see the same directory.
	root, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." {
			return nil
		}
		if d.Name() == "__pycache__" || strings.HasPrefix(d.Name(), ".git") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		// Symlinks and special files (FIFOs, sockets) are not copied; opening a
		// FIFO would block the sync forever.
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := root.Open(filepath.FromSlash(rel))
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		// root.Open follows symlinks that stay inside srcDir: refuse an entry
		// swapped since the walk checked it, or content the walk skips (.git)
		// could be copied under this name.
		opened, err := in.Stat()
		if err != nil {
			return err
		}
		if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			return fmt.Errorf("%s changed while being copied", rel)
		}
		mode := info.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) // #nosec G304 -- temp staging dir
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
	if err != nil {
		return err
	}
	marker := fmt.Sprintf("plugin=%s\ncommit=%s\n", plugin, commit)
	if err := os.WriteFile(filepath.Join(tmp, antigravitySkillMarker), []byte(marker), 0o600); err != nil {
		return err
	}
	// The copy can take a while: recheck that the user has not replaced the
	// managed skill with their own since the caller looked.
	if !antigravitySkillReplaceable(dstDir) {
		return fmt.Errorf("%s was replaced by a user-authored skill during the copy; leaving it alone", dstDir)
	}
	var backup string
	if _, err := os.Lstat(dstDir); err == nil {
		bDir, bErr := os.MkdirTemp(parent, ".wp-skill-bak-*")
		if bErr != nil {
			return bErr
		}
		_ = os.Remove(bDir)
		if err := os.Rename(dstDir, bDir); err != nil {
			return err
		}
		backup = bDir
	}
	if err := os.Rename(tmp, dstDir); err != nil {
		if backup != "" {
			_ = os.Rename(backup, dstDir)
		}
		return err
	}
	cleanup = false
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return nil
}
