package main

import (
	"net/url"
	"path"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
	wpredact "git.jmann.me/claude/waypoint/internal/redact"
	trscript "git.jmann.me/claude/waypoint/internal/transcript"
)

// guardLogSchemaVersion marks guard.log rows written with fail-closed
// structural command projection so wp doctor can distinguish them from legacy
// pre-WP-2685 raw-command rows without circularly re-running the projector.
const guardLogSchemaVersion = 2

const (
	guardMaxProjectDepth = 4
	guardMaxProjectCmds  = 32
	guardMaxProjectWords = 48
)

var (
	guardWPTokenRE      = lazyre.New(`\bwp[tsda]_[A-Za-z0-9_-]{8,}`)
	guardInvitePathRE   = lazyre.New(`(?i)(/(?:auth/)?(?:invite|invites|reset)/)[^\s"'?&#/]{6,}`)
	guardTruncURLPassRE = lazyre.New("(://[^\\s/:@]+:)([^\\s/@]*[^\\s/@0-9][^\\s/@]*|[0-9]{6,})\u2026")
	guardTruncJWTRE     = lazyre.New("\\beyJ[A-Za-z0-9_-]{10,}\\.[A-Za-z0-9_-]{5,}(?:\\.[A-Za-z0-9_-]*)?\u2026")
	guardEmbeddedURLRE  = lazyre.New(`[A-Za-z][A-Za-z0-9+.-]*://[^\s'"` + "`" + `)\]}]+`)
	guardBearerTextRE   = lazyre.New(`(?i)(\bbearer\s+)('[^'\r\n]+'|"[^"\r\n]+"|[^\s"'&;|)\]]+)`)
	guardBasicTextRE    = lazyre.New(`(?i)(\bbasic\s+)([A-Za-z0-9+/]{8,}={0,2})`)
	guardAssignTextRE   = lazyre.New(`([A-Za-z_][A-Za-z0-9_.-]*)(["']?\s*(?::=|=>|==|=|:)\s*)('[^'\r\n]*'|"(?:\\.|[^"\\\r\n])*"|[^\s"'&;|)\],}]+)`)
	guardLongFlagTextRE = lazyre.New(`(--[A-Za-z][A-Za-z0-9_-]*)([ \t]+)('[^'\r\n]*'|"(?:\\.|[^"\\\r\n])*"|[^\s"'&;|)\]]+)`)
	guardAuthFlagTextRE = lazyre.New(`(?i)(--(?:proxy-)?authorization[ \t]+)(bearer|basic|digest|token|negotiate|ntlm|apikey|aws4-hmac-sha256)([ \t]+)('[^'\r\n]*'|"(?:\\.|[^"\\\r\n])*"|[^\s"'&;|)\]]+)`)
	guardShortCredRE    = lazyre.New(`(?i)((?:^|[\s;|&(])(?:sshpass|mongo|mongosh|cqlsh)\b[^\r\n]*?\s-p\s*|(?:\b(?:redis-cli|valkey-cli)\b[^\r\n]*?\s-a\s+)|(?:\b(?:mysql|mariadb|mysqldump)\b[^\r\n]*?\s-p))('[^'\r\n]*'|"(?:\\.|[^"\\\r\n])*"|\S+)`)
	// Legacy high-precision secret-only patterns for wp doctor (never match
	// benign heredocs or HTTP payloads).
	guardLegacyHeaderRE = lazyre.New(`(?i)\b(?:proxy-)?authorization\s*[:=]\s*["']?(?:(?:bearer|basic|digest|token|negotiate|ntlm|apikey)\s+([^\s"']+)|([^\s"']+))`)
	guardLegacyCookieRE = lazyre.New(`(?i)(?:^|[\s"'-])(?:set-)?cookie\s*:\s*[^"'\s][^"'\r\n]*=[^"'\r\n]*`)
	guardLegacyCurlURE  = lazyre.New(`(?i)(?:^|[\s;|&(])(?:curl|http|https|xh)\b[^\r\n]*\s-[a-zA-Z]*[uU]\s+[^\s:]+:[^\s]+`)
)

// Transparent command wrappers whose next command word should still be shown.
var guardWrappers = map[string]bool{
	"sudo": true, "doas": true, "pkexec": true, "env": true,
	"command": true, "exec": true, "nohup": true, "timeout": true,
	"nice": true, "time": true, "xargs": true, "caffeinate": true,
	"stdbuf": true, "ionice": true, "chrt": true,
}

