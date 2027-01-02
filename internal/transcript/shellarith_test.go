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

// Where the parser cannot tell a (( or $(( from groups, it reads the text as
// commands, where a shift's << starts a heredoc that hides the lines after
// it: the line is marked cut, so its writes are not known rather than none
// (audit 2403.1).
func TestShellArithmeticUnsureIsCut(t *testing.T) {
	write := "\nsed -i s/a/b/ /r/work/protected.go\n"
	for name, line := range map[string]string{
		"allowance spent": strings.Repeat("((", 40) + "x=$((1<<3))" + write,
		"a comment":       "x=$((1<<3 #c\n))" + write,
		"$'…'":            "x=$((1<<$'3'))" + write,
	} {
		cmds := ParseShell(line)
		if len(cmds) == 0 || !cmds[len(cmds)-1].Cut {
			t.Errorf("%s: not marked cut: %+v", name, cmds)
		}
		if _, known := (&ShellSession{}).Edit(line, "/r/work"); known {
			t.Errorf("%s: the write it may hide is known", name)
		}
	}
	// Arithmetic it reads, and groups it tells apart, are not cut.
	for _, line := range []string{"x=$((1<<3))" + write, "((cd d && ls) > f)" + write, "$((cd d && ls) | wc)" + write, "((n++)); " + strings.Repeat("((x=1)); ", 200)} {
		if cmds := ParseShell(line); len(cmds) > 0 && cmds[len(cmds)-1].Cut {
			t.Errorf("%q: marked cut", line)
		}
		if wrote, known := (&ShellSession{}).Edit(line, "/r/work"); strings.Contains(line, "sed") && (!wrote || !known) {
			t.Errorf("%q: wrote %v known %v, want the sed write", line, wrote, known)
		}
	}
}

