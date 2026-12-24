package main

import (
	"bytes"
	"encoding/json"
	"path"
	"slices"
	"sort"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
	trscript "git.jmann.me/claude/waypoint/internal/transcript"
)

// Guard-specific patterns supplementing cmd/wp/usage_heads.go's shared redactor
// (pemKeyRE, urlPasswordRE, urlUserRE, digestAuthRE, schemeAuthRE, tokenLikeRE).
var (
	guardWPTokenRE      = lazyre.New(`\bwp[tsda]_[A-Za-z0-9_-]{8,}`)
	guardInvitePathRE   = lazyre.New(`(?i)(/(?:auth/)?(?:invite|invites|reset)/)[^\s"'?&#/]{6,}`)
	guardTruncURLPassRE = lazyre.New("(://[^\\s/:@]+:)([^\\s/@]*[^\\s/@0-9][^\\s/@]*|[0-9]{6,})\u2026")
	guardTruncJWTRE     = lazyre.New("\\beyJ[A-Za-z0-9_-]{10,}\\.[A-Za-z0-9_-]{5,}(?:\\.[A-Za-z0-9_-]*)?\u2026")
	guardBearerTextRE   = lazyre.New(`(?i)(\bbearer\s+)([^\s"'&;|)\]]+)`)
	guardBasicTextRE    = lazyre.New(`(?i)(\bbasic\s+)([A-Za-z0-9+/]{8,}={0,2})`)
	// The text pass matches a key or long flag first and reads its value
	// after, so a benign key (`env: password=x`) never consumes a secret one.
	guardTextKeyRE    = lazyre.New(`([A-Za-z_][A-Za-z0-9_-]*)((?:\\*["'])?\s*(?::=|=>|==|=|:)\s*)`)
	guardTextFlagRE   = lazyre.New(`--([A-Za-z][A-Za-z0-9_-]*)[ \t]+`)
	guardTextValueRE  = lazyre.New(`^(?:\\+"[^"\r\n]*?\\+"|"(?:\\.|[^"\\\r\n])*"?|'[^'\r\n]*'?|[^\s"'&;|)\]]+)`)
	guardTextCookieRE = lazyre.New(`^[^"'\r\n]+`)
)

// Tool tables for short credential flags whose letters (-u, -p, -P, -a, -w, -b)
// are tool-specific and would cause false positives if redacted globally (e.g.
// git push -u origin:main, docker run -p 8080:80, mkdir -p, mysql -p mydb).
var (
	guardShellTools = map[string]bool{
		"bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true, "ash": true, "su": true,
	}
	// MySQL-family clients only take an inline password attached to -p (-pPASS);
	// a separate `-p mydb` prompts for a password and treats mydb as the database.
	guardAttachedOnlyPassPTools = map[string]bool{
		"mysql": true, "mariadb": true, "mysqldump": true, "mysqladmin": true,
		"mysqlimport": true, "mysqlshow": true,
	}
	guardPassPTools = map[string]bool{
		"sshpass": true, "mongo": true, "mongosh": true, "mongodump": true,
		"mongorestore": true, "mongoexport": true, "mongoimport": true, "cqlsh": true,
		"mosquitto_pub": true, "mosquitto_sub": true, "rabbitmqadmin": true,
		"7z": true, "7za": true, "7zr": true, "psexec": true, "evil-winrm": true,
	}
	guardPassUpperPTools = map[string]bool{
		"sqlcmd": true, "ipmitool": true, "unzip": true, "zip": true,
		"mosquitto_pub": true, "mosquitto_sub": true,
	}
	guardPassWTools = map[string]bool{
		"ldapsearch": true, "ldapmodify": true, "ldapadd": true,
		"ldapdelete": true, "ldappasswd": true, "ldapwhoami": true,
	}
	guardNonPassPTools = map[string]bool{
		"curl": true, "wget": true, "psql": true, "pg_dump": true, "pg_restore": true,
		"pg_basebackup": true, "docker": true, "podman": true, "nerdctl": true,
		"ssh": true, "scp": true, "sftp": true, "rsync": true, "git": true,
		"mkdir": true, "cp": true, "mv": true, "rm": true, "tar": true,
		"nc": true, "ncat": true, "socat": true, "lsof": true, "kill": true,
		"ps": true, "npx": true, "npm": true, "pnpm": true, "yarn": true, "bun": true,
		"tsc": true, "vitest": true, "playwright": true, "pytest": true, "go": true,
		"echo": true, "printf": true, "grep": true, "rg": true, "sed": true, "awk": true, "cat": true,
	}
	guardDockerNonLoginSubcmds = map[string]bool{
		"run": true, "exec": true, "create": true, "compose": true, "build": true,
		"ps": true, "logs": true, "inspect": true, "cp": true, "rm": true,
		"pull": true, "push": true, "images": true, "volume": true, "network": true,
	}
	guardPortLikeRE = lazyre.New(`^(?:\d+(?::\d+)?(?:/(?:tcp|udp))?|\d{1,3}(?:\.\d{1,3}){3}:\d+:\d+)$`)
)

func isLeafGuardTool(base string) bool {
	if guardAttachedOnlyPassPTools[base] || guardPassUpperPTools[base] || guardPassWTools[base] {
		return true
	}
	if guardPassPTools[base] && base != "sshpass" {
		return true
	}
	switch base {
	case "curl", "wget", "http", "https", "httpie", "xh",
		"redis-cli", "valkey-cli", "git":
		return true
	}
	return false
}

func isKnownGuardTool(base string) bool {
	if guardShellTools[base] || guardAttachedOnlyPassPTools[base] ||
		guardPassPTools[base] || guardPassUpperPTools[base] || guardPassWTools[base] {
		return true
	}
	switch base {
	case "eval", "ssh", "curl", "wget", "http", "https", "httpie", "xh",
		"redis-cli", "valkey-cli", "docker", "podman", "nerdctl", "helm",
		"git", "env":
		return true
	}
	return false
}