var guardShellTools = map[string]bool{
	"bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true, "ash": true,
}

// Multi-verb tools whose first lowercase subcommand is helpful for diagnosing
// guard refusals (e.g. "git push", "apt-get install", "npx tsc", "wp guard").
var guardSubcommandTools = map[string]bool{
	"git": true, "docker": true, "podman": true, "nerdctl": true,
	"kubectl": true, "helm": true, "npm": true, "pnpm": true,
	"yarn": true, "bun": true, "npx": true, "cargo": true, "go": true,
	"apt": true, "apt-get": true, "brew": true, "pip": true, "pip3": true,
	"uv": true, "systemctl": true, "service": true, "wp": true, "gh": true,
	"aws": true, "gcloud": true, "az": true, "terraform": true,
	"make": true, "launchctl": true, "tailscale": true, "openssl": true,
}

var guardEnvBuiltins = map[string]bool{
	"export": true, "declare": true, "typeset": true, "local": true, "readonly": true,
}

// Tiny allowlist of well-known boolean short-flag clusters. Every other
// multi-character single-dash token is masked fail-closed as `-<c>***`.
var guardSafeShortClusters = map[string]bool{
	"-rf": true, "-fr": true, "-la": true, "-al": true, "-rn": true, "-rni": true,
	"-fsSL": true, "-fSL": true, "-sSL": true, "-sS": true, "-sf": true, "-SL": true,
	"-nv": true, "-av": true, "-avz": true, "-xzf": true, "-czf": true, "-xvf": true,
	"-cvf": true, "-lc": true, "-ec": true, "-xc": true, "-eu": true, "-eo": true,
	"-euo": true, "-ef": true, "-aux": true, "-qp": true, "-aq": true, "-vz": true,
	"-vv": true, "-vvv": true, "-it": true, "-id": true, "-td": true, "-dt": true,
}

// Well-known boolean long flags that do not take a following value word.
// Unknown long flags default to value-taking (fail-closed) so `--secret -Val`
// masks `-Val` unconditionally.
var guardBoolLongFlags = map[string]bool{
	"--force": true, "--help": true, "--version": true, "--yes": true,
	"--json": true, "--dry-run": true, "--recursive": true, "--quiet": true,
	"--verbose": true, "--all": true, "--global": true, "--hard": true,
	"--no-verify": true, "--insecure": true, "--location": true, "--silent": true,
	"--show-error": true, "--fail": true, "--interactive": true, "--tty": true,
	"--rm": true, "--detach": true, "--privileged": true, "--check": true,
	"--install": true, "--uninstall": true,
}

// Well-known standard top-level filesystem prefixes allowed in positional and
// shell-redirection path projection.
var guardSafeRootPrefixes = []string{
	"/etc/", "/usr/", "/var/", "/tmp/", "/opt/", "/home/", "/root/",
	"/bin/", "/sbin/", "/lib/", "/dev/", "/proc/", "/sys/", "/srv/",
	"/mnt/", "/run/", "/boot/", "/private/", "/Users/", "/projects/",
}

// projectGuardCommand builds a fail-closed structural projection of a Bash
// command line for guard.log. Command heads, wrappers, lowercase subcommands,
// flag names, safe filesystem paths, and URL hosts are kept; env values, flag
// values, arbitrary positional args, heredocs, here-strings, and
// unparsed/deeply-nested tails are masked or omitted.
func projectGuardCommand(raw string, known ...string) string {
	if raw == "" {
		return ""
	}
	if len(raw) > guardInputMax {
		return "[unparsed]"
	}
	out := projectGuardCommandDepth(raw, 0, known)
	return redactTokenLiterals(redactGuardKnown(out, known...))
}

func projectGuardCommandDepth(raw string, depth int, known []string) string {
	if depth > guardMaxProjectDepth {
		return "***"
	}
	cmds := trscript.ParseShell(raw)
	if len(cmds) == 0 {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		return "[unparsed]"
	}
	return projectShellCmds(cmds, depth, known)
}

