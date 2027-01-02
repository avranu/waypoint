package transcript

import (
	"path"
	"strings"
)

// ShellCmd is one simple command of a parsed shell line. The guard, the
// usage heads and the write recogniser all read lines with this parser.
type ShellCmd struct {
	Words  []string
	Open   []bool
	Subs   [][]*ShellCmd
	Redirs []string
	// Appends are the Redirs written with >> (the text is added to what the
	// file holds); NotOut are those of a numbered descriptor other than 1
	// (2> F: the file gets the errors, not what the command prints).
	Appends []string
	NotOut  []string
	Ins     []string // files it reads with <
	Heredoc string
	// HeredocExpands: a heredoc's delimiter was unquoted (<<EOF, not
	// <<'EOF'), so the shell expands $ and substitutions in its text.
	HeredocExpands bool
	RedirIn        bool // stdin redirected from other than a heredoc (<, <<<, <&)
	PipeIn         bool
	// FeedsPipe: the command is part of a compound group whose output feeds
	// a following pipeline stage (e.g. `{ curl URL; true; } | sh`), so
	// pipeline dataflow survives `;`-separated siblings inside the compound.
	FeedsPipe bool
	// PipeOutCut: this command's fd 1 was statically redirected away from
	// stdout by an enclosing compound redirect before a stdout-only `|`, so
	// its stdout does not feed that outer pipe (while siblings before or
	// after the inner group still share FeedsPipe).
	PipeOutCut bool
	AndIn      bool

	Detached bool

	// InLoop: it runs in the condition or body of a while, until, for or
	// select, or in a substitution there.
	InLoop bool

	// Conditional: the command may be skipped at runtime (inside if/case/
	// while/until/for/select, or after ||).
	Conditional bool

	// MathBefore: a (( ... )) arithmetic command ran immediately before this
	// command (and emitted no ShellCmd of its own).
	MathBefore bool

	// FuncDef: this command defines a shell function (`name() ...` or
	// `function name ...`).
	FuncDef bool

	// Cut, on the last command of a line, says the parser did not read all of
	// the line as bash does: it nests deeper than the parser reads
	// (shellMaxNest), or holds a (( or $(( the parser could not tell from
	// groups (arithEnd).
	Cut bool

	// Group is the innermost ( ) group the command stands in (nil at the top
	// level of the line): a subshell, whose cd and variables end with it.
	Group *ShellGroup
}

// ShellGroup is a ( ) group; Parent is the group around it. Groups nested
// deeper than shellMaxGroups share the one outside them.
type ShellGroup struct {
	Parent *ShellGroup
	depth  int
}

const shellMaxGroups = 64

type shellHeredoc struct {
	cmd   *ShellCmd
	delim string
	strip bool
}

type shellParser struct {
	s       string
	i       int
	end     byte
	nest    int
	pending []shellHeredoc
	open    bool
	cut     bool
	fd      string // the descriptor number just read before a redirect (2 in 2> F)
	scan    int    // the bytes arithEnd may still look at
	looped  bool   // what is read now stands in a loop
}

const shellMaxNest = 12

// ParseShell reads a command line into simple commands.
func ParseShell(s string) []*ShellCmd {
	p := &shellParser{s: s, scan: 4*len(s) + 1024}
	out := p.list(0)
	if p.cut {
		if len(out) == 0 {
			out = append(out, &ShellCmd{})
		}
		out[len(out)-1].Cut = true
	}
	return out
}

// shellKeywords begin a command without being one.
// for and select stay words (see list), as a command's name.
var shellKeywords = map[string]bool{"then": true, "do": true, "else": true, "elif": true, "if": true, "while": true, "until": true, "!": true, "{": true, "}": true, "fi": true, "done": true, "esac": true}

// compoundOpeners begin a compound command, or (!) a pipeline.
var compoundOpeners = map[string]bool{"while": true, "until": true, "for": true, "select": true, "if": true, "case": true, "{": true, "!": true}

