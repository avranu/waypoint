package requestsafety

import (
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	proseGitRE         = lazyre.New(`(?:\b[A-Za-z_][A-Za-z0-9_]*=\S*[ \t]+)*\bgit[ \t]`)
	envTokenRE         = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*=`)
	proseGitNegationRE = lazyre.New(`(?i)\b(?:never|not|don['’]t|mustn['’]t|shouldn['’]t|cannot|can['’]t|won['’]t|avoid|refuse\s+to)(?:\s+(?:use|using|run|running|pass|passing))?[\s\x60]+$`)
)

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
	"commit": {"--message", "--file", "--reuse-message", "--reedit-message", "--author", "--date", "--fixup", "--squash", "--template", "--trailer", "--cleanup", "--pathspec-from-file"},
	"push":   {"--push-option", "--repo", "--receive-pack", "--exec"},
}

// gitShortValueFlags take a value, so the rest of a cluster (or the next word)
// is not more flags. gitShortAttachedFlags only take an attached value.
var (
	gitShortValueFlags    = map[string]string{"commit": "mFCct", "push": "o"}
	gitShortAttachedFlags = map[string]string{"commit": "uS", "push": ""}
)

// hookSkippingEnv reports whether the assignment turns git hooks off for the
// command it prefixes.
func hookSkippingEnv(assignment string) bool {
	name, val, _ := strings.Cut(assignment, "=")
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

// gitWordsBypassHooks reports whether words, a tokenized git command with any
// VAR=value prefixes, commit or push with hooks skipped.
func gitWordsBypassHooks(words []string) bool {
	skipped := false
	for ; len(words) > 0 && envTokenRE.MatchString(words[0]); words = words[1:] {
		skipped = skipped || hookSkippingEnv(words[0])
	}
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

// matchGitHookBypass reports whether the shell command cmd skips git hooks.
func matchGitHookBypass(cmd string) bool {
	cmd = strings.TrimLeft(cmd, "$( \t")
	words, _ := shellWords(cmd, false)
	return gitWordsBypassHooks(words)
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
		if gitWordsBypassHooks(words) && !proseGitNegationRE.MatchString(s[:loc[0]]) {
			return s[loc[0]:consumed], true
		}
	}
	return "", false
}
