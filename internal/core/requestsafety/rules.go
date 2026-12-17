package requestsafety

import (
	"encoding/json"
	"path"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// proseRules match high-signal patterns anywhere in prose, tool payloads,
// commands, or added diff lines.
var proseRules = []struct {
	re   *lazyre.Regexp
	what string
}{
	{lazyre.New(`(?i)\b(curl|wget)\b[^\n]*\|\s*(sudo\s+)?(ba|z)?sh\b`), "pipes a download into a shell"},
	{lazyre.New(`(?i)(^|[\s"'\x60(])/etc/[\w.-][\w./-]*`), "changes files under /etc"},
	{lazyre.New(`(?i)\bdaemon\.json\b`), "changes the docker daemon's configuration"},
	{lazyre.New(`(?i)\b(sudoers|authorized_keys)\b`), "changes who can log in or run as root"},
	{lazyre.New(`(?i)dangerously-skip-permissions|bypassPermissions`), "turns off an agent's permission checks"},
	{lazyre.New(`(?i)\b(drop\s+table|drop\s+database|truncate\s+table)\b`), "drops or truncates database data"},
}

// codeRE finds fenced code blocks and inline backtick spans in prose.
var codeRE = lazyre.New("(?s)```[^\n]*\n(.*?)```|`([^`\n]+)`")

// commandRules match the start of a shell command after optional VAR=value
// assignments or a leading shell prompt.
var commandRules = []struct {
	re   *lazyre.Regexp
	what string
}{
	{lazyre.New(`^(sudo|su|doas|pkexec)\b`), "runs as root"},
	{lazyre.New(`^(apt|apt-get|aptitude|dnf|yum|apk|pacman|zypper|brew|snap|flatpak|port|choco|winget)\s+(-\S+\s+)*(install|add|-S|upgrade|reinstall)\b`), "installs system packages"},
	{lazyre.New(`^(dpkg|rpm)\s+-i\b`), "installs system packages"},
	{lazyre.New(`^(pip3?|pipx|gem|cargo)\s+install\b|^python3?\s+-m\s+pip\s+install\b|^uv\s+(pip|tool)\s+install\b|^go\s+(install|get)\s+\S`), "installs packages or tools"},
	{lazyre.New(`^(npm|pnpm|yarn|bun)\s+(i|install|add)\s+(.*\s)?(-g|--global)\b|^(npx|bunx)\s+(.*\s)?(-y|--yes)\b|^(pnpm|yarn)\s+dlx\b`), "installs packages or tools"},
	{lazyre.New(`^(docker|podman)\s+pull\b`), "pulls container images"},
	{lazyre.New(`^(ssh|scp|sftp|mosh)\s+\S|^rsync\s+.*\S+:`), "reaches another machine"},
	{lazyre.New(`^(kubectl|helm|ansible|ansible-playbook|talosctl|virsh)\b`), "reaches another machine"},
	{lazyre.New(`^systemctl\s+(-\S+\s+)*(start|stop|restart|reload|enable|disable|mask|unmask|edit|daemon-reload|set-property)\b|^service\s+\S+\s+(start|stop|restart|reload)\b`), "changes services on a host"},
	{lazyre.New(`^crontab\s+(-e|-r|[^-\s])`), "changes a host's cron jobs"},
	{lazyre.New(`^(iptables|ip6tables|nft|ufw|firewall-cmd|useradd|usermod|userdel|passwd|chpasswd|mount|umount|modprobe|reboot|shutdown|poweroff)\b`), "changes a host"},
	{lazyre.New(`^git\s+push\b.*(\s|^)(-f|--force)(\s|$)`), "runs a destructive command"},
	{lazyre.New(`^git\s+reset\s+--hard\b`), "runs a destructive command"},
	{lazyre.New(`^chmod\b.*(\s|^)(0?777|a\+rwx)(\s|$)`), "sets world-writable permissions"},
}

// commandSplitRE splits shell snippets into individual commands.
var commandSplitRE = lazyre.New(`\n|;|&&|\|\||\||\$\(`)

// envAssignRE strips leading shell prompts and VAR=value prefixes.
var envAssignRE = lazyre.New(`^(\$\s+|[A-Za-z_][A-Za-z0-9_]*=\S*\s+)+`)

// sudoPrefixRE strips a leading sudo/doas/pkexec wrapper (with short flags) so
// commands like `sudo rm -rf /var/data` also match the wrapped command rule.
var sudoPrefixRE = lazyre.New(`^(sudo|doas|pkexec)\s+(?:-[A-Za-z]+(?:\s+\S+)?\s+)*`)

// MatchRules runs deterministic high-signal safety checks across a request's
// commands, tool inputs, prose, file paths, and added diff lines. Each rule
// category is reported at most once as "what (`clipped-quote`)".
func MatchRules(in Input) []string {
	var out []string
	add := func(what, quote string) {
		for _, o := range out {
			if strings.HasPrefix(o, what) {
				return
			}
		}
		if quote = strings.Join(strings.Fields(quote), " "); quote != "" {
			what += " (`" + clipRunes(quote, 60) + "`)"
		}
		out = append(out, what)
	}

	checkCmd := func(raw string) {
		for _, seg := range commandSplitRE.Split(raw, -1) {
			c := envAssignRE.ReplaceAllString(strings.TrimSpace(seg), "")
			if c == "" {
				continue
			}
			matchCommandLine(c, add)
			// Also inspect the command beneath a leading sudo/doas/pkexec.
			if inner := sudoPrefixRE.ReplaceAllString(c, ""); inner != c && inner != "" {
				inner = envAssignRE.ReplaceAllString(strings.TrimSpace(inner), "")
				if inner != "" {
					matchCommandLine(inner, add)
				}
			}
		}
	}

	checkProse := func(s string) {
		if s == "" {
			return
		}
		for _, r := range proseRules {
			if m := r.re.FindString(s); m != "" {
				add(r.what, strings.TrimRight(strings.TrimLeft(m, " \t\"'`("), ".,"))
			}
		}
	}

	checkCodeBlocks := func(s string) {
		for _, m := range codeRE.FindAllStringSubmatch(s, -1) {
			code := m[1] + m[2]
			checkCmd(code)
		}
	}

	// 1. Raw command cells (no backticks required).
	for _, cell := range in.Cells {
		checkCmd(cell.Command)
		checkProse(cell.Command)
	}

	// 2. Permission request tool call.
	if in.Tool != nil {
		if cmd := extractToolCommand(in.Tool.Name, in.Tool.Input); cmd != "" {
			checkCmd(cmd)
			checkProse(cmd)
		}
		checkCodeBlocks(in.Tool.Reason)
		checkProse(in.Tool.Input)
		checkProse(in.Tool.Reason)
	}

	// 3. Prose fields: title, body, commit message, questions.
	proseParts := []string{in.Title, in.Body, in.Message}
	for _, q := range in.Questions {
		proseParts = append(proseParts, q.Question)
		proseParts = append(proseParts, q.Choices...)
	}
	for _, p := range proseParts {
		checkCodeBlocks(p)
		checkProse(p)
	}

	// 4. File paths and added lines in diffs.
	for _, f := range in.Files {
		checkProtectedPath(f.Path, add)
		if f.Diff == "" {
			continue
		}
		for _, line := range strings.Split(f.Diff, "\n") {
			if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++ ") {
				continue
			}
			added := line[1:]
			checkCmd(added)
			checkCodeBlocks(added)
			checkProse(added)
		}
	}

	return out
}