// compoundClosers maps each keyword compound opener to its closing keyword.
var compoundClosers = map[string]string{
	"{":      "}",
	"if":     "fi",
	"while":  "done",
	"until":  "done",
	"for":    "done",
	"select": "done",
	"case":   "esac",
}

// beforeCompound says words are ones after which bash still reads a compound
// command's keyword as one: time [-p] [--], coproc, function NAME. coproc NAME
// is not read: in coproc rm > F { x, rm is the program, which the guard must see.
func beforeCompound(words []string) bool {
	if len(words) == 0 {
		return false
	}
	switch words[0] {
	case "coproc":
		return len(words) == 1
	case "function":
		return len(words) == 2
	}
	for i, w := range words {
		if w != "time" && (i == 0 || w != "-p" && w != "--") {
			return false
		}
	}
	return true
}

func isShellMeta(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ';', '&', '|', '(', ')', '<', '>':
		return true
	}
	return false
}

// IsDigits says s is one or more ASCII digits.
func IsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (p *shellParser) peek(n int) byte {
	if p.i+n < len(p.s) {
		return p.s[p.i+n]
	}
	return 0
}

// list reads commands until end (or the end of the text).
func (p *shellParser) list(end byte) []*ShellCmd {
	prevEnd := p.end
	p.end = end
	defer func() { p.end = prevEnd }()
	p.nest++
	defer func() { p.nest-- }()
	outerLoop, loops := p.looped, 0 // the loops open in this list
	defer func() { p.looped = outerLoop }()
	var out []*ShellCmd
	var cutOut []bool // out[j] had its fd 1 redirected to a static non-stdout target
	cur := &ShellCmd{}
	pipe := false
	and := false
	orIn := false
	sawMath := false
	sawFuncDef := false
	listStart := 0
	inner := 0 // { } groups open inside ${ cmd; }
	type groupState struct {
		listStart int
		outStart  int
		group     *ShellGroup
		closer    string // ")", "}", "fi", "done", "esac"
		pipeIn    bool   // group (or an ancestor) receives piped stdin
		cond      bool   // group (or an ancestor) is conditional (if/case/loop/||)
	}
	var stack []groupState
	var grp *ShellGroup
	math := false        // a (( )) command was read, which cur holds no word of
	closedGroup := false // a compound group just closed, so && / | after it still chains
	closedStart := 0     // start index in out of the compound group that just closed
	cut := false         // a (( )) not joined by && stands between cur and the command before
	redirOut := false    // cur redirected fd 1 to a static non-stdout target
	dupOut := false      // cur duplicated fd 1 before redirecting it (e.g. 2>&1 >/tmp/out)
	const (
		pipeNone = iota
		pipeStdout
		pipeBoth
	)
	hasCur := func() bool {
		return len(cur.Words) > 0 || len(cur.Redirs) > 0 || len(cur.Subs) > 0 || len(cur.Ins) > 0
	}
	markFeedsPipe := func(nextPipe int) {
		for j := closedStart; j < len(out); j++ {
			out[j].FeedsPipe = true
			if nextPipe == pipeStdout && cutOut[j] {
				out[j].PipeOutCut = true
			}
		}
	}
	pushGroup := func(closer string, subshell bool) {
		closedGroup = false
		parentPipe := len(stack) > 0 && stack[len(stack)-1].pipeIn
		parentCond := len(stack) > 0 && stack[len(stack)-1].cond
		isCond := orIn || parentCond || closer == "fi" || closer == "esac" || closer == "done"
		stack = append(stack, groupState{
			listStart: listStart,
			outStart:  len(out),
			group:     grp,
			closer:    closer,
			pipeIn:    pipe || parentPipe,
			cond:      isCond,
		})
		pipe = false
		if subshell && (grp == nil || grp.depth < shellMaxGroups) {
			d := 0
			if grp != nil {
				d = grp.depth
			}
			grp = &ShellGroup{Parent: grp, depth: d + 1}
		}
		listStart = len(out)
	}
	popGroup := func(closer string) bool {
		n := len(stack)
		if n == 0 || stack[n-1].closer != closer {
			return false
		}
		f := stack[n-1]
		stack = stack[:n-1]
		listStart = f.listStart
		grp = f.group
		closedGroup = len(out) > f.outStart
		closedStart = f.outStart
		return true
	}
	flush := func(nextPipe int) bool {
		added := false
		isPipe := nextPipe != pipeNone
		// A command of only an input redirect is kept too: $(< F) reads F.
		if hasCur() {
			groupRedir := closedGroup && len(cur.Words) == 0
			groupPipe := len(stack) > 0 && stack[len(stack)-1].pipeIn
			groupCond := len(stack) > 0 && stack[len(stack)-1].cond
			if groupRedir && redirOut && !dupOut {
				for j := closedStart; j < len(out); j++ {
					cutOut[j] = true
				}
			}
			stdoutCut := nextPipe == pipeStdout && redirOut && !dupOut
			groupFeeds := groupRedir && isPipe && !stdoutCut
			if groupFeeds {
				markFeedsPipe(nextPipe)
			}
			cur.PipeIn = pipe || groupPipe || groupFeeds
			cur.FeedsPipe = groupFeeds
			cur.AndIn = (and || groupRedir) && !cut
			cur.Conditional = orIn || groupCond
			cur.MathBefore = cur.MathBefore || sawMath
			cur.FuncDef = cur.FuncDef || sawFuncDef
			sawMath, sawFuncDef = false, false
			cur.Group, cur.InLoop = grp, p.looped
			out = append(out, cur)
			cutOut = append(cutOut, groupRedir && redirOut && !dupOut)
			pipe, and, cut, closedGroup, added = isPipe, false, false, false, true
		} else if math {
			// && and | follow it as any command; the && before it ends here.
			cut = cut || !and && len(out) > 0
			sawMath = true
			pipe, and, closedGroup, added = isPipe, false, false, true
		} else if closedGroup {
			// Preserve cut so `(cmd; ((1))) && next` does not clear the math cut.
			if isPipe {
				markFeedsPipe(nextPipe)
			}
			pipe, and, closedGroup, added = isPipe, false, false, true
		} else if !isPipe {
			pipe = false
		}
		cur, math, redirOut, dupOut = &ShellCmd{}, false, false, false
		return added
	}
	if p.nest > shellMaxNest {
		p.i = len(p.s)
		p.cut = true
		return nil
	}
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			p.i++
		case c == '\\' && p.peek(1) == '\n':
			p.i += 2 // a line continued: no word of its own
		case c == '\n':
			p.i++
			flush(pipeNone)
			orIn = false
			listStart = len(out)
			p.readHeredocs()
		case c == '#':
			// A word that begins with # begins a comment, wherever on the line
			// (a # inside a word is read by word, and never comes here).
			// A comment inside backticks ends at the closing one.
			for p.i < len(p.s) && p.s[p.i] != '\n' && (end != '`' || p.s[p.i] != '`') {
				p.i++
			}
		case c == ';':
			p.i++
			flush(pipeNone)
			orIn = false
			listStart = len(out)
		case c == '&' && p.peek(1) == '&':
			p.i += 2
			and = flush(pipeNone)
		case c == '&' && p.peek(1) == '>':
			p.i++
			p.redirect(cur, &redirOut, &dupOut)
		case c == '&':
			p.i++
			flush(pipeNone)
			orIn = false
			for _, x := range out[listStart:] {
				x.Detached = true
			}
			listStart = len(out)
		case c == '|':
			p.i++
			switch p.peek(0) {
			case '|':
				p.i++
				flush(pipeNone)
				orIn = true
			case '&':
				p.i++
				flush(pipeBoth)
			default:
				flush(pipeStdout)
			}
		case c == '(' && p.arithCommand(cur):
			math = true
		case c == '(':
			p.i++
			if beforeCompound(cur.Words) {
				if cur.Words[0] == "function" {
					sawFuncDef = true
				}
				cur.Words, cur.Open = nil, nil
			} else if len(cur.Words) > 0 && !strings.Contains(cur.Words[len(cur.Words)-1], "=") {
				cur.FuncDef = true
			}
			if hasCur() || math {
				flush(pipeNone)
			}
			pushGroup(")", true)
		case c == ')':
			p.i++
			flush(pipeNone)
			if !popGroup(")") && end == ')' && len(stack) == 0 {
				return out
			}
		case c == '`' && end == '`':
			p.i++
			flush(pipeNone)
			return out
		case (c == '<' || c == '>') && p.peek(1) != '(':
			p.redirect(cur, &redirOut, &dupOut)
		case c == '}' && end == '}' && len(cur.Words) == 0 && inner == 0:
			// The } that closes ${ cmd; }: a word of its own where a command
			// would begin, and not the end of a { } group inside.
			p.i++
			flush(pipeNone)
			return out
		default:
			w, quoted := p.word(cur)
			if !quoted && compoundOpeners[w] && beforeCompound(cur.Words) {
				// time while …, function f { …: what opens here is read as it
				// is at the start of a command.
				if cur.Words[0] == "function" {
					sawFuncDef = true
				}
				cur.Words, cur.Open = nil, nil
			}
			if end == '}' && !quoted && len(cur.Words) == 0 {
				switch w {
				case "{":
					inner++
				case "}":
					inner--
				}
			}
			if !quoted && IsDigits(w) && (p.peek(0) == '<' || p.peek(0) == '>') {
				p.fd = w
				continue
			}
			if len(cur.Words) == 0 && !quoted {
				if closer, ok := compoundClosers[w]; ok {
					if hasCur() || math {
						flush(pipeNone)
					}
					pushGroup(closer, false)
				}
				switch w {
				case "while", "until", "for", "select":
					loops++
				case "done":
					flush(pipeNone)
					popGroup("done")
					loops = max(loops-1, 0)
				case "}", "fi", "esac":
					flush(pipeNone)
					popGroup(w)
				}
				p.looped = outerLoop || loops > 0
				if shellKeywords[w] {
					continue
				}
			}
			cur.Words = append(cur.Words, w)
			cur.Open = append(cur.Open, p.open)
		}
	}
	flush(pipeNone)
	return out
}