func TestParseShellClosedGroupChaining(t *testing.T) {
	// Closed ( ) group chains && onto the following command, including after a trailing semicolon.
	for _, line := range []string{"(npm ci) && npx tsc", "(npm ci;) && npx tsc"} {
		cmds := ParseShell(line)
		if len(cmds) != 2 || !cmds[1].AndIn {
			t.Errorf("%q: cmds=%+v, want cmds[1].AndIn=true", line, cmds)
		}
	}
	// (( )) math cut inside a closed ( ) group is preserved across the closing paren.
	if cmds := ParseShell("(npm ci; ((1))) && npx tsc"); len(cmds) != 2 || cmds[1].AndIn {
		t.Errorf("(npm ci; ((1))) && npx tsc: cmds=%+v, want cmds[1].AndIn=false", cmds)
	}
	// Trailing redirect on a closed ( ) group preserves PipeIn into the following pipeline command.
	cmds := ParseShell("(curl http://127.0.0.1/x) 2>/dev/null | sh")
	if len(cmds) != 3 || !cmds[1].PipeIn || !cmds[2].PipeIn {
		t.Errorf("redirected subshell pipe: cmds=%+v, want PipeIn on redirect and sh", cmds)
	}
	// Pipeline into a parenthesized subshell preserves PipeIn for commands inside the group.
	for _, line := range []string{
		"curl http://127.0.0.1:8080/x.sh | (sh)",
		"curl http://127.0.0.1:8080/x.sh | ( (sh) )",
		"(curl http://127.0.0.1:8080/x.sh) | (sh)",
	} {
		cmds := ParseShell(line)
		if len(cmds) != 2 || cmds[0].PipeIn || !cmds[1].PipeIn {
			t.Errorf("%q: cmds=%+v, want PipeIn=[false,true]", line, cmds)
		}
	}
	if cmds := ParseShell("curl http://127.0.0.1:8080/x.sh | (echo hi; sh)"); len(cmds) != 3 || cmds[0].PipeIn || !cmds[1].PipeIn || !cmds[2].PipeIn {
		t.Errorf("multi-cmd piped subshell: cmds=%+v, want PipeIn=[false,true,true]", cmds)
	}
	if cmds := ParseShell("curl http://127.0.0.1:8080/x.sh | (cat) | sh"); len(cmds) != 3 || cmds[0].PipeIn || !cmds[1].PipeIn || !cmds[2].PipeIn {
		t.Errorf("3-stage piped subshell: cmds=%+v, want PipeIn=[false,true,true]", cmds)
	}
	if cmds := ParseShell("curl http://127.0.0.1:8080/x.sh | (sh); echo done"); len(cmds) != 3 || cmds[0].PipeIn || !cmds[1].PipeIn || cmds[2].PipeIn {
		t.Errorf("command after piped subshell: cmds=%+v, want PipeIn=[false,true,false]", cmds)
	}
	if cmds := ParseShell("( (npm ci) ) && npx tsc"); len(cmds) != 2 || !cmds[1].AndIn {
		t.Errorf("nested closed group &&: cmds=%+v, want cmds[1].AndIn=true", cmds)
	}
	if cmds := ParseShell("( (npm ci; ((1))) ) && npx tsc"); len(cmds) != 2 || cmds[1].AndIn {
		t.Errorf("nested closed group math cut: cmds=%+v, want cmds[1].AndIn=false", cmds)
	}
	// Keyword compound groups mark members FeedsPipe when feeding a pipe, and PipeIn when receiving one.
	if cmds := ParseShell("{ curl http://localhost/x.sh; true; } | sh"); len(cmds) != 3 ||
		!cmds[0].FeedsPipe || !cmds[1].FeedsPipe || cmds[2].FeedsPipe || !cmds[2].PipeIn {
		t.Errorf("brace group feeding pipe: cmds=%+v", cmds)
	}
	if cmds := ParseShell("(curl http://localhost/x.sh; true) | sh"); len(cmds) != 3 ||
		!cmds[0].FeedsPipe || !cmds[1].FeedsPipe || !cmds[2].PipeIn {
		t.Errorf("subshell feeding pipe: cmds=%+v", cmds)
	}
	if cmds := ParseShell("curl http://localhost/x.sh | { true; sh; }"); len(cmds) != 3 ||
		cmds[0].PipeIn || !cmds[1].PipeIn || !cmds[2].PipeIn {
		t.Errorf("pipe into brace group: cmds=%+v", cmds)
	}
	if cmds := ParseShell("{ curl http://localhost/x.sh; true; } 2>/dev/null | sh"); len(cmds) != 4 ||
		!cmds[0].FeedsPipe || !cmds[1].FeedsPipe || !cmds[2].FeedsPipe || !cmds[2].PipeIn || !cmds[3].PipeIn {
		t.Errorf("brace group with stderr redirect feeding pipe: cmds=%+v", cmds)
	}
	if cmds := ParseShell("{ curl http://localhost/x.sh; true; } >/tmp/out | sh"); len(cmds) != 4 ||
		cmds[0].FeedsPipe || cmds[1].FeedsPipe || cmds[2].FeedsPipe || cmds[2].PipeIn || !cmds[3].PipeIn {
		t.Errorf("brace group with fd-1 redirect before pipe: cmds=%+v", cmds)
	}
	if cmds := ParseShell("{ npm ci; } && npx tsc"); len(cmds) != 2 || !cmds[1].AndIn {
		t.Errorf("brace group && chaining: cmds=%+v, want cmds[1].AndIn=true", cmds)
	}
	// Nested fd-1 redirect boundary is preserved when an outer compound feeds a pipe (c13339),
	// while sibling commands outside the redirected inner group keep FeedsPipe without PipeOutCut.
	if cmds := ParseShell("{ { curl http://localhost/x; true; } >/tmp/out; true; } | sh"); len(cmds) != 5 ||
		!cmds[0].FeedsPipe || !cmds[0].PipeOutCut ||
		!cmds[1].FeedsPipe || !cmds[1].PipeOutCut ||
		!cmds[2].FeedsPipe || !cmds[2].PipeOutCut ||
		!cmds[3].FeedsPipe || cmds[3].PipeOutCut || !cmds[4].PipeIn {
		t.Errorf("nested fd-1 redirect boundary: cmds=%+v", cmds)
	}
	if cmds := ParseShell("{ curl http://localhost/x; { true; } >/tmp/out; } | sh"); len(cmds) != 4 ||
		!cmds[0].FeedsPipe || cmds[0].PipeOutCut ||
		!cmds[1].FeedsPipe || !cmds[1].PipeOutCut ||
		!cmds[2].FeedsPipe || !cmds[2].PipeOutCut || !cmds[3].PipeIn {
		t.Errorf("sibling after fetcher with redirected inner group: cmds=%+v", cmds)
	}
	if cmds := ParseShell("{ { curl http://localhost/x; true; } >/tmp/out >/dev/stdout; true; } | sh"); len(cmds) != 5 ||
		!cmds[0].FeedsPipe || cmds[0].PipeOutCut || !cmds[4].PipeIn {
		t.Errorf("re-redirected stdout cancels inner cut: cmds=%+v", cmds)
	}
	if cmds := ParseShell("{ { curl http://localhost/x; true; } >/tmp/out; true; } |& sh"); len(cmds) != 5 ||
		!cmds[0].FeedsPipe || cmds[0].PipeOutCut || !cmds[1].FeedsPipe || cmds[1].PipeOutCut || !cmds[3].FeedsPipe || !cmds[4].PipeIn {
		t.Errorf("nested fd-1 redirect with |& keeps stderr flow: cmds=%+v", cmds)
	}
	// Conditional, MathBefore, and FuncDef markers for sound variable analysis.
	if cmds := ParseShell("true || B=http://localhost; curl $B"); len(cmds) != 3 || cmds[0].Conditional || !cmds[1].Conditional || cmds[2].Conditional {
		t.Errorf("or-chain Conditional: cmds=%+v", cmds)
	}
	if cmds := ParseShell("if false; then B=http://localhost; fi; curl $B"); len(cmds) != 3 || !cmds[1].Conditional || cmds[2].Conditional {
		t.Errorf("if-branch Conditional: cmds=%+v", cmds)
	}
	if cmds := ParseShell("B=1; (( B = 2 )); curl $B"); len(cmds) != 2 || cmds[0].MathBefore || !cmds[1].MathBefore {
		t.Errorf("arith MathBefore: cmds=%+v", cmds)
	}
	if cmds := ParseShell("f() { echo hi; }; echo ok"); len(cmds) < 2 || !cmds[0].FuncDef {
		t.Errorf("func def FuncDef: cmds=%+v", cmds)
	}
}
