// Package wql parses Waypoint's issue query language.
//
// A query is a boolean expression of space-separated terms (ANDed by default),
// with optional OR, AND, NOT, `-` negation, parentheses, and quoted phrases:
//
//	assignee:me is:open (priority:>=high OR label:urgent) "A/B test" -label:wontfix order:-updated
//
// Terms are `key:value`, optionally prefixed with `-` to negate, with an
// optional comparison after the colon (`>`, `<`, `>=`, `<=`, `!=`). A value
// may list alternatives separated by commas (`type:bug,task`) and may be
// quoted (`status:"In Review"`). Anything that is not a key:value term is free
// text, matched against keys, titles, descriptions and comments.
//
// This package only parses; the meaning of each key lives with the code that
// turns a Query into SQL.
package wql

import (
	"fmt"
	"strings"
	"unicode"
)

// Term is one key:value filter.
type Term struct {
	Key    string   // lower-cased key
	Op     string   // "=", "!=", ">", ">=", "<", "<="
	Values []string // alternatives, ORed together
	Negate bool
}

// Order is one sort key; Desc reverses it.
type Order struct {
	Field string
	Desc  bool
}

// Expr is a node in the parsed boolean query tree.
type Expr interface {
	wqlExpr()
}

// AndExpr matches when all Children match.
type AndExpr struct {
	Children []Expr
}

// OrExpr matches when any Child matches.
type OrExpr struct {
	Children []Expr
}

// NotExpr matches when Inner does not match.
type NotExpr struct {
	Inner Expr
}

// TermExpr wraps one key:value filter term.
type TermExpr struct {
	Term Term
}

// TextExpr is a free-text word or quoted phrase.
type TextExpr struct {
	Text   string
	Quoted bool
}

func (*AndExpr) wqlExpr()  {}
func (*OrExpr) wqlExpr()   {}
func (*NotExpr) wqlExpr()  {}
func (*TermExpr) wqlExpr() {}
func (*TextExpr) wqlExpr() {}

// Query is a parsed query.
type Query struct {
	Terms   []Term
	Text    []string // flat list of free text words and quoted phrases
	Order   []Order
	Expr    Expr   // full boolean AST; nil when empty
	RawText string // free-text portion preserving quotes/parens/operators
}

// Empty reports whether the query has no filters and no text.
func (q Query) Empty() bool { return q.Expr == nil && len(q.Terms) == 0 && len(q.Text) == 0 }

// ManualOrder reports whether the query lists issues in manual rank: no
// order: term, or order:rank alone.
func (q Query) ManualOrder() bool {
	return len(q.Order) == 0 || (len(q.Order) == 1 && q.Order[0].Field == "rank" && !q.Order[0].Desc)
}

// Has reports whether the query contains a term with key.
func (q Query) Has(key string) bool {
	for _, t := range q.Terms {
		if t.Key == key {
			return true
		}
	}
	return false
}

// Error is a parse error at a byte offset.
type Error struct {
	Pos int
	Msg string
}

func (e *Error) Error() string { return fmt.Sprintf("query: %s at position %d", e.Msg, e.Pos+1) }

// Parse parses s. It is forgiving for interactive typing: unterminated quotes,
// unbalanced parentheses, and dangling boolean operators degrade cleanly
// rather than failing, while malformed key:value operators still return an Error.
func Parse(s string) (Query, error) {
	var q Query
	toks, err := tokenize(s)
	if err != nil {
		return q, err
	}
	// First validate all key:value terms and pull out order:/sort: tokens.
	var exprToks []token
	for _, tk := range toks {
		if tk.kind == tokTerm {
			key := strings.ToLower(tk.key)
			if key == "order" || key == "sort" {
				for _, v := range splitValues(tk.value) {
					o := Order{Field: strings.ToLower(v)}
					if strings.HasPrefix(o.Field, "-") {
						o.Desc, o.Field = true, o.Field[1:]
					} else if strings.HasPrefix(o.Field, "+") {
						o.Field = o.Field[1:]
					}
					if o.Field != "" {
						q.Order = append(q.Order, o)
					}
				}
				continue
			}
			op, rest := splitOp(tk.op)
			if rest != "" {
				return q, &Error{Pos: tk.pos, Msg: fmt.Sprintf("%q isn't an operator; use >, <, >=, <= or !=", tk.op)}
			}
			vals := tk.values
			if len(vals) == 0 {
				return q, &Error{Pos: tk.pos, Msg: fmt.Sprintf("%q needs a value", key)}
			}
			tk.parsed = Term{Key: key, Op: op, Values: vals, Negate: tk.negate}
			q.Terms = append(q.Terms, tk.parsed)
			exprToks = append(exprToks, tk)
			continue
		}
		exprToks = append(exprToks, tk)
	}
	pr := exprParser{toks: exprToks}
	expr := pr.parseOr()
	for pr.pos < len(pr.toks) {
		if pr.toks[pr.pos].kind == tokRParen {
			pr.pos++
			continue
		}
		more := pr.parseOr()
		if more != nil {
			expr = combineAnd(expr, more)
		} else {
			pr.pos++
		}
	}
	q.Expr = simplifyExpr(expr)
	collectFlatText(q.Expr, false, &q.Text)
	// Build RawText from the parsed text projection so filter-only subtrees
	// (including any NOT/- wrapping them) drop structurally and can never
	// attach their negation to a following text word (c8594).
	q.RawText = buildRawText(q.Expr)
	return q, nil
}

var rawQuoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func buildRawText(e Expr) string {
	return formatTextExpr(projectTextExpr(e), false)
}

func projectTextExpr(e Expr) Expr {
	switch x := e.(type) {
	case nil, *TermExpr:
		return nil
	case *TextExpr:
		if x.Text == "" {
			return nil
		}
		return x
	case *NotExpr:
		inner := projectTextExpr(x.Inner)
		if inner == nil {
			return nil
		}
		return &NotExpr{Inner: inner}
	case *AndExpr:
		var kids []Expr
		for _, c := range x.Children {
			if p := projectTextExpr(c); p != nil {
				kids = append(kids, p)
			}
		}
		switch len(kids) {
		case 0:
			return nil
		case 1:
			return kids[0]
		default:
			return &AndExpr{Children: kids}
		}
	case *OrExpr:
		var kids []Expr
		for _, c := range x.Children {
			if p := projectTextExpr(c); p != nil {
				kids = append(kids, p)
			}
		}
		switch len(kids) {
		case 0:
			return nil
		case 1:
			return kids[0]
		default:
			return &OrExpr{Children: kids}
		}
	}
	return nil
}

func formatTextExpr(e Expr, parenCompound bool) string {
	switch x := e.(type) {
	case nil:
		return ""
	case *TextExpr:
		if x.Quoted {
			return `"` + rawQuoteEscaper.Replace(x.Text) + `"`
		}
		return x.Text
	case *NotExpr:
		if inner, ok := x.Inner.(*TextExpr); ok && (inner.Quoted || !strings.HasPrefix(inner.Text, "-")) {
			return "-" + formatTextExpr(inner, false)
		}
		if _, ok := x.Inner.(*NotExpr); ok {
			return "NOT " + formatTextExpr(x.Inner, false)
		}
		return "-(" + formatTextExpr(x.Inner, false) + ")"
	case *AndExpr:
		parts := make([]string, 0, len(x.Children))
		for _, c := range x.Children {
			_, isOr := c.(*OrExpr)
			parts = append(parts, formatTextExpr(c, isOr))
		}
		s := strings.Join(parts, " ")
		if parenCompound {
			return "(" + s + ")"
		}
		return s
	case *OrExpr:
		parts := make([]string, 0, len(x.Children))
		for _, c := range x.Children {
			_, isAnd := c.(*AndExpr)
			parts = append(parts, formatTextExpr(c, isAnd))
		}
		s := strings.Join(parts, " OR ")
		if parenCompound {
			return "(" + s + ")"
		}
		return s
	}
	return ""
}

func collectFlatText(e Expr, negated bool, out *[]string) {
	switch x := e.(type) {
	case nil:
	case *TextExpr:
		if x.Text == "" {
			return
		}
		if negated {
			*out = append(*out, "-"+x.Text)
		} else {
			*out = append(*out, x.Text)
		}
	case *NotExpr:
		collectFlatText(x.Inner, !negated, out)
	case *AndExpr:
		for _, c := range x.Children {
			collectFlatText(c, negated, out)
		}
	case *OrExpr:
		for _, c := range x.Children {
			collectFlatText(c, negated, out)
		}
	}
}

func splitOp(v string) (string, string) {
	for _, op := range []string{">=", "<=", "!=", ">", "<", "="} {
		if strings.HasPrefix(v, op) {
			return op, v[len(op):]
		}
	}
	return "=", v
}

