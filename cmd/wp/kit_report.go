package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
	wpredact "git.jmann.me/claude/waypoint/internal/redact"
)

var kitReportCmd = &command{
	name: "report", args: "[FLAGS]",
	summary: "send this machine's agent files and setup checks to Waypoint",
	about: `Sends ~/.claude (CLAUDE.md, agents, commands, skills, hook scripts,
settings.json with env and secret values masked), MCP server names,
~/.codex/AGENTS.md and wp setup checks to Agents → Setup, visible to you
and admins. wp kit sync and session starts send it too. --check lists
the files and checks that would be sent; with --json it includes the contents.`,
	examples: []string{"wp kit report", "wp kit report --check"},
	run:      kitReport,
}

// machineReportEvery is how often a session's start sends the report.
const machineReportEvery = 6 * time.Hour

// Bounds on what is sent (the server keeps 64 KB a file).
const (
	maxReportFile  = 64 << 10
	maxReportFiles = 300
)

type machineFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type machineCheck struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	State string `json:"state"` // ok, warn, fail
	Note  string `json:"note,omitempty"`
}

type machineReport struct {
	Machine   string         `json:"machine"`
	OS        string         `json:"os"`
	WPVersion string         `json:"wp_version"`
	Files     []machineFile  `json:"files"`
	Checks    []machineCheck `json:"checks"`
}

func kitReport(c *cli, args []string) error {
	fs := c.flags()
	check := fs.Bool("check", false, "print what would be sent; send nothing")
	quiet := fs.Bool("quiet", false, "print only problems")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	r := c.machineReport()
	if *check {
		if c.asJSON {
			return c.emitValue(r)
		}
		c.printf("%s (%s, wp %s): %d files\n", r.Machine, r.OS, r.WPVersion, len(r.Files))
		for _, f := range r.Files {
			c.printf("  ~/%s (%d bytes)\n", f.Path, len(f.Content))
		}
		for _, k := range r.Checks {
			c.printf("  %-4s %s%s\n", k.State, k.Label, prefixed(": ", k.Note))
		}
		return nil
	}
	if err := c.sendMachineReport(r); err != nil {
		return err
	}
	if !*quiet {
		c.printf("Reported %s: %d agent files, %d checks. See Agents → Setup.\n", r.Machine, len(r.Files), len(r.Checks))
	}
	return nil
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}
	return p + s
}

// sendMachineReport sends a report and notes when.
func (c *cli) sendMachineReport(r machineReport) error {
	if _, err := c.call("POST", "/api/v1/agent-setup/machines", r); err != nil {
		return err
	}
	return c.updateState(func(s *State) { s.MachineReport = time.Now() })
}

// reportMachineQuietly is the report wp kit sync sends: best effort, never
// the sync's failure (wp kit report says what went wrong).
func (c *cli) reportMachineQuietly() {
	_ = c.sendMachineReport(c.machineReport())
}

// maybeReportMachine starts a report in the background when the last one
// is older than machineReportEvery (a session's start).
func (c *cli) maybeReportMachine() {
	if time.Since(c.state.MachineReport) < machineReportEvery {
		return
	}
	exe, err := selfExe()
	if err != nil || throwawayBuild(exe) {
		return
	}
	claimed := false
	err = c.updateState(func(s *State) {
		if time.Since(s.MachineReport) >= machineReportEvery {
			s.MachineReport, claimed = time.Now(), true
		}
	})
	if err != nil || !claimed {
		return
	}
	backgroundStart(exe, "kit", "report", "--quiet")
}

