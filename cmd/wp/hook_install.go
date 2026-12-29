package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// preferCanonicalConfigPath returns canonical when saved is empty or resolves
// to the same file as canonical (for example when pre-PR wp setup persisted a
// dotfiles symlink target in State instead of ~/.codex/hooks.json or
// ~/.gemini/settings.json). Using the harness's symlink path ensures generated
// slash-command/skill files land inside the harness directory rather than a
// dotfiles repository (WP-2795).
func preferCanonicalConfigPath(saved, canonical string) string {
	if saved == "" {
		return canonical
	}
	if canonical == "" || saved == canonical {
		return saved
	}
	canonTarget, err := filepath.EvalSymlinks(canonical)
	if err != nil {
		return saved
	}
	savedTarget := saved
	if r, err := filepath.EvalSymlinks(saved); err == nil {
		savedTarget = r
	}
	if filepath.Clean(canonTarget) == filepath.Clean(savedTarget) {
		return canonical
	}
	return saved
}

func (c *cli) recordHarnessHooks(name, path string, res harness.InstallResult, exe string, uninstall bool) {
	_ = c.updateState(func(s *State) {
		if uninstall {
			if s.HarnessHooks != nil {
				delete(s.HarnessHooks, name)
			}
			return
		}
		if s.HarnessHooks == nil {
			s.HarnessHooks = map[string]*hooksInstalled{}
		}
		a := harness.ByName(name)
		schema := 1
		if a != nil {
			schema = a.SchemaVersion()
		}
		s.HarnessHooks[name] = &hooksInstalled{Schema: schema, Exe: exe, Settings: path, NoPrompts: res.NoPrompts}
	})
}

func (c *cli) refreshHarnessHooks(adapter harness.Adapter) {
	defer func() { _ = recover() }()
	if adapter == nil || adapter.Name() == "claude" {
		c.refreshHooks()
		return
	}
	exe := hookExe()
	name := adapter.Name()
	path, ok := c.claimHookRefresh(
		exe,
		adapter.SchemaVersion(),
		func() string {
			home, _ := os.UserHomeDir()
			return adapter.ConfigPath(home, os.Getenv)
		},
		func(s *State) *hooksInstalled { return s.HarnessHooks[name] },
		func(s *State) *hooksInstalled {
			if s.HarnessHooks == nil {
				s.HarnessHooks = map[string]*hooksInstalled{}
			}
			if s.HarnessHooks[name] == nil {
				s.HarnessHooks[name] = &hooksInstalled{}
			}
			return s.HarnessHooks[name]
		},
	)
	if !ok {
		return
	}
	// Never silently rewrite hook commands for harnesses that require explicit
	// user trust (e.g. Codex /hooks), as modifying hooks.json disables them.
	// Still sync Codex's non-hook prompt/skill files when hooks are present so
	// existing installs receive slash commands without invalidating /hooks trust.
	if adapter.Caps().RequiresHookTrust {
		if name == "codex" {
			dry, err := adapter.Install(path, harness.InstallOpts{Exe: exe, KeepNoPrompts: true, OnlyIfInstalled: true, DryRun: true})
			if err == nil && dry.Present {
				if _, err := harness.SyncCodexSlashFiles(path, false, false); err != nil {
					return
				}
				// Re-check whether hooks.json itself still needs user-approved
				// `wp hook codex`. If only slash files were missing, record the
				// refreshed schema; otherwise heal any dotfiles target path in
				// state without advancing Schema so doctor/refresh still know
				// hooks.json needs attention.
				after, aErr := adapter.Install(path, harness.InstallOpts{Exe: exe, KeepNoPrompts: true, OnlyIfInstalled: true, DryRun: true})
				if aErr == nil && after.Present && !after.Changed {
					c.recordHarnessHooks(name, path, after, exe, false)
				} else {
					_ = c.updateState(func(s *State) {
						if s.HarnessHooks != nil && s.HarnessHooks[name] != nil && s.HarnessHooks[name].Settings != path {
							s.HarnessHooks[name].Settings = path
						}
					})
				}
			}
		}
		return
	}
	res, err := installHarnessHooks(adapter, path, harness.InstallOpts{Exe: exe, KeepNoPrompts: true, OnlyIfInstalled: true})
	if err != nil || !res.Present {
		return
	}
	if name == "antigravity" && !res.Disabled {
		if _, err := syncAntigravityHookSkills(false, false); err != nil {
			return
		}
	}
	c.recordHarnessHooks(name, path, res, exe, false)
}