// isStaticNonStdoutTarget says a redirect target is a concrete path that does
// not alias fd 1 (so redirecting fd 1 there disconnects a compound from `|`).
func isStaticNonStdoutTarget(w string) bool {
	if w == "" || strings.Contains(w, "$") || strings.Contains(w, ShellSubPlaceholder) {
		return false
	}
	clean := path.Clean(w)
	switch {
	case clean == "/dev/stdout", clean == "stdout", clean == "1",
		strings.HasSuffix(clean, "/stdout"),
		strings.HasPrefix(clean, "/dev/fd/"),
		strings.HasPrefix(clean, "/proc/"):
		return false
	}
	return true
}

// redirect reads a redirection at p.i (on its < or >) into cur.
func (p *shellParser) redirect(cur *ShellCmd, redirOut, dupOut *bool) {
	c := p.s[p.i]
	p.i++
	fd := p.fd
	p.fd = ""
	amp, adds := false, false
	switch {
	case c == '>' && p.peek(0) == '>':
		p.i++
		adds = true
	case c == '>' && p.peek(0) == '|':
		p.i++
	case c == '>' && p.peek(0) == '&':
		p.i++
		amp = true
	case c == '<' && p.peek(0) == '<':
		p.i++
		isStdin := fd == "" || fd == "0"
		if p.peek(0) == '<' {
			p.i++
			if isStdin {
				cur.RedirIn = true
			}
			p.skipSpaces()
			p.word(cur)
			return
		}
		strip := p.peek(0) == '-'
		if strip {
			p.i++
		}
		p.skipSpaces()
		d, quoted := p.word(cur)
		target := cur
		if isStdin {
			cur.HeredocExpands = cur.HeredocExpands || !quoted
		} else {
			// Consume non-stdin heredoc bodies from the stream without treating
			// them as stdin (prevents decoy 3<<'EOF' + pipe bypasses).
			target = nil
		}
		p.pending = append(p.pending, shellHeredoc{cmd: target, delim: d, strip: strip})
		return
	case c == '<' && p.peek(0) == '&':
		p.i++
		if fd == "" || fd == "0" {
			cur.RedirIn = true
		}
		p.skipSpaces()
		p.word(cur)
		return
	}
	p.skipSpaces()
	w, _ := p.word(cur)
	if c == '<' && (fd == "" || fd == "0") {
		cur.RedirIn = true
	}
	if c == '<' && w != "" {
		cur.Ins = append(cur.Ins, w)
	}
	if c == '>' && amp && w == "1" && !*redirOut {
		*dupOut = true
	}
	if c == '>' && amp && (fd == "" || fd == "1") && (IsDigits(w) || w == "-") {
		// Re-redirecting fd 1 (e.g. >/tmp/out 1>&2 or >&1) cancels an earlier
		// static fd-1 redirect unless fd 1 is explicitly closed (>&-).
		if w != "-" {
			*redirOut = false
		}
		return
	}
	if c == '<' || w == "" || (amp && (IsDigits(w) || w == "-")) {
		return
	}
	cur.Redirs = append(cur.Redirs, w)
	if adds {
		cur.Appends = append(cur.Appends, w)
	}
	if fd != "" && fd != "1" {
		cur.NotOut = append(cur.NotOut, w)
	} else {
		// Assign unconditionally so a later fd-1 redirect (e.g. >/tmp/out >/dev/stdout
		// or >/tmp/out >$OUT) clears an earlier static cut.
		*redirOut = isStaticNonStdoutTarget(w)
	}
}

