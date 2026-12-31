package requestsafety

import (
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const negationLookbackBytes = 80

var (
	proseGitRE         = lazyre.New(`(?:\b(?:(?:env|command)[ \t]+(?:-p[ \t]+)?|[A-Za-z_][A-Za-z0-9_]*=\S*[ \t]+))*\bgit[ \t]`)
	envTokenRE         = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*=`)
	proseGitNegationRE = lazyre.New(`(?i)\b(?:never|not|don['’]t|mustn['’]t|shouldn['’]t|cannot|can['’]t|won['’]t|avoid|refuse\s+to)(?:\s+(?:be|ever|to|just|simply|use|using|run|running|pass|passing|call|calling|invoke|invoking|execute|executing|add|adding))*\s+$`)
)

// tailLookback returns at most the last n bytes of s, advancing past any
// leading UTF-8 continuation bytes so regex matching never sees a split rune.
func tailLookback(s string, n int) string {
	if len(s) <= n {
		return s
	}
	start := len(s) - n
	for start < len(s) && (s[start]&0xc0) == 0x80 {
		start++
	}
	return s[start:]
}

// stripInlineMarkdown removes Markdown emphasis/code delimiters (*, `, ~, and
// boundary _) from a short lookback snippet so formatting such as
// "Do not **disable**" or "**Never `bypass`" still matches negation patterns.
func stripInlineMarkdown(s string) string {
	if !strings.ContainsAny(s, "*_`~") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	isAlphaNum := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '*', '`', '~':
			continue
		case '_':
			if i > 0 && isAlphaNum(s[i-1]) && i+1 < len(s) && isAlphaNum(s[i+1]) {
				b.WriteByte(c)
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// splitShellCommands splits a shell snippet into individual commands while
// honoring single/double quotes, backslash escapes, and # comments. Command
// substitutions $(...) are extracted even inside double quotes so embedded
// commands like "$(git commit --no-verify)" are still inspected.
func splitShellCommands(raw string) []string {
	return splitShell(raw, true)
}

// splitShellPipelines splits a shell snippet into pipelines, each represented
// as its pipe-separated stages, while honoring shell quoting and escapes.
func splitShellPipelines(raw string) [][]string {
	pipelines := splitShell(raw, false)
	out := make([][]string, 0, len(pipelines))
	for _, p := range pipelines {
		out = append(out, splitUnquotedPipe(p))
	}
	return out
}

func splitShell(s string, splitPipe bool) []string {
	var out []string
	start := 0
	var quote byte
	inComment := false
	atWordStart := true
	emit := func(end int) {
		if seg := strings.TrimSpace(s[start:end]); seg != "" {
			out = append(out, seg)
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inComment {
			if c == '\n' || c == '\r' {
				inComment = false
				start = i + 1
				atWordStart = true
			}
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '"' {
				quote = 0
				continue
			}
			if c == '$' && i+1 < len(s) && s[i+1] == '(' {
				if inner, endIdx, ok := extractCmdSubst(s, i+2); ok {
					out = append(out, splitShell(inner, splitPipe)...)
					i = endIdx
				}
			}
			continue
		}
		if c == '#' && atWordStart {
			emit(i)
			inComment = true
			continue
		}
		if c == '\\' && i+1 < len(s) {
			atWordStart = false
			i++
			continue
		}
		if c == '\'' {
			// English contractions like "Don't" inside prose are not shell quotes.
			if i > 0 && isASCIIAlpha(s[i-1]) && i+1 < len(s) && isASCIIAlpha(s[i+1]) {
				atWordStart = false
				continue
			}
			quote = '\''
			atWordStart = false
			continue
		}
		if c == '"' {
			quote = '"'
			atWordStart = false
			continue
		}
		if c == '\n' || c == '\r' || c == ';' {
			emit(i)
			start = i + 1
			atWordStart = true
			continue
		}
		if (c == '&' && i+1 < len(s) && s[i+1] == '&') || (c == '|' && i+1 < len(s) && s[i+1] == '|') {
			emit(i)
			i++
			start = i + 1
			atWordStart = true
			continue
		}
		if splitPipe && c == '|' {
			emit(i)
			start = i + 1
			atWordStart = true
			continue
		}
		if c == '$' && i+1 < len(s) && s[i+1] == '(' {
			emit(i)
			i++
			start = i + 1
			atWordStart = true
			continue
		}
		atWordStart = c == ' ' || c == '\t' || c == '('
	}
	if quote != 0 {
		// Fail closed on an unclosed quote: split the unclosed tail with the
		// raw separator regex so a stray quote cannot hide trailing commands.
		re := pipelineSplitRE
		if splitPipe {
			re = commandSplitRE
		}
		for _, seg := range re.Split(s[start:], -1) {
			if seg = strings.TrimSpace(seg); seg != "" {
				out = append(out, seg)
			}
		}
		return out
	}
	emit(len(s))
	return out
}

// extractCmdSubst finds the balanced closing ')' for a $( starting at bodyStart.
func extractCmdSubst(s string, bodyStart int) (inner string, closeIdx int, ok bool) {
	depth := 1
	var quote byte
	for i := bodyStart; i < len(s); i++ {
		c := s[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '"' {
				quote = 0
			}
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[bodyStart:i], i, true
			}
		}
	}
	return "", 0, false
}

func splitUnquotedPipe(s string) []string {
	var stages []string
	start := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '"' {
				quote = 0
			}
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case '\'':
			if i == 0 || !isASCIIAlpha(s[i-1]) || i+1 >= len(s) || !isASCIIAlpha(s[i+1]) {
				quote = '\''
			}
		case '"':
			quote = '"'
		case '|':
			stages = append(stages, s[start:i])
			start = i + 1
		}
	}
	if quote != 0 {
		return strings.Split(s, "|")
	}
	stages = append(stages, s[start:])
	return stages
}

// shellWords tokenizes the first shell command of s, honoring quotes and
// backslash escapes. It stops at an unquoted newline, separator, or backtick,
// and in prose also after a word ending in sentence punctuation. It returns the
// words and how many bytes of s they span.
func shellWords(s string, prose bool) (words []string, end int) {
	var b strings.Builder
	var quote byte
	inWord, bare := false, false // bare: the last byte added was unquoted
	flush := func() (stop bool) {
		if !inWord {
			return false
		}
		w := b.String()
		if prose && bare {
			if t := strings.TrimRight(w, ".,?!:"); t != w {
				w, stop = t, true
			}
		}
		words = append(words, w)
		b.Reset()
		inWord, bare = false, false
		return stop
	}
	for end = 0; end < len(s); end++ {
		c := s[end]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
				continue
			}
			if c == '\\' && quote == '"' && end+1 < len(s) && strings.IndexByte("\"\\$`", s[end+1]) >= 0 {
				end++
				c = s[end]
			}
		case c == '"' || c == '\'':
			quote, inWord, bare = c, true, false
			continue
		case c == '\\' && end+1 < len(s):
			end++
			c = s[end]
		case c == ' ' || c == '\t':
			if flush() {
				return words, end
			}
			continue
		case strings.IndexByte("\n\r;&|`()", c) >= 0:
			flush()
			return words, end
		default:
			bare = true
		}
		b.WriteByte(c)
		inWord = true
	}
	flush()
	return words, end
}

// gitValueFlags are the subcommand options whose next word is their value.
var gitValueFlags = map[string][]string{
	"commit":      {"--message", "--file", "--reuse-message", "--reedit-message", "--author", "--date", "--fixup", "--squash", "--template", "--trailer", "--cleanup", "--pathspec-from-file"},
	"push":        {"--push-option", "--repo", "--receive-pack", "--exec"},
	"merge":       {"--message", "--file", "--strategy", "--strategy-option", "--into-name", "--cleanup"},
	"rebase":      {"--onto", "--exec", "--strategy", "--strategy-option"},
	"cherry-pick": {"--mainline", "--strategy", "--strategy-option", "--cleanup"},
	"am":          {"--directory", "--exclude", "--include", "--whitespace", "--patch-format", "--quoted-cr"},
}

// gitShortValueFlags take a value, so the rest of a cluster (or the next word)
// is not more flags. gitShortAttachedFlags only take an attached value.
var (
	gitShortValueFlags    = map[string]string{"commit": "mFCct", "push": "o", "merge": "mFsX", "rebase": "xsX", "cherry-pick": "msX", "am": "pC"}
	gitShortAttachedFlags = map[string]string{"commit": "uS", "push": "", "merge": "S", "rebase": "S", "cherry-pick": "S", "am": "S"}
)

// hookSkippingEnv reports whether the assignment turns git hooks off for the
// command it prefixes.
func hookSkippingEnv(assignment string) bool {
	name, val, ok := strings.Cut(assignment, "=")
	if !ok {
		return false
	}
	switch name {
	case "HUSKY", "LEFTHOOK":
		return val == "0"
	case "HUSKY_SKIP_HOOKS":
		return val == "1" || strings.EqualFold(val, "true")
	case "SKIP":
		return val != ""
	}
	return false
}

func setsHooksPath(config string) bool {
	return strings.HasPrefix(strings.ToLower(config), "core.hookspath=")
}

// stripGitCommandWrappers strips leading VAR=value assignments as well as
// `env` and `command` wrappers, reporting whether any hook-skipping env var
// was assigned along the way.
func stripGitCommandWrappers(words []string) ([]string, bool) {
	skipped := false
	for len(words) > 0 {
		w := words[0]
		if envTokenRE.MatchString(w) {
			skipped = skipped || hookSkippingEnv(w)
			words = words[1:]
			continue
		}
		if w == "env" || strings.HasSuffix(w, "/env") {
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				switch flag {
				case "-u", "--unset", "-C", "--chdir", "-S", "--split-string":
					if len(words) > 0 {
						words = words[1:]
					}
				}
			}
			continue
		}
		if w == "command" {
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if strings.ContainsAny(flag[1:], "vV") {
					// `command -v git` / `command -V git` only inspects PATH.
					return nil, false
				}
			}
			continue
		}
		break
	}
	return words, skipped
}

