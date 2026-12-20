package kernel

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExcerpt(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    string
		n    int
		want string
	}{
		{"collapses whitespace", "a \n\t b", 10, "a b"},
		{"shorter than n", "abc", 10, "abc"},
		{"equal to n", "abc", 3, "abc"},
		{"cut with an ellipsis", "abcdef", 4, "abc…"},
		{"cuts on a rune", "héllo wörld", 6, "héllo…"},
		{"zero", "abc", 0, ""},
		{"negative", "abc", -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Excerpt(tc.s, tc.n)
			if got != tc.want {
				t.Fatalf("Excerpt(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
			}
			if tc.n > 0 && utf8.RuneCountInString(got) > tc.n {
				t.Fatalf("%q is longer than %d runes", got, tc.n)
			}
		})
	}
	if got := Excerpt(strings.Repeat("x", 50), 6); utf8.RuneCountInString(got) != 6 {
		t.Fatalf("%q", got)
	}
}

func TestMarkdownFence(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"plain", "```"},
		{"one ` two `` here", "```"},
		{"```\nbreak out\n```", "````"},
		{"a ````` run", "``````"},
		{"ends with ``````", "```````"},
	} {
		if got := MarkdownFence(tc.in); got != tc.want {
			t.Errorf("MarkdownFence(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLastJSONObject(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
	}{
		{"none", "no answer here", ""},
		{"one", `{"a":1}`, `{"a":1}`},
		{"prose around", `Here: {"a":1} done.`, `{"a":1}`},
		// The shape of audit 5216's answer: the object, then fenced repeats with prose between.
		{"repeated", "{\"findings\":[],\"summary\":\"s\"} ```json { \"summary\": \"s\", \"findings\": [] } ``` Blocked: the hook denies `finish`. ```json { \"summary\": \"last\", \"findings\": [] } ```", `{ "summary": "last", "findings": [] }`},
		{"nested is not picked", `{"a":{"b":2}} tail`, `{"a":{"b":2}}`},
		{"braces that are no JSON", `func f() { return } {"a":1}`, `{"a":1}`},
		{"brace in a string", `{"a":"}{"}`, `{"a":"}{"}`},
		{"cut short", `{"a":1} {"b":`, `{"a":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(LastJSONObject(tc.text)); got != tc.want {
				t.Errorf("LastJSONObject = %q, want %q", got, tc.want)
			}
		})
	}
	// Asked for keys, a later object without them is passed over (the shape
	// WP-2566 reports of audit 5114: the findings, then a summary alone).
	split := "{\"findings\":[{\"title\":\"t\"}]} ```json { \"summary\": \"s\" } ```"
	if got := string(LastJSONObject(split, "findings")); got != `{"findings":[{"title":"t"}]}` {
		t.Errorf("with a key: %q", got)
	}
	if got := LastJSONObject(split, "findings", "summary"); got != nil {
		t.Errorf("no object has both keys, got %q", got)
	}
	if got := JSONObjects(split); len(got) != 2 {
		t.Errorf("JSONObjects = %q, want 2", got)
	}
}
