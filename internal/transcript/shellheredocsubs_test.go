package transcript

import (
	"strings"
	"testing"
	"time"
)

// The shell runs the substitutions in a heredoc's text unless its delimiter
// is quoted, whatever descriptor it is on; quotes there are characters.
func TestParseShellHeredocSubstitutions(t *testing.T) {
	for cmd, want := range map[string]string{
		"cat <<EOF\nit's $(ssh a) here\nEOF":            "ssh",
		"cat <<-EOF\n\t`ssh a`\n\tEOF":                  "ssh",
		"cat 3<<EOF\n\"$(ssh a)\nEOF":                   "ssh",
		"cat <<EOF\n${X:-$(ssh a)}\nEOF":                "ssh",
		"cat <<A <<B\n$(one)\nA\n$(two)\nB":             "one two",
		"cat <<'EOF'\n$(ssh a)\nEOF":                    "",
		"cat <<\\EOF\n$(ssh a)\nEOF":                    "",
		"cat <<EOF\n\\$(ssh a) \\`ssh a\\`\nEOF":        "",
		"cat <<EOF\nplain $HOME text\nEOF\nssh a":       "",
		"{ cat; } <<EOF\n$(ssh a)\nEOF":                 "ssh",
		"(cat) <<EOF\n$(ssh a)\nEOF":                    "ssh",
		"while read x; do :; done <<EOF\n$(ssh a)\nEOF": "ssh",
		"<<EOF\n$(ssh a)\nEOF":                          "ssh",
		"{ cat; } <<A <<B\n$(one)\nA\n$(two)\nB":        "one two",
	} {
		var got []string
		for _, cmd := range ParseShell(cmd) {
			for _, sub := range cmd.Subs {
				for _, c := range sub {
					got = append(got, c.Words[0])
				}
			}
		}
		if g := strings.Join(got, " "); g != want {
			t.Errorf("%q: substitutions %q, want %q", cmd, g, want)
		}
	}
	for name, cmd := range map[string]string{
		"many":   "cat <<E\n" + strings.Repeat("$(a) `b` ", 40000) + "\nE\n",
		"open":   "cat <<E\n" + strings.Repeat("$(", 100000) + "\nE\n",
		"nested": strings.Repeat("cat <<E\n$(", 3000) + "a" + strings.Repeat(")\nE\n", 3000),
	} {
		start := time.Now()
		ParseShell(cmd)
		if d := time.Since(start); d > shellSlow {
			t.Errorf("%s: %v", name, d)
		}
	}
}

// c12456: orphaned heredoc owners (bare <<EOF or compound-command redirects)
// must preserve the Group, InLoop, and InCond active where the redirect
// appeared, even when if/fi/done/) change parser state before the newline.
func TestParseShellOrphanedHeredocContext(t *testing.T) {
	cases := []struct {
		name      string
		cmd       string
		wantGroup bool
		wantLoop  bool
		wantCond  bool
	}{
		{
			name:     "bare heredoc closed by fi before newline",
			cmd:      "if true; then <<EOF; fi\n$(echo hi)\nEOF",
			wantCond: true,
		},
		{
			name:     "bare heredoc closed by done before newline",
			cmd:      "while true; do <<EOF; done\n$(echo hi)\nEOF",
			wantLoop: true,
		},
		{
			name:      "bare heredoc closed by subshell before newline",
			cmd:       "(<<EOF)\n$(echo hi)\nEOF",
			wantGroup: true,
		},
		{
			name:     "bare heredoc followed by if before newline stays unconditional",
			cmd:      "<<EOF; if true; then\n$(echo hi)\nEOF\nfi",
			wantCond: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmds := ParseShell(tc.cmd)
			var owner *ShellCmd
			for _, c := range cmds {
				if len(c.Subs) > 0 {
					owner = c
					break
				}
			}
			if owner == nil {
				t.Fatalf("no command with heredoc substitution in %q", tc.cmd)
			}
			if (owner.Group != nil) != tc.wantGroup || owner.InLoop != tc.wantLoop || owner.InCond != tc.wantCond {
				t.Errorf("owner = (group=%v loop=%v cond=%v), want (group=%v loop=%v cond=%v)",
					owner.Group != nil, owner.InLoop, owner.InCond, tc.wantGroup, tc.wantLoop, tc.wantCond)
			}
			sub := owner.Subs[0][0]
			if sub.InLoop != tc.wantLoop || sub.InCond != tc.wantCond {
				t.Errorf("heredoc sub = (loop=%v cond=%v), want (loop=%v cond=%v)",
					sub.InLoop, sub.InCond, tc.wantLoop, tc.wantCond)
			}
		})
	}
}
