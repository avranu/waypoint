// Package searchquery parses user search text into a boolean expression tree,
// compiles SQLite FTS5 MATCH expressions, evaluates expressions in memory, and
// scores exact vs fuzzy/stemmed/prefix matches consistently across every search
// and suggestion surface in Waypoint.
//
// It imports only the standard library so both internal/core and domain
// packages can share one algorithm (WP-840, WP-ADR151).
package searchquery

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Node is one node in a parsed boolean text query.
type Node interface {
	searchNode()
}

// And matches when all Children match.
type And struct {
	Children []Node
}

// Or matches when any Child matches.
type Or struct {
	Children []Node
}

// Not matches when Inner does not match.
type Not struct {
	Inner Node
}

// Term is a single word or quoted phrase.
type Term struct {
	Text   string
	Quoted bool
}

func (*And) searchNode()  {}
func (*Or) searchNode()   {}
func (*Not) searchNode()  {}
func (*Term) searchNode() {}

// KeyHint describes issue-key intent parsed from a raw query (e.g. "WP-840",
// partial "WP-84", or bare number "840" / "#840").
type KeyHint struct {
	FullKey   string // exact key spelling "WP-840" (uppercased), when the whole query is a key
	PrefixKey string // project-number prefix "WP-84" or "WP-" (uppercased)
	Number    int    // issue number when query is "840", "#840", or "WP-840"
	Project   string // project prefix when query is "WP-840" or "WP-" (uppercased)
}

// Plan is a parsed search text ready for FTS5 execution and exact-match scoring.
type Plan struct {
	Raw string // trimmed original query
	// RawExact is the literal text to check for exact-match ranking (outer
	// quotes stripped when the entire query is a single quoted phrase).
	RawExact string
	Expr     Node // boolean AST; nil when empty

	// FTS5 expressions compiled from Expr.
	FTSMatch       string // full FTS5 MATCH expression (empty if pure-negation or punctuation-only)
	PositiveFTS    string // FTS5 MATCH of positive terms only (for title boosts and snippets)
	ExcludeFTS     string // non-empty when Expr is pure negation (e.g. "-draft" or "NOT old")
	NeedsSQLFilter bool   // true when Expr mixes OR + NOT in ways FTS5 MATCH cannot represent directly

	// PositiveTerms lists all non-negated leaf terms for exact-word/phrase scoring.
	PositiveTerms []Term
	// QuotedPhrases lists all positive quoted terms (lowercased) for exact phrase boosts.
	QuotedPhrases []string
	// LiteralRequired lists positive terms that contain zero FTS-indexable runes
	// (e.g. `"->"`) and must be matched via literal substring fallback.
	LiteralRequired []string

	Key KeyHint
}

// Empty reports whether the query has nothing to match.
func (p Plan) Empty() bool {
	return p.Expr == nil && len(p.LiteralRequired) == 0
}

// Parse parses a free-text search query into a Plan.
//
// Supported syntax:
//   - Quoted exact phrases / words: "A/B test", "proc", "search AND filter"
//   - Boolean operators (uppercase): AND, OR, NOT
//   - Negation prefix: -word, -"phrase", -(a OR b)
//   - Grouping parentheses: (a OR b) c
//
// Parsing is intentionally forgiving for interactive typing: unterminated
// quotes, unbalanced parentheses, and dangling operators degrade cleanly rather
// than failing.
func Parse(raw string) Plan {
	raw = strings.TrimSpace(raw)
	p := Plan{Raw: raw, RawExact: stripOuterQuotes(raw), Key: ParseKeyHint(raw)}
	if raw == "" {
		return p
	}
	toks := lex(raw)
	pr := parser{toks: toks}
	p.Expr = pr.parseOr()
	// Consume any stray closing parens / trailing tokens so nothing is lost.
	for pr.pos < len(pr.toks) {
		if pr.toks[pr.pos].kind == tokRParen {
			pr.pos++
			continue
		}
		more := pr.parseOr()
		if more != nil {
			p.Expr = combineAnd(p.Expr, more)
		} else {
			pr.pos++
		}
	}
	p.Expr = simplify(p.Expr)
	if p.Expr == nil {
		return p
	}

	collectPositives(p.Expr, false, false, &p)
	compileFTSPlan(&p)
	return p
}

// FromExpr builds a Plan from a pre-parsed Node tree and its raw query text.
func FromExpr(raw string, expr Node) Plan {
	raw = strings.TrimSpace(raw)
	p := Plan{
		Raw:      raw,
		RawExact: stripOuterQuotes(raw),
		Expr:     simplify(expr),
		Key:      ParseKeyHint(raw),
	}
	if p.Expr == nil {
		return p
	}
	collectPositives(p.Expr, false, false, &p)
	compileFTSPlan(&p)
	return p
}

