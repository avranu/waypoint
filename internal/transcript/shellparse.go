package transcript

import "strings"

// ShellSubKind classifies a substitution in ShellCmd.Subs.
type ShellSubKind uint8

const (
	ShellSubNormal  ShellSubKind = iota // $(...), `...`, ${ ...; }, $((...)), <(...)
	ShellSubOut                         // >(...) output process substitution (receives command output on stdin)
	ShellSubHeredoc                     // substitution expanded inside a stdin heredoc (<<EOF)
)

// ShellCmd is one simple command of a parsed shell line. The guard, the
// usage heads and the write recogniser all read lines with this parser.
type ShellCmd struct {
	Words []string
	// WordSpans holds the [start, end) byte range in the input string for each
	// entry in Words.
	WordSpans [][2]int
	Open      []bool
	Subs      [][]*ShellCmd
	SubKinds  []ShellSubKind
	// SubSpans locates each substitution read inside a word or here-string of
	// this command: its byte range in the input string and the byte offset of
	// its ShellSubPlaceholder in the decoded word.
	SubSpans []ShellSubSpan
	Redirs   []string
	// Appends are the Redirs written with >> (the text is added to what the
	// file holds); NotOut are those of a numbered descriptor other than 1
	// (2> F: the file gets the errors, not what the command prints).
	Appends []string
	NotOut  []string
	Ins     []string // files it reads with <
	Heredoc string
	// HeredocSpans holds the [start, end) byte range in the input string for
	// each heredoc body attached to this command.
	HeredocSpans [][2]int
	// HereStrings and HereStringSpans hold the unquoted word and [start, end)
	// byte range for each <<< here-string attached to this command.
	HereStrings     []string
	HereStringSpans [][2]int
	// HasHeredoc: stdin (fd 0) is redirected from a heredoc (<< or <<-),
	// even when its body is empty.
	HasHeredoc bool
	// HeredocExpands: a heredoc's delimiter was unquoted (<<EOF, not
	// <<'EOF'), so the shell expands $ and substitutions in its text.
	HeredocExpands bool
	RedirIn        bool // stdin redirected from other than a heredoc (<, <<<, <&)
	PipeIn         bool
	AndIn          bool

	Detached bool

	// InLoop: it runs in the condition or body of a while, until, for or
	// select, or in a substitution there.
	InLoop bool

	// Cut, on the last command of a line, says the parser did not read all of
	// the line as bash does: it nests deeper than the parser reads
	// (shellMaxNest), or holds a (( or $(( the parser could not tell from
	// groups (arithEnd).
	Cut bool

	// Group is the innermost ( ) subshell or compound command ({ }, if, loop,
	// case) the command stands in (nil at the top level of the line).
	Group *ShellGroup
}

// ShellGroup is a ( ) subshell or compound command; Parent is the group around
// it. Groups nested deeper than shellMaxGroups share the one outside them.
type ShellGroup struct {
	Parent      *ShellGroup
	Subshell    bool // true for ( ), whose cd and variables end with it
	PipeIn      bool // true when the group is entered via | or |&
	PipeOut     bool // true when the group's stdout is piped via | or |&
	Conditional bool // true for if, while/until/for/select, case (body may not execute)
	Func        bool // true for a function definition body (does not execute at definition time)
	Detached    bool // true when the group runs in the background (&)
	depth       int
}

const shellMaxGroups = 64

func (c *ShellCmd) addSub(sub []*ShellCmd, kind ShellSubKind) {
	c.Subs = append(c.Subs, sub)
	c.SubKinds = append(c.SubKinds, kind)
}

// SubKind reports the ShellSubKind of c.Subs[i].
func (c *ShellCmd) SubKind(i int) ShellSubKind {
	if i >= 0 && i < len(c.SubKinds) {
		return c.SubKinds[i]
	}
	return ShellSubNormal
}