func splitValues(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type tokKind int

const (
	tokWord tokKind = iota
	tokQuoted
	tokTerm
	tokLParen
	tokRParen
	tokAnd
	tokOr
	tokNot
	tokMinus
)

type token struct {
	kind   tokKind
	pos    int
	raw    string
	key    string
	value  string
	negate bool
	quoted bool
	op     string
	values []string
	parsed Term
}

func isKeyRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func tokenize(s string) ([]token, error) {
	var out []token
	rs := []rune(s)
	i := 0
	for i < len(rs) {
		for i < len(rs) && unicode.IsSpace(rs[i]) {
			i++
		}
		if i >= len(rs) {
			break
		}
		start := i
		if rs[i] == '(' {
			out = append(out, token{kind: tokLParen, pos: start, raw: "("})
			i++
			continue
		}
		if rs[i] == ')' {
			out = append(out, token{kind: tokRParen, pos: start, raw: ")"})
			i++
			continue
		}
		negate := false
		if rs[i] == '-' && i+1 < len(rs) && !unicode.IsSpace(rs[i+1]) && rs[i+1] != '-' {
			if rs[i+1] == '(' {
				out = append(out, token{kind: tokMinus, pos: start, raw: "-"})
				i++
				continue
			}
			negate = true
			i++
		}
		if rs[i] == '"' {
			v, n := readQuoted(rs, i)
			raw := string(rs[start:n])
			i = n
			if negate {
				out = append(out, token{kind: tokMinus, pos: start, raw: "-"})
				raw = string(rs[start+1 : n])
			}
			out = append(out, token{kind: tokQuoted, pos: start, raw: raw, value: v, quoted: true})
			continue
		}
		j := i
		for j < len(rs) && isKeyRune(rs[j]) {
			j++
		}
		if j < len(rs) && j > i && rs[j] == ':' && (j+1 >= len(rs) || rs[j+1] != '/') {
			tk := token{kind: tokTerm, pos: start, key: string(rs[i:j]), negate: negate}
			j++
			k := j
			for k < len(rs) && strings.ContainsRune("<>=!", rs[k]) {
				k++
			}
			op := string(rs[j:k])
			for {
				if k < len(rs) && rs[k] == '"' {
					v, n := readQuoted(rs, k)
					tk.quoted = true
					if v != "" {
						tk.values = append(tk.values, v)
					}
					k = n
				} else if k < len(rs) && rs[k] == '(' {
					// Read balanced parenthesized value (e.g. text:(a OR b)) so spaces
					// inside parens stay part of the value and outer OR/AND stays intact.
					m := k + 1
					depth := 1
					for m < len(rs) && depth > 0 {
						if rs[m] == '"' {
							_, m = readQuoted(rs, m)
							continue
						}
						switch rs[m] {
						case '(':
							depth++
						case ')':
							depth--
						}
						m++
					}
					if v := strings.TrimSpace(string(rs[k:m])); v != "" {
						tk.values = append(tk.values, v)
					}
					k = m
				} else {
					m := k
					parenDepth := 0
					for m < len(rs) && !unicode.IsSpace(rs[m]) && rs[m] != ',' {
						if rs[m] == '(' {
							parenDepth++
						} else if rs[m] == ')' {
							if parenDepth == 0 {
								break
							}
							parenDepth--
						}
						m++
					}
					if v := strings.TrimSpace(string(rs[k:m])); v != "" {
						tk.values = append(tk.values, v)
					}
					k = m
				}
				if k < len(rs) && rs[k] == ',' {
					k++
					continue
				}
				break
			}
			tk.op, tk.value = op, op+strings.Join(tk.values, ",")
			tk.raw = string(rs[start:k])
			i = k
			out = append(out, tk)
			continue
		}
		// Read a free word, keeping balanced internal parens like "ListPages(ctx)"
		// while stopping before a closing ")" of an outer group.
		parenDepth := 0
		for j < len(rs) && !unicode.IsSpace(rs[j]) {
			if rs[j] == '"' {
				break
			}
			if rs[j] == '(' {
				parenDepth++
			} else if rs[j] == ')' {
				if parenDepth == 0 {
					break
				}
				parenDepth--
			}
			j++
		}
		w := string(rs[i:j])
		if negate {
			out = append(out, token{kind: tokMinus, pos: start, raw: "-"})
			out = append(out, token{kind: tokWord, pos: i, raw: w, value: w})
		} else {
			switch w {
			case "AND":
				out = append(out, token{kind: tokAnd, pos: start, raw: w, value: w})
			case "OR":
				out = append(out, token{kind: tokOr, pos: start, raw: w, value: w})
			case "NOT":
				out = append(out, token{kind: tokNot, pos: start, raw: w, value: w})
			default:
				out = append(out, token{kind: tokWord, pos: start, raw: w, value: w})
			}
		}
		i = j
	}
	return out, nil
}

type exprParser struct {
	toks []token
	pos  int
}

func (p *exprParser) peek() (token, bool) {
	if p.pos >= len(p.toks) {
		return token{}, false
	}
	return p.toks[p.pos], true
}

func (p *exprParser) parseOr() Expr {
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
			// An empty operand such as "()" or `""`: drop it and keep the OR
			// chain, so "a OR () OR b" stays "a OR b".
			continue
		}
		if right == nil {
			if left == nil {
				left = &TextExpr{Text: tk.value}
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

func (p *exprParser) parseAnd() Expr {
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
			// An empty operand such as "()" or `""`: drop it and keep the AND chain.
			continue
		}
		if right == nil {
			if explicitAnd && left == nil {
				left = &TextExpr{Text: tk.value}
			}
			break
		}
		left = combineAnd(left, right)
	}
	return left
}

func (p *exprParser) parseNot() Expr {
	tk, ok := p.peek()
	if !ok {
		return nil
	}
	if tk.kind == tokNot || tk.kind == tokMinus {
		p.pos++
		inner := p.parseNot()
		if inner == nil {
			if tk.kind == tokNot {
				return &TextExpr{Text: tk.value}
			}
			return nil
		}
		return &NotExpr{Inner: inner}
	}
	return p.parsePrimary()
}

func (p *exprParser) parsePrimary() Expr {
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
	case tokTerm:
		p.pos++
		return &TermExpr{Term: tk.parsed}
	case tokQuoted:
		p.pos++
		if tk.value == "" {
			return nil
		}
		return &TextExpr{Text: tk.value, Quoted: true}
	case tokWord:
		p.pos++
		if tk.value == "" {
			return nil
		}
		return &TextExpr{Text: tk.value}
	default:
		return nil
	}
}