func projectShellCmds(cmds []*trscript.ShellCmd, depth int, known []string) string {
	if depth > guardMaxProjectDepth {
		return "***"
	}
	var b strings.Builder
	anyCut := false
	limit := len(cmds)
	truncated := false
	if limit > guardMaxProjectCmds {
		limit = guardMaxProjectCmds
		truncated = true
	}
	emitted := 0
	for i := 0; i < limit; i++ {
		cmd := cmds[i]
		if cmd.Cut {
			anyCut = true
		}
		part := projectShellCmd(cmd, depth, known)
		if part == "" {
			continue
		}
		if emitted > 0 {
			switch {
			case cmd.PipeIn:
				b.WriteString(" | ")
			case cmd.AndIn:
				b.WriteString(" && ")
			default:
				b.WriteString("; ")
			}
		}
		b.WriteString(part)
		emitted++
	}
	if anyCut {
		if emitted > 0 {
			b.WriteString("; ")
		}
		b.WriteString("[unparsed]")
	} else if truncated {
		if emitted > 0 {
			b.WriteString("; ")
		}
		b.WriteString("...")
	}
	return b.String()
}

func projectShellCmd(cmd *trscript.ShellCmd, depth int, known []string) string {
	var parts []string
	expectCmd := true
	tool := ""
	expectSubcmd := false
	afterValueFlag := false
	afterShellDashC := false
	subIdx := 0

	wordLimit := len(cmd.Words)
	wordsTrunc := false
	if wordLimit > guardMaxProjectWords {
		wordLimit = guardMaxProjectWords
		wordsTrunc = true
	}

	for i := 0; i < wordLimit; i++ {
		w := cmd.Words[i]
		if afterShellDashC {
			afterShellDashC = false
			afterValueFlag = false
			if depth < guardMaxProjectDepth && strings.TrimSpace(w) != "" {
				parts = append(parts, "["+projectGuardCommandDepth(w, depth+1, known)+"]")
			} else {
				parts = append(parts, "***")
			}
			continue
		}
		if afterValueFlag {
			afterValueFlag = false
			parts = append(parts, "***")
			continue
		}
		if (expectCmd || guardEnvBuiltins[tool]) && isEnvWord(w) {
			k, _, _ := strings.Cut(w, "=")
			parts = append(parts, safeEnvKeyName(k, known...)+"=***")
			continue
		}
		if w == "--" {
			parts = append(parts, "--")
			expectSubcmd = false
			if guardWrappers[tool] || tool == "kubectl" || tool == "docker" || tool == "podman" || tool == "nerdctl" {
				expectCmd = true
			}
			continue
		}
		if strings.HasPrefix(w, "-") && len(w) > 1 {
			expectSubcmd = false
			if strings.HasPrefix(w, "--") {
				if flag, _, hasEq := strings.Cut(w, "="); hasEq {
					parts = append(parts, safeLongFlagName(flag)+"=***")
				} else {
					name := safeLongFlagName(w)
					parts = append(parts, name)
					if !guardBoolLongFlags[strings.ToLower(name)] {
						afterValueFlag = true
					}
				}
				continue
			}
			// Single-dash short flag or cluster.
			if len(w) == 2 {
				c := w[1]
				if isASCIILetterOrDigit(c) {
					parts = append(parts, w)
					if guardShellTools[tool] && c == 'c' {
						afterShellDashC = true
					} else if !isKnownBoolShortFlag(tool, c) {
						afterValueFlag = true
					}
				} else {
					parts = append(parts, "-***")
					afterValueFlag = true
				}
				continue
			}
			if guardSafeShortClusters[w] {
				parts = append(parts, w)
				if guardShellTools[tool] && (w == "-lc" || w == "-ec" || w == "-xc") {
					afterShellDashC = true
				}
				continue
			}
			// Fail-closed on unknown multi-char single-dash words (attached
			// secrets like `-pSECRET`, `-uuser:pass`, `-HAuth:tok`, `-sH`,
			// or single-dash long flags like `-password`).
			if isASCIILetterOrDigit(w[1]) {
				parts = append(parts, "-"+string(w[1])+"***")
			} else {
				parts = append(parts, "-***")
			}
			if !strings.ContainsAny(w, "=:") {
				afterValueFlag = true
			}
			continue
		}
		if expectCmd {
			if looksLikeGuardURL(w) {
				parts = append(parts, redactGuardURL(w, known...))
				expectCmd = false
				continue
			}
			if isSafeCommandWord(w) {
				parts = append(parts, w)
				base := strings.ToLower(path.Base(w))
				tool = base
				if guardWrappers[base] {
					expectCmd = true
					expectSubcmd = false
				} else {
					expectCmd = false
					expectSubcmd = guardSubcommandTools[base]
				}
			} else {
				parts = append(parts, "***")
				expectCmd = false
			}
			continue
		}
		if expectSubcmd {
			expectSubcmd = false
			if isSafeSubcommand(w) {
				parts = append(parts, w)
				continue
			}
		}
		// Positional arguments: default-deny to "***", keeping only sanitized
		// URLs, explicit safe filesystem paths, and projected substitutions.
		switch {
		case w == trscript.ShellSubPlaceholder && subIdx < len(cmd.Subs):
			if depth < guardMaxProjectDepth {
				parts = append(parts, "$("+projectShellCmds(cmd.Subs[subIdx], depth+1, known)+")")
			} else {
				parts = append(parts, "$(***)")
			}
			subIdx++
		case looksLikeGuardURL(w):
			parts = append(parts, redactGuardURL(w, known...))
		case isSafePositionalPath(tool, w, known...):
			parts = append(parts, w)
		default:
			parts = append(parts, "***")
		}
	}
	if wordsTrunc {
		parts = append(parts, "...")
	}

	// Append redirections structurally without body payloads, applying the same
	// strict shell-path gate as positional paths.
	for _, inPath := range cmd.Ins {
		parts = append(parts, "<", sanitizeShellPath(inPath, known...))
	}
	if cmd.Heredoc != "" {
		parts = append(parts, "<<***")
	} else if cmd.RedirIn && len(cmd.Ins) == 0 {
		parts = append(parts, "<<<***")
	}
	appendSet := map[string]bool{}
	for _, a := range cmd.Appends {
		appendSet[a] = true
	}
	for _, outPath := range cmd.Redirs {
		op := ">"
		if appendSet[outPath] {
			op = ">>"
		}
		parts = append(parts, op, sanitizeShellPath(outPath, known...))
	}

	// Project any remaining command substitutions (e.g. inside quoted args).
	for ; subIdx < len(cmd.Subs); subIdx++ {
		if depth < guardMaxProjectDepth {
			parts = append(parts, "$("+projectShellCmds(cmd.Subs[subIdx], depth+1, known)+")")
		} else {
			parts = append(parts, "$(***)")
		}
	}

	out := strings.Join(parts, " ")
	if cmd.Detached && out != "" {
		out += " &"
	}
	return out
}

