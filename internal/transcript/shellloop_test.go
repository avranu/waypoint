package transcript

import (
	"slices"
	"strings"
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
		// Words bash reads a loop's keyword after (audit 4759.2).
		{"time while a; do b; done; c", []string{"a", "b"}},
		{"time -p -- until a; do b; done; c", []string{"a", "b"}},
		{"time for i in 1 2; do b; done; c", []string{"for", "b"}},
		{"time for ((i=0; i<3; i++)); do b; done; c", []string{"for", "b"}},
		{"! time while a; do b; done; c", []string{"a", "b"}},
		{"time ! while a; do b; done; c", []string{"a", "b"}},
		{"time { while a; do b; done; c; }; d", []string{"a", "b"}},
		{"time if a; then while b; do c; done; fi; d", []string{"b", "c"}},
		{"coproc while a; do b; done; c", []string{"a", "b"}},
		{"coproc { while a; do b; done; }; c", []string{"a", "b"}},
		{"function f { while a; do b; done; }; f", []string{"a", "b"}},
		{"function f while a; do b; done; f", []string{"a", "b"}},
		{"f() { while a; do b; done; }; f", []string{"a", "b"}},
		{"x=$(time while a; do b; done; c); d", []string{"a", "b"}},
		{"x=${ time { while a; do b; done; }; c; }; d", []string{"a", "b"}},
		{"echo time while; time grep while f; sleep 1", nil},
	} {
		got := looped(ParseShell(c.line))
		slices.Sort(got)
		slices.Sort(c.want)
		if !slices.Equal(got, c.want) {
			t.Errorf("%q: in a loop %q, want %q", c.line, got, c.want)
		}
	}
}

// InCond marks commands inside if/elif/else and case conditionals, and OrIn
// marks commands preceded by ||.
func TestParseShellInCondAndOrIn(t *testing.T) {
	for _, tc := range []struct {
		line     string
		wantCond []string
		wantOr   []string
	}{
		{
			line:     "a; if true; then cd /tmp; else cd /tmp/a/b; fi && scp x web1:",
			wantCond: []string{"true", "cd", "cd"},
		},
		{
			line:     "case x in a) cd ~/.local ;; b) cd /tmp ;; esac; rm x",
			wantCond: []string{"case", "cd", "b", "cd"},
		},
		{
			line:   "a || b && c; d || e",
			wantOr: []string{"b", "e"},
		},
		{
			line:   "(false) || cd /tmp; echo ok",
			wantOr: []string{"cd"},
		},
		{
			line:     "cd /tmp; false && { true; cd /tmp/a/b/c; }; scp ../etc/hosts web1:/tmp/",
			wantCond: []string{"true", "cd"},
		},
		{
			line:     "cd /tmp; true || { true; cd /tmp/a/b/c; }; echo ok",
			wantCond: []string{"true", "cd"},
			wantOr:   []string{"true"},
		},
		{
			line:     "cd ~/.local; f() { cd /tmp/y; }; rm -f ../.claude/settings.json",
			wantCond: []string{"cd"},
		},
		{
			line:     "function f { cd /tmp/y; }; rm x",
			wantCond: []string{"cd"},
		},
		{
			line:     "{ true; cd /tmp; }; echo ok",
			wantCond: nil,
		},
	} {
		var gotCond, gotOr []string
		for _, c := range ParseShell(tc.line) {
			if len(c.Words) == 0 {
				continue
			}
			if c.InCond {
				gotCond = append(gotCond, c.Words[0])
			}
			if c.OrIn {
				gotOr = append(gotOr, c.Words[0])
			}
		}
		if !slices.Equal(gotCond, tc.wantCond) {
			t.Errorf("%q: InCond = %q, want %q", tc.line, gotCond, tc.wantCond)
		}
		if !slices.Equal(gotOr, tc.wantOr) {
			t.Errorf("%q: OrIn = %q, want %q", tc.line, gotOr, tc.wantOr)
		}
	}
}

// StripParsed reads past every option of a wrapper that takes a value, in
// each spelling (audit 4759.1), to the program it runs.
func TestStripParsedWrapperOptions(t *testing.T) {
	for wrapper, flags := range wrapperValueFlags {
		for flag := range flags {
			words := []string{wrapper, flag, "5"}
			for range wrapperArgs[wrapper] {
				words = append(words, "60")
			}
			if got := StripParsed(append(words, "prog", "-x")); !slices.Equal(got, []string{"prog", "-x"}) {
				t.Errorf("%q: read as %q", words, got)
			}
			// An assignment is no option, whatever letter it ends in (audit 4782.1).
			words[1], words[2] = "X="+flag[len(flag)-1:], "prog"
			if wrapperArgs[wrapper] == 0 {
				if got := StripParsed(words); !slices.Equal(got, []string{"prog"}) {
					t.Errorf("%q: read as %q", words, got)
				}
			}
		}
	}
	for _, c := range []struct{ line, want string }{
		{"timeout --kill-after=5 --signal=KILL 60 prog a", "prog a"},
		{"timeout --foreground -vk 5 60 prog a", "prog a"},
		{"timeout -k5 -- 60 prog a", "prog a"},
		{"nice -n5 prog a", "prog a"},
		{"nice -5 prog a", "prog a"},
		{"stdbuf -oL -e 0 prog a", "prog a"},
		{"sudo -nu root -- X=1 prog a", "prog a"},
		{"sudo -nuroot prog a", "prog a"},
		{"env -iu HOME X=1 prog a", "prog a"},
		{"env LC_ALL=C prog -x", "prog -x"},
		{"env -u HOME LC_ALL=C X=a prog a", "prog a"},
		{"sudo X=u -u root prog a", "prog a"},
		{"/usr/bin/time -vo out prog a", "prog a"},
		{"exec -a name prog a", "prog a"},
		{"exec -cla name prog a", "prog a"},
		{"command -p prog a", "prog a"},
		{"command -- prog a", "prog a"},
		{"setsid -w prog a", "prog a"},
		{"/usr/bin/nohup -- prog a", "prog a"},
		{"command -v prog", "-v prog"},
		{"command -pV prog", "-pV prog"},
		{"exec -a", ""},
		{"timeout --signal", ""},
	} {
		if got := StripParsed(strings.Fields(c.line)); !slices.Equal(got, strings.Fields(c.want)) {
			t.Errorf("%q: read as %q, want %q", c.line, got, c.want)
		}
	}
}