type shellHeredoc struct {
	cmd     *ShellCmd
	delim   string
	strip   bool
	isStdin bool
	expands bool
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
	cur := &ShellCmd{}
	pipe := false
	and := false
	listStart := 0
	inner := 0 // { } groups open inside ${ cmd; }
	type openGroup struct {
		kind      byte // '(', '{', 'i' (if), 'l' (while/until/for/select), 'c' (case)
		listStart int
		outStart  int
		outer     *ShellGroup
		group     *ShellGroup
	}
	var stack []openGroup
	var grp *ShellGroup
	math := false        // a (( )) command was read, which cur holds no word of
	closedGroup := false // a ( ) or { } group just closed, so && / | after it still chains
	closedPipe := false  // any compound command just closed, so | after it still chains
	var closedObj *ShellGroup
	cut := false          // a (( )) not joined by && stands between cur and the command before
	nextFuncBody := false // a function header (f() or function f) precedes the next compound command
	hasPendingHeredoc := func(c *ShellCmd) bool {
		for _, h := range p.pending {
			if h.cmd == c {
				return true
			}
		}
		return false
	}
	hasPending := func() bool {
		return len(cur.Words) > 0 || len(cur.Redirs) > 0 || len(cur.Subs) > 0 || len(cur.Ins) > 0 || cur.RedirIn || cur.HasHeredoc || math || hasPendingHeredoc(cur)
	}
	pushGroup := func(kind byte, subshell bool) {
		cond := kind == 'i' || kind == 'l' || kind == 'c'
		fn := nextFuncBody
		nextFuncBody = false
		outerGrp := grp
		if grp == nil || grp.depth < shellMaxGroups {
			d := 0
			if grp != nil {
				d = grp.depth
			}
			grp = &ShellGroup{Parent: grp, Subshell: subshell, PipeIn: pipe, Conditional: cond, Func: fn, depth: d + 1}
		} else {
			if pipe {
				grp.PipeIn = true
			}
			if cond {
				grp.Conditional = true
			}
			if fn {
				grp.Func = true
			}
		}
		stack = append(stack, openGroup{
			kind:      kind,
			listStart: listStart,
			outStart:  len(out),
			outer:     outerGrp,
			group:     grp,
		})
		listStart = len(out)
	}
	popGroup := func(kind byte) bool {
		idx := -1
		for j := len(stack) - 1; j >= 0; j-- {
			if stack[j].kind == kind {
				idx = j
				break
			}
			// A ')' inside a case statement closes a case pattern, not an outer '('.
			if kind == '(' && stack[j].kind == 'c' {
				break
			}
			// Never cross a '(' subshell boundary when closing a keyword compound.
			if kind != '(' && stack[j].kind == '(' {
				break
			}
		}
		if idx < 0 {
			return false
		}
		g0 := stack[idx]
		stack = stack[:idx]
		listStart = g0.listStart
		grp = g0.outer
		hasOut := len(out) > g0.outStart
		closedPipe = hasOut
		closedGroup = hasOut && (kind == '(' || kind == '{')
		if hasOut {
			closedObj = g0.group
		} else {
			closedObj = nil
		}
		return true
	}
	flush := func(nextPipe bool) bool {
		added := false
		// A command of only an input redirect is kept too: $(< F) reads F, and
		// compound trailers like `{ sh; } <<< "$S"` or `{ sh; } < /dev/null`
		// override the group's stdin.
		if len(cur.Words) > 0 || len(cur.Redirs) > 0 || len(cur.Subs) > 0 || len(cur.Ins) > 0 || cur.RedirIn || cur.HasHeredoc || hasPendingHeredoc(cur) {
			groupRedir := closedGroup && len(cur.Words) == 0
			pipeRedir := closedPipe && len(cur.Words) == 0
			if pipeRedir && nextPipe && closedObj != nil {
				closedObj.PipeOut = true
			}
			cur.PipeIn = pipe || (pipeRedir && nextPipe)
			cur.AndIn = (and || groupRedir) && !cut
			cur.Group, cur.InLoop = grp, p.looped
			out = append(out, cur)
			pipe, and, cut, closedGroup, closedPipe, closedObj, added = nextPipe, false, false, false, false, nil, true
		} else if math {
			// && and | follow it as any command; the && before it ends here.
			cut = cut || !and && len(out) > 0
			pipe, and, closedGroup, closedPipe, closedObj, added = nextPipe, false, false, false, nil, true
		} else if closedGroup {
			if nextPipe && closedObj != nil {
				closedObj.PipeOut = true
			}
			pipe, and, closedGroup, closedPipe, closedObj, added = nextPipe, false, false, false, nil, true
		} else if closedPipe {
			if nextPipe && closedObj != nil {
				closedObj.PipeOut = true
			}
			pipe, and, closedPipe, closedObj = nextPipe, false, false, nil
		} else if !nextPipe {
			pipe = false
		}
		cur, math = &ShellCmd{}, false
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
			if hasPending() || closedGroup || closedPipe {
				flush(false)
			}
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
			nextFuncBody = false
			flush(false)
			listStart = len(out)
		case c == '&' && p.peek(1) == '&':
			p.i += 2
			nextFuncBody = false
			and = flush(false)
		case c == '&' && p.peek(1) == '>':
			p.i++
			p.redirect(cur)
		case c == '&':
			p.i++
			nextFuncBody = false
			flush(false)
			for _, x := range out[listStart:] {
				x.Detached = true
				for xg := x.Group; xg != nil && xg != grp; xg = xg.Parent {
					xg.Detached = true
				}
			}
			listStart = len(out)
		case c == '|':
			p.i++
			nextFuncBody = false
			switch p.peek(0) {
			case '|':
				p.i++
				flush(false)
			case '&':
				p.i++
				flush(true)
			default:
				flush(true)
			}
		case c == '(' && p.arithCommand(cur):
			math = true
		case c == '(':
			isFuncName := (len(cur.Words) == 1 && !strings.Contains(cur.Words[0], "=")) ||
				(len(cur.Words) == 2 && cur.Words[0] == "function")
			if !math && isFuncName && len(cur.Redirs) == 0 && len(cur.Subs) == 0 && len(cur.Ins) == 0 && !hasPendingHeredoc(cur) {
				j := p.i + 1
				for j < len(p.s) && (p.s[j] == ' ' || p.s[j] == '\t') {
					j++
				}
				if j < len(p.s) && p.s[j] == ')' {
					p.i = j + 1
					cur.Words, cur.WordSpans, cur.Open = nil, nil, nil
					nextFuncBody = true
					continue
				}
			}
			p.i++
			if hasPending() {
				flush(false)
			}
			pushGroup('(', true)
		case c == ')':
			p.i++
			flush(false)
			if popGroup('(') {
				// closed a ( ) subshell
			} else if len(stack) > 0 && stack[len(stack)-1].kind == 'c' {
				// pattern delimiter inside a case statement, not the end of $(...)
			} else if end == ')' {
				return out
			}
		case c == '`' && end == '`':
			p.i++
			flush(false)
			return out
		case (c == '<' || c == '>') && p.peek(1) != '(':
			p.redirect(cur)
		case c == '}' && end == '}' && len(cur.Words) == 0 && inner == 0:
			// The } that closes ${ cmd; }: a word of its own where a command
			// would begin, and not the end of a { } group inside.
			p.i++
			flush(false)
			return out
		default:
			wStart := p.i
			w, quoted := p.word(cur)
			wEnd := p.i
			if !quoted && compoundOpeners[w] && beforeCompound(cur.Words) {
				// time while …, function f { …: what opens here is read as it
				// is at the start of a command.
				if cur.Words[0] == "function" {
					nextFuncBody = true
				}
				cur.Words, cur.WordSpans, cur.Open = nil, nil, nil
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
				switch w {
				case "{":
					if hasPending() {
						flush(false)
					}
					pushGroup('{', false)
				case "}":
					flush(false)
					popGroup('{')
				case "if":
					if hasPending() {
						flush(false)
					}
					pushGroup('i', false)
				case "fi":
					flush(false)
					popGroup('i')
				case "while", "until", "for", "select":
					if hasPending() {
						flush(false)
					}
					pushGroup('l', false)
					loops++
				case "done":
					flush(false)
					popGroup('l')
					loops = max(loops-1, 0)
				case "case":
					if hasPending() {
						flush(false)
					}
					pushGroup('c', false)
				case "esac":
					flush(false)
					popGroup('c')
				}
				p.looped = outerLoop || loops > 0
				if shellKeywords[w] {
					continue
				}
			}
			nextFuncBody = false
			cur.Words = append(cur.Words, w)
			cur.WordSpans = append(cur.WordSpans, [2]int{wStart, wEnd})
			cur.Open = append(cur.Open, p.open)
		}
	}
	flush(false)
	return out
}