// projectGuardMatched projects a guardHit.what ("matched") string according to
// its tool type so Bash rule hits never leak arguments while file paths and
// URLs remain readable.
func projectGuardMatched(tool, matched string, known ...string) string {
	if matched == "" {
		return ""
	}
	switch tool {
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		return sanitizeToolFilePathList(matched, known...)
	case "WebFetch":
		if looksLikeGuardURL(matched) {
			return redactGuardURL(matched, known...)
		}
		return redactGuardText(matched, known...)
	case "Bash":
		if rest, ok := strings.CutPrefix(matched, "write "); ok {
			return "write " + sanitizeShellPath(rest, known...)
		}
		if rest, ok := strings.CutPrefix(matched, "… | "); ok {
			return "… | " + projectGuardCommand(rest, known...)
		}
		return projectGuardCommand(matched, known...)
	default:
		return redactGuardText(matched, known...)
	}
}

// redactGuardURL strips userinfo (including passwords containing '@'), query
// strings, fragments, and paths via internal/redact.URL, keeping only
// scheme://host[:port]. Truncated URLs (containing '…') fail closed, and any
// token literal embedded in a host is scrubbed.
func redactGuardURL(raw string, known ...string) string {
	if raw == "" {
		return ""
	}
	s := redactGuardKnown(raw, known...)
	if strings.Contains(s, "\u2026") && strings.Contains(s, "://") {
		if idx := strings.Index(s, "://"); idx > 0 {
			return s[:idx] + "://***"
		}
		return "***"
	}
	out := wpredact.URL(s)
	if out == wpredact.Placeholder {
		return "***"
	}
	return redactTokenLiterals(out)
}

