package main

import (
	"path"
	"strings"

	redactor "git.jmann.me/claude/waypoint/internal/redact"
	trscript "git.jmann.me/claude/waypoint/internal/transcript"
)

// shellWords splits a command line into segments (at && || ; | & and
// newlines) of words with quotes removed. It follows the shell closely
// enough for heads, not for running anything: quoted strings and $(…) stay
// inside their word, here-document bodies and comments are skipped,
// redirections are dropped.
func shellWords(cmd string) [][]string {
	var segs [][]string
	var cur []string
	var word strings.Builder
	inWord := false
	var heredocs []string
	flushWord := func() {
		if inWord {
			cur = append(cur, word.String())
			word.Reset()
			inWord = false
		}
	}
	endSeg := func() {
		flushWord()
		if len(cur) > 0 {
			segs = append(segs, cur)
		}
		cur = nil
	}
	r := []rune(cmd)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			flushWord()
		case c == '\n':
			endSeg()
			for len(heredocs) > 0 {
				delim := heredocs[0]
				heredocs = heredocs[1:]
				for i+1 < len(r) {
					j := i + 1
					for j < len(r) && r[j] != '\n' {
						j++
					}
					line := strings.TrimSpace(string(r[i+1 : j]))
					i = j
					if line == delim || j >= len(r) {
						break
					}
				}
			}
		case c == ';':
			endSeg()
		case c == '|':
			endSeg()
			if i+1 < len(r) && (r[i+1] == '|' || r[i+1] == '&') {
				i++
			}
		case c == '&':
			if i+1 < len(r) && r[i+1] == '&' {
				endSeg()
				i++
			} else if i+1 < len(r) && r[i+1] == '>' || inWord && strings.HasSuffix(word.String(), ">") || i > 0 && r[i-1] == '>' {
				word.WriteRune(c)
				inWord = true
			} else {
				endSeg()
			}
		case c == '#' && !inWord:
			for i < len(r) && r[i] != '\n' {
				i++
			}
			i--
		case c == ')' || (c == '}' && !inWord):
			endSeg()
		case (c == '(' || c == '{') && !inWord:
		case c == '\\':
			if i+1 < len(r) {
				i++
				word.WriteRune(r[i])
				inWord = true
			}
		case c == '\'':
			inWord = true
			for i++; i < len(r) && r[i] != '\''; i++ {
				word.WriteRune(r[i])
			}
		case c == '"':
			inWord = true
			for i++; i < len(r) && r[i] != '"'; i++ {
				if r[i] == '\\' && i+1 < len(r) {
					i++
				}
				word.WriteRune(r[i])
			}
		case c == '`':
			inWord = true
			word.WriteRune(c)
			for i++; i < len(r) && r[i] != '`'; i++ {
				word.WriteRune(r[i])
			}
			word.WriteRune('`')
		case c == '$' && i+1 < len(r) && r[i+1] == '(':
			inWord = true
			depth := 0
			for ; i < len(r); i++ {
				word.WriteRune(r[i])
				if r[i] == '(' {
					depth++
				} else if r[i] == ')' {
					depth--
					if depth == 0 {
						break
					}
				}
			}
		case c == '<' && i+1 < len(r) && r[i+1] == '<' && (i+2 >= len(r) || r[i+2] != '<'):
			j := i + 2
			if j < len(r) && r[j] == '-' {
				j++
			}
			for j < len(r) && (r[j] == ' ' || r[j] == '\t') {
				j++
			}
			k := j
			for k < len(r) && !strings.ContainsRune(" \t\n;|&)", r[k]) {
				k++
			}
			heredocs = append(heredocs, strings.Trim(string(r[j:k]), `'"\`))
			i = k - 1
			flushWord()
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	endSeg()
	return segs
}

var (
	assignRE        = trscript.AssignRE
	subcommandTools = trscript.SubcommandTools
	shells          = trscript.Shells
)

const maxHeads = 12

func stripWords(seg []string) []string     { return trscript.StripWords(seg) }
func stripParsed(w []string) []string      { return trscript.StripParsed(w) }
func headOf(words []string) string         { return trscript.HeadOf(words) }
func shellDashC(a []string) (string, bool) { return trscript.ShellDashC(a) }

// CommandHeads returns the heads of a shell command line, in order, without
// arguments or duplicates within the call.
func CommandHeads(cmd string) []string {
	var heads []string
	seen := map[string]bool{}
	add := func(h string) {
		if h != "" && !seen[h] && len(heads) < maxHeads {
			seen[h] = true
			heads = append(heads, h)
		}
	}
	walkCommands(cmd, 0, func(words []string) { add(headOf(words)) })
	return heads
}

// walkCommands calls fn with the words of each command a line runs, going
// into `bash -c SCRIPT`.
func walkCommands(cmd string, depth int, fn func(words []string)) {
	for _, seg := range shellWords(cmd) {
		words := stripWords(seg)
		if len(words) == 0 {
			continue
		}
		if depth < 3 && shells[path.Base(words[0])] {
			if inner, ok := shellDashC(words[1:]); ok {
				walkCommands(inner, depth+1, fn)
				continue
			}
		}
		fn(words)
	}
}

// Free-text credential redaction delegates to internal/redact so cmd/wp and
// server-side indexing share one implementation (WP-2845).
var (
	secretRE      = redactor.SecretRE
	tokenLikeRE   = redactor.TokenLikeRE
	digestAuthRE  = redactor.DigestAuthRE
	schemeAuthRE  = redactor.SchemeAuthRE
	pemKeyRE      = redactor.PEMKeyRE
	urlPasswordRE = redactor.URLPasswordRE
	urlUserRE     = redactor.URLUserRE
	redactSteps   = redactor.Steps
)

const pemKeyRepl = redactor.PEMKeyRepl

type redactStep = redactor.Step

func replaceStep(s string, st redactStep, fix func(m, r string) string) string {
	return redactor.ReplaceStep(s, st, fix)
}

// redact hides credentials in text that may leave the machine. Redact
// before cutting, so a cut never leaves part of a token.
func redact(s string) string {
	return redactor.Text(s)
}