// redirect reads a redirection at p.i (on its < or >) into cur.
func (p *shellParser) redirect(cur *ShellCmd) {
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
			hsStart := p.i
			hs, _ := p.word(cur)
			if p.i > hsStart {
				cur.HereStrings = append(cur.HereStrings, hs)
				cur.HereStringSpans = append(cur.HereStringSpans, [2]int{hsStart, p.i})
			}
			return
		}
		strip := p.peek(0) == '-'
		if strip {
			p.i++
		}
		p.skipSpaces()
		d, quoted := p.word(cur)
		if isStdin {
			cur.HasHeredoc = true
			cur.HeredocExpands = cur.HeredocExpands || !quoted
		}
		p.pending = append(p.pending, shellHeredoc{cmd: cur, delim: d, strip: strip, isStdin: isStdin, expands: !quoted})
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
	if c == '<' || w == "" || (amp && (IsDigits(w) || w == "-")) {
		return
	}
	cur.Redirs = append(cur.Redirs, w)
	if adds {
		cur.Appends = append(cur.Appends, w)
	}
	if fd != "" && fd != "1" {
		cur.NotOut = append(cur.NotOut, w)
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
		bodyStart := p.i
		bodyEnd := p.i
		for p.i < len(p.s) {
			lineStart := p.i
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
				bodyEnd = lineStart
				break
			}
			bodyEnd = p.i
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if h.cmd != nil {
			body := b.String()
			if h.isStdin {
				h.cmd.Heredoc += body
			}
			if h.expands {
				kind := ShellSubNormal
				if h.isStdin {
					kind = ShellSubHeredoc
				}
				p.parseHeredocSubs(body, h.cmd, kind)
			}
		}
		if h.cmd != nil && bodyEnd > bodyStart {
			h.cmd.HeredocSpans = append(h.cmd.HeredocSpans, [2]int{bodyStart, bodyEnd})
		}
	}
	p.pending = nil
}