func (p *shellParser) skipSpaces() {
	for p.i < len(p.s) {
		switch {
		case p.s[p.i] == ' ' || p.s[p.i] == '\t':
			p.i++
		case p.s[p.i] == '\\' && p.peek(1) == '\n':
			p.i += 2 // > \<newline> FILE
		default:
			return
		}
	}
}

// readHeredocs takes the bodies of the heredocs started on the line just
// ended: lines up to the one that is the delimiter.
func (p *shellParser) readHeredocs() {
	for _, h := range p.pending {
		var b strings.Builder
		for p.i < len(p.s) {
			line := p.s[p.i:]
			if j := strings.IndexByte(line, '\n'); j >= 0 {
				line = line[:j]
				p.i += j + 1
			} else {
				p.i = len(p.s)
			}
			t := line
			if h.strip {
				t = strings.TrimLeft(line, "\t")
			}
			if t == h.delim {
				break
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if h.cmd != nil {
			h.cmd.Heredoc += b.String()
		}
	}
	p.pending = nil
}

// ShellSubPlaceholder stands for a substitution in a word.
const ShellSubPlaceholder = "$(…)"

// word reads one word, unquoted; quoted says any of it was quoted or escaped.
// The code a substitution in it runs is read into cur.Subs. p.open says the
// shell may make other words of it, which the guard doesn't see: an
// unquoted $ or substitution (split into words), or a glob or brace at its
// start ({-d,x=1} is -d x=1; ?d can be a file named -d). A ${ } expansion
// is one word to its closing brace, spaces and # included (${x:- #}); ${ cmd; }
// is a substitution, and the { after $$ is a plain character.
func (p *shellParser) word(cur *ShellCmd) (string, bool) {
	var b strings.Builder
	quoted := false
	open := false
	braces := 0
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '\\':
			if p.peek(1) == '\n' {
				p.i += 2 // a continued line quotes nothing
			} else if p.i+1 < len(p.s) {
				quoted = true
				b.WriteByte(p.s[p.i+1])
				p.i += 2
			} else {
				quoted = true
				p.i++
			}
		case c == '\'':
			quoted = true
			rest := p.s[p.i+1:]
			if j := strings.IndexByte(rest, '\''); j >= 0 {
				b.WriteString(rest[:j])
				p.i += j + 2
			} else {
				b.WriteString(rest)
				p.i = len(p.s)
			}
		case c == '"':
			quoted = true
			p.i++
			p.dquote(&b, cur)
		case p.substitution(&b, cur):
			open = true
		case c == '$' && p.peek(1) == '\'':
			quoted = true
			p.i += 2
			p.ansiQuote(&b)
		case c == '$' && p.peek(1) == '"':
			quoted = true
			p.i += 2
			p.dquote(&b, cur)
		case c == '$' && p.peek(1) == '$':
			// The shell's own number: the second $ opens no expansion ($${).
			open = true
			b.WriteString("$$")
			p.i += 2
		case c == '$' && p.peek(1) == '{':
			braces++
			open = true
			b.WriteString("${")
			p.i += 2
		case c == '}' && braces > 0:
			braces--
			b.WriteByte(c)
			p.i++
		case (c == '<' || c == '>') && p.peek(1) == '(' && b.Len() == 0:
			p.i += 2
			cur.Subs = append(cur.Subs, p.list(')'))
			b.WriteString(ShellSubPlaceholder)
		case braces == 0 && (isShellMeta(c) || (c == '`' && p.end == '`')):
			p.open = open
			return b.String(), quoted
		default:
			if c == '$' || b.Len() == 0 && (strings.IndexByte("{*?[", c) >= 0 || strings.IndexByte("@!+", c) >= 0 && p.peek(1) == '(') {
				open = true
			}
			b.WriteByte(c)
			p.i++
		}
	}
	p.open = open
	return b.String(), quoted
}