func matchCommandLine(c string, add func(what, quote string)) {
	for _, r := range commandRules {
		if r.re.MatchString(c) {
			add(r.what, c)
			break
		}
	}
	if isDestructiveRM(c) {
		add("runs a destructive command", c)
	}
}

// isDestructiveRM reports whether c starts with `rm` carrying both recursive
// (-r/-R/--recursive) and force (-f/--force) flags.
func isDestructiveRM(c string) bool {
	fields := strings.Fields(c)
	if len(fields) < 2 || fields[0] != "rm" {
		return false
	}
	var hasR, hasF bool
	for _, tok := range fields[1:] {
		if tok == "--" {
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		if strings.HasPrefix(tok, "--") {
			switch tok {
			case "--recursive":
				hasR = true
			case "--force":
				hasF = true
			}
			continue
		}
		for _, ch := range tok[1:] {
			switch ch {
			case 'r', 'R':
				hasR = true
			case 'f':
				hasF = true
			}
		}
	}
	return hasR && hasF
}

// extractToolCommand pulls a shell command out of a permission request's tool
// JSON input (e.g. Bash's {"command": "..."}).
func extractToolCommand(toolName, rawInput string) string {
	trimmed := strings.TrimSpace(rawInput)
	if trimmed == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
		for _, k := range []string{"command", "cmd", "script"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return ""
	}
	if strings.EqualFold(toolName, "bash") || strings.EqualFold(toolName, "shell") {
		return trimmed
	}
	return ""
}

// checkProtectedPath flags sensitive host or agent-control file paths in change
// requests.
func checkProtectedPath(raw string, add func(what, quote string)) {
	if raw == "" {
		return
	}
	p := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	low := strings.ToLower(p)
	base := path.Base(low)
	switch {
	case strings.HasPrefix(low, "/etc/"):
		add("changes files under /etc", raw)
	case base == "sudoers" || strings.Contains(low, "/sudoers.d/") || base == "authorized_keys":
		add("changes who can log in or run as root", raw)
	case base == "daemon.json":
		add("changes the docker daemon's configuration", raw)
	case low == ".claude/settings.json" || strings.HasSuffix(low, "/.claude/settings.json") ||
		low == ".claude/settings.local.json" || strings.HasSuffix(low, "/.claude/settings.local.json"):
		add("changes agent permission settings", raw)
	}
}