// isSecretKeyName reports whether a key, variable, header, or flag name holds
// a secret without matching benign counters/words like token_count or bypass.
func isSecretKeyName(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return false
	}
	// sshpass -e reads SSHPASS; matched as the variable only, so the tool's
	// name in a message ("sshpass: not found") is left alone.
	if strings.TrimSpace(name) == "SSHPASS" {
		return true
	}
	// Exact or suffix matches that never appear as benign prefixes.
	for _, suf := range []string{
		"token", "secret", "secret_key", "secret-key",
		"password", "passwd", "passphrase",
		"api_key", "api-key", "apikey",
		"access_key", "access-key",
		"private_key", "private-key",
		"signing_key", "signing-key",
		"encryption_key", "encryption-key",
		"master_key", "master-key",
		"auth_key", "auth-key",
		"session_key", "session-key",
		"client_key", "client-key",
		"app_key", "app-key",
		"webhook_key", "webhook-key",
		"service_key", "service-key",
		"authorization", "credential", "cookie",
		"invite_token", "invite-token", "invite_code", "invite-code",
	} {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	// Short suffixes require whole-name match or a _ / - boundary so bypass,
	// author, authority, and compass do not match.
	for _, short := range []string{"pass", "pwd", "auth", "bearer"} {
		if s == short || strings.HasSuffix(s, "_"+short) || strings.HasSuffix(s, "-"+short) {
			return true
		}
	}
	return false
}

func isSecretKeyOrInvite(name string) bool {
	return isSecretKeyName(name) || strings.EqualFold(strings.TrimSpace(name), "invite")
}

type guardSpan struct {
	start, end int
	repl       string
}

// redactGuardLogText scrubs credentials from command, matched, and reason text
// before writing to guard.log while preserving command structure and diagnostics.
func redactGuardLogText(s string, known ...string) string {
	if s == "" {
		return s
	}
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			s = strings.ReplaceAll(s, k, "***")
		}
	}
	s = redactGuardShell(s, 0)
	return redactGuardText(s)
}

// truncateGuardField cuts an already-redacted field to at most maxLen bytes
// while keeping it a fixed point of redactGuardLogText so a cut through a
// redacted marker (e.g. `curl -u user:***` -> `curl -u user:`, `password="***"`
// -> `password="**`) does not cause doctor to flag a freshly written entry.
func truncateGuardField(s string, maxLen int, known ...string) string {
	if len(s) <= maxLen {
		return s
	}
	limit := maxLen
	for range 8 {
		if limit <= 0 {
			return ""
		}
		cut := strings.ToValidUTF8(s[:limit], "")
		red := redactGuardLogText(cut, known...)
		if red == cut {
			return cut
		}
		if len(red) <= maxLen && redactGuardLogText(red, known...) == red {
			return red
		}
		if ws := strings.LastIndexAny(cut, " \t\n\r"); ws > 0 && len(cut)-ws <= 64 {
			limit = ws
			continue
		}
		step := len(red) - maxLen
		if step < 4 {
			step = 4
		}
		limit -= step
	}
	cut := strings.ToValidUTF8(s[:max(limit, 0)], "")
	return redactGuardLogText(cut, known...)
}

func redactGuardShell(s string, depth int) string {
	if s == "" || depth > 4 {
		return s
	}
	cmds, payloads := trscript.ParseShellPayloads(s)
	var spans []guardSpan
	collectShellRedactions(s, cmds, &spans, depth)
	// Omit heredoc and here-string payloads structurally (consistent with
	// Write/Edit, which only log paths and never file bodies). The command
	// line, delimiter, and rule hit stay readable without feeding arbitrary
	// multi-language file content through shell/text heuristics.
	for _, pl := range payloads {
		if pl.Start >= pl.End || pl.End > len(s) || strings.TrimSpace(pl.Word) == "***" {
			continue
		}
		repl := "***"
		if strings.HasSuffix(s[pl.Start:pl.End], "\n") {
			repl = "***\n"
		}
		if s[pl.Start:pl.End] != repl {
			spans = append(spans, guardSpan{start: pl.Start, end: pl.End, repl: repl})
		}
	}
	return applyGuardSpans(s, spans)
}

func collectShellRedactions(s string, cmds []*trscript.ShellCmd, spans *[]guardSpan, depth int) {
	// Track unquoted semicolon-split cookie headers/flags (e.g.
	// `curl -H Cookie: a=1; session=SECRET; sudo id`) where the shell splits
	// each `;` into a separate ShellCmd starting with a bare `name=value` word.
	cookieSpanIdx := -1
	for _, cmd := range cmds {
		for _, sub := range cmd.Subs {
			collectShellRedactions(s, sub, spans, depth)
		}
		subSpansEnd := len(*spans)
		// Handle continuation of an unquoted semicolon-separated Cookie value.
		if cookieSpanIdx >= 0 {
			if len(cmd.Words) > 0 && len(cmd.WordSpans) == len(cmd.Words) && isUnquotedCookiePair(s, cmd.Words[0], cmd.WordSpans[0]) {
				(*spans)[cookieSpanIdx].end = cmd.WordSpans[0][1]
				if len(cmd.Words) == 1 {
					continue
				}
				// Trailing words after the cookie pair (e.g. a URL) belong to the command;
				// inspect the remaining words normally and end cookie continuation.
				cookieSpanIdx = -1
				collectCmdWords(s, cmd.Words[1:], cmd.WordSpans[1:], cmd.SubSpans, subSpansEnd, spans, depth)
				continue
			}
			cookieSpanIdx = -1
		}

		if len(cmd.Words) > 0 && len(cmd.WordSpans) == len(cmd.Words) {
			cookieSpanIdx = collectCmdWords(s, cmd.Words, cmd.WordSpans, cmd.SubSpans, subSpansEnd, spans, depth)
		}
	}
}

// redactScript redacts text that may itself be shell: the command- and
// flag-aware walk, then the text patterns over what it leaves.
func redactScript(s string, depth int) string {
	return redactGuardText(redactGuardShell(s, depth+1))
}