// dquote reads the inside of "..." (p.i is past the opening quote).
func (p *shellParser) dquote(b *strings.Builder, cur *ShellCmd) {
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '"':
			p.i++
			return
		case c == '\\' && p.i+1 < len(p.s):
			n := p.s[p.i+1]
			if n == '"' || n == '\\' || n == '$' || n == '`' {
				b.WriteByte(n)
			} else if n != '\n' {
				b.WriteByte(c)
				b.WriteByte(n)
			}
			p.i += 2
		case p.substitution(b, cur):
		case c == '$' && p.peek(1) == '{':
			b.WriteString("${")
			p.i += 2
			p.braced(b, cur)
		default:
			b.WriteByte(c)
			p.i++
		}
	}
}

// braced reads the rest of a ${…} inside "...", to its closing brace (p.i is
// past the ${). A " in it opens a quote of its own, as bash reads
// "${X:-"a b"}": the string does not end there. A ' in it is a character.
func (p *shellParser) braced(b *strings.Builder, cur *ShellCmd) {
	depth := 1
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '}':
			b.WriteByte(c)
			p.i++
			if depth--; depth == 0 {
				return
			}
		case c == '"':
			p.i++
			p.dquote(b, cur)
		case c == '\\' && p.i+1 < len(p.s):
			n := p.s[p.i+1]
			if n == '"' || n == '\\' || n == '$' || n == '`' || n == '}' {
				b.WriteByte(n)
			} else if n != '\n' {
				b.WriteByte(c)
				b.WriteByte(n)
			}
			p.i += 2
		case p.substitution(b, cur):
		case c == '$' && p.peek(1) == '{':
			depth++
			b.WriteString("${")
			p.i += 2
		default:
			b.WriteByte(c)
			p.i++
		}
	}
}