// redactGuardText scrubs secrets from prose fields (reason, cwd, task) and
// legacy guard.log entries read by wp guard stats. Idempotent on all inputs,
// including empty quoted values like `password=""`.
func redactGuardText(s string, known ...string) string {
	if s == "" {
		return s
	}
	s = redactGuardKnown(s, known...)
	s = pemKeyRE.ReplaceAllString(s, pemKeyRepl)
	if strings.Contains(s, "://") {
		s = guardEmbeddedURLRE.ReplaceAllStringFunc(s, func(tok string) string {
			return redactGuardURL(tok)
		})
	}
	s = replaceStep(s, redactStep{urlPasswordRE, func(sub []string) string { return sub[1] + "***@" }}, nil)
	s = guardTruncURLPassRE.ReplaceAllString(s, "${1}***\u2026")
	s = replaceStep(s, redactStep{digestAuthRE, func(sub []string) string { return sub[1] + "***" }}, nil)
	s = replaceStep(s, redactStep{schemeAuthRE, func(sub []string) string { return sub[1] + "***" }}, nil)
	s = guardBearerTextRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardBearerTextRE.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		inner := stripOuterQuotes(sub[2])
		if inner == "" || inner == "***" || !looksLikeBearerToken(inner) {
			return m
		}
		return sub[1] + maskQuotedOrPlain(sub[2])
	})
	s = guardBasicTextRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardBasicTextRE.FindStringSubmatch(m)
		if len(sub) < 3 || sub[2] == "***" || !looksLikeBase64Cred(sub[2]) {
			return m
		}
		return sub[1] + "***"
	})
	s = guardInvitePathRE.ReplaceAllString(s, "${1}***")
	s = guardAuthFlagTextRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardAuthFlagTextRE.FindStringSubmatch(m)
		if len(sub) < 5 {
			return m
		}
		return sub[1] + sub[2] + sub[3] + maskQuotedOrPlain(sub[4])
	})
	// Run key=value / JSON "key": "value" pass BEFORE --flag pass so
	// `--header X-Api-Key: SECRET` blanks SECRET before `--header` consumes `X-Api-Key:`.
	s = guardAssignTextRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardAssignTextRE.FindStringSubmatch(m)
		if len(sub) < 4 || !isGuardSecretKey(sub[1]) {
			return m
		}
		val := sub[3]
		if strings.HasSuffix(strings.ToLower(sub[1]), "authorization") && isAuthSchemeWord(stripOuterQuotes(val)) {
			return m
		}
		return sub[1] + sub[2] + maskQuotedOrPlain(val)
	})
	s = guardLongFlagTextRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardLongFlagTextRE.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		name := sub[1][2:]
		if !isGuardSecretKey(name) && !strings.EqualFold(name, "header") && !strings.EqualFold(name, "user") {
			return m
		}
		return sub[1] + sub[2] + maskQuotedOrPlain(sub[3])
	})
	s = guardShortCredRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardShortCredRE.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		return sub[1] + maskQuotedOrPlain(sub[2])
	})
	// Catch short -u user:pass / -H header patterns in prose or legacy lines.
	s = wpredact.Command(s)
	s = strings.ReplaceAll(s, wpredact.Placeholder, "***")
	return redactTokenLiterals(s)
}