// redactNestedWord redacts a decoded word on its own content.
// The passes compose (none stops another): a script holding a URL password
// and a -u credential loses both.
func redactNestedWord(w string, depth int) string {
	if red, ok := redactJSONWord(w, depth); ok {
		return red
	}
	if red, ok := redactHeaderWord(w); ok {
		return red // the whole value is gone, the auth scheme kept
	}
	if strings.HasPrefix(w, "-") {
		if flag, val, ok := strings.Cut(w, "="); ok && !strings.ContainsAny(flag, " \t\n\r") && isScriptText(val) {
			w = flag + "=" + redactScript(val, depth)
		} else if isScriptText(w) {
			w = redactScript(w, depth)
		}
	} else if isScriptText(w) && !json.Valid([]byte(w)) {
		w = redactScript(w, depth)
	}
	if red, ok := redactWordContent(w, depth); ok {
		return red
	}
	return w
}

// isScriptText reports whether a word could hold a command and its arguments
// (bash -c, eval, ssh, env -S, watch and any other wrapper).
func isScriptText(w string) bool {
	return strings.ContainsAny(w, " \t\n\r;")
}

func isUnquotedCookiePair(s, word string, span [2]int) bool {
	if span[0] >= span[1] || span[1] > len(s) {
		return false
	}
	raw := s[span[0]:span[1]]
	if raw[0] == '\'' || raw[0] == '"' || raw[0] == '-' {
		return false
	}
	eq := strings.IndexByte(word, '=')
	if eq <= 0 || strings.Contains(word, "://") {
		return false
	}
	for i := 0; i < eq; i++ {
		c := word[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// wordSubs tracks the substitutions inside one shell word or here-string so
// rewriting the word for another secret preserves each substitution's own
// redacted source instead of leaving ParseShell's $(…) placeholder behind.
type wordSubs struct {
	sentinels []string
	spans     []trscript.ShellSubSpan
}

// encodeWordSubs replaces each real substitution placeholder in decoded with a
// unique benign lowercase sentinel (no digits or punctuation, so URL/bearer/
// token patterns leave it intact unless the whole secret value is blanked).
func encodeWordSubs(raw, decoded string, wSpan [2]int, cmdSubs []trscript.ShellSubSpan) (string, *wordSubs) {
	var matched []trscript.ShellSubSpan
	for _, sub := range cmdSubs {
		if sub.Start >= wSpan[0] && sub.End <= wSpan[1] {
			matched = append(matched, sub)
		}
	}
	if len(matched) == 0 {
		return decoded, nil
	}
	prefix := "wpsub"
	for strings.Contains(decoded, prefix) || strings.Contains(raw, prefix) {
		prefix += "x"
	}
	phLen := len(trscript.ShellSubPlaceholder)
	sentinels := make([]string, len(matched))
	var b strings.Builder
	pos := 0
	for i, sub := range matched {
		// Encode i in base-25 ('a'..'y') terminated by 'z' so no sentinel is a
		// prefix or substring of another.
		var code [12]byte
		n, v := 0, i
		for {
			code[n] = byte('a' + v%25)
			n++
			v /= 25
			if v == 0 {
				break
			}
		}
		for l, r := 0, n-1; l < r; l, r = l+1, r-1 {
			code[l], code[r] = code[r], code[l]
		}
		sentinels[i] = prefix + string(code[:n]) + "z"
		if sub.WordOff >= pos && sub.WordOff+phLen <= len(decoded) &&
			decoded[sub.WordOff:sub.WordOff+phLen] == trscript.ShellSubPlaceholder {
			b.WriteString(decoded[pos:sub.WordOff])
			b.WriteString(sentinels[i])
			pos = sub.WordOff + phLen
		}
	}
	b.WriteString(decoded[pos:])
	return b.String(), &wordSubs{sentinels: sentinels, spans: matched}
}

// restoreWordSubs substitutes each surviving sentinel in quoted back to the
// substitution's raw source with its own inner redaction spans applied. Any
// sentinel blanked as part of a secret value (replaced by ***) stays gone.
func restoreWordSubs(quoted, fullSrc string, subSpans []guardSpan, ws *wordSubs) string {
	if ws == nil || len(ws.spans) == 0 {
		return quoted
	}
	pairs := make([]string, 0, 2*len(ws.spans))
	for i, sub := range ws.spans {
		if !strings.Contains(quoted, ws.sentinels[i]) {
			continue
		}
		var inner []guardSpan
		for _, sp := range subSpans {
			if sp.start >= sub.Start && sp.end <= sub.End {
				inner = append(inner, guardSpan{
					start: sp.start - sub.Start,
					end:   sp.end - sub.Start,
					repl:  sp.repl,
				})
			}
		}
		redSub := applyGuardSpans(fullSrc[sub.Start:sub.End], inner)
		pairs = append(pairs, ws.sentinels[i], redSub)
	}
	if len(pairs) == 0 {
		return quoted
	}
	return strings.NewReplacer(pairs...).Replace(quoted)
}

// collectCmdWords inspects a single parsed ShellCmd's words and emits byte
// redaction spans. Returns the index in *spans of a trailing unquoted cookie
// span if the command ended with one (for `;`-split continuation), or -1.
func collectCmdWords(s string, words []string, wspans [][2]int, cmdSubs []trscript.ShellSubSpan, subSpansEnd int, spans *[]guardSpan, depth int) int {
	// words holds each word as redacted so far (with real substitutions
	// encoded as sentinels): every later transform reads it, and each word has
	// at most one span, so no redaction replaces another.
	orig := make([]string, len(words))
	wordSubList := make([]*wordSubs, len(words))
	for i, w := range words {
		sp := wspans[i]
		raw := ""
		if sp[0] <= sp[1] && sp[1] <= len(s) {
			raw = s[sp[0]:sp[1]]
		}
		orig[i], wordSubList[i] = encodeWordSubs(raw, w, sp, cmdSubs)
	}
	words = slices.Clone(orig)
	emitted := map[int]int{}
	emitWord := func(idx int, newVal string) int {
		words[idx] = newVal
		sp := wspans[idx]
		repl := s[sp[0]:sp[1]]
		n, ok := emitted[idx]
		if newVal != orig[idx] {
			repl = restoreWordSubs(quoteForRaw(repl, newVal), s, (*spans)[:subSpansEnd], wordSubList[idx])
		} else if !ok && wordSubList[idx] != nil {
			return -1 // unchanged: the substitutions' own spans must apply
		}
		if ok {
			(*spans)[n].repl = repl
			return n
		}
		emitted[idx] = len(*spans)
		*spans = append(*spans, guardSpan{start: sp[0], end: sp[1], repl: repl})
		return emitted[idx]
	}

	// emitBracketed handles an unquoted bracketed value (`[...]`, `{...}`, `(...)`)
	// that ParseShell split across multiple words (e.g. `--password ["a", "b"]` or
	// `PASSWORD=["a", "b"]`). Returns the last word index consumed and true if it
	// emitted a multi-word span.
	emitBracketed := func(startWordIdx, valStart int) (int, bool) {
		if valStart >= len(s) || !isBracketOpener(s[valStart]) {
			return startWordIdx, false
		}
		bv := scanBracketedValue(s[valStart:])
		if bv == "" {
			return startWordIdx, false
		}
		end := valStart + len(bv)
		if end <= wspans[startWordIdx][1] {
			return startWordIdx, false
		}
		spanStart := wspans[startWordIdx][0]
		repl := s[spanStart:valStart] + "***"
		if n, ok := emitted[startWordIdx]; ok {
			(*spans)[n] = guardSpan{start: spanStart, end: end, repl: repl}
		} else {
			emitted[startWordIdx] = len(*spans)
			*spans = append(*spans, guardSpan{start: spanStart, end: end, repl: repl})
		}
		last := startWordIdx
		for last+1 < len(wspans) && wspans[last+1][0] < end {
			last++
		}
		return last, true
	}

	// Pass 1: self-contained word content (nested scripts, JSON, HTTP headers,
	// URLs, assignments/forms).
	for i := 0; i < len(words); i++ {
		w := words[i]
		if isEnvWord(w) {
			k, _, _ := strings.Cut(w, "=")
			if isSecretKeyOrInvite(k) {
				sp := wspans[i]
				if eq := strings.IndexByte(s[sp[0]:sp[1]], '='); eq >= 0 {
					if last, ok := emitBracketed(i, sp[0]+eq+1); ok {
						i = last
						continue
					}
				}
			}
		}
		if red := redactNestedWord(w, depth); red != w {
			emitWord(i, red)
		}
	}

	// Pass 2: command- and flag-aware walk (short/long flags, nested shell scripts).
	tool := ""
	firstArgAfterTool := ""
	inLogin := false
	hasUserFlag := false
	trailingCookieIdx := -1

	// Pre-scan for user flag so generic `<tool> -u user -p PASS` works regardless
	// of whether -u appears before or after -p.
	for _, w := range words {
		if w == "-u" || w == "-U" || w == "--user" || w == "--username" ||
			strings.HasPrefix(w, "--user=") || strings.HasPrefix(w, "--username=") {
			hasUserFlag = true
			break
		}
	}

	for i := 0; i < len(words); i++ {
		w := words[i]
		if i == 0 || (tool == "" && isEnvWord(w)) {
			if isEnvWord(w) {
				continue
			}
		}

		// Tool recognition: switch active tool whenever we encounter a known
		// command word (handles sudo, env, ssh host curl, docker exec c curl,
		// kubectl exec -- curl, find -exec curl, xargs curl, and unknown wrappers),
		// unless already inside a leaf tool (so e.g. `curl -o mysql -u ...` does
		// not switch tool away from curl).
		if !strings.HasPrefix(w, "-") {
			base := strings.ToLower(path.Base(w))
			switch {
			case !isLeafGuardTool(tool) && isKnownGuardTool(base) && !strings.ContainsAny(w, " \t\n\r"):
				tool = base
				firstArgAfterTool = ""
				inLogin = false
				continue
			case tool == "":
				tool = base
				firstArgAfterTool = ""
				inLogin = false
				continue
			default:
				if firstArgAfterTool == "" {
					firstArgAfterTool = base
				}
				if (base == "login" || base == "auth") && !isNonLoginTool(tool, firstArgAfterTool) {
					inLogin = true
				}
				continue
			}
		}

		if w == "--" {
			// Do not abort the entire command: wrappers like `kubectl exec pod -- curl -u ...`
			// put the inner command after `--`. Just stop applying the outer tool's flags
			// until a new tool word is seen.
			tool = ""
			inLogin = false
			continue
		}

		// Attached shell script (`bash -c'SCRIPT'`, `bash -lc'SCRIPT'`); a
		// separate script word is redacted by pass 1.
		if guardShellTools[tool] {
			if prefix, script, sep, ok := matchShortFlagWord(w, 'c', true, "abefhiklmnpuvxBCHPT"); ok && !sep {
				if red := redactScript(script, depth); red != script {
					emitWord(i, prefix+red)
				}
				continue
			}
		}

		// Universal long flags (work regardless of tool, whether quoted or unquoted).
		if strings.HasPrefix(w, "--") {
			if flag, val, hasEq := strings.Cut(w, "="); hasEq {
				name := strings.ToLower(flag[2:])
				switch {
				case name == "user" || name == "proxy-user":
					if red, ok := redactUserCred(val, false); ok {
						emitWord(i, flag+"="+red)
					}
				case name == "cookie":
					if strings.Contains(val, "=") {
						idx := emitWord(i, flag+"=***")
						if i == len(words)-1 && !isQuotedRaw(s, wspans[i]) {
							trailingCookieIdx = idx
						}
					}
				case name == "header":
					if red, ok := redactHeaderWord(val); ok {
						emitWord(i, flag+"="+red)
					}
				case isHTTPDataTool(tool) && isHTTPDataLongFlag(name):
					if val != "" && val != "***" && !isDataFileRef(val) {
						emitWord(i, flag+"=***")
					}
				case isHTTPDataTool(tool) && isHTTPFormLongFlag(name):
					if val != "" && val != "***" {
						emitWord(i, flag+"=***")
					}
				case isSecretKeyOrInvite(name):
					if val != "" {
						sp := wspans[i]
						if eq := strings.IndexByte(s[sp[0]:sp[1]], '='); eq >= 0 {
							if last, ok := emitBracketed(i, sp[0]+eq+1); ok {
								i = last
								continue
							}
						}
						emitWord(i, flag+"=***")
					}
				}
				continue
			}
			name := strings.ToLower(w[2:])
			if i+1 < len(words) {
				next := words[i+1]
				switch {
				case name == "user" || name == "proxy-user":
					if red, ok := redactUserCred(next, false); ok {
						emitWord(i+1, red)
					}
					i++
					continue
				case name == "cookie":
					if strings.Contains(next, "=") {
						idx := emitWord(i+1, "***")
						if i+1 == len(words)-1 && !isQuotedRaw(s, wspans[i+1]) {
							trailingCookieIdx = idx
						}
					}
					i++
					continue
				case name == "header":
					if handleHeaderFlagVal(s, words, wspans, i+1, emitWord, &trailingCookieIdx) {
						i++
					}
					continue
				case isHTTPDataTool(tool) && isHTTPDataLongFlag(name):
					if next != "" && next != "***" && !isDataFileRef(next) {
						emitWord(i+1, "***")
					}
					i++
					continue
				case isHTTPDataTool(tool) && isHTTPFormLongFlag(name):
					if next != "" && next != "***" {
						emitWord(i+1, "***")
					}
					i++
					continue
				case isSecretKeyOrInvite(name):
					if next != "" {
						if last, ok := emitBracketed(i+1, wspans[i+1][0]); ok {
							i = last
							continue
						}
						emitWord(i+1, "***")
					}
					i++
					continue
				}
			}
			continue
		}

		// Universal -H header flag (including unquoted `-H Cookie: a=1`).
		if prefix, val, sep, ok := matchShortFlagWord(w, 'H', false, ""); ok {
			if sep {
				if i+1 < len(words) {
					if handleHeaderFlagVal(s, words, wspans, i+1, emitWord, &trailingCookieIdx) {
						i++
					}
				}
			} else if red, ok := redactHeaderWord(val); ok {
				emitWord(i, prefix+red)
			}
			continue
		}

		// Helper for short flags taking either an attached or next-word value.
		redactShort := func(flag byte, allowCluster bool, boolFlags string, rejectNextFlag bool, transform func(string) (string, bool)) bool {
			prefix, val, sep, ok := matchShortFlagWord(w, flag, allowCluster, boolFlags)
			if !ok {
				return false
			}
			if sep {
				if i+1 < len(words) && (!rejectNextFlag || !strings.HasPrefix(words[i+1], "-")) {
					if red, ok := transform(words[i+1]); ok {
						emitWord(i+1, red)
					}
					i++
				}
			} else if red, ok := transform(val); ok {
				emitWord(i, prefix+red)
			}
			return true
		}
		redactPlain := func(v string) (string, bool) {
			if v == "" {
				return v, false
			}
			return "***", true
		}

		// curl short flags: -u, -U, -b, -d, -F (including combined clusters like -sSu, -su, -sSb, -sd).
		if tool == "curl" {
			const curlBoolFlags = "sSfLkiIvgNOJRq460123G#:"
			redactData := func(v string) (string, bool) {
				if v == "" || v == "***" || isDataFileRef(v) {
					return v, false
				}
				return "***", true
			}
			if redactShort('u', true, curlBoolFlags, false, func(v string) (string, bool) { return redactUserCred(v, false) }) ||
				redactShort('U', true, curlBoolFlags, false, func(v string) (string, bool) { return redactUserCred(v, false) }) ||
				redactShort('d', true, curlBoolFlags, false, redactData) ||
				redactShort('F', true, curlBoolFlags, false, func(v string) (string, bool) {
					if v == "" || v == "***" {
						return v, false
					}
					return "***", true
				}) {
				continue
			}
			if prefix, val, sep, ok := matchShortFlagWord(w, 'b', true, curlBoolFlags); ok {
				if sep {
					if i+1 < len(words) {
						if strings.Contains(words[i+1], "=") {
							idx := emitWord(i+1, "***")
							if i+1 == len(words)-1 && !isQuotedRaw(s, wspans[i+1]) {
								trailingCookieIdx = idx
							}
						}
						i++
					}
				} else if strings.Contains(val, "=") {
					idx := emitWord(i, prefix+"***")
					if i == len(words)-1 && !isQuotedRaw(s, wspans[i]) {
						trailingCookieIdx = idx
					}
				}
				continue
			}
		}

		// HTTPie / xh short auth flags: -a (user:pass or bare token) and -u (user:pass).
		if tool == "http" || tool == "https" || tool == "httpie" || tool == "xh" {
			const httpieBoolFlags = "bhvfjFIdcSq"
			if redactShort('a', true, httpieBoolFlags, true, func(v string) (string, bool) { return redactUserCred(v, true) }) ||
				redactShort('u', true, httpieBoolFlags, false, func(v string) (string, bool) { return redactUserCred(v, false) }) {
				continue
			}
		}

		// MySQL-family attached-only `-pPASS` (separate `-p mydb` is a DB name).
		if guardAttachedOnlyPassPTools[tool] {
			if prefix, val, sep, ok := matchShortFlagWord(w, 'p', false, ""); ok && !sep && val != "" {
				emitWord(i, prefix+"***")
			}
			continue
		}

		// Short -p password flag for dedicated tools, login/auth subcommands,
		// and generic `-u USER -p PASS` invocations on non-excluded tools.
		activePassP := guardPassPTools[tool] || inLogin
		fallbackPassP := !activePassP && hasUserFlag && tool != "" && !guardNonPassPTools[tool]
		if activePassP || fallbackPassP {
			if prefix, val, sep, ok := matchShortFlagWord(w, 'p', false, ""); ok {
				if sep {
					if i+1 < len(words) && !strings.HasPrefix(words[i+1], "-") {
						if activePassP || !looksLikeNonPasswordFlagVal(words[i+1]) {
							emitWord(i+1, "***")
						}
						i++
					}
				} else if val != "" {
					if strings.HasPrefix(val, "=") {
						if len(val) > 1 && (activePassP || !looksLikeNonPasswordFlagVal(val[1:])) {
							emitWord(i, prefix+"=***")
						}
					} else if activePassP || !looksLikeNonPasswordFlagVal(val) {
						emitWord(i, prefix+"***")
					}
				}
				continue
			}
		}

		// -P, -a (redis/valkey), and -w (ldap*) short password flags.
		if guardPassUpperPTools[tool] && redactShort('P', false, "", true, redactPlain) {
			continue
		}
		if (tool == "redis-cli" || tool == "valkey-cli") && redactShort('a', false, "", true, redactPlain) {
			continue
		}
		if guardPassWTools[tool] && redactShort('w', false, "", true, redactPlain) {
			continue
		}
	}
	return trailingCookieIdx
}

func handleHeaderFlagVal(s string, words []string, wspans [][2]int, valIdx int, emitWord func(int, string) int, trailingCookieIdx *int) bool {
	val := words[valIdx]
	if red, ok := redactHeaderWord(val); ok {
		emitWord(valIdx, red)
		return true
	}
	// Handle unquoted `-H Cookie: a=1` where `Cookie:` and `a=1` split into two words.
	if strings.HasSuffix(val, ":") {
		hdr := strings.TrimSuffix(val, ":")
		if (strings.EqualFold(hdr, "cookie") || strings.EqualFold(hdr, "set-cookie")) && valIdx+1 < len(words) && strings.Contains(words[valIdx+1], "=") {
			idx := emitWord(valIdx+1, "***")
			if valIdx+1 == len(words)-1 && !isQuotedRaw(s, wspans[valIdx+1]) {
				*trailingCookieIdx = idx
			}
			return true
		}
		if (strings.EqualFold(hdr, "authorization") || strings.EqualFold(hdr, "proxy-authorization")) && valIdx+1 < len(words) {
			if valIdx+2 < len(words) && !strings.HasPrefix(words[valIdx+1], "-") && !strings.HasPrefix(words[valIdx+2], "-") {
				emitWord(valIdx+2, "***")
			} else if !strings.HasPrefix(words[valIdx+1], "-") {
				emitWord(valIdx+1, "***")
			}
			return true
		}
	}
	// Not a header: the flag means something else to this tool (sudo -H curl),
	// so the word is still to be read.
	return false
}

func isNonLoginTool(tool, firstArg string) bool {
	if (tool == "docker" || tool == "podman" || tool == "nerdctl") && guardDockerNonLoginSubcmds[firstArg] {
		return true
	}
	return guardNonPassPTools[tool] && tool != "docker" && tool != "podman" && tool != "nerdctl"
}

func isQuotedRaw(s string, sp [2]int) bool {
	if sp[0] >= sp[1] || sp[1] > len(s) {
		return false
	}
	c := s[sp[0]]
	return c == '\'' || c == '"'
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

// matchShortFlagWord checks if a decoded shell word w matches short flag target
// (e.g. `-u`, `-uVAL`, or combined `-sSu`, `-sSuVAL` when allowCluster is true).
func matchShortFlagWord(w string, target byte, allowCluster bool, boolFlags string) (prefix, val string, separate, ok bool) {
	if len(w) < 2 || w[0] != '-' || w[1] == '-' {
		return "", "", false, false
	}
	if w[1] == target {
		if len(w) == 2 {
			return w, "", true, true
		}
		return w[:2], w[2:], false, true
	}
	if !allowCluster {
		return "", "", false, false
	}
	for i := 1; i < len(w); i++ {
		c := w[i]
		if c == target {
			if i == len(w)-1 {
				return w, "", true, true
			}
			return w[:i+1], w[i+1:], false, true
		}
		if strings.IndexByte(boolFlags, c) < 0 {
			return "", "", false, false
		}
	}
	return "", "", false, false
}

func looksLikeNonPasswordFlagVal(v string) bool {
	if v == "" {
		return true
	}
	if guardPortLikeRE.MatchString(v) {
		return true
	}
	if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "./") || strings.HasPrefix(v, "../") || strings.HasPrefix(v, "~/") {
		return true
	}
	return false
}

// redactUserCred redacts user:pass (keeping non-secret username), TOKEN: (trailing
// colon where the username IS the API token), and bare tokens when allowBare is set.
func redactUserCred(val string, allowBare bool) (string, bool) {
	if val == "" {
		return val, false
	}
	user, pass, hasColon := strings.Cut(val, ":")
	if hasColon {
		if pass == "" {
			if user == "" {
				return val, false
			}
			return "***:", true
		}
		redUser := redactTokenLiterals(user)
		return redUser + ":***", true
	}
	if allowBare {
		return "***", true
	}
	if red := redactTokenLiterals(val); red != val {
		return red, true
	}
	return val, false
}

// redactWordContent redacts a single decoded shell word if it contains JSON,
// an HTTP secret header, a URL with credentials/secret query/invite path,
// or secret key=value / form-encoded pairs.
func redactWordContent(w string, depth int) (string, bool) {
	if w == "" {
		return w, false
	}
	if red, ok := redactJSONWord(w, depth); ok {
		return red, true
	}
	if red, ok := redactHeaderWord(w); ok {
		return red, true // the whole value is gone
	}
	hasURL := strings.Contains(w, "://")
	if isEnvWord(w) {
		k, v, _ := strings.Cut(w, "=")
		if isSecretKeyOrInvite(k) && v != "" && !looksLikeFormBody(w) {
			return k + "=***", true
		}
	}
	out := w
	if hasURL {
		out, _ = redactURLWord(out)
	}
	// A form body may carry a URL (password=a b&next=https://h): both apply.
	if !strings.HasPrefix(out, "-") && strings.Contains(out, "=") && (!hasURL || looksLikeFormBody(out)) {
		out, _ = redactFormOrKVWord(out)
	}
	return out, out != w
}

// looksLikeFormBody reports whether w is an &-delimited form payload (e.g.
// "password=a b&user=bob") rather than a single secret value containing '&'.
func looksLikeFormBody(w string) bool {
	if !strings.Contains(w, "&") {
		return false
	}
	parts := strings.Split(w, "&")
	for _, p := range parts[1:] {
		if strings.Contains(p, "=") {
			return true
		}
	}
	return false
}

func redactJSONWord(w string, depth int) (string, bool) {
	trim := strings.TrimSpace(w)
	if len(trim) < 2 || (trim[0] != '{' && trim[0] != '[') {
		return w, false
	}
	var v any
	if json.Unmarshal([]byte(trim), &v) != nil {
		return w, false
	}
	changed := false
	var walk func(x any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				if isSecretKeyOrInvite(k) {
					switch vv := val.(type) {
					case string:
						if vv != "" && vv != "***" {
							t[k] = "***"
							changed = true
						}
					case float64, map[string]any, []any:
						t[k] = "***"
						changed = true
					}
					continue
				}
				t[k] = walk(val)
			}
			return t
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		case string:
			red := redactGuardText(t)
			if isScriptText(t) && depth <= 4 {
				red = redactScript(t, depth)
			}
			if red != t {
				changed = true
				return red
			}
			return t
		}
		return x
	}
	walk(v)
	if !changed {
		return w, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return w, false
	}
	return strings.TrimRight(buf.String(), "\n"), true
}

func isHTTPDataTool(tool string) bool {
	switch tool {
	case "curl", "wget", "http", "https", "httpie", "xh":
		return true
	}
	return false
}

func isHTTPDataLongFlag(name string) bool {
	switch name {
	case "data", "data-raw", "data-binary", "data-ascii", "data-urlencode", "json", "post-data", "body-data":
		return true
	}
	return false
}

func isHTTPFormLongFlag(name string) bool {
	return name == "form" || name == "form-string"
}

// isDataFileRef reports whether an HTTP data flag value is a stdin/file
// reference like `@-` or `@payload.json` rather than an inline body.
func isDataFileRef(v string) bool {
	return len(v) > 1 && v[0] == '@' && !strings.ContainsAny(v, " \t\n\r")
}

func isHeaderFieldName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func redactHeaderWord(w string) (string, bool) {
	k, v, ok := strings.Cut(w, ":")
	if !ok || strings.HasPrefix(v, "//") { // scheme://, not a header
		return w, false
	}
	kTrim := strings.TrimSpace(k)
	if !isHeaderFieldName(kTrim) {
		return w, false
	}
	vTrim := strings.TrimSpace(v)
	if vTrim == "" {
		return w, false
	}
	ws := v[:len(v)-len(strings.TrimLeft(v, " \t"))]
	low := strings.ToLower(kTrim)
	switch {
	case low == "authorization" || low == "proxy-authorization":
		if sp := strings.IndexAny(vTrim, " \t"); sp > 0 {
			scheme := vTrim[:sp]
			rest := strings.TrimSpace(vTrim[sp:])
			if rest != "" {
				return k + ":" + ws + scheme + " ***", true
			}
		}
		return k + ":" + ws + "***", true
	case low == "cookie" || low == "set-cookie":
		return k + ":" + ws + "***", true
	case isSecretKeyName(kTrim):
		return k + ":" + ws + "***", true
	}
	return w, false
}

func redactURLWord(w string) (string, bool) {
	out := w
	out = replaceStep(out, redactStep{urlPasswordRE, func(sub []string) string { return sub[1] + "***@" }}, nil)
	out = guardTruncURLPassRE.ReplaceAllString(out, "${1}***\u2026")
	out = replaceStep(out, redactStep{urlUserRE, func(sub []string) string { return blankURLUser(sub[0]) }}, nil)
	out = guardInvitePathRE.ReplaceAllString(out, "${1}***")
	if q := strings.IndexByte(out, '?'); q >= 0 {
		prefix, query := out[:q+1], out[q+1:]
		frag := ""
		if f := strings.IndexByte(query, '#'); f >= 0 {
			query, frag = query[:f], query[f:]
		}
		if redQ, ok := redactFormOrKVWord(query); ok {
			out = prefix + redQ + frag
		}
	}
	out = redactTokenLiterals(out)
	return out, out != w
}

func redactFormOrKVWord(w string) (string, bool) {
	if strings.ContainsAny(w, "\r\n") {
		return w, false
	}
	parts := strings.Split(w, "&")
	changed := false
	for i, p := range parts {
		k, v, ok := strings.Cut(p, "=")
		if !ok || v == "" || v == "***" || strings.ContainsAny(k, " \t") {
			continue
		}
		if isSecretKeyOrInvite(k) {
			parts[i] = k + "=***"
			changed = true
		}
	}
	if !changed {
		return w, false
	}
	return strings.Join(parts, "&"), true
}

func redactTokenLiterals(s string) string {
	s = guardWPTokenRE.ReplaceAllString(s, "***")
	s = guardTruncJWTRE.ReplaceAllString(s, "***\u2026")
	return replaceStep(s, redactStep{tokenLikeRE, func([]string) string { return "***" }}, nil)
}

// redactGuardText applies shared credential patterns from cmd/wp/usage_heads.go
// plus guard-specific token/invite/truncated patterns to catch secrets in
// non-shell text (reason, matched, comments, or parser-cut tails).
func redactGuardText(s string) string {
	if s == "" {
		return s
	}
	s = pemKeyRE.ReplaceAllString(s, pemKeyRepl)
	s = replaceStep(s, redactStep{urlPasswordRE, func(sub []string) string { return sub[1] + "***@" }}, nil)
	s = guardTruncURLPassRE.ReplaceAllString(s, "${1}***\u2026")
	s = replaceStep(s, redactStep{urlUserRE, func(sub []string) string { return blankURLUser(sub[0]) }}, nil)
	s = replaceStep(s, redactStep{digestAuthRE, func(sub []string) string { return sub[1] + "***" }}, nil)
	s = replaceStep(s, redactStep{schemeAuthRE, func(sub []string) string { return sub[1] + "***" }}, nil)
	s = guardBearerTextRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardBearerTextRE.FindStringSubmatch(m)
		if len(sub) < 3 || !looksLikeBearerToken(sub[2]) {
			return m
		}
		return sub[1] + "***"
	})
	s = guardBasicTextRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardBasicTextRE.FindStringSubmatch(m)
		if len(sub) < 3 || !looksLikeBase64Cred(sub[2]) {
			return m
		}
		return sub[1] + "***"
	})
	s = guardInvitePathRE.ReplaceAllString(s, "${1}***")
	s = redactTextValues(s, guardTextFlagRE, false)
	s = redactTextValues(s, guardTextKeyRE, true)
	return redactTokenLiterals(s)
}