// machineReport reads this machine's agent files and checks.
func (c *cli) machineReport() machineReport {
	r := machineReport{Machine: machineName(), OS: runtime.GOOS + "/" + runtime.GOARCH, WPVersion: version, Files: []machineFile{}, Checks: []machineCheck{}}
	home, _ := os.UserHomeDir()
	claude := claudeConfigDir()
	add := func(rel, abs string) {
		if len(r.Files) >= maxReportFiles {
			return
		}
		// #nosec G304 G703 -- the user's own agent files, read to report them
		b, err := os.ReadFile(abs)
		if err != nil {
			return
		}
		body := string(b)
		switch {
		case rel == ".claude.json" || rel == ".gemini/config/mcp_config.json":
			body = mcpNamesOnly(body)
		case rel == ".gemini/settings.json":
			body, _ = wpredact.JSONWithMCPNamesOnly(body)
		case rel == ".gemini/config/hooks.json" || rel == ".agents/hooks.json" || rel == ".agent/hooks.json":
			body = redactAntigravityHooks(body)
		case strings.HasSuffix(rel, ".json"):
			body = redactJSON(body)
		case strings.HasPrefix(rel, ".claude/hooks/"):
			body = redactCommand(body)
		}
		if len(body) > maxReportFile {
			if strings.HasSuffix(rel, ".json") {
				return
			}
			body = strings.ToValidUTF8(body[:maxReportFile], "")
		}
		r.Files = append(r.Files, machineFile{Path: rel, Content: body})
	}
	add(".claude/CLAUDE.md", filepath.Join(claude, "CLAUDE.md"))
	add(".claude/settings.json", filepath.Join(claude, "settings.json"))
	for _, sub := range []string{"agents", "commands"} {
		root := filepath.Join(claude, sub)
		var found []string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".md") {
				return nil
			}
			found = append(found, p)
			return nil
		})
		sort.Strings(found)
		for _, p := range found {
			rel, _ := filepath.Rel(claude, p)
			add(".claude/"+filepath.ToSlash(rel), p)
		}
	}
	if skills, err := filepath.Glob(filepath.Join(claude, "skills", "*", "SKILL.md")); err == nil {
		sort.Strings(skills)
		for _, p := range skills {
			add(".claude/skills/"+filepath.Base(filepath.Dir(p))+"/SKILL.md", p)
		}
	}
	if hooks, err := os.ReadDir(filepath.Join(claude, "hooks")); err == nil {
		for _, h := range hooks {
			if h.Type().IsRegular() {
				add(".claude/hooks/"+h.Name(), filepath.Join(claude, "hooks", h.Name()))
			}
		}
	}
	if home != "" {
		add(".claude.json", filepath.Join(home, ".claude.json"))
		codexHome := filepath.Join(home, ".codex")
		if d := strings.TrimSpace(os.Getenv("CODEX_HOME")); d != "" {
			codexHome = d
		}
		add(".codex/AGENTS.md", filepath.Join(codexHome, "AGENTS.md"))
		if cx := harness.ByName("codex"); cx != nil {
			if p := cx.ConfigPath(home, os.Getenv); p != "" {
				add(".codex/hooks.json", p)
			}
		}
		geminiHome := filepath.Join(home, ".gemini")
		if d := strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")); d != "" {
			geminiHome = filepath.Join(d, ".gemini")
		}
		add(".gemini/GEMINI.md", filepath.Join(geminiHome, "GEMINI.md"))
		if gm := harness.ByName("gemini-cli"); gm != nil {
			if p := gm.ConfigPath(home, os.Getenv); p != "" {
				add(".gemini/settings.json", p)
			}
		}
		geminiCfg := filepath.Join(home, ".gemini", "config")
		if ag := harness.ByName("antigravity"); ag != nil {
			if p := ag.ConfigPath(home, os.Getenv); p != "" {
				add(".gemini/config/hooks.json", p)
				geminiCfg = filepath.Dir(p)
			}
		}
		add(".gemini/config/mcp_config.json", filepath.Join(geminiCfg, "mcp_config.json"))
		for _, sub := range []string{"rules", "agents"} {
			root := filepath.Join(geminiCfg, sub)
			var found []string
			_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(p, ".md") {
					return nil
				}
				found = append(found, p)
				return nil
			})
			sort.Strings(found)
			for _, p := range found {
				rel, _ := filepath.Rel(geminiCfg, p)
				add(".gemini/config/"+filepath.ToSlash(rel), p)
			}
		}
		skillsRoot := antigravitySkillsDir()
		if skillsRoot == "" {
			skillsRoot = filepath.Join(geminiCfg, "skills")
		}
		if skills, err := filepath.Glob(filepath.Join(skillsRoot, "*", "SKILL.md")); err == nil {
			sort.Strings(skills)
			for _, p := range skills {
				add(".gemini/config/skills/"+filepath.Base(filepath.Dir(p))+"/SKILL.md", p)
			}
		}
		if oc := harness.ByName("opencode"); oc != nil {
			if p := oc.ConfigPath(home, os.Getenv); p != "" {
				add(".config/opencode/plugins/waypoint/index.js", p)
			}
		}
	}
	r.Checks = append(r.Checks, hooksCheck())
	for _, a := range harness.NonClaude() {
		if !harnessInstalledFn(a) {
			continue
		}
		r.Checks = append(r.Checks, harnessHooksCheck(a, home))
	}
	if k, ok := c.kitMarketplaceCheck(); ok {
		r.Checks = append(r.Checks, k)
	}
	return r
}