// substitution reads the substitution that starts at p.i, if one does: $( ),
// backticks, ${ cmd; } or $(( )). The code it runs goes into cur.Subs and the
// placeholder into b.
func (p *shellParser) substitution(b *strings.Builder, cur *ShellCmd) bool {
	var end byte
	switch c := p.s[p.i]; {
	case c == '$' && p.peek(1) == '(':
		if p.peek(2) == '(' {
			if j := p.arithEnd(p.i + 3); j >= 0 {
				p.i += 3
				p.arith(cur, j)
				b.WriteString(ShellSubPlaceholder)
				return true
			}
		}
		p.i, end = p.i+2, ')'
	case c == '$' && p.peek(1) == '{' && isFunsub(p.peek(2)):
		p.i, end = p.i+3, '}'
	case c == '`' && p.end != '`':
		p.i, end = p.i+1, '`'
	default:
		return false
	}
	cur.Subs = append(cur.Subs, p.list(end))
	b.WriteString(ShellSubPlaceholder)
	return true
}

// arithCommand reads (( a > b )) or the (( ;; )) of a for, if one starts at
// p.i where a command would: there < and > compare and << shifts.
func (p *shellParser) arithCommand(cur *ShellCmd) bool {
	begins := len(cur.Words) == 0 || len(cur.Words) == 1 && cur.Words[0] == "for"
	if !begins || p.peek(1) != '(' {
		return false
	}
	j := p.arithEnd(p.i + 2)
	if j < 0 {
		return false
	}
	p.i += 2
	p.arith(cur, j)
	return true
}