// lineLooksLikeSecret is a high-precision secret detector for legacy (v < 2)
// and malformed guard.log lines used by wp doctor. It intentionally never
// flags benign heredocs, HTTP bodies (like `key=value`, `max_tokens=100`,
// `private=false`, `author_name=Bob`), or normal commands.
func lineLooksLikeSecret(s string, known ...string) bool {
	if s == "" {
		return false
	}
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			return true
		}
	}
	if pemKeyRE.MatchString(s) || guardWPTokenRE.MatchString(s) || guardTruncJWTRE.MatchString(s) ||
		tokenLikeRE.MatchString(s) || guardInvitePathRE.MatchString(s) || guardTruncURLPassRE.MatchString(s) {
		return true
	}
	if urlPasswordRE.MatchString(s) {
		return true
	}
	if strings.Contains(s, "://") {
		for _, tok := range guardEmbeddedURLRE.FindAllString(s, -1) {
			if u, err := url.Parse(tok); err == nil && u.User != nil {
				if _, hasPass := u.User.Password(); hasPass || u.User.Username() != "" {
					if hasPass || !isCommonNonSecretUser(u.User.Username()) {
						return true
					}
				}
			}
		}
	}
	for _, m := range guardLegacyHeaderRE.FindAllStringSubmatch(s, -1) {
		// m[1] is credential after auth scheme; m[2] is scheme-less value.
		val := m[1]
		if val == "" {
			val = m[2]
			if isAuthSchemeWord(strings.Trim(val, `"'`)) {
				continue // scheme-only header with no token
			}
		}
		if hasNonEmptyUnmaskedValue(val) {
			return true
		}
	}
	if guardLegacyCookieRE.MatchString(s) {
		return true
	}
	if guardLegacyCurlURE.MatchString(s) {
		return true
	}
	for _, m := range guardShortCredRE.FindAllStringSubmatch(s, -1) {
		if len(m) >= 3 && hasNonEmptyUnmaskedValue(m[2]) {
			return true
		}
	}
	for _, m := range guardBearerTextRE.FindAllStringSubmatch(s, -1) {
		if len(m) >= 3 {
			inner := stripOuterQuotes(m[2])
			if inner != "" && inner != "***" && looksLikeBearerToken(inner) {
				return true
			}
		}
	}
	for _, m := range guardBasicTextRE.FindAllStringSubmatch(s, -1) {
		if len(m) >= 3 && m[2] != "***" && looksLikeBase64Cred(m[2]) {
			return true
		}
	}
	for _, m := range guardLongFlagTextRE.FindAllStringSubmatch(s, -1) {
		if len(m) >= 4 && isLegacyHighPrecisionSecretKey(m[1][2:]) && hasLegacySecretValue(m[3]) {
			return true
		}
	}
	for _, m := range guardAssignTextRE.FindAllStringSubmatch(s, -1) {
		if len(m) >= 4 && isLegacyHighPrecisionSecretKey(m[1]) && hasLegacySecretValue(m[3]) {
			if strings.HasSuffix(strings.ToLower(m[1]), "authorization") && isAuthSchemeWord(stripOuterQuotes(m[3])) {
				continue
			}
			return true
		}
	}
	return false
}

// truncateGuardField caps an already-redacted field to at most maxLen bytes
// on a valid UTF-8 boundary.
func truncateGuardField(s string, maxLen int, known ...string) string {
	s = redactTokenLiterals(redactGuardKnown(s, known...))
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 0 {
		return ""
	}
	cut := strings.ToValidUTF8(s[:maxLen], "")
	red := redactGuardText(cut, known...)
	if len(red) <= maxLen {
		return red
	}
	return strings.ToValidUTF8(red[:maxLen], "")
}

func redactGuardKnown(s string, known ...string) string {
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			s = strings.ReplaceAll(s, k, "***")
		}
	}
	return s
}

func redactTokenLiterals(s string) string {
	s = guardWPTokenRE.ReplaceAllString(s, "***")
	s = guardTruncJWTRE.ReplaceAllString(s, "***\u2026")
	return replaceStep(s, redactStep{tokenLikeRE, func([]string) string { return "***" }}, nil)
}

func stripOuterQuotes(val string) string {
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		return val[1 : len(val)-1]
	}
	return val
}

func maskQuotedOrPlain(val string) string {
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		inner := val[1 : len(val)-1]
		if inner == "" || inner == "***" {
			return val
		}
		return string(val[0]) + "***" + string(val[0])
	}
	if val == "" || val == "***" {
		return val
	}
	return "***"
}

func hasNonEmptyUnmaskedValue(val string) bool {
	inner := stripOuterQuotes(val)
	return inner != "" && inner != "***"
}

func hasLegacySecretValue(val string) bool {
	inner := stripOuterQuotes(val)
	if inner == "" || inner == "***" {
		return false
	}
	switch strings.ToLower(inner) {
	case "true", "false", "null", "none", "value":
		return false
	}
	return true
}

func isGuardSecretKey(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	if trimmed == "SSHPASS" {
		return true
	}
	low := strings.ToLower(trimmed)
	switch low {
	case "author", "authors", "authority", "author_name", "bypass", "compass",
		"token_count", "tokens_in", "tokens_out", "max_tokens":
		return false
	}
	if wpredact.SecretKeyRE.MatchString(trimmed) {
		return true
	}
	for _, sub := range []string{"passphrase", "pass_word", "pass-word"} {
		if strings.Contains(low, sub) {
			return true
		}
	}
	for _, short := range []string{"pass", "pwd", "invite", "signature"} {
		if low == short || strings.HasSuffix(low, "_"+short) || strings.HasSuffix(low, "-"+short) {
			return true
		}
	}
	return false
}

