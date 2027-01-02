package redact

import (
	"bytes"
	"encoding/json"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Free-text and transcript JSONL secret redaction (WP-1466, WP-2845).
// Used by cmd/wp (transcript archive & testsum) and server-side indexing
// (session_human_prompts / corpus) so both sides enforce the exact same rules.
var (
	// SecretRE finds credentials in text: NAME=value and name: value where the
	// name holds a secret word, --password-style flags (with space or =),
	// quoted multi-word values, and Bearer values.
	SecretRE = lazyre.New(`(?i)([\w-]*(?:token|secret|passw(?:or)?d|api[_-]?key|apikey|access[_-]?key|private[_-]?key|authorization|credential)[\w-]*["']?\s*[=:]\s*|--(?:token|secret|password|passwd|api[_-]?key|auth|access[_-]?key)(?:\s+|=)|bearer\s+)(?:(')[^'\r\n]{4,}'|(")[^"\r\n]{4,}"|(["']?)(?:(?:bearer|basic|token|negotiate|ntlm)\s+)?[^\s"']{4,})`)

	// TokenLikeRE matches recognizable vendor/format credential shapes.
	TokenLikeRE = lazyre.New(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{22,}|glpat-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|AIza[A-Za-z0-9_-]{35,}|npm_[A-Za-z0-9]{36,}|pypi-[A-Za-z0-9_-]{16,}|xapp-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,})`)

	// DigestAuthRE takes a Digest Authorization header's whole value.
	DigestAuthRE = lazyre.New(`(?i)(\bauthorization["']?\s*[=:]\s*["']?digest\s+)[^\r\n']+`)

	// SchemeAuthRE takes any scheme word and credential in an Authorization value.
	SchemeAuthRE = lazyre.New(`(?i)(\bauthorization["']?\s*[=:]\s*["']?)[\w-]+\s+[^\s"']{4,}`)

	// PEMKeyRE blanks a PEM or PGP private key's body between BEGIN and END.
	PEMKeyRE = lazyre.New(`(-----BEGIN [A-Z ]*PRIVATE KEY-----)(?s:.*?)(-----END [A-Z ]*PRIVATE KEY-----|\z)|(-----BEGIN [A-Z ]*PRIVATE KEY BLOCK-----)(?s:.*?)(-----END [A-Z ]*PRIVATE KEY BLOCK-----|\z)`)

	// URLPasswordRE finds the password in a URL's userinfo (scheme://user:pw@host).
	URLPasswordRE = lazyre.New(`(://[^\s/:@]+:)[^\s/@]+@`)

	// URLUserRE finds a URL user part that may itself be a token.
	URLUserRE = lazyre.New(`://[^\s/:@?#]{8,}(?::\*\*\*|:)?@`)

	// TranscriptSecretKeyRE matches JSON object keys whose string values are
	// secrets in transcripts. "auth" is matched as a word of its own so author
	// and authority are not caught.
	TranscriptSecretKeyRE = lazyre.New(`(?i)token|secret|passw(?:or)?d|api[_-]?key|access[_-]?key|private[_-]?key|authorization|credential|cookie|jwt|bearer|(?:^|[^a-z])auth(?:$|[^a-z])`)
)

// PEMKeyRepl is the replacement template used with PEMKeyRE.
const PEMKeyRepl = "${1}${3}***${2}${4}"

// Step is one pattern of Text and what replaces a match of it; sub is the match
// and its groups, as FindStringSubmatch gives them.
type Step struct {
	RE   *lazyre.Regexp
	Repl func(sub []string) string
}

// Steps are Text's patterns after PEMKeyRE, in the order they run.
var Steps = []Step{
	{URLPasswordRE, func(sub []string) string { return sub[1] + "***@" }},
	{URLUserRE, func(sub []string) string { return blankURLUser(sub[0]) }},
	{DigestAuthRE, func(sub []string) string { return sub[1] + "***" }},
	{SchemeAuthRE, func(sub []string) string { return sub[1] + "***" }},
	{SecretRE, func(sub []string) string {
		switch {
		case len(sub) > 2 && sub[2] == "'":
			return sub[1] + "'***'"
		case len(sub) > 3 && sub[3] == `"`:
			return sub[1] + `"***"`
		case len(sub) > 4:
			return sub[1] + sub[4] + "***"
		default:
			return sub[1] + "***"
		}
	}},
	{TokenLikeRE, func([]string) string { return "***" }},
}

func blankURLUser(m string) string {
	u := m[len("://") : len(m)-1]
	rest := ""
	if i := strings.IndexByte(u, ':'); i >= 0 {
		u, rest = u[:i], u[i:]
	}
	if len(u) < 20 && (!strings.ContainsAny(u, "0123456789") || strings.Trim(u, "0123456789") == "") {
		return m
	}
	return "://***" + rest + "@"
}

// ReplaceStep replaces every match of st in s; fix, when set, may change a
// match's replacement given the matched text.
func ReplaceStep(s string, st Step, fix func(m, r string) string) string {
	idx := st.RE.FindAllStringSubmatchIndex(s, -1)
	if idx == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, ix := range idx {
		sub := make([]string, len(ix)/2)
		for g := range sub {
			if ix[2*g] >= 0 {
				sub[g] = s[ix[2*g]:ix[2*g+1]]
			}
		}
		r := st.Repl(sub)
		if fix != nil {
			r = fix(sub[0], r)
		}
		b.WriteString(s[last:ix[0]])
		b.WriteString(r)
		last = ix[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

// Text hides credentials in free text (prompts, commands, logs, transcript
// strings). Redact before cutting, so a cut never leaves part of a token.
func Text(s string) string {
	s = PEMKeyRE.ReplaceAllString(s, PEMKeyRepl)
	for _, st := range Steps {
		s = ReplaceStep(s, st, nil)
	}
	return s
}

// TextCounted redacts known secrets (length >= 8) and credential patterns from
// s, reporting whether a known secret and/or a pattern changed the text.
func TextCounted(s string, known []string) (out string, knownHit, patternHit bool) {
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			s = strings.ReplaceAll(s, k, "***")
			knownHit = true
		}
	}
	r := Text(s)
	return r, knownHit, r != s
}

// Count says how many string values redaction blanked in a line (or a piece),
// and by which rule.
type Count struct {
	Total   int64
	Key     int64 // under a key that names a secret
	Known   int64 // a caller-provided known secret
	Pattern int64 // a credential of a known shape
}

// Add merges o's counts into r.
func (r *Count) Add(o Count) {
	r.Total += o.Total
	r.Key += o.Key
	r.Known += o.Known
	r.Pattern += o.Pattern
}

// Rules returns the non-zero per-rule counts for server storage.
func (r Count) Rules() map[string]int64 {
	m := map[string]int64{}
	for k, n := range map[string]int64{"secret_key": r.Key, "known_value": r.Known, "pattern": r.Pattern} {
		if n > 0 {
			m[k] = n
		}
	}
	return m
}

// StubLine is the fail-closed JSONL replacement when a line cannot be safely
// redacted.
func StubLine() []byte {
	return []byte(`{"type":"redaction-failed","note":"a line that redaction could not make safe was not sent"}` + "\n")
}

// TranscriptLine redacts one JSONL line in place, keeping JSON structure intact.
func TranscriptLine(line []byte, known []string) ([]byte, bool) {
	out, ok, _ := TranscriptLineCounted(line, known)
	return out, ok
}

// TranscriptLineCounted redacts one JSONL line (or plain text line if not valid
// JSON) and counts what it blanked.
func TranscriptLineCounted(line []byte, known []string) ([]byte, bool, Count) {
	var cnt Count
	if !json.Valid(bytes.TrimSpace(line)) {
		body, end := line, []byte(nil)
		if n := len(bytes.TrimRight(line, "\r\n")); n < len(line) {
			body, end = line[:n], line[n:]
		}
		r, kh, ph := TextCounted(string(body), known)
		if kh || ph {
			cnt.Total = 1
			if kh {
				cnt.Known = 1
			}
			if ph {
				cnt.Pattern = 1
			}
		}
		return append([]byte(r), end...), true, cnt
	}
	var out []byte
	copied := 0
	pendingSecret := false
	depth := 0
	for i := 0; i < len(line); {
		c := line[i]
		if c != '"' {
			switch {
			case pendingSecret && (c == ':' || c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			case pendingSecret && (c == '[' || c == '{'):
				pendingSecret, depth = false, 1
			case pendingSecret:
				pendingSecret = false
			case depth > 0 && (c == '[' || c == '{'):
				depth++
			case depth > 0 && (c == ']' || c == '}'):
				depth--
			}
			i++
			continue
		}
		j := i + 1
		for j < len(line) && line[j] != '"' {
			if line[j] == '\\' {
				j++
			}
			j++
		}
		if j >= len(line) {
			return StubLine(), false, Count{}
		}
		lit := line[i+1 : j]
		k := j + 1
		for k < len(line) && (line[k] == ' ' || line[k] == '\t' || line[k] == '\n' || line[k] == '\r') {
			k++
		}
		var repl []byte
		switch {
		case k < len(line) && line[k] == ':':
			if depth == 0 {
				pendingSecret = isSecretKeyLiteral(lit)
			}
		case pendingSecret || depth > 0:
			pendingSecret = false
			if len(lit) > 0 && string(lit) != "***" {
				repl = []byte("***")
				cnt.Total++
				cnt.Key++
			}
		case MayHoldSecret(lit, known):
			var s string
			if err := json.Unmarshal(line[i:j+1], &s); err != nil {
				return StubLine(), false, Count{}
			}
			if r, kh, ph := TextCounted(s, known); r != s {
				if kh {
					cnt.Known++
				}
				if ph {
					cnt.Pattern++
				}
				cnt.Total++
				q, err := MarshalString(r)
				if err != nil {
					return StubLine(), false, Count{}
				}
				repl = q[1 : len(q)-1]
			}
		}
		if repl != nil {
			out = append(out, line[copied:i+1]...)
			out = append(out, repl...)
			copied = j
		}
		i = j + 1
	}
	if out == nil {
		return line, true, cnt
	}
	return append(out, line[copied:]...), true, cnt
}

// isSecretKeyLiteral matches a JSON object key literal against
// TranscriptSecretKeyRE, decoding JSON escapes (\u0074oken -> token) first so
// unicode-escaped secret keys cannot evade redaction.
func isSecretKeyLiteral(lit []byte) bool {
	if bytes.IndexByte(lit, '\\') >= 0 {
		var decoded string
		if json.Unmarshal(append(append([]byte{'"'}, lit...), '"'), &decoded) == nil {
			return TranscriptSecretKeyRE.MatchString(decoded)
		}
	}
	return TranscriptSecretKeyRE.Match(lit)
}

// MarshalString JSON-encodes s without HTML escaping or a trailing newline.
func MarshalString(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// secretHints are lower-case substrings that a string must contain for Text to
// have any chance of finding a secret.
var secretHints = []string{"token", "secret", "passw", "apikey", "api_key", "api-key", "access_key", "access-key",
	"accesskey", "private_key", "private-key", "privatekey", "authorization", "credential", "bearer", "://", "--auth",
	"sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-", "xox", "akia", "eyj", "private key",
	"sk_live_", "sk_test_", "rk_live_", "rk_test_", "aiza", "npm_", "pypi-", "xapp-"}

// MayHoldSecret reports whether a JSON-escaped string literal might hold a
// secret matching Text or any known value.
func MayHoldSecret(lit []byte, known []string) bool {
	if len(lit) < 4 {
		return false
	}
	s := string(lit)
	if bytes.IndexByte(lit, '\\') >= 0 {
		var d string
		if json.Unmarshal(append(append([]byte{'"'}, lit...), '"'), &d) == nil {
			s = d
		}
	}
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			return true
		}
	}
	l := strings.ToLower(s)
	for _, h := range secretHints {
		if strings.Contains(l, h) {
			return true
		}
	}
	return false
}