// arithEnd is where the "))" stands that closes the (( or $(( whose inside
// begins at i. -1 says this is no arithmetic: as bash reads it, the ) that
// matches the second ( must have the other right after it, else the two open
// a group each ($((cd d && ls) | wc)), and a line that ends first is a syntax
// error bash runs none of. Where it cannot tell (a comment, $'…', a backtick
// inside backticks) or has used the parser's allowance of bytes to look at,
// which keeps a line of many (( linear, it gives -1 too but marks the line
// cut: read as commands, the << of a shift would start a heredoc that hides
// the lines after it, so what the line writes is not known (audit 2403.1).
func (p *shellParser) arithEnd(i int) int {
	depth := 0
	var quote byte
	unsure := func() int {
		p.cut = true
		return -1
	}
	for ; i < len(p.s); i++ {
		if p.scan <= 0 {
			return unsure()
		}
		p.scan--
		c := p.s[i]
		switch {
		case c == '`' && p.end == '`':
			return unsure()
		case c == '\\' && quote != '\'':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '$' && i+1 < len(p.s) && p.s[i+1] == '\'':
			return unsure()
		case c == '\'' || c == '"':
			quote = c
		case c == '#' && strings.IndexByte(" \t\n;&|(", p.s[i-1]) >= 0:
			return unsure()
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case c == ')':
			if i+1 < len(p.s) && p.s[i+1] == ')' {
				return i
			}
			return -1
		}
	}
	return -1
}

// arith reads an arithmetic expression, from p.i to the "))" at end. Nothing
// in it is a command or a redirect, but its substitutions run (quotes don't
// stop them), so those are read into cur.Subs.
func (p *shellParser) arith(cur *ShellCmd, end int) {
	full := p.s
	p.s = full[:end] // a substitution inside ends where the expression does
	p.nest++
	defer func() {
		p.s, p.i = full, end+2
		p.nest--
	}()
	if p.nest > shellMaxNest {
		p.cut = true
		return
	}
	var b strings.Builder // the value is a number: the text is not kept
	for p.i < len(p.s) {
		switch {
		case p.s[p.i] == '\\':
			p.i += 2
		case !p.substitution(&b, cur):
			p.i++
		}
	}
}

// isFunsub says the byte after ${ makes it bash 5.3's command substitution
// (${ cmd; } and ${| cmd; }), whose commands run in the shell itself, not a
// parameter's expansion.
func isFunsub(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '|' }

