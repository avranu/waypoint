package wql

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		in    string
		terms []Term
		text  []string
		order []Order
	}{
		{in: "", terms: nil},
		{in: "login bug", text: []string{"login", "bug"}},
		{in: `"login page" crash`, text: []string{"login page", "crash"}},
		{
			in:    "assignee:me is:open",
			terms: []Term{{Key: "assignee", Op: "=", Values: []string{"me"}}, {Key: "is", Op: "=", Values: []string{"open"}}},
		},
		{
			in:    "type:bug,task -label:wontfix",
			terms: []Term{{Key: "type", Op: "=", Values: []string{"bug", "task"}}, {Key: "label", Op: "=", Values: []string{"wontfix"}, Negate: true}},
		},
		{
			in:    `status:"In Review" priority:>=high`,
			terms: []Term{{Key: "status", Op: "=", Values: []string{"In Review"}}, {Key: "priority", Op: ">=", Values: []string{"high"}}},
		},
		{
			in:    `Status:"a, b" due:<7d`,
			terms: []Term{{Key: "status", Op: "=", Values: []string{"a, b"}}, {Key: "due", Op: "<", Values: []string{"7d"}}},
		},
		{in: "order:-updated,priority", order: []Order{{Field: "updated", Desc: true}, {Field: "priority"}}},
		{in: "http://example.com", text: []string{"http://example.com"}},
		{in: "-foo", text: []string{"-foo"}},
		{in: `"unterminated phrase`, text: []string{"unterminated phrase"}},
		{in: "WAY-12", text: []string{"WAY-12"}},
	}
	for _, c := range cases {
		q, err := Parse(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if !reflect.DeepEqual(q.Terms, c.terms) {
			t.Errorf("%q terms = %#v, want %#v", c.in, q.Terms, c.terms)
		}
		if !reflect.DeepEqual(q.Text, c.text) {
			t.Errorf("%q text = %#v, want %#v", c.in, q.Text, c.text)
		}
		if !reflect.DeepEqual(q.Order, c.order) {
			t.Errorf("%q order = %#v, want %#v", c.in, q.Order, c.order)
		}
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := Parse("status:"); err == nil {
		t.Fatal("expected error for empty value")
	}
}

func TestQuoteRoundTrip(t *testing.T) {
	for _, v := range []string{"simple", "In Review", `with "quotes"`, "a,b", ""} {
		q, err := Parse("status:" + Quote(v))
		if v == "" {
			if err == nil {
				t.Errorf("empty value should not parse")
			}
			continue
		}
		if err != nil || len(q.Terms) != 1 || q.Terms[0].Values[0] != v {
			t.Errorf("round trip %q: %#v %v", v, q.Terms, err)
		}
	}
}

func TestQuotedLists(t *testing.T) {
	q, err := Parse(`status:"In Review",Done repo:"me/app","org/lib" label:a,"b c" -assignee:"x y"`)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"In Review", "Done"}, {"me/app", "org/lib"}, {"a", "b c"}, {"x y"}}
	if len(q.Terms) != len(want) || len(q.Text) != 0 {
		t.Fatalf("terms %+v text %v", q.Terms, q.Text)
	}
	for n, w := range want {
		if strings.Join(q.Terms[n].Values, "|") != strings.Join(w, "|") {
			t.Errorf("term %d values = %q, want %q", n, q.Terms[n].Values, w)
		}
	}
	if !q.Terms[3].Negate {
		t.Error("negation lost")
	}
	if _, err := Parse(`status:""`); err == nil {
		t.Error("empty quoted value accepted")
	}
}

func TestUnknownOperators(t *testing.T) {
	for _, in := range []string{"priority:<>high", "points:=>3", "due:!<today", "points:>>2"} {
		if _, err := Parse(in); err == nil {
			t.Errorf("%s parsed without an error", in)
		}
	}
	for _, in := range []string{"priority:>=high", "points:<3", "status:!=Done", "points:=3"} {
		if _, err := Parse(in); err != nil {
			t.Errorf("%s: %v", in, err)
		}
	}
}

func TestManualOrder(t *testing.T) {
	for q, want := range map[string]bool{
		"": true, "label:x": true, "order:rank": true, "ORDER:Rank": true,
		"order:-rank": false, "sort:priority": false, "order:rank,priority": false,
	} {
		p, err := Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.ManualOrder(); got != want {
			t.Errorf("%q: ManualOrder() = %v, want %v", q, got, want)
		}
	}
}

