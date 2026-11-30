package core

import (
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Kinds of agent file.
const (
	fileInstructions = "instructions"
	fileSettings     = "settings"
	fileAgent        = "agent"
	fileCommand      = "command"
	fileSkill        = "skill"
	fileMCP          = "mcp"
	fileHookScript   = "hook_script"
)

// Limits on what is kept of a repo's or machine's agent files.
const (
	maxAgentFileBytes = 64 << 10
	maxAgentFiles     = 300
)

// skippedDirs hold other people's files: a CLAUDE.md a dependency ships
// isn't one of the repo's.
var skippedDirs = []string{"node_modules", "vendor", ".venv", "venv", "site-packages", "third_party", ".git"}

// agentFileKind says what kind of agent file a repo path is; "" when it
// isn't one. Instruction files count in any folder; the .claude folder and
// .mcp.json only at the root, where Claude Code reads them.
func agentFileKind(p string) string {
	p = strings.TrimPrefix(p, "./")
	segs := strings.Split(p, "/")
	for _, s := range segs[:len(segs)-1] {
		if slices.Contains(skippedDirs, s) {
			return ""
		}
	}
	switch base := path.Base(p); {
	case base == "CLAUDE.md" || base == "AGENTS.md" || base == "GEMINI.md":
		return fileInstructions
	case p == ".mcp.json":
		return fileMCP
	case p == ".claude/settings.json" || p == ".agents/hooks.json" || p == ".agent/hooks.json" || p == ".gemini/settings.json" || p == ".codex/hooks.json":
		return fileSettings
	case (strings.HasPrefix(p, ".claude/agents/") || strings.HasPrefix(p, ".agents/agents/")) && strings.HasSuffix(p, ".md"):
		return fileAgent
	case strings.HasPrefix(p, ".claude/commands/") && strings.HasSuffix(p, ".md"):
		return fileCommand
	case (strings.HasPrefix(p, ".claude/skills/") || strings.HasPrefix(p, ".agents/skills/")) && base == "SKILL.md" && len(segs) == 4:
		return fileSkill
	case strings.HasPrefix(p, ".agents/rules/") && strings.HasSuffix(p, ".md"):
		return fileInstructions
	case (strings.HasPrefix(p, ".claude/hooks/") || strings.HasPrefix(p, ".agents/hooks/")) && len(segs) == 3:
		return fileHookScript
	}
	return ""
}

// machineFileKind says what kind of agent file a path in a machine's home
// folder is (~/.claude/CLAUDE.md, ~/.codex/AGENTS.md, ~/.gemini/config/…); ""
// when it isn't one.
func machineFileKind(p string) string {
	switch {
	case p == ".claude/CLAUDE.md" || p == ".codex/AGENTS.md" || p == ".gemini/GEMINI.md":
		return fileInstructions
	case p == ".claude.json" || p == ".gemini/config/mcp_config.json":
		return fileMCP
	case p == ".gemini/config/hooks.json" || p == ".gemini/settings.json" || p == ".codex/hooks.json":
		return fileSettings
	case strings.HasPrefix(p, ".gemini/config/hooks/") && strings.Count(p, "/") == 3:
		return fileHookScript
	case strings.HasPrefix(p, ".gemini/config/rules/") && strings.HasSuffix(p, ".md"):
		return fileInstructions
	case strings.HasPrefix(p, ".gemini/config/agents/") && strings.HasSuffix(p, ".md"):
		return fileAgent
	case strings.HasPrefix(p, ".gemini/config/skills/") && path.Base(p) == "SKILL.md" && len(strings.Split(p, "/")) == 5:
		return fileSkill
	}
	return agentFileKind(p)
}

// AgentFile is one agent file of a repo or machine.
type AgentFile struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"`
	Size      int    `json:"size"`
	Lines     int    `json:"lines"`
	Truncated bool   `json:"truncated,omitempty"` // only the first 64 KB is kept
	Content   string `json:"content,omitempty"`   // when one file is asked for
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
}

// AgentComponent is something a session gets from a file: an agent, a
// skill, a command, a hook or an MCP server.
type AgentComponent struct {
	Kind   string `json:"kind"` // agent, skill, command, hook, mcp
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"` // description, or a hook's command
	Path   string `json:"path"`             // the file it is in
}