// parseHeredocSubs extracts command/arithmetic substitutions expanded by the
// shell inside an unquoted heredoc body (<<EOF), respecting \$, \`, \\ and
// \<newline> escapes while treating quotes as literal characters.
func (p *shellParser) parseHeredocSubs(body string, cur *ShellCmd, kind ShellSubKind) {
	if !strings.ContainsAny(body, "$`") {
		return
	}
	sp := shellParser{s: body, nest: p.nest, scan: p.scan, looped: p.looped}
	var scratch ShellCmd
	var b strings.Builder
	for sp.i < len(sp.s) {
		c := sp.s[sp.i]
		switch {
		case c == '\\' && sp.i+1 < len(sp.s):
			n := sp.s[sp.i+1]
			if n == '$' || n == '`' || n == '\\' || n == '\n' {
				sp.i += 2
			} else {
				sp.i++
			}
		case sp.substitution(&b, &scratch, false):
		case c == '$' && sp.peek(1) == '{':
			sp.i += 2
			sp.braced(&b, &scratch)
		default:
			sp.i++
		}
	}
	p.scan = sp.scan
	if sp.cut {
		p.cut = true
		cur.Cut = true
	}
	for _, sub := range scratch.Subs {
		cur.addSub(sub, kind)
	}
}

// ShellSubSpan locates a substitution inside a word or here-string: Start..End
// is its byte range in the input string, and WordOff is the byte offset of its
// ShellSubPlaceholder in the decoded word.
type ShellSubSpan struct {
	Start, End int
	WordOff    int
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
		case p.substitution(&b, cur, true):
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
			subStart := p.i
			p.i += 2
			kind := ShellSubNormal
			if c == '>' {
				kind = ShellSubOut
			}
			cur.addSub(p.list(')'), kind)
			cur.SubSpans = append(cur.SubSpans, ShellSubSpan{Start: subStart, End: p.i, WordOff: b.Len()})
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
		case p.substitution(b, cur, true):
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
		case p.substitution(b, cur, true):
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
func (p *shellParser) substitution(b *strings.Builder, cur *ShellCmd, record bool) bool {
	subStart := p.i
	var end byte
	switch c := p.s[p.i]; {
	case c == '$' && p.peek(1) == '(':
		if p.peek(2) == '(' {
			if j := p.arithEnd(p.i + 3); j >= 0 {
				p.i += 3
				p.arith(cur, j)
				if record {
					cur.SubSpans = append(cur.SubSpans, ShellSubSpan{Start: subStart, End: p.i, WordOff: b.Len()})
				}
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
	cur.addSub(p.list(end), ShellSubNormal)
	if record {
		cur.SubSpans = append(cur.SubSpans, ShellSubSpan{Start: subStart, End: p.i, WordOff: b.Len()})
	}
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
		case !p.substitution(&b, cur, false):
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