func combineAnd(a, b Expr) Expr {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	var kids []Expr
	if aa, ok := a.(*AndExpr); ok {
		kids = append(kids, aa.Children...)
	} else {
		kids = append(kids, a)
	}
	if bb, ok := b.(*AndExpr); ok {
		kids = append(kids, bb.Children...)
	} else {
		kids = append(kids, b)
	}
	return &AndExpr{Children: kids}
}

func combineOr(a, b Expr) Expr {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	var kids []Expr
	if aa, ok := a.(*OrExpr); ok {
		kids = append(kids, aa.Children...)
	} else {
		kids = append(kids, a)
	}
	if bb, ok := b.(*OrExpr); ok {
		kids = append(kids, bb.Children...)
	} else {
		kids = append(kids, b)
	}
	return &OrExpr{Children: kids}
}

func simplifyExpr(e Expr) Expr {
	switch x := e.(type) {
	case nil:
		return nil
	case *NotExpr:
		in := simplifyExpr(x.Inner)
		if in == nil {
			return nil
		}
		if nn, ok := in.(*NotExpr); ok {
			return nn.Inner
		}
		return &NotExpr{Inner: in}
	case *AndExpr:
		var kids []Expr
		for _, c := range x.Children {
			if sc := simplifyExpr(c); sc != nil {
				kids = append(kids, sc)
			}
		}
		if len(kids) == 0 {
			return nil
		}
		if len(kids) == 1 {
			return kids[0]
		}
		return &AndExpr{Children: kids}
	case *OrExpr:
		var kids []Expr
		for _, c := range x.Children {
			if sc := simplifyExpr(c); sc != nil {
				kids = append(kids, sc)
			}
		}
		if len(kids) == 0 {
			return nil
		}
		if len(kids) == 1 {
			return kids[0]
		}
		return &OrExpr{Children: kids}
	}
	return e
}

// readQuoted reads a "..." string starting at rs[i] == '"'. Backslash escapes
// the next rune. Returns the unquoted value and the index after the closing quote.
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

// Quote renders v so that Parse reads it back as one value.
func Quote(v string) string {
	if v == "" || strings.ContainsAny(v, " \t\",:()") {
		return `"` + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `"`, `\"`) + `"`
	}
	return v
}