// isLegacyHighPrecisionSecretKey avoids flagging benign legacy HTTP payloads
// like `key=value`, `private=false`, `max_tokens=100`, `author_name=Bob`, or
// `invite: bob@example.com` as credentials requiring rotation.
func isLegacyHighPrecisionSecretKey(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	if trimmed == "SSHPASS" {
		return true
	}
	low := strings.ToLower(trimmed)
	switch low {
	case "token_count", "tokens_in", "tokens_out", "max_tokens", "author", "authors", "authority", "author_name":
		return false
	}
	for _, suf := range []string{
		"password", "passwd", "passphrase", "pass_word", "pass-word",
		"secret", "api_key", "api-key", "apikey", "access_key", "access-key",
		"private_key", "private-key", "signing_key", "signing-key",
		"encryption_key", "encryption-key", "master_key", "master-key",
		"client_key", "client-key", "service_key", "service-key",
		"token", "authorization", "credential", "cookie",
	} {
		if low == suf || strings.HasSuffix(low, "_"+suf) || strings.HasSuffix(low, "-"+suf) || strings.HasSuffix(low, "."+suf) {
			return true
		}
	}
	return false
}

func isCommonNonSecretUser(u string) bool {
	switch strings.ToLower(u) {
	case "git", "root", "admin", "user", "deploy", "ubuntu", "ec2-user", "postgres", "mysql", "redis":
		return true
	}
	return false
}

func isKnownBoolShortFlag(tool string, c byte) bool {
	switch tool {
	case "sudo":
		return strings.IndexByte("HEniskKvbA", c) >= 0
	case "doas":
		return strings.IndexByte("Lns", c) >= 0
	case "env":
		return c == 'i' || c == '0'
	case "curl":
		return strings.IndexByte("sSfLkiIvgNOJRq460123G", c) >= 0
	case "rm", "cp", "mv", "mkdir", "chmod", "chown", "ln":
		return strings.IndexByte("rRfivpanLPd", c) >= 0
	case "git":
		return strings.IndexByte("pP", c) >= 0
	}
	return false
}

func isASCIILetterOrDigit(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func looksHighEntropy(s string) bool {
	if len(s) < 12 {
		return false
	}
	var upper, lower, digit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= '0' && c <= '9':
			digit = true
		}
	}
	return upper && lower && digit
}

func safeEnvKeyName(k string, known ...string) string {
	if len(k) == 0 || len(k) > 48 || looksHighEntropy(k) || tokenLikeRE.MatchString(k) || guardWPTokenRE.MatchString(k) {
		return "***"
	}
	for _, kn := range known {
		if len(kn) >= 8 && strings.Contains(k, kn) {
			return "***"
		}
	}
	return k
}