// ParseKeyHint detects if raw looks like an issue key ("WP-840"), partial key
// ("WP-84", "WP-"), or bare issue number ("840", "#840").
func ParseKeyHint(raw string) KeyHint {
	s := strings.TrimSpace(stripOuterQuotes(strings.TrimSpace(raw)))
	if s == "" || strings.ContainsAny(s, " \t\n\r") {
		return KeyHint{}
	}
	if strings.HasPrefix(s, "#") && len(s) > 1 {
		if n, err := strconv.Atoi(s[1:]); err == nil && n > 0 {
			return KeyHint{Number: n}
		}
		return KeyHint{}
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return KeyHint{Number: n}
	}
	dash := strings.IndexByte(s, '-')
	if dash < 1 || dash > 10 {
		return KeyHint{}
	}
	proj := s[:dash]
	rest := s[dash+1:]
	if !isProjectPrefix(proj) {
		return KeyHint{}
	}
	upProj := strings.ToUpper(proj)
	if rest == "" {
		return KeyHint{PrefixKey: upProj + "-", Project: upProj}
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return KeyHint{}
		}
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return KeyHint{PrefixKey: upProj + "-" + rest, Project: upProj}
	}
	full := upProj + "-" + rest
	return KeyHint{FullKey: full, PrefixKey: full, Number: n, Project: upProj}
}