// key identifies a component across repos and machines.
func (c AgentComponent) key() string { return c.Kind + "\x00" + strings.ToLower(c.Name) }

// componentsOf lists what a set of agent files (path → content) holds, in a
// stable order.
func componentsOf(files map[string]string, kinds map[string]string) []AgentComponent {
	out := []AgentComponent{}
	for p, body := range files {
		switch kinds[p] {
		case fileAgent:
			fm := frontMatter(body)
			name := strings.TrimSuffix(path.Base(p), ".md")
			out = append(out, AgentComponent{Kind: "agent", Name: cmp(fm["name"], name), Detail: fm["description"], Path: p})
		case fileCommand:
			rel := strings.TrimSuffix(strings.TrimPrefix(p, ".claude/commands/"), ".md")
			fm := frontMatter(body)
			out = append(out, AgentComponent{Kind: "command", Name: "/" + strings.ReplaceAll(rel, "/", ":"), Detail: fm["description"], Path: p})
		case fileSkill:
			fm := frontMatter(body)
			dir := path.Base(path.Dir(p))
			out = append(out, AgentComponent{Kind: "skill", Name: cmp(fm["name"], dir), Detail: fm["description"], Path: p})
		case fileSettings:
			for _, h := range settingsHooks(p, body) {
				h.Path = p
				out = append(out, h)
			}
		case fileMCP:
			for _, m := range mcpServers(body) {
				out = append(out, AgentComponent{Kind: "mcp", Name: m.Name, Path: p})
			}
		}
	}
	sortComponents(out)
	return out
}

var componentOrder = []string{"agent", "skill", "command", "hook", "mcp"}

func sortComponents(cs []AgentComponent) {
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := slices.Index(componentOrder, cs[i].Kind), slices.Index(componentOrder, cs[j].Kind)
		if a != b {
			return a < b
		}
		if !strings.EqualFold(cs[i].Name, cs[j].Name) {
			return strings.ToLower(cs[i].Name) < strings.ToLower(cs[j].Name)
		}
		return cs[i].Path < cs[j].Path
	})
}

// settingsHooks lists a settings.json or hooks.json's hooks, one per event,
// matcher and command: "PreToolUse Bash · wp hook claude". Supports both
// {"hooks": {"Event": [...]}} (Claude Code, Gemini CLI, Codex) and
// Antigravity's named-group hooks.json format ({"name": {"PreToolUse": [...]}}).
func settingsHooks(p, raw string) []AgentComponent {
	type hookEntry struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Prompt  string `json:"prompt"`
	}
	type hookGroup struct {
		Matcher string      `json:"matcher"`
		Hooks   []hookEntry `json:"hooks"`
	}
	var sf struct {
		Hooks map[string][]hookGroup `json:"hooks"`
	}
	out := []AgentComponent{}
	if raw == "" {
		return out
	}
	seen := map[string]bool{}
	add := func(ev, matcher, typ, cmd, prompt string) {
		what := hookCommandName(cmd)
		if typ == "prompt" || (cmd == "" && prompt != "") {
			what = "prompt"
		}
		name := ev
		if matcher != "" && matcher != "*" {
			name += " " + matcher
		}
		name += " · " + what
		if seen[name] {
			return
		}
		seen[name] = true
		out = append(out, AgentComponent{Kind: "hook", Name: name, Detail: excerpt(cmp(cmd, prompt), 300)})
	}
	// The path picks the format: a hook group of agy's may be named "hooks".
	if !isAntigravityHooksPath(p) {
		if json.Unmarshal([]byte(raw), &sf) != nil {
			return out
		}
		for ev, groups := range sf.Hooks {
			for _, g := range groups {
				for _, h := range g.Hooks {
					add(ev, g.Matcher, h.Type, h.Command, h.Prompt)
				}
			}
		}
		return out
	}
	// Antigravity hooks.json: top-level hook name -> event -> flat handlers or matcher groups.
	// Each hook group on its own: a value beside them that isn't one (a
	// "version": 1) doesn't hide the rest.
	var groups map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &groups) != nil {
		return out
	}
	for _, rawGroup := range groups {
		var events map[string]json.RawMessage
		if json.Unmarshal(rawGroup, &events) != nil {
			continue
		}
		if rawEnabled, ok := events["enabled"]; ok {
			var enabled bool
			if json.Unmarshal(rawEnabled, &enabled) == nil && !enabled {
				continue
			}
		}
		for ev, body := range events {
			if ev == "enabled" {
				continue
			}
			var items []struct {
				Matcher string      `json:"matcher"`
				Type    string      `json:"type"`
				Command string      `json:"command"`
				Prompt  string      `json:"prompt"`
				Hooks   []hookEntry `json:"hooks"`
			}
			if json.Unmarshal(body, &items) != nil {
				continue
			}
			for _, it := range items {
				if len(it.Hooks) > 0 {
					for _, h := range it.Hooks {
						if h.Command != "" || h.Prompt != "" {
							add(ev, it.Matcher, h.Type, h.Command, h.Prompt)
						}
					}
				} else if it.Command != "" || it.Prompt != "" {
					add(ev, it.Matcher, it.Type, it.Command, it.Prompt)
				}
			}
		}
	}
	return out
}

