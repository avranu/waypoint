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