// gitConfigDisablesHooks reports whether `git config ...` sets core.hooksPath
// (as opposed to reading or unsetting it).
func gitConfigDisablesHooks(args []string) bool {
	var pos []string
	endOpts := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !endOpts && w == "--" {
			endOpts = true
			continue
		}
		if !endOpts && strings.HasPrefix(w, "-") {
			switch w {
			case "--get", "--get-all", "--get-regexp", "--get-urlmatch", "--list", "-l", "--unset", "--unset-all":
				return false
			case "-f", "--file", "--blob", "--type", "--default", "--value", "--comment":
				i++
			}
			continue
		}
		pos = append(pos, w)
	}
	return len(pos) >= 2 && strings.EqualFold(pos[0], "core.hookspath")
}

// gitWordsBypassHooks reports whether words, a tokenized git command with any
// VAR=value, env, or command prefixes, bypasses or disables git hooks.
func gitWordsBypassHooks(words []string) bool {
	return gitWordsBypassHooksWithEnv(words, false)
}

func gitWordsBypassHooksWithEnv(words []string, inheritedSkip bool) bool {
	words, skipped := stripGitCommandWrappers(words)
	skipped = skipped || inheritedSkip
	if len(words) < 2 || (words[0] != "git" && !strings.HasSuffix(words[0], "/git")) {
		return false
	}
	i := 1
	for ; i < len(words) && strings.HasPrefix(words[i], "-"); i++ {
		switch w := words[i]; w {
		case "-c":
			i++
			skipped = skipped || (i < len(words) && setsHooksPath(words[i]))
		case "-C", "--git-dir", "--work-tree", "--namespace", "--config-env":
			i++
		default:
			if v, ok := strings.CutPrefix(w, "-c"); ok {
				skipped = skipped || setsHooksPath(v)
			}
		}
	}
	if i >= len(words) {
		return false
	}
	sub := words[i]
	if sub == "config" {
		return gitConfigDisablesHooks(words[i+1:])
	}
	long, ok := gitValueFlags[sub]
	if !ok {
		return false
	}
	if skipped {
		return true
	}
	for i++; i < len(words); i++ {
		w := words[i]
		switch {
		case w == "--":
			return false
		case w == "--no-verify":
			return true
		case strings.HasPrefix(w, "--"):
			if slices.Contains(long, w) {
				i++
			}
		case strings.HasPrefix(w, "-"):
			for j := 1; j < len(w); j++ {
				if w[j] == 'n' && sub == "commit" {
					return true
				}
				if strings.IndexByte(gitShortValueFlags[sub], w[j]) >= 0 {
					if j == len(w)-1 {
						i++
					}
					break
				}
				if strings.IndexByte(gitShortAttachedFlags[sub], w[j]) >= 0 {
					break
				}
			}
		}
	}
	return false
}