func TestBooleanExpressions(t *testing.T) {
	q, err := Parse(`is:open (label:bug OR priority:>=high) ("A/B test" OR signup) -mobile`)
	if err != nil {
		t.Fatal(err)
	}
	root, ok := q.Expr.(*AndExpr)
	if !ok || len(root.Children) != 4 {
		t.Fatalf("expected 4-way AndExpr, got %#v", q.Expr)
	}
	if _, ok := root.Children[1].(*OrExpr); !ok {
		t.Errorf("expected OrExpr for filter group, got %#v", root.Children[1])
	}
	textOr, ok := root.Children[2].(*OrExpr)
	if !ok || len(textOr.Children) != 2 {
		t.Fatalf("expected 2-way OrExpr for text group, got %#v", root.Children[2])
	}
	ab, ok := textOr.Children[0].(*TextExpr)
	if !ok || ab.Text != "A/B test" || !ab.Quoted {
		t.Errorf("expected quoted A/B test, got %#v", textOr.Children[0])
	}
	if _, ok := root.Children[3].(*NotExpr); !ok {
		t.Errorf("expected NotExpr for -mobile, got %#v", root.Children[3])
	}
	if !q.Has("is") || !q.Has("label") || !q.Has("priority") {
		t.Errorf("flat Terms missing keys: %+v", q.Terms)
	}

	// c8390: an empty group or empty quote drops out of the OR chain instead
	// of ending it, so the rest is not ANDed on.
	for _, in := range []string{`foo OR () OR bar`, `foo OR "" OR bar`, `(foo () bar) OR baz`} {
		eq, err := Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if or, ok := eq.Expr.(*OrExpr); !ok || len(or.Children) != 2 {
			t.Errorf("Parse(%q).Expr = %#v, want a 2-way OrExpr", in, eq.Expr)
		}
	}

	// Lowercase "or" / "and" / "not" stay plain text words, not operators.
	q2, err := Parse(`search and filter not working`)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(q2.Text, " "); got != "search and filter not working" {
		t.Errorf("lowercase words altered: %q", got)
	}

	// Unbalanced parens and dangling operators never error while typing and keep parsed terms.
	for _, tc := range []struct {
		in       string
		wantText []string
	}{
		{`(login OR`, []string{"login"}},
		{`login AND`, []string{"login"}},
		{`NOT`, []string{"NOT"}},
		{`((foo`, []string{"foo"}},
		{`foo))`, []string{"foo"}},
		{`-(a OR b`, []string{"-a", "-b"}},
	} {
		parsed, err := Parse(tc.in)
		if err != nil {
			t.Errorf("forgiving parse failed on %q: %v", tc.in, err)
			continue
		}
		if parsed.Expr == nil || !slices.Equal(parsed.Text, tc.wantText) {
			t.Errorf("forgiving parse(%q) expr=%v text=%v, want non-nil expr and text=%v", tc.in, parsed.Expr, parsed.Text, tc.wantText)
		}
	}
}

// c8594: Removing negated filter terms or filter groups must also remove their
// negation so RawText never attaches `-` or `NOT` to a following text word.
func TestRawTextDropsNegatedFilterGroups(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{`-(type:bug) login`, `login`},
		{`NOT type:bug login`, `login`},
		{`NOT (type:bug OR type:epic) login`, `login`},
		{`-(type:bug) OR login`, `login`},
		{`-(type:bug) -mobile`, `-mobile`},
		{`-(type:bug) "A/B test"`, `"A/B test"`},
		{`-(login OR type:bug)`, `-login`},
		{`-(login OR signup) type:bug`, `-(login OR signup)`},
		{`type:bug AND (login OR signup) -mobile`, `(login OR signup) -mobile`},
		{`-(type:bug)`, ``},
		{`NOT type:bug`, ``},
		{`"a\\b \"c\"" type:bug`, `"a\\b \"c\""`},
	} {
		q, err := Parse(tc.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.in, err)
		}
		if q.RawText != tc.want {
			t.Errorf("c8594: Parse(%q).RawText = %q, want %q", tc.in, q.RawText, tc.want)
		}
	}
}
