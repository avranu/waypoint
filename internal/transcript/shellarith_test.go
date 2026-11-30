package transcript

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// shellRead lists the commands of a line, those of its substitutions
// included, and the files its redirects write.
func shellRead(cmds []*ShellCmd) (names, redirs []string) {
	for _, c := range cmds {
		for _, sub := range c.Subs {
			n, r := shellRead(sub)
			names, redirs = append(names, n...), append(redirs, r...)
		}
		if len(c.Words) > 0 {
			names = append(names, c.Words[0])
		}
		redirs = append(redirs, c.Redirs...)
	}
	return names, redirs
}

// In arithmetic << shifts and > compares: no heredoc starts there to swallow
// the lines after it, and no file is written (review c7745).
func TestParseShellArithmetic(t *testing.T) {
	for _, c := range []struct {
		line          string
		names, redirs []string
	}{
		{"x=$((1<<3))\nrm a\n3", []string{"x=$(…)", "rm", "3"}, nil},
		{"echo \"$((1<<3))\"\nrm a", []string{"echo", "rm"}, nil},
		{"echo \"${x:-$((1<<3))}\"\nrm a", []string{"echo", "rm"}, nil},
		{"echo $((a>b)) $(( (a) >> 2 ))", []string{"echo"}, nil},
		{"((i<<=1))\nrm a", []string{"rm"}, nil},
		{"if ((a>b)); then rm a; fi", []string{"rm"}, nil},
		{"for ((i=0; i<9; i++)); do rm a; done", []string{"for", "rm"}, nil},
		{"((n++)) && rm a > f", []string{"rm"}, []string{"f"}},
		// Substitutions in arithmetic run.
		{"echo $(( $(rm a) + `ls` + $((1<<$(id))) ))", []string{"rm", "ls", "id", "echo"}, nil},
		{"echo $(( '$(rm a)' ))", []string{"rm", "echo"}, nil},
		{"(( x = $(rm a) ))", []string{"rm"}, nil},
		// A ) apart from the other: groups, whose commands and redirects run.
		{"echo $((cd d; ls) > f)", []string{"cd", "ls", "echo"}, []string{"f"}},
		{"((cd d && rm a) > f)", []string{"cd", "rm"}, []string{"f"}},
		{"((ls) )\nrm a", []string{"ls", "rm"}, nil},
	} {
		names, redirs := shellRead(ParseShell(c.line))
		if !slices.Equal(names, c.names) || !slices.Equal(redirs, c.redirs) {
			t.Errorf("%q: commands %q writing %q, want %q writing %q", c.line, names, redirs, c.names, c.redirs)
		}
	}
	cmds := ParseShell("((n++)) && rm a; ((n)) | cat")
	if len(cmds) != 2 || !cmds[0].AndIn || !cmds[1].PipeIn {
		t.Errorf("&& and | after (( )) are lost: %+v", cmds)
	}
	// The command after is && joined to the one before only when every step
	// between them is.
	for line, joined := range map[string]bool{
		"a && ((n++)); b":          false,
		"a; ((n)) && b":            false,
		"a && ((n++)) && b":        true,
		"a; ((n)); c && b":         true,
		"a && ((n)) && ((m)) && b": true,
	} {
		cmds := ParseShell(line)
		if last := cmds[len(cmds)-1]; last.AndIn != joined {
			t.Errorf("%q: b joined by && is %v, want %v", line, last.AndIn, joined)
		}
	}
}

func TestShellEditArithmeticWritesNothing(t *testing.T) {
	for _, cmd := range []string{"echo $((a>b))", "if ((a > b.go)); then echo; fi", "x=$((1<<3))"} {
		if wrote, known := (&ShellSession{}).Edit(cmd, "/r"); wrote || !known {
			t.Errorf("%q: wrote %v known %v, want false true", cmd, wrote, known)
		}
	}
	if wrote, _ := (&ShellSession{}).Edit("x=$((1<<3))\necho y > a.go\n3", "/r"); !wrote {
		t.Error("the write after a shift is not seen")
	}
}

// Lines of many (( or of deeply nested arithmetic are read in bounded time.
func TestParseShellArithmeticBounded(t *testing.T) {
	for name, line := range map[string]string{
		"unclosed":     strings.Repeat("((", shellMaxCommand/2),
		"unclosed $((": strings.Repeat("$((", shellMaxCommand/3),
		"nested":       strings.Repeat("$((", 20000) + strings.Repeat("))", 20000),
	} {
		start := time.Now()
		ParseShell("echo " + line)
		ParseShell(line)
		if d := time.Since(start); d > shellSlow {
			t.Errorf("%s: %v", name, d)
		}
	}
	if cmds := ParseShell("echo " + strings.Repeat("$((", 50) + strings.Repeat("))", 50)); !cmds[len(cmds)-1].Cut {
		t.Error("arithmetic nested past the depth read is not marked cut")
	}
}