// updateHookSkipEnv tracks `export HUSKY=0`, `HUSKY=0; export HUSKY`, and
// `unset HUSKY` across shell commands in the same snippet.
func updateHookSkipEnv(seg string, shellVars, exported map[string]bool) {
	words, _ := shellWords(strings.TrimLeft(seg, "$( \t"), false)
	if len(words) == 0 {
		return
	}
	if words[0] == "export" {
		for _, w := range words[1:] {
			if strings.HasPrefix(w, "-") {
				continue
			}
			if name, _, ok := strings.Cut(w, "="); ok {
				skip := hookSkippingEnv(w)
				shellVars[name] = skip
				exported[name] = skip
			} else if skip, ok := shellVars[w]; ok {
				exported[w] = skip
			}
		}
		return
	}
	if words[0] == "unset" {
		for _, w := range words[1:] {
			if strings.HasPrefix(w, "-") {
				continue
			}
			delete(shellVars, w)
			delete(exported, w)
		}
		return
	}
	// Bare assignment-only segment (e.g. `HUSKY=0` before `export HUSKY`).
	for _, w := range words {
		if !envTokenRE.MatchString(w) {
			return
		}
	}
	for _, w := range words {
		name, _, _ := strings.Cut(w, "=")
		shellVars[name] = hookSkippingEnv(w)
	}
}