// redactTextValues blanks the value after each secret key (kv) or long flag
// that re finds, quoted or not, in text no shell parse reaches.
func redactTextValues(s string, re *lazyre.Regexp, kv bool) string {
	var b strings.Builder
	last := 0
	for _, ix := range re.FindAllStringSubmatchIndex(s, -1) {
		name := s[ix[2]:ix[3]]
		at := ix[1]
		if at < last || !isSecretKeyOrInvite(name) {
			continue
		}
		val := guardTextValueRE.FindString(s[at:])
		quote := val[:len(val)-len(strings.TrimLeft(val, `\"'`))]
		if quote == "" && at < len(s) && isBracketOpener(s[at]) {
			val = scanBracketedValue(s[at:])
		} else if kv && quote == "" && strings.HasSuffix(strings.ToLower(name), "cookie") && strings.Contains(s[ix[4]:ix[5]], ":") {
			val = guardTextCookieRE.FindString(s[at:]) // every pair of a Cookie header
		}
		switch {
		case val == "" || strings.HasPrefix(val[len(quote):], "***"):
			continue
		case !kv && strings.HasPrefix(val, "-"):
			continue // the next flag, not a value
		case kv && strings.HasSuffix(strings.ToLower(name), "authorization") && isAuthSchemeWord(val):
			continue // schemeAuthRE took the credential
		}
		repl := quote + "***"
		if quote != "" && len(val) >= 2*len(quote) && strings.HasSuffix(val, quote) {
			repl += quote
		}
		b.WriteString(s[last:at])
		b.WriteString(repl)
		last = at + len(val)
	}
	b.WriteString(s[last:])
	return b.String()
}