func isProjectPrefix(s string) bool {
	if len(s) < 1 || len(s) > 10 {
		return false
	}
	for i, r := range s {
		isLetter := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func stripOuterQuotes(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		// Only strip if the opening quote actually closes at the very end.
		rs := []rune(s)
		val, next := readQuoted(rs, 0)
		if next == len(rs) {
			return val
		}
	}
	return s
}

type tokKind int

const (
	tokWord tokKind = iota
	tokQuoted
	tokLParen
	tokRParen
	tokAnd
	tokOr
	tokNot
	tokMinus
)

type tok struct {
	kind tokKind
	text string
}

func lex(s string) []tok {
	rs := []rune(s)
	var out []tok
	i := 0
	for i < len(rs) {
		for i < len(rs) && unicode.IsSpace(rs[i]) {
			i++
		}
		if i >= len(rs) {
			break
		}
		r := rs[i]
		if r == '(' {
			out = append(out, tok{kind: tokLParen, text: "("})
			i++
			continue
		}
		if r == ')' {
			out = append(out, tok{kind: tokRParen, text: ")"})
			i++
			continue
		}
		if r == '"' {
			v, next := readQuoted(rs, i)
			i = next
			if v != "" {
				out = append(out, tok{kind: tokQuoted, text: v})
			}
			continue
		}
		if r == '-' && i+1 < len(rs) && !unicode.IsSpace(rs[i+1]) && rs[i+1] != '-' {
			out = append(out, tok{kind: tokMinus, text: "-"})
			i++
			continue
		}
		// Read a word token. Keep internal parentheses like "ListPages(ctx)"
		// attached to the word, but stop at trailing ")" that closes a group.
		start := i
		parenDepth := 0
		for i < len(rs) && !unicode.IsSpace(rs[i]) {
			if rs[i] == '"' {
				break
			}
			if rs[i] == '(' {
				parenDepth++
			} else if rs[i] == ')' {
				if parenDepth == 0 {
					break
				}
				parenDepth--
			}
			i++
		}
		w := string(rs[start:i])
		switch w {
		case "AND":
			out = append(out, tok{kind: tokAnd, text: w})
		case "OR":
			out = append(out, tok{kind: tokOr, text: w})
		case "NOT":
			out = append(out, tok{kind: tokNot, text: w})
		default:
			out = append(out, tok{kind: tokWord, text: w})
		}
	}
	return out
}

func readQuoted(rs []rune, i int) (string, int) {
	var b strings.Builder
	i++
	for i < len(rs) {
		r := rs[i]
		if r == '\\' && i+1 < len(rs) {
			b.WriteRune(rs[i+1])
			i += 2
			continue
		}
		if r == '"' {
			return b.String(), i + 1
		}
		b.WriteRune(r)
		i++
	}
	return b.String(), i
}

type parser struct {
	toks []tok
	pos  int
}

func (p *parser) peek() (tok, bool) {
	if p.pos >= len(p.toks) {
		return tok{}, false
	}
	return p.toks[p.pos], true
}

func (p *parser) parseOr() Node {
	left := p.parseAnd()
	for {
		tk, ok := p.peek()
		if !ok || tk.kind != tokOr {
			break
		}
		p.pos++
		at := p.pos
		right := p.parseAnd()
		if right == nil && p.pos > at {
			// An empty operand such as "()": drop it and keep the OR chain,
			// so "a OR () OR b" stays "a OR b".
			continue
		}
		if right == nil {
			// Dangling OR while typing: if nothing preceded it, treat as literal "OR".
			if left == nil {
				left = &Term{Text: tk.text}
			}
			break
		}
		if left == nil {
			left = right
		} else {
			left = combineOr(left, right)
		}
	}
	return left
}

func (p *parser) parseAnd() Node {
	left := p.parseNot()
	for {
		tk, ok := p.peek()
		if !ok || tk.kind == tokRParen || tk.kind == tokOr {
			break
		}
		explicitAnd := false
		if tk.kind == tokAnd {
			explicitAnd = true
			p.pos++
		}
		at := p.pos
		right := p.parseNot()
		if right == nil && p.pos > at {
			// An empty operand such as "()": drop it and keep the AND chain.
			continue
		}
		if right == nil {
			if explicitAnd && left == nil {
				left = &Term{Text: tk.text}
			}
			break
		}
		left = combineAnd(left, right)
	}
	return left
}

func (p *parser) parseNot() Node {
	tk, ok := p.peek()
	if !ok {
		return nil
	}
	if tk.kind == tokNot || tk.kind == tokMinus {
		p.pos++
		inner := p.parseNot()
		if inner == nil {
			if tk.kind == tokNot {
				return &Term{Text: tk.text}
			}
			return nil
		}
		return &Not{Inner: inner}
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() Node {
	tk, ok := p.peek()
	if !ok {
		return nil
	}
	switch tk.kind {
	case tokLParen:
		p.pos++
		inner := p.parseOr()
		if next, ok := p.peek(); ok && next.kind == tokRParen {
			p.pos++
		}
		return inner
	case tokQuoted:
		p.pos++
		return &Term{Text: tk.text, Quoted: true}
	case tokWord:
		p.pos++
		return &Term{Text: tk.text}
	default:
		return nil
	}
}

func combineAnd(a, b Node) Node {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	var kids []Node
	if aa, ok := a.(*And); ok {
		kids = append(kids, aa.Children...)
	} else {
		kids = append(kids, a)
	}
	if bb, ok := b.(*And); ok {
		kids = append(kids, bb.Children...)
	} else {
		kids = append(kids, b)
	}
	return &And{Children: kids}
}

func combineOr(a, b Node) Node {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	var kids []Node
	if aa, ok := a.(*Or); ok {
		kids = append(kids, aa.Children...)
	} else {
		kids = append(kids, a)
	}
	if bb, ok := b.(*Or); ok {
		kids = append(kids, bb.Children...)
	} else {
		kids = append(kids, b)
	}
	return &Or{Children: kids}
}

func simplify(n Node) Node {
	switch x := n.(type) {
	case nil:
		return nil
	case *Term:
		t := strings.TrimSpace(x.Text)
		if t == "" {
			return nil
		}
		return &Term{Text: t, Quoted: x.Quoted}
	case *Not:
		in := simplify(x.Inner)
		if in == nil {
			return nil
		}
		if nn, ok := in.(*Not); ok {
			return nn.Inner
		}
		return &Not{Inner: in}
	case *And:
		var kids []Node
		for _, c := range x.Children {
			if sc := simplify(c); sc != nil {
				kids = append(kids, sc)
			}
		}
		if len(kids) == 0 {
			return nil
		}
		if len(kids) == 1 {
			return kids[0]
		}
		return &And{Children: kids}
	case *Or:
		var kids []Node
		for _, c := range x.Children {
			if sc := simplify(c); sc != nil {
				kids = append(kids, sc)
			}
		}
		if len(kids) == 0 {
			return nil
		}
		if len(kids) == 1 {
			return kids[0]
		}
		return &Or{Children: kids}
	}
	return n
}

func collectPositives(n Node, negated, inOr bool, p *Plan) {
	switch x := n.(type) {
	case *Term:
		if negated {
			return
		}
		p.PositiveTerms = append(p.PositiveTerms, *x)
		if x.Quoted {
			p.QuotedPhrases = append(p.QuotedPhrases, strings.ToLower(x.Text))
		}
		if !HasIndexedRune(x.Text) && x.Quoted && !inOr {
			p.LiteralRequired = append(p.LiteralRequired, strings.ToLower(x.Text))
		}
	case *Not:
		collectPositives(x.Inner, !negated, inOr, p)
	case *And:
		for _, c := range x.Children {
			collectPositives(c, negated, inOr, p)
		}
	case *Or:
		for _, c := range x.Children {
			collectPositives(c, negated, true, p)
		}
	}
}

// hasComplexLiteralTerm reports whether n contains a quoted punctuation-only
// term inside an Or or Not node (where simply ANDing it in WHERE would be wrong).
func hasComplexLiteralTerm(n Node, underOrOrNot bool) bool {
	switch x := n.(type) {
	case *Term:
		return underOrOrNot && x.Quoted && !HasIndexedRune(x.Text)
	case *Not:
		return hasComplexLiteralTerm(x.Inner, true)
	case *Or:
		for _, c := range x.Children {
			if hasComplexLiteralTerm(c, true) {
				return true
			}
		}
	case *And:
		for _, c := range x.Children {
			if hasComplexLiteralTerm(c, underOrOrNot) {
				return true
			}
		}
	}
	return false
}

// HasIndexedRune reports whether s has at least one letter or digit that
// SQLite's unicode61 tokenizer will turn into a searchable token.
func HasIndexedRune(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// ShortWord reports whether w has at most two letters/digits (and no CJK/Thai
// runes), so unquoted prefix expansion is suppressed (WP-610: "PR" must not
// expand to "project", "process", "prompt").
func ShortWord(w string) bool {
	n := 0
	for _, r := range w {
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai) {
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n <= 2
}

// FTSTerm turns a single Term into an FTS5 MATCH fragment, or "" if it has no
// FTS-indexable runes (such as standalone "-" or "/").
func FTSTerm(t Term) string {
	w := strings.TrimSpace(t.Text)
	if w == "" || !HasIndexedRune(w) {
		return ""
	}
	quoted := `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
	// Quoted terms (exact phrases OR quoted single words like "proc") never
	// get prefix-expanded; multi-word phrases and short words don't either.
	if t.Quoted || strings.ContainsAny(w, " \t") || ShortWord(w) {
		return quoted
	}
	return "(" + quoted + " OR " + quoted + "*)"
}

func compileFTSPlan(p *Plan) {
	if p.Expr == nil {
		return
	}
	if hasComplexLiteralTerm(p.Expr, false) {
		p.NeedsSQLFilter = true
		p.LiteralRequired = nil
		if pos, _ := compileFTSPositiveOnly(p.Expr); pos != "" {
			p.PositiveFTS = pos
		}
		return
	}
	// Check if the expression is pure negation (e.g. "-draft", "NOT (a OR b)").
	// The excluded expression keeps its own nested NOTs: `-(a -b)` excludes
	// "a without b", not every "a". When FTS5 cannot express the inner
	// expression, fall back to SQL boolean composition.
	if neg, ok := pureNegationInner(p.Expr); ok {
		m, valid := compileFTSNode(neg)
		switch {
		case !valid:
			p.NeedsSQLFilter = true
		case m != "":
			p.ExcludeFTS = m
		}
		return
	}
	m, ok := compileFTSNode(p.Expr)
	if ok {
		p.FTSMatch = m
	} else {
		p.NeedsSQLFilter = true
	}
	if pos, _ := compileFTSPositiveOnly(p.Expr); pos != "" {
		p.PositiveFTS = pos
	}
}

func pureNegationInner(n Node) (Node, bool) {
	switch x := n.(type) {
	case *Not:
		return x.Inner, true
	case *And:
		var negs []Node
		for _, c := range x.Children {
			inner, ok := pureNegationInner(c)
			if !ok {
				return nil, false
			}
			negs = append(negs, inner)
		}
		if len(negs) == 0 {
			return nil, false
		}
		if len(negs) == 1 {
			return negs[0], true
		}
		return &Or{Children: negs}, true
	}
	return nil, false
}

// compileFTSNode compiles n into a valid SQLite FTS5 MATCH expression.
// Returns ("", false) when n uses negation in a position FTS5 cannot express
// directly (such as "a OR NOT b"), signaling the caller to fall back to SQL
// boolean composition.
func compileFTSNode(n Node) (string, bool) {
	switch x := n.(type) {
	case *Term:
		return FTSTerm(*x), true
	case *Not:
		// A bare NOT without a positive sibling cannot be represented directly
		// in FTS5 MATCH.
		return "", false
	case *And:
		var pos, neg []string
		for _, c := range x.Children {
			if notNode, isNot := c.(*Not); isNot {
				inner, ok := compileFTSNode(notNode.Inner)
				if !ok {
					return "", false
				}
				if inner != "" {
					neg = append(neg, wrapCompound(notNode.Inner, inner))
				}
				continue
			}
			sub, ok := compileFTSNode(c)
			if !ok {
				return "", false
			}
			if sub != "" {
				pos = append(pos, wrapCompound(c, sub))
			}
		}
		if len(pos) == 0 {
			return "", false
		}
		out := strings.Join(pos, " AND ")
		if len(neg) > 0 {
			if len(pos) > 1 {
				out = "(" + out + ")"
			}
			for _, ng := range neg {
				out += " NOT " + ng
			}
		}
		return out, true
	case *Or:
		var parts []string
		for _, c := range x.Children {
			sub, ok := compileFTSNode(c)
			if !ok {
				return "", false
			}
			if sub != "" {
				parts = append(parts, wrapCompound(c, sub))
			}
		}
		if len(parts) == 0 {
			return "", true
		}
		return strings.Join(parts, " OR "), true
	}
	return "", true
}

// compileFTSPositiveOnly extracts an FTS5 MATCH expression covering only
// positive branches (skipping NOT subtrees). Used for title boosts and snippets.
func compileFTSPositiveOnly(n Node) (string, bool) {
	switch x := n.(type) {
	case *Term:
		return FTSTerm(*x), true
	case *Not:
		return "", true
	case *And:
		var parts []string
		for _, c := range x.Children {
			sub, _ := compileFTSPositiveOnly(c)
			if sub != "" {
				parts = append(parts, wrapCompound(c, sub))
			}
		}
		return strings.Join(parts, " AND "), true
	case *Or:
		var parts []string
		for _, c := range x.Children {
			sub, _ := compileFTSPositiveOnly(c)
			if sub != "" {
				parts = append(parts, wrapCompound(c, sub))
			}
		}
		return strings.Join(parts, " OR "), true
	}
	return "", true
}

func wrapCompound(n Node, s string) string {
	switch n.(type) {
	case *And, *Or:
		return "(" + s + ")"
	}
	return s
}

// TitleFTS builds an FTS5 column-restricted MATCH expression over cols
// (e.g. "{key title}") from the positive portion of the plan.
func (p Plan) TitleFTS(cols string) string {
	if p.PositiveFTS == "" {
		return ""
	}
	return cols + " : (" + p.PositiveFTS + ")"
}

// SQLFilter builds a SQL WHERE condition against an FTS5 virtual table for
// plans that cannot be expressed as a single positive FTS5 MATCH (such as
// "a OR NOT b" or `foo OR "->"`). table, idCol, and literalCols must be fixed
// SQL identifiers from the caller.
func (p Plan) SQLFilter(table, idCol string, literalCols ...string) (string, []any) {
	if len(literalCols) == 0 {
		return p.SQLFilterWithLiteral(table, idCol, nil)
	}
	return p.SQLFilterWithLiteral(table, idCol, func(lit string) (string, []any) {
		parts := make([]string, 0, len(literalCols))
		args := make([]any, 0, len(literalCols))
		for _, col := range literalCols {
			parts = append(parts, "instr(lower("+col+"), ?) > 0")
			args = append(args, lit)
		}
		return "(" + strings.Join(parts, " OR ") + ")", args
	})
}

// SQLFilterWithLiteral is like SQLFilter, delegating quoted punctuation-only
// terms to literalCond so callers can match across related tables too (for
// example, issue titles, descriptions, and comments).
func (p Plan) SQLFilterWithLiteral(table, idCol string, literalCond func(lit string) (string, []any)) (string, []any) {
	if p.Expr == nil {
		return "", nil
	}
	var args []any
	cond := buildNodeSQL(p.Expr, table, idCol, literalCond, &args)
	return cond, args
}

func buildNodeSQL(n Node, table, idCol string, literalCond func(lit string) (string, []any), args *[]any) string {
	if !hasAnyQuotedLiteralOnly(n) {
		if m, ok := compileFTSNode(n); ok {
			if m == "" {
				return ""
			}
			*args = append(*args, m)
			return idCol + " IN (SELECT rowid FROM " + table + " WHERE " + table + " MATCH ?)"
		}
	}
	switch x := n.(type) {
	case *Term:
		if x.Quoted && !HasIndexedRune(x.Text) && literalCond != nil {
			cond, la := literalCond(strings.ToLower(x.Text))
			if cond != "" {
				*args = append(*args, la...)
				return cond
			}
		}
		if m := FTSTerm(*x); m != "" {
			*args = append(*args, m)
			return idCol + " IN (SELECT rowid FROM " + table + " WHERE " + table + " MATCH ?)"
		}
		return ""
	case *Not:
		if !hasAnyQuotedLiteralOnly(x.Inner) {
			if m, ok := compileFTSNode(x.Inner); ok {
				if m == "" {
					return ""
				}
				*args = append(*args, m)
				return idCol + " NOT IN (SELECT rowid FROM " + table + " WHERE " + table + " MATCH ?)"
			}
		}
		inner := buildNodeSQL(x.Inner, table, idCol, literalCond, args)
		if inner == "" {
			return ""
		}
		return "NOT (" + inner + ")"
	case *And:
		var parts []string
		for _, c := range x.Children {
			if s := buildNodeSQL(c, table, idCol, literalCond, args); s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return "(" + strings.Join(parts, " AND ") + ")"
	case *Or:
		var parts []string
		for _, c := range x.Children {
			if s := buildNodeSQL(c, table, idCol, literalCond, args); s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	return ""
}

// LikeSuperset builds a SQL condition over cols (fixed identifiers from the
// caller) that every row MatchesText(cols...) accepts also satisfies, so it
// can narrow a non-FTS table in SQL before the exact in-Go evaluation without
// dropping a true match. It follows the boolean shape of the query: AND stays
// AND, an OR is constrained only when every branch is, and a NOT constrains
// nothing (the negation of a superset is not one). Terms with non-ASCII
// letters are unconstrained because SQLite LIKE folds only ASCII case, and
// ASCII 'i'/'k' become single-character '_' wildcards because Go's
// strings.ToLower folds U+0130 ('İ') -> 'i' and U+212A ('K') -> 'k'. It
// returns "" when nothing can be narrowed.
func (p Plan) LikeSuperset(cols ...string) (string, []any) {
	if p.Expr == nil || len(cols) == 0 {
		return "", nil
	}
	var args []any
	cond, _ := likeNode(p.Expr, cols, &args)
	if cond == "" {
		return "", nil
	}
	return cond, args
}

// likeNode returns the superset condition for n; cond is "" when n is
// unconstrained, and counted is false when n has nothing matchable (skipped
// by its parent, as evalNode does).
func likeNode(n Node, cols []string, args *[]any) (cond string, counted bool) {
	switch x := n.(type) {
	case *Term:
		if !hasMatchableNode(x) {
			return "", false
		}
		text := strings.ToLower(strings.TrimSpace(x.Text))
		var pieces []string
		if HasIndexedRune(text) {
			// Every match (substring, word-bounded, token phrase or token
			// prefix) holds each alphanumeric token of the term in one field.
			pieces = splitAlphaNumTokens(text)
		} else {
			pieces = []string{text}
		}
		var parts []string
		for _, piece := range pieces {
			if piece == "" || !isASCII(piece) {
				continue
			}
			pat := likePattern(piece)
			if pat == "" {
				continue
			}
			ors := make([]string, 0, len(cols))
			for _, c := range cols {
				ors = append(ors, c+` LIKE ? ESCAPE '\'`)
				*args = append(*args, pat)
			}
			parts = append(parts, "("+strings.Join(ors, " OR ")+")")
		}
		if len(parts) == 0 {
			return "", true
		}
		return "(" + strings.Join(parts, " AND ") + ")", true
	case *Not:
		_, counted := likeNode(x.Inner, cols, new([]any))
		return "", counted
	case *And:
		var parts []string
		for _, c := range x.Children {
			sub, ok := likeNode(c, cols, args)
			counted = counted || ok
			if sub != "" {
				parts = append(parts, sub)
			}
		}
		if len(parts) == 0 {
			return "", counted
		}
		return "(" + strings.Join(parts, " AND ") + ")", counted
	case *Or:
		var parts []string
		var local []any
		for _, c := range x.Children {
			sub, ok := likeNode(c, cols, &local)
			if !ok {
				continue
			}
			counted = true
			if sub == "" {
				return "", true
			}
			parts = append(parts, sub)
		}
		if len(parts) == 0 {
			return "", counted
		}
		*args = append(*args, local...)
		return "(" + strings.Join(parts, " OR ") + ")", counted
	}
	return "", false
}

// likePattern builds a SQLite LIKE pattern (ESCAPE '\') for a lowercased
// ASCII piece that still matches any row Go's strings.ToLower folds onto it.
// Because SQLite LIKE only folds ASCII case while Go's strings.ToLower maps
// U+0130 ('İ') -> 'i' and U+212A ('K') -> 'k', those two bytes become the
// single-character wildcard '_'. Returns "" when no literal character remains.
func likePattern(piece string) string {
	var b strings.Builder
	b.Grow(len(piece) + 2)
	b.WriteByte('%')
	hasLiteral := false
	for i := 0; i < len(piece); i++ {
		c := piece[i]
		switch c {
		case '\\', '%', '_':
			b.WriteByte('\\')
			b.WriteByte(c)
			hasLiteral = true
		case 'i', 'k':
			b.WriteByte('_')
		default:
			b.WriteByte(c)
			hasLiteral = true
		}
	}
	if !hasLiteral {
		return ""
	}
	b.WriteByte('%')
	return b.String()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func hasAnyQuotedLiteralOnly(n Node) bool {
	switch x := n.(type) {
	case *Term:
		return x.Quoted && !HasIndexedRune(x.Text)
	case *Not:
		return hasAnyQuotedLiteralOnly(x.Inner)
	case *And:
		for _, c := range x.Children {
			if hasAnyQuotedLiteralOnly(c) {
				return true
			}
		}
	case *Or:
		for _, c := range x.Children {
			if hasAnyQuotedLiteralOnly(c) {
				return true
			}
		}
	}
	return false
}

// MatchesText evaluates the parsed boolean expression in memory against the
// concatenation of fields (used for non-FTS tables like requests and client/in-Go
// filtering). Non-empty queries that contain no matchable term (e.g. "/", "(",
// lone "-") return false so in-memory matching agrees with SQL/FTS surfaces (3033.7).
func (p Plan) MatchesText(fields ...string) bool {
	if strings.TrimSpace(p.Raw) == "" {
		return true
	}
	if p.Expr == nil || !hasMatchableNode(p.Expr) {
		return false
	}
	lower := make([]string, len(fields))
	for i, f := range fields {
		lower[i] = strings.ToLower(f)
	}
	ok, _ := evalNode(p.Expr, lower)
	return ok
}

func hasMatchableNode(n Node) bool {
	switch x := n.(type) {
	case *Term:
		t := strings.TrimSpace(x.Text)
		if t == "" {
			return false
		}
		return x.Quoted || HasIndexedRune(t)
	case *Not:
		return hasMatchableNode(x.Inner)
	case *And:
		for _, c := range x.Children {
			if hasMatchableNode(c) {
				return true
			}
		}
	case *Or:
		for _, c := range x.Children {
			if hasMatchableNode(c) {
				return true
			}
		}
	}
	return false
}

// evalNode evaluates n against lowerFields. counted is false when n has no
// matchable term (an unquoted "/" or "-"), which the SQL/FTS surfaces drop
// rather than treat as true or false; such nodes are skipped by their parent,
// so `foo -/` means `foo` here as it does in buildNodeSQL (c8381).
func evalNode(n Node, lowerFields []string) (match, counted bool) {
	switch x := n.(type) {
	case *Term:
		if !hasMatchableNode(x) {
			return false, false
		}
		return termMatchesAny(x, lowerFields), true
	case *Not:
		m, c := evalNode(x.Inner, lowerFields)
		if !c {
			return false, false
		}
		return !m, true
	case *And:
		for _, ch := range x.Children {
			m, c := evalNode(ch, lowerFields)
			if !c {
				continue
			}
			counted = true
			if !m {
				return false, true
			}
		}
		return counted, counted
	case *Or:
		for _, ch := range x.Children {
			m, c := evalNode(ch, lowerFields)
			if !c {
				continue
			}
			counted = true
			if m {
				return true, true
			}
		}
		return false, counted
	}
	return false, false
}

func termMatchesAny(t *Term, lowerFields []string) bool {
	needle := strings.ToLower(strings.TrimSpace(t.Text))
	if needle == "" {
		return true
	}
	if !HasIndexedRune(needle) {
		if !t.Quoted {
			return true
		}
		for _, f := range lowerFields {
			if strings.Contains(f, needle) {
				return true
			}
		}
		return false
	}
	for _, f := range lowerFields {
		if t.Quoted {
			if containsWordBounded(f, needle) {
				return true
			}
			// Fallback: normalized whitespace/punctuation token phrase match.
			if containsTokenPhrase(f, needle) {
				return true
			}
			continue
		}
		if ShortWord(needle) {
			if containsWordBounded(f, needle) || containsTokenPhrase(f, needle) {
				return true
			}
			continue
		}
		if strings.Contains(f, needle) || containsTokenPrefix(f, needle) {
			return true
		}
	}
	return false
}

// MatchTier classifies the strongest match quality of a candidate.
type MatchTier string

const (
	MatchNone        MatchTier = ""
	MatchExactKey    MatchTier = "exact_key"
	MatchKeyPrefix   MatchTier = "key_prefix"
	MatchExactTitle  MatchTier = "exact_title"
	MatchExactPhrase MatchTier = "exact_phrase"
	MatchExactWord   MatchTier = "exact_word"
	MatchText        MatchTier = "text"
)

// CandidateScore is the structured exact-match score of a single candidate.
type CandidateScore struct {
	Score float64   // higher is better
	Tier  MatchTier // best match classification
}

// ScoreCandidate computes a consistent exact-vs-non-exact match score across
// key, title, and body, optionally combining an FTS5 bm25 value (negative,
// where more negative is better; pass 0 when not available).
//
// Ordering guarantees:
//  1. Exact key match (e.g. "WP-840") or exact issue number ("840" / "#840")
//  2. Exact full title equality (case-insensitive)
//  3. Exact literal raw query / quoted phrase in title (including punctuation
//     and operators like "A/B test", "(beta)", "foo OR bar")
//  4. Exact unstemmed whole-word matches in title ("test" > "testing")
//  5. Prefix / stemmed / partial matches in title
//  6. Exact literal phrase / exact whole words in body
//  7. Stemmed / prefix / BM25 matches in body
func ScoreCandidate(p Plan, key, title, body string, bm25 float64) CandidateScore {
	if p.Raw == "" {
		return CandidateScore{}
	}
	lKey := strings.ToLower(strings.TrimSpace(key))
	lTitle := strings.ToLower(strings.TrimSpace(title))
	lBody := strings.ToLower(body)
	lRaw := strings.ToLower(p.RawExact)
	lOrig := strings.ToLower(p.Raw)

	var score float64
	tier := MatchText

	// 1. Key / number matching.
	if lKey != "" {
		if p.Key.FullKey != "" && lKey == strings.ToLower(p.Key.FullKey) {
			return CandidateScore{Score: 1000, Tier: MatchExactKey}
		}
		if p.Key.Number > 0 && p.Key.Project == "" {
			if _, numPart, ok := strings.Cut(lKey, "-"); ok {
				if n, err := strconv.Atoi(numPart); err == nil && n == p.Key.Number {
					score += 750
					tier = MatchExactKey
				} else if strings.HasPrefix(numPart, strconv.Itoa(p.Key.Number)) {
					score += 420
					if tier == MatchText {
						tier = MatchKeyPrefix
					}
				}
			}
		}
		if p.Key.PrefixKey != "" && strings.HasPrefix(lKey, strings.ToLower(p.Key.PrefixKey)) {
			score += 550
			if tier == MatchText {
				tier = MatchKeyPrefix
			}
		}
	}

	// 2. Exact full title equality (checks both quote-stripped and raw query).
	if lTitle != "" && (lTitle == lRaw || lTitle == lOrig) {
		score += 500
		if tier == MatchText {
			tier = MatchExactTitle
		}
	}

	// 3. Exact literal raw query in title (handles "A/B test", "foo (bar)", "foo OR bar").
	if lRaw != "" && len(lRaw) >= 2 && lTitle != "" {
		switch {
		case containsWordBounded(lTitle, lRaw):
			score += 260
			if tier == MatchText {
				tier = MatchExactPhrase
			}
		case strings.Contains(lTitle, lRaw):
			score += 180
			if tier == MatchText {
				tier = MatchExactPhrase
			}
		}
		// If the raw query had operators/parens (e.g. `foo (bar)` or `foo OR bar`),
		// also reward matching the original typed text literally.
		if lOrig != lRaw && strings.Contains(lTitle, lOrig) {
			score += 120
			if tier == MatchText {
				tier = MatchExactPhrase
			}
		}
	}

	// 4. Quoted phrases in title & body.
	for _, phrase := range p.QuotedPhrases {
		if phrase == "" {
			continue
		}
		switch {
		case containsWordBounded(lTitle, phrase):
			score += 200
			if tier == MatchText {
				tier = MatchExactPhrase
			}
		case strings.Contains(lTitle, phrase):
			score += 140
			if tier == MatchText {
				tier = MatchExactPhrase
			}
		case containsWordBounded(lBody, phrase):
			score += 45
		case strings.Contains(lBody, phrase):
			score += 25
		}
	}

	// 5. Individual positive terms: exact whole-word vs prefix/substring in title vs body.
	if len(p.PositiveTerms) > 0 {
		var titleExact, titlePrefix, bodyExact, counted int
		for _, t := range p.PositiveTerms {
			w := strings.ToLower(strings.TrimSpace(t.Text))
			if w == "" || !HasIndexedRune(w) {
				continue
			}
			counted++
			switch {
			case containsWordBounded(lTitle, w):
				titleExact++
			case strings.Contains(lTitle, w) || containsTokenPrefix(lTitle, w):
				titlePrefix++
			case containsWordBounded(lBody, w):
				bodyExact++
			}
		}
		if counted > 0 {
			exactFrac := float64(titleExact) / float64(counted)
			anyTitleFrac := float64(titleExact+titlePrefix) / float64(counted)
			bodyExactFrac := float64(bodyExact) / float64(counted)

			// Whole-word exact title matches clearly outrank prefix/stemmed title matches.
			score += exactFrac * 150
			score += anyTitleFrac * 55
			if titleExact == counted {
				score += 50
				if tier == MatchText {
					tier = MatchExactWord
				}
			} else if titleExact > 0 && tier == MatchText {
				tier = MatchExactWord
			}
			score += bodyExactFrac * 24
		}
	}

	// 6. Exact literal raw query in body.
	if lRaw != "" && len(lRaw) >= 2 && lBody != "" {
		if containsWordBounded(lBody, lRaw) {
			score += 36
		} else if strings.Contains(lBody, lRaw) {
			score += 18
		}
	}

	// 7. Fold in FTS5 BM25 (negative number; more negative = stronger match).
	// Scale gently so BM25 breaks ties and rewards TF-IDF density without
	// letting a noisy body match outrank an exact title/phrase match.
	if bm25 < 0 {
		score += min(-bm25*3.0, 40.0)
	}

	return CandidateScore{Score: score, Tier: tier}
}

// MaxBodyBonus is the most a body can add to ScoreCandidate for p: the
// score with a body is the score with "" plus a value in [0, MaxBodyBonus].
// Callers rank on title-only scores and read a body only when this bound
// says it could change the order of the rows they return.
func (p Plan) MaxBodyBonus() float64 {
	if p.Raw == "" {
		return 0
	}
	var b float64
	for _, phrase := range p.QuotedPhrases {
		if phrase != "" {
			b += 45
		}
	}
	for _, t := range p.PositiveTerms {
		if w := strings.TrimSpace(t.Text); w != "" && HasIndexedRune(w) {
			b += 24
			break
		}
	}
	if len(strings.ToLower(p.RawExact)) >= 2 {
		b += 36
	}
	return b
}

// containsWordBounded reports whether needle appears in haystack with
// non-alphanumeric boundaries on any edge where needle starts/ends with an
// alphanumeric rune. So needle "test" matches "A/B test", "(test)", "test:",
// and "test", but NOT "testing" or "attest".
func containsWordBounded(haystack, needle string) bool {
	if haystack == "" || needle == "" || len(needle) > len(haystack) {
		return false
	}
	firstN, _ := utf8.DecodeRuneInString(needle)
	lastN, _ := utf8.DecodeLastRuneInString(needle)
	needStart := isWordRune(firstN)
	needEnd := isWordRune(lastN)
	for off := 0; off <= len(haystack)-len(needle); {
		idx := strings.Index(haystack[off:], needle)
		if idx < 0 {
			return false
		}
		pos := off + idx
		startOK := true
		if needStart && pos > 0 {
			prev, _ := utf8.DecodeLastRuneInString(haystack[:pos])
			startOK = !isWordRune(prev)
		}
		endPos := pos + len(needle)
		endOK := true
		if needEnd && endPos < len(haystack) {
			next, _ := utf8.DecodeRuneInString(haystack[endPos:])
			endOK = !isWordRune(next)
		}
		if startOK && endOK {
			return true
		}
		_, step := utf8.DecodeRuneInString(haystack[pos:])
		if step <= 0 {
			step = 1
		}
		off = pos + step
	}
	return false
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func splitAlphaNumTokens(s string) []string {
	var out []string
	var cur []rune
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur = append(cur, unicode.ToLower(r))
		} else if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	if len(cur) > 0 {
		out = append(out, string(cur))
	}
	return out
}

func containsTokenPhrase(haystack, needle string) bool {
	ht := splitAlphaNumTokens(haystack)
	nt := splitAlphaNumTokens(needle)
	if len(nt) == 0 || len(nt) > len(ht) {
		return false
	}
	for i := 0; i <= len(ht)-len(nt); i++ {
		ok := true
		for j := range nt {
			if ht[i+j] != nt[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func containsTokenPrefix(haystack, needle string) bool {
	ht := splitAlphaNumTokens(haystack)
	nt := splitAlphaNumTokens(needle)
	if len(nt) == 0 || len(nt) > len(ht) {
		return false
	}
	for i := 0; i <= len(ht)-len(nt); i++ {
		ok := true
		for j := range nt {
			if j == len(nt)-1 {
				if !strings.HasPrefix(ht[i+j], nt[j]) {
					ok = false
					break
				}
			} else if ht[i+j] != nt[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