func hasAnyTrue(m map[string]bool) bool {
	for _, v := range m {
		if v {
			return true
		}
	}
	return false
}

// matchGitHookBypass reports whether the shell command cmd skips git hooks.
func matchGitHookBypass(cmd string) bool {
	return matchGitHookBypassWithEnv(cmd, false)
}

func matchGitHookBypassWithEnv(cmd string, inheritedSkip bool) bool {
	cmd = strings.TrimLeft(cmd, "$( \t")
	words, _ := shellWords(cmd, false)
	return gitWordsBypassHooksWithEnv(words, inheritedSkip)
}

// isNegatedBefore reports whether the text immediately before pos ends with a
// prose negation such as "Never use", "Do not run", or "Avoid" (ignoring
// adjacent Markdown formatting and excluding rhetorical "why not").
func isNegatedBefore(s string, pos int) bool {
	before := stripInlineMarkdown(tailLookback(s[:pos], negationLookbackBytes))
	return proseGitNegationRE.MatchString(before) && !whyNotRE.MatchString(before)
}

// matchProseGitHookBypass finds a hook-skipping git command written inline in
// prose. Text already consumed by an earlier git command (such as a quoted
// commit message) is not rescanned.
func matchProseGitHookBypass(s string) (string, bool) {
	consumed := 0
	for _, loc := range proseGitRE.FindAllStringIndex(s, -1) {
		if loc[0] < consumed {
			continue
		}
		words, n := shellWords(s[loc[0]:], true)
		consumed = loc[0] + n
		if gitWordsBypassHooks(words) && !isNegatedBefore(s, loc[0]) {
			return s[loc[0]:consumed], true
		}
	}
	return "", false
}