func isSafeLongFlag(flag string) bool {
	if len(flag) < 3 || len(flag) > 36 || !strings.HasPrefix(flag, "--") {
		return false
	}
	name := flag[2:]
	if looksHighEntropy(name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !isASCIILetterOrDigit(c) && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return !tokenLikeRE.MatchString(name) && !guardWPTokenRE.MatchString(name)
}

func safeLongFlagName(flag string) string {
	if isSafeLongFlag(flag) {
		return flag
	}
	return "--***"
}

func isSafeCommandWord(w string) bool {
	if w == "" || len(w) > 64 {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if !isASCIILetterOrDigit(c) && c != '/' && c != '.' && c != '_' && c != '-' && c != '~' {
			return false
		}
	}
	base := path.Base(w)
	if base == "" || base == "." || base == "/" || len(base) > 32 || looksHighEntropy(base) {
		return false
	}
	return !tokenLikeRE.MatchString(w) && !guardWPTokenRE.MatchString(w)
}

func isSafeSubcommand(w string) bool {
	if len(w) == 0 || len(w) > 24 {
		return false
	}
	if w[0] < 'a' || w[0] > 'z' {
		return false
	}
	for i := 1; i < len(w); i++ {
		c := w[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func isEnvWord(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := w[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func looksLikeGuardURL(w string) bool {
	idx := strings.Index(w, "://")
	if idx <= 0 {
		return false
	}
	scheme := w[:idx]
	// Handle wrapped schemes like jdbc:postgresql:// or git::https://
	if colon := strings.LastIndexByte(scheme, ':'); colon >= 0 {
		scheme = scheme[colon+1:]
	}
	if scheme == "" {
		return false
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && ((c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'))
		if !ok {
			return false
		}
	}
	return true
}

func hasSafeShellPathPrefix(w string) bool {
	if strings.HasPrefix(w, "./") || strings.HasPrefix(w, "../") || strings.HasPrefix(w, "~/") {
		return true
	}
	if strings.HasPrefix(w, "/") {
		for _, pfx := range guardSafeRootPrefixes {
			if strings.HasPrefix(w, pfx) {
				return true
			}
		}
	}
	return false
}

// sanitizeShellPath strictly validates a Bash redirection or positional path:
// requires a safe path prefix, disallows shell/query/assignment characters
// (`=`, `?`, `#`, `:`, `@`, spaces), and rejects high-entropy or token segments.
func sanitizeShellPath(p string, known ...string) string {
	if p == "" {
		return ""
	}
	if len(p) > 160 || !hasSafeShellPathPrefix(p) {
		return "***"
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !isASCIILetterOrDigit(c) && c != '/' && c != '.' && c != '_' && c != '-' && c != '~' {
			return "***"
		}
	}
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(p, k) {
			return "***"
		}
	}
	if guardInvitePathRE.MatchString(p) || guardWPTokenRE.MatchString(p) || tokenLikeRE.MatchString(p) {
		return "***"
	}
	for _, seg := range strings.Split(p, "/") {
		if len(seg) > 48 || looksHighEntropy(seg) {
			return "***"
		}
	}
	return p
}

func isSafePositionalPath(tool, w string, known ...string) bool {
	switch tool {
	case "sshpass", "redis-cli", "valkey-cli", "mysql", "mariadb", "mongosh", "mongo", "cqlsh", "ldapsearch", "ldapwhoami":
		return false
	}
	return sanitizeShellPath(w, known...) == w
}

// sanitizeToolFilePath sanitizes structured Write/Edit/MultiEdit/NotebookEdit
// file_path fields (which may legitimately contain spaces such as
// "docs/this is notes/AGENTS.md") while still stripping known/recognized tokens.
func sanitizeToolFilePath(p string, known ...string) string {
	if p == "" {
		return ""
	}
	if len(p) > 256 || strings.ContainsAny(p, "\r\n\t\"'`;|&$") {
		return "***"
	}
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(p, k) {
			return "***"
		}
	}
	if looksLikeGuardURL(p) {
		return redactGuardURL(p, known...)
	}
	if guardInvitePathRE.MatchString(p) || guardWPTokenRE.MatchString(p) || tokenLikeRE.MatchString(p) {
		return "***"
	}
	return p
}

func sanitizeToolFilePathList(s string, known ...string) string {
	if !strings.Contains(s, ", ") {
		return sanitizeToolFilePath(s, known...)
	}
	parts := strings.Split(s, ", ")
	for i, p := range parts {
		parts[i] = sanitizeToolFilePath(p, known...)
	}
	return strings.Join(parts, ", ")
}

func isAuthSchemeWord(s string) bool {
	switch strings.ToLower(s) {
	case "bearer", "basic", "digest", "token", "negotiate", "ntlm", "apikey", "aws4-hmac-sha256":
		return true
	}
	return false
}

func looksLikeBase64Cred(s string) bool {
	if strings.ContainsAny(s, "=+/") {
		return true
	}
	var hasUpperAfterFirst, hasLower, hasDigit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			if i > 0 {
				hasUpperAfterFirst = true
			}
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	return (hasUpperAfterFirst && hasLower) || (hasDigit && (hasUpperAfterFirst || hasLower))
}

func looksLikeBearerToken(s string) bool {
	if strings.HasPrefix(s, "-") && (len(s) <= 3 || strings.HasPrefix(s, "--")) {
		return false
	}
	if len(s) >= 12 || strings.ContainsAny(s, "-_.+/=:") {
		return true
	}
	var hasDigit, hasUpperAfterFirst bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if i > 0 && c >= 'A' && c <= 'Z' {
			hasUpperAfterFirst = true
		}
	}
	return hasDigit || hasUpperAfterFirst
}