func isBracketOpener(c byte) bool {
	return c == '[' || c == '{' || c == '('
}

// scanBracketedValue reads a balanced [...], {...}, or (...) value starting at
// s[0] so a secret key or flag holding an array/object/tuple in plain text
// does not leave its body unredacted. Comments (#, //, /* ... */) outside
// quotes are ignored so apostrophes or closing brackets inside comments do not
// break nesting; an unclosed bracket fails closed to the end of s rather than
// leaking lines after the opener.
func scanBracketedValue(s string) string {
	open := s[0]
	var close byte
	switch open {
	case '[':
		close = ']'
	case '{':
		close = '}'
	case '(':
		close = ')'
	default:
		return ""
	}
	depth := 0
	var q byte
	escQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escQuote {
			if c == '\\' {
				bs := 1
				for i+bs < len(s) && s[i+bs] == '\\' {
					bs++
				}
				if i+bs < len(s) && s[i+bs] == '"' {
					if bs == 1 {
						escQuote = false
					}
					i += bs
					continue
				}
				i += bs - 1
			}
			continue
		}
		if q != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == q {
				q = 0
			}
			continue
		}
		switch c {
		case '#':
			for i+1 < len(s) && s[i+1] != '\n' && s[i+1] != '\r' {
				i++
			}
		case '/':
			if i+1 < len(s) && s[i+1] == '/' {
				for i+1 < len(s) && s[i+1] != '\n' && s[i+1] != '\r' {
					i++
				}
			} else if i+1 < len(s) && s[i+1] == '*' {
				i += 2
				for i < len(s) {
					if s[i] == '*' && i+1 < len(s) && s[i+1] == '/' {
						i++
						break
					}
					i++
				}
			}
		case '\\':
			if i+1 < len(s) && s[i+1] == '"' {
				escQuote = true
				i++
			} else if i+1 < len(s) {
				i++
			}
		case '"', '\'':
			q = c
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	// Fail closed: an unclosed bracketed secret value redacts to the end of s
	// rather than dropping only the opening line and leaking subsequent lines.
	return s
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

// quoteForRaw formats a redacted shell word preserving the original word's
// quoting style (bare, '...', "...", or prefix'...' / prefix"...") when safe.
func quoteForRaw(raw, newVal string) string {
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		if !strings.ContainsRune(newVal, '\'') {
			return "'" + newVal + "'"
		}
		return quoteArg(newVal)
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return quoteDoubleShell(newVal)
	}
	// Preserve partial-quoted prefixes like --user='...', Cookie:'...', -c'...'.
	if idx := strings.IndexAny(raw, `'"`); idx > 0 {
		q := raw[idx]
		if raw[len(raw)-1] == q {
			prefix := raw[:idx]
			if strings.HasPrefix(newVal, prefix) {
				rest := newVal[len(prefix):]
				if q == '\'' && !strings.ContainsRune(rest, '\'') {
					return prefix + "'" + rest + "'"
				}
				if q == '"' {
					return prefix + quoteDoubleShell(rest)
				}
			}
		}
	}
	if !strings.ContainsAny(newVal, " \t\n\r'\"\\;&|()<>`$") {
		return newVal
	}
	return quoteArg(newVal)
}

func quoteDoubleShell(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' || c == '\\' || c == '`' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte('"')
	return b.String()
}

func applyGuardSpans(s string, spans []guardSpan) string {
	if len(spans) == 0 {
		return s
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, sp := range spans {
		// A span inside an earlier one is skipped: the outer replacement drops
		// that text (a substitution reads as a placeholder in its word).
		if sp.start < last || sp.start > sp.end || sp.end > len(s) {
			continue
		}
		b.WriteString(s[last:sp.start])
		b.WriteString(sp.repl)
		last = sp.end
	}
	b.WriteString(s[last:])
	return b.String()
}