func hookInstallHarnessCmd(c *cli, harnessName string, args []string) error {
	fs := c.flags()
	uninstall := fs.Bool("uninstall", false, "remove the hooks")
	noPrompts := fs.Bool("no-prompts", false, "leave prompt text out of the reports")
	force := fs.Bool("force", false, "allow installing hooks pointing at a temporary or worktree wp binary")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	adapter := harness.ByName(harnessName)
	if adapter == nil {
		return fmt.Errorf("unknown harness %q", harnessName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := adapter.ConfigPath(home, os.Getenv)
	if path == "" {
		return fmt.Errorf("could not determine hook config path for %s", adapter.Label())
	}
	exe := hookExe()
	var res harness.InstallResult
	if *force {
		res, err = adapter.Install(path, harness.InstallOpts{Exe: exe, NoPrompts: *noPrompts, Uninstall: *uninstall})
	} else {
		res, err = installHarnessHooks(adapter, path, harness.InstallOpts{Exe: exe, NoPrompts: *noPrompts, Uninstall: *uninstall})
	}
	if err != nil {
		return err
	}
	if adapter.Name() == "antigravity" {
		ch, err := syncAntigravityHookSkills(*uninstall, false)
		if err != nil {
			return err
		}
		res.Changed = res.Changed || ch
	}
	c.recordHarnessHooks(adapter.Name(), path, res, exe, *uninstall)
	if !res.Changed {
		if *uninstall {
			c.println(adapter.Label() + " hooks weren't installed.")
		} else {
			c.println(adapter.Label() + " hooks are already installed in " + res.Path + ".")
		}
		return nil
	}
	if res.Backup != "" {
		c.println("Backed up", res.Path, "to", res.Backup)
	}
	if *uninstall {
		c.println("Removed the Waypoint hooks from", res.Path)
	} else {
		c.println("Installed " + adapter.Label() + " hooks in " + res.Path + ".")
		if adapter.Caps().RequiresHookTrust {
			c.println("Run /hooks in " + adapter.Label() + " to approve the new or updated hooks before they run.")
		}
		if res.NoPrompts {
			c.println("Prompts are not sent.")
		}
		for _, n := range res.Notes {
			c.println("Also: " + n + ".")
		}
	}
	return nil
}

func hookAllCmd(c *cli, args []string) error {
	fs := c.flags()
	uninstall := fs.Bool("uninstall", false, "remove the hooks")
	noPrompts := fs.Bool("no-prompts", false, "leave prompt text out of the reports")
	force := fs.Bool("force", false, "allow installing hooks pointing at a temporary or worktree wp binary")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	var pass []string
	if *uninstall {
		pass = append(pass, "--uninstall")
	}
	if *noPrompts {
		pass = append(pass, "--no-prompts")
	}
	if *force {
		pass = append(pass, "--force")
	}
	found := 0
	var errs []error
	for _, a := range harness.All() {
		if !harnessInstalledFn(a) {
			continue
		}
		found++
		var err error
		if a.Name() == "claude" {
			err = hookClaude(c, pass)
		} else {
			err = hookInstallHarnessCmd(c, a.Name(), pass)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Label(), err))
		}
	}
	if found == 0 {
		c.println("No supported coding-agent harnesses found on this machine.")
	}
	return errors.Join(errs...)
}