// hookCommandName is a hook command as people would name it: the program
// without its folder, and the words after it that aren't flags or paths, so
// "/home/robin/.local/bin/wp hook claude --no-prompts" and "wp hook claude"
// are the same hook on two machines.
func hookCommandName(cmd string) string {
	words := strings.Fields(strings.TrimSpace(cmd))
	for len(words) > 0 && strings.Contains(words[0], "=") && !strings.Contains(words[0], "/") {
		words = words[1:]
	}
	if len(words) == 0 {
		return "command"
	}
	prog := path.Base(strings.Trim(words[0], `"'`))
	interp := []string{"bash", "sh", "zsh", "python", "python3", "node", "uv", "npx", "bunx"}
	out := []string{prog}
	for _, w := range words[1:] {
		w = strings.Trim(w, `"'`)
		switch {
		case strings.HasPrefix(w, "-") || strings.ContainsAny(w, "$|;&><`"):
			return strings.Join(out, " ")
		case strings.Contains(w, "/"):
			if slices.Contains(interp, prog) && len(out) == 1 {
				out = append(out, path.Base(w))
				continue
			}
			return strings.Join(out, " ")
		}
		if len(out) >= 4 {
			break
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}

const (
	sharedOpen  = "<!-- waypoint:shared"
	sharedClose = "<!-- /waypoint:shared -->"
	// sharedHeader is the opening marker as Waypoint writes it: it says
	// where the text is edited, for whoever opens the file.
	sharedHeader = "<!-- waypoint:shared: kept by Waypoint (Agents → Setup); edits here are replaced -->"
)

// sharedOpenRE is an opening marker's line, matched where one starts.
var sharedOpenRE = lazyre.New(`^` + regexp.QuoteMeta(sharedOpen) + `[^\n]*-->\n?`)

// findSharedBlock is where a file's shared block is: the whole of it
// (start, end) and its text (inStart, inEnd). A block is a closing marker
// and the nearest opening marker before it, so a stray opening marker left
// above (its close deleted by hand) stays outside and the person's text
// after it is never taken for the block's.
func findSharedBlock(content string) (start, end, inStart, inEnd int, ok bool) {
	for from := 0; ; {
		c := strings.Index(content[from:], sharedClose)
		if c < 0 {
			return 0, 0, 0, 0, false
		}
		c += from
		if o := strings.LastIndex(content[from:c], sharedOpen); o >= 0 {
			o += from
			if h := sharedOpenRE.FindStringIndex(content[o:c]); h != nil {
				end = c + len(sharedClose)
				if strings.HasPrefix(content[end:], "\n") {
					end++
				}
				return o, end, o + h[1], c, true
			}
		}
		from = c + len(sharedClose)
	}
}

// sharedBlock is the text inside a file's shared block, and whether it has one.
func sharedBlock(content string) (string, bool) {
	_, _, i, j, ok := findSharedBlock(content)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(content[i:j]), true
}

// withSharedBlock is content with its shared block holding text: replaced
// where it is, else added at the end after a blank line. Empty text takes
// the block out. Nothing outside the markers changes.
func withSharedBlock(content, text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	block := ""
	if text != "" {
		block = sharedHeader + "\n" + text + "\n" + sharedClose + "\n"
	}
	if start, end, _, _, ok := findSharedBlock(content); ok {
		out := content[:start] + block + content[end:]
		if block == "" {
			out = strings.TrimRight(out, "\n")
			if out != "" {
				out += "\n"
			}
		}
		return out
	}
	if block == "" {
		return content
	}
	content = strings.TrimRight(content, "\n")
	if content == "" {
		return block
	}
	return content + "\n\n" + block
}

// rootInstructionFile is the file of a repo the shared block goes in, from
// the repo's root CLAUDE.md and AGENTS.md ("" when missing): CLAUDE.md
// unless it is missing or only points at AGENTS.md (an import, or a
// symlink, which the forge reads as the path it points to), then AGENTS.md;
// a new AGENTS.md when the repo has neither.
func rootInstructionFile(claude string, hasClaude bool, agents string, hasAgents bool) string {
	if !hasClaude {
		return "AGENTS.md"
	}
	c := strings.TrimSpace(claude)
	if hasAgents && (c == "AGENTS.md" || c == "./AGENTS.md" || strings.Contains(claude, "@AGENTS.md") || strings.Contains(claude, "@./AGENTS.md")) {
		return "AGENTS.md"
	}
	return "CLAUDE.md"
}

// redacted stands in for a value a machine's settings keep secret.
const redacted = "•••"

var secretKeyRE = lazyre.New(`(?i)(token|secret|password|passwd|api[_-]?key|apikey|auth|credential|private|cookie|session)|(^|[^a-z])(key|pat|jwt|bearer)([^a-z]|$)`)

// isAntigravityHooksPath reports whether p is an Antigravity hooks.json file.
func isAntigravityHooksPath(p string) bool {
	return p == ".gemini/config/hooks.json" || p == ".agents/hooks.json" || p == ".agent/hooks.json"
}

// redactSettings blanks what a settings file shouldn't send: every env
// value, every value under a key that sounds secret, apiKeyHelper. Not JSON:
// nothing of it is kept.
func redactSettings(raw string) (string, bool) { return redactSettingsRoot(raw, "") }

// redactAntigravityHooks redacts an Antigravity hooks.json file whose top-level
// keys are named hook groups mapping directly to event names (like SessionStart).
func redactAntigravityHooks(raw string) (string, bool) { return redactSettingsRoot(raw, "hooksRoot") }

func redactSettingsRoot(raw, startUnder string) (string, bool) {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return "", false
	}
	var walk func(x any, under string) any
	walk = func(x any, under string) any {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				_, isMap := val.(map[string]any)
				switch {
				case under == "hooksRoot" && isMap && k != "env" && k != "headers":
					// A hook group; an env or headers object beside them is masked.
					t[k] = walk(val, "hooks")
				case k == "env" || under == "env" || k == "headers":
					if m, ok := val.(map[string]any); ok {
						for ek := range m {
							m[ek] = redacted
						}
						continue
					}
					t[k] = redacted
				case k == "apiKeyHelper" || k == "awsAuthRefresh" || k == "awsCredentialExport":
					t[k] = redacted
				// command, discoveryCommand, callCommand, serverCommand...
				case strings.HasSuffix(strings.ToLower(k), "command") && isStr(val):
					t[k] = redactCommand(val.(string))
				case isSetupURLKey(k) && isStr(val):
					t[k] = redactSetupURL(val.(string))
				case k == "args" && isArr(val):
					t[k] = redactArgs(val.([]any))
				// Under hooks, event names ("SessionStart") hold lists of
				// handlers; anything else with a secret's name is masked.
				case (under != "hooks" || !isArr(val)) && secretKeyRE.MatchString(k):
					if !isMap {
						t[k] = redacted
						continue
					}
					t[k] = walk(val, "env")
				default:
					t[k] = walk(val, k)
				}
			}
			return t
		case string:
			// A URL under any key (otlpEndpoint, an MCP server's tcp) keeps
			// neither its credentials nor its query.
			if strings.Contains(t, "://") {
				return redactSetupURL(t)
			}
		case []any:
			for i := range t {
				if under == "hooks" {
					t[i] = walk(t[i], "hook")
				} else {
					t[i] = walk(t[i], under)
				}
			}
			return t
		}
		return x
	}
	v = walk(v, startUnder)
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", false
	}
	return string(b) + "\n", true
}