// ansiQuote reads the rest of a $'…' word: a backslash escapes the next
// character, \' included, so the quote ends only at an unescaped '. The
// escapes are decoded as bash decodes them, numeric ones too ($'\x72m' is
// rm, $'\057etc' is /etc), so the command name and the paths read are the
// ones bash runs. A NUL ends the word's value, as it does in bash.
func (p *shellParser) ansiQuote(b *strings.Builder) {
	cut := false // after a NUL: the rest is read, not kept
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '\'':
			p.i++
			return
		case c == '\\' && p.i+1 < len(p.s):
			v, n := ansiEscape(p.s[p.i+1:])
			p.i += 1 + n
			if cut {
				continue
			}
			if i := strings.IndexByte(v, 0); i >= 0 {
				v, cut = v[:i], true
			}
			b.WriteString(v)
		default:
			if !cut {
				b.WriteByte(c)
			}
			p.i++
		}
	}
}

// ansiEscape decodes the escape after a backslash in $'…': its value and how
// many bytes of e it took. \NNN is octal (1 to 3 digits), \xHH hex (1 or 2),
// \uHHHH and \UHHHHHHHH a character (1 to 4 or 8 hex digits), \cX a control
// character (\c? is DEL). One it does not know keeps its backslash, as bash
// keeps it. TestAnsiQuoteMatchesBash checks these against bash itself.
func ansiEscape(e string) (string, int) {
	digits := func(from, most, base int) (int, int) {
		v, n := 0, 0
		for n < most && from+n < len(e) {
			d := hexDigit(e[from+n])
			if d < 0 || d >= base {
				break
			}
			v, n = v*base+d, n+1
		}
		return v, n
	}
	switch c := e[0]; {
	case c >= '0' && c <= '7':
		v, n := digits(0, 3, 8)
		return string([]byte{byte(v & 0xff)}), n // bash keeps \NNN's low byte
	case c == 'x':
		if v, n := digits(1, 2, 16); n > 0 {
			return string([]byte{byte(v & 0xff)}), 1 + n
		}
	case c == 'u' || c == 'U':
		most := 4
		if c == 'U' {
			most = 8
		}
		if v, n := digits(1, most, 16); n > 0 {
			return bashUTF8(v), 1 + n
		}
	case c == 'c' && len(e) > 1:
		switch {
		case e[1] == '\\' && len(e) > 2 && e[2] == '\\':
			return "\x1c", 3
		case e[1] == '?':
			return "\x7f", 2
		}
		return string([]byte{e[1] & 0x1f}), 2
	default:
		if r, ok := ansiEscapes[c]; ok {
			return string([]byte{r}), 1
		}
	}
	return "\\" + e[:1], 1
}

// bashUTF8 is the bytes bash writes for \u and \U: UTF-8 as first defined,
// up to six bytes, so a surrogate or a value past U+10FFFF is encoded too
// (not replaced, as Go's encoder does), and one past 0x7FFFFFFF is nothing.
func bashUTF8(v int) string {
	switch {
	case v < 0x80:
		return string([]byte{byte(v & 0x7f)})
	case v > 0x7fffffff:
		return ""
	}
	n, lead := 2, byte(0xc0)
	for _, l := range []struct {
		max  int
		lead byte
	}{{0x800, 0xc0}, {0x10000, 0xe0}, {0x200000, 0xf0}, {0x4000000, 0xf8}, {0x80000000, 0xfc}} {
		if v < l.max {
			lead = l.lead
			break
		}
		n++
	}
	b := make([]byte, n)
	for i := n - 1; i > 0; i-- {
		b[i] = 0x80 | byte(v&0x3f)
		v >>= 6
	}
	b[0] = lead | byte(v&0x7f) // what is left of v fits under lead's bits
	return string(b)
}

// hexDigit is a hex digit's value, -1 for any other byte.
func hexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

var ansiEscapes = map[byte]byte{'n': '\n', 't': '\t', 'r': '\r', 'a': '\a', 'b': '\b', 'f': '\f', 'v': '\v', 'e': 0x1b, 'E': 0x1b, '\\': '\\', '\'': '\'', '"': '"', '?': '?'}