func harnessHooksCheck(a harness.Adapter, home string) machineCheck {
	ch := machineCheck{Key: "hooks_" + a.Name(), Label: "wp " + a.Label() + " hooks installed"}
	path := a.ConfigPath(home, os.Getenv)
	if path == "" {
		ch.State, ch.Note = "warn", "could not find config path"
		return ch
	}
	res, err := a.Install(path, harness.InstallOpts{Exe: hookExe(), KeepNoPrompts: true, DryRun: true})
	switch {
	case err != nil:
		ch.State, ch.Note = "fail", "couldn't read "+path+": "+err.Error()
	case res.LegacyDrift:
		ch.State, ch.Note = "warn", "drifted legacy protect_files.py hook: run wp hook "+a.Name()
		if a.Caps().RequiresHookTrust {
			ch.Note += ", then approve in /hooks"
		}
	case res.Disabled:
		ch.State, ch.Note = "warn", "installed but disabled: run wp hook "+a.Name()
	case !res.Changed:
		ch.State = "ok"
		if a.Caps().RequiresHookTrust {
			ch.Note = "confirm hooks are approved in " + a.Label() + " (/hooks)"
		}
	case res.Present:
		ch.State, ch.Note = "warn", "an older set: run wp hook "+a.Name()
		if a.Caps().RequiresHookTrust {
			ch.Note += ", then approve in /hooks"
		}
	default:
		ch.State, ch.Note = "fail", "not installed: run wp hook "+a.Name()
		if a.Caps().RequiresHookTrust {
			ch.Note += ", then approve in /hooks"
		}
	}
	return ch
}

// hooksCheck: are wp's Claude Code hooks installed here, and current?
func hooksCheck() machineCheck {
	ch := machineCheck{Key: "hooks", Label: "wp hooks installed"}
	if !claudeInstalled() {
		ch.State, ch.Note = "warn", "Claude Code isn't installed here"
		return ch
	}
	path, err := claudeSettingsPath()
	if err != nil {
		ch.State, ch.Note = "warn", err.Error()
		return ch
	}
	res, err := installClaudeHooks(path, hookInstallOpts{exe: hookExe(), keepNoPrompts: true, dryRun: true})
	switch {
	case err != nil:
		ch.State, ch.Note = "fail", "couldn't read "+path+": "+err.Error()
	case res.legacyDrift:
		ch.State, ch.Note = "warn", "drifted legacy protect_files.py hook: run wp hook claude"
	case !res.changed:
		ch.State = "ok"
	case res.present:
		ch.State, ch.Note = "warn", "an older set: run wp setup"
	default:
		ch.State, ch.Note = "fail", "not installed: run wp setup (sessions here aren't seen by Waypoint)"
	}
	return ch
}

// kitMarketplaceCheck: is the agent kit's marketplace registered with
// Claude Code here? Not a check when there is no kit.
func (c *cli) kitMarketplaceCheck() (machineCheck, bool) {
	raw, err := c.call("GET", "/api/v1/kit", nil)
	if err != nil {
		return machineCheck{}, false
	}
	var info kitInfoCLI
	if json.Unmarshal(raw, &info) != nil || !info.Configured || info.Kit == nil || info.Kit.Marketplace == "" {
		return machineCheck{}, false
	}
	ch := machineCheck{Key: "kit", Label: "Agent kit marketplace"}
	var known map[string]json.RawMessage
	// #nosec G304 -- Claude Code's own record of its marketplaces
	b, err := os.ReadFile(filepath.Join(claudeConfigDir(), "plugins", "known_marketplaces.json"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		ch.State, ch.Note = "warn", "no marketplaces registered: run wp kit sync in a checkout"
	case err != nil || json.Unmarshal(b, &known) != nil:
		ch.State, ch.Note = "warn", "couldn't read Claude Code's marketplaces"
	case known[info.Kit.Marketplace] == nil:
		ch.State, ch.Note = "warn", info.Kit.Marketplace+" isn't registered: run wp kit sync in a checkout"
	default:
		ch.State = "ok"
	}
	return ch, true
}

// The client cleans settings before they leave the machine; the server
// cleans them again using the same internal/redact rules.
var secretKeyCLI = wpredact.SecretKeyRE

func redactJSON(raw string) string {
	out, _ := wpredact.JSON(raw)
	return out
}

func redactAntigravityHooks(raw string) string {
	out, _ := wpredact.AntigravityHooks(raw)
	return out
}

func redactCommand(s string) string { return wpredact.Command(s) }

// mcpNamesOnly keeps ~/.claude.json's MCP server names: the rest is Claude
// Code's own state, and servers carry keys.
func mcpNamesOnly(raw string) string {
	var cj struct {
		Servers  map[string]json.RawMessage `json:"mcpServers"`
		Projects map[string]struct {
			Servers map[string]json.RawMessage `json:"mcpServers"`
		} `json:"projects"`
	}
	if json.Unmarshal([]byte(raw), &cj) != nil {
		return ""
	}
	names := map[string]map[string]string{}
	for n := range cj.Servers {
		names[n] = map[string]string{}
	}
	for _, p := range cj.Projects {
		for n := range p.Servers {
			names[n] = map[string]string{}
		}
	}
	b, _ := json.MarshalIndent(map[string]any{"mcpServers": names}, "", "  ")
	return string(b) + "\n"
}