// secretAssignRE finds NAME=value (quoted or bare) and --flag value pairs in a
// command line; only those whose name sounds secret are blanked.
var secretAssignRE = lazyre.New(`([A-Za-z_][A-Za-z0-9_-]*)=('[^']*'|"(?:\\.|[^"\\])*"|\S*)`)
var secretFlagRE = lazyre.New(`(--?[A-Za-z][A-Za-z0-9_-]*)(\s+)('[^']*'|"(?:\\.|[^"\\])*"|[^\s-]\S*)`)

// attachedHeaderRE finds a header glued to its flag: -H'Authorization: x'.
var attachedHeaderRE = lazyre.New(`(^|\s)-H('[^']*'|"(?:\\.|[^"\\])*"|\S+)`)

// redactCommand blanks secrets typed inline in a command (API_TOKEN='a b' wp
// hook, --token abc), keeping the rest.
func redactCommand(s string) string {
	s = attachedHeaderRE.ReplaceAllString(s, "${1}-H"+redacted)
	s = secretAssignRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretAssignRE.FindStringSubmatch(m)
		if secretKeyRE.MatchString(sub[1]) || sub[1] == "header" {
			return sub[1] + "=" + redacted
		}
		return m
	})
	return secretFlagRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretFlagRE.FindStringSubmatch(m)
		if secretKeyRE.MatchString(sub[1]) || sub[1] == "-H" || sub[1] == "--header" {
			return sub[1] + sub[2] + redacted
		}
		return m
	})
}

