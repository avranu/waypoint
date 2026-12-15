package transcript

import (
	"slices"
	"testing"
)

// InLoop marks the commands a loop runs, and none beside it.
func TestParseShellInLoop(t *testing.T) {
	var looped func(cmds []*ShellCmd) []string
	looped = func(cmds []*ShellCmd) (names []string) {
		for _, c := range cmds {
			for _, sub := range c.Subs {
				names = append(names, looped(sub)...)
			}
			if c.InLoop && len(c.Words) > 0 {
				names = append(names, c.Words[0])
			}
		}
		return names
	}
	for _, c := range []struct {
		line string
		want []string
	}{
		{"a; while b; do c; done; d", []string{"b", "c"}},
		{"until b\ndo\nc\ndone\nd", []string{"b", "c"}},
		{"for i in 1 2; do c | d; done | e; f", []string{"for", "c", "d"}},
		{"for ((i=0; i<3; i++)); do c; done && d", []string{"for", "c"}},
		{"while a; do for i in x; do b; done; c; done; d", []string{"a", "for", "b", "c"}},
		{"while a; do (b; c); done; d", []string{"a", "b", "c"}},
		{"(while a; do b; done); c", []string{"a", "b"}},
		{"while a; do x=$(b); done; y=$(c)", []string{"b", "a", "x=$(…)"}},
		{"x=$(while a; do b; done; c); d", []string{"a", "b"}},
		{"if a; then b; fi; echo while; echo for do; 'while' c", nil},
		{"cat <<E\nwhile a; do b; done\nE\nc", nil},
		{"done; a; while b; do c; done", []string{"b", "c"}},
	} {
		got := looped(ParseShell(c.line))
		slices.Sort(got)
		slices.Sort(c.want)
		if !slices.Equal(got, c.want) {
			t.Errorf("%q: in a loop %q, want %q", c.line, got, c.want)
		}
	}
}