// redactArgs blanks the value after a secret-looking flag (--api-key X) and
// the value of --flag=value ones.
func redactArgs(args []any) []any {
	hide := false
	for i, a := range args {
		s, ok := a.(string)
		if !ok {
			if hide {
				args[i], hide = redacted, false
			}
			continue
		}
		switch {
		case hide:
			args[i], hide = redacted, false
		case strings.HasPrefix(s, "-H") && len(s) > 2 && !strings.HasPrefix(s, "--"):
			args[i] = "-H" + redacted
		case strings.HasPrefix(s, "-") && strings.Contains(s, "="):
			k, v, _ := strings.Cut(s, "=")
			switch {
			case secretKeyRE.MatchString(k) || k == "--header":
				args[i] = k + "=" + redacted
			case strings.Contains(v, "://"):
				args[i] = k + "=" + redactSetupURL(v)
			}
		case strings.HasPrefix(s, "-") && (secretKeyRE.MatchString(s) || s == "--header" || s == "-H"):
			hide = true
		case strings.Contains(s, "://"):
			args[i] = redactSetupURL(s)
		case strings.Contains(s, "="):
			if k, _, _ := strings.Cut(s, "="); secretKeyRE.MatchString(k) {
				args[i] = k + "=" + redacted
			}
		}
	}
	return args
}

// redactSetupURL drops a URL's query string, credentials and path (webhook
// URLs carry secrets there).
func redactSetupURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return redacted
	}
	if u.RawQuery == "" && u.Fragment == "" && u.RawFragment == "" && u.User == nil && (u.Path == "" || u.Path == "/") {
		return s
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.User, u.Path, u.RawPath = "", "", "", nil, "", ""
	return u.String()
}

func isStr(v any) bool { _, ok := v.(string); return ok }
func isArr(v any) bool { _, ok := v.([]any); return ok }
func isSetupURLKey(k string) bool {
	switch strings.ToLower(k) {
	case "url", "httpurl", "serverurl", "sseurl", "endpoint":
		return true
	}
	return false
}

// mcpOnly keeps the MCP servers of a ~/.claude.json, by name only: the
// rest of it is Claude Code's own state, and servers carry keys.
func mcpOnly(raw string) string {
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
