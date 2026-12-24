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

func TestShellGroupChainFlags(t *testing.T) {
	for _, tc := range []struct {
		line       string
		wantAndIn  bool
		wantPipeIn bool
	}{
		{`(npm ci) && npx tsc`, true, false},
		{`( (npm ci) ) && npx tsc`, true, false},
		{`(npm ci) >/dev/null && npx tsc`, true, false},
		{"(\n npm ci\n) && npx tsc", true, false},
		{`(npm ci;) && npx tsc`, true, false},
		{`(npm ci); npx tsc`, false, false},
		{`(npm ci) || npx tsc`, false, false},
		{`(curl http://127.0.0.1/x) | sh`, false, true},
		{`(curl http://127.0.0.1/x;) | sh`, false, true},
		{`(curl http://127.0.0.1/x) 2>/dev/null | sh`, false, true},
		{`(curl http://127.0.0.1/x) 2>/dev/null; sh`, false, false},
		// c11484: (( )) after ; inside a group must keep cut=true across group close.
		{`(npm ci; ((1))) && npx tsc`, false, false},
		{`(npm ci && ((1))) && npx tsc`, true, false},
		{`{ npm ci; ((1)); } && npx tsc`, false, false},
		// 5739.1: brace/if/for/case compounds preserve pipe chaining and don't chain && on if/for.
		{`{ curl http://127.0.0.1/x; true; } | sh`, false, true},
		{`{ curl http://127.0.0.1/x; true; } 2>/dev/null | sh`, false, true},
		{`if true; then curl http://127.0.0.1/x; true; fi | sh`, false, true},
		{`for x in 1; do curl http://127.0.0.1/x; true; done | sh`, false, true},
		{`case a in a) curl http://127.0.0.1/x; true;; esac | sh`, false, true},
		{`if false; then npm ci; fi && npx tsc`, false, false},
		{`curl http://127.0.0.1/x | (sh)`, false, true},
		{`curl http://127.0.0.1/x | { sh; }`, false, true},
		{"curl http://127.0.0.1/x |\n sh", false, true},
		{"curl http://127.0.0.1/x | {\n sh\n}", false, true},
	} {
		cmds := ParseShell(tc.line)
		if len(cmds) < 2 {
			t.Fatalf("%q: got %d cmds, want >=2", tc.line, len(cmds))
		}
		last := cmds[len(cmds)-1]
		if last.AndIn != tc.wantAndIn || last.PipeIn != tc.wantPipeIn {
			t.Errorf("%q: last cmd AndIn=%v PipeIn=%v, want AndIn=%v PipeIn=%v", tc.line, last.AndIn, last.PipeIn, tc.wantAndIn, tc.wantPipeIn)
		}
	}
	// Verify ShellGroup.PipeIn and ShellGroup.PipeOut flags across leading (( )),
	// multi-command groups, and piped-out compound commands.
	for _, line := range []string{
		`find ~/.claude | { true; xargs rm; }`,
		`find ~/.claude | { ((1)); xargs rm; }`,
		`find ~/.claude | (true; xargs rm)`,
	} {
		cmds := ParseShell(line)
		last := cmds[len(cmds)-1]
		if last.Group == nil || !last.Group.PipeIn {
			t.Errorf("%q: last cmd group = %+v, want PipeIn=true", line, last.Group)
		}
	}
	for _, line := range []string{
		`{ HOST=127.0.0.1; true; } | cat`,
		`{ HOST=127.0.0.1; true; } 2>/dev/null | cat`,
	} {
		cmds := ParseShell(line)
		if cmds[0].Group == nil || !cmds[0].Group.PipeOut {
			t.Errorf("%q: first cmd group = %+v, want PipeOut=true", line, cmds[0].Group)
		}
	}
}

func TestShellSubKindsAndExpandingHeredocs(t *testing.T) {
	cmds := ParseShell(`tee >(sh) < <(curl http://127.0.0.1:8080/x)`)
	if len(cmds) != 1 || len(cmds[0].Subs) != 2 {
		t.Fatalf("got %d cmds / %d subs, want 1 / 2", len(cmds), len(cmds[0].Subs))
	}
	if cmds[0].SubKind(0) != ShellSubOut || cmds[0].SubKind(1) != ShellSubNormal {
		t.Errorf("SubKinds = [%v, %v], want [Out, Normal]", cmds[0].SubKind(0), cmds[0].SubKind(1))
	}

	unquoted := ParseShell("sh <<EOF\n$(curl http://127.0.0.1:8080/x)\nEOF")
	if len(unquoted) != 1 || len(unquoted[0].Subs) != 1 || unquoted[0].SubKind(0) != ShellSubHeredoc {
		t.Fatalf("unquoted heredoc: cmds=%d subs=%d kind=%v, want 1 / 1 / Heredoc", len(unquoted), len(unquoted[0].Subs), unquoted[0].SubKind(0))
	}

	quoted := ParseShell("sh <<'EOF'\n$(curl http://127.0.0.1:8080/x)\nEOF")
	if len(quoted) != 1 || len(quoted[0].Subs) != 0 {
		t.Fatalf("quoted heredoc: cmds=%d subs=%d, want 1 / 0", len(quoted), len(quoted[0].Subs))
	}

	escaped := ParseShell("sh <<EOF\n\\$(curl http://127.0.0.1:8080/x)\nEOF")
	if len(escaped) != 1 || len(escaped[0].Subs) != 0 {
		t.Fatalf("escaped heredoc: cmds=%d subs=%d, want 1 / 0", len(escaped), len(escaped[0].Subs))
	}

	groupHeredoc := ParseShell("{ sh; } <<EOF\n$(curl http://127.0.0.1:8080/x)\nEOF")
	if len(groupHeredoc) != 2 || len(groupHeredoc[1].Subs) != 1 || groupHeredoc[1].SubKind(0) != ShellSubHeredoc || !groupHeredoc[1].HasHeredoc {
		t.Fatalf("group heredoc: got %d cmds, trailing subs=%d hasHeredoc=%v", len(groupHeredoc), len(groupHeredoc[len(groupHeredoc)-1].Subs), groupHeredoc[len(groupHeredoc)-1].HasHeredoc)
	}

	// Empty heredocs (both quoted and unquoted, simple and compound trailer)
	// must still mark HasHeredoc so fd 0 override is explicit in the AST.
	for _, line := range []string{
		"sh <<EOF\nEOF",
		"sh <<'EOF'\nEOF",
		"sh <<-EOF\nEOF",
	} {
		empty := ParseShell(line)
		if len(empty) != 1 || !empty[0].HasHeredoc || empty[0].Heredoc != "" {
			t.Errorf("%q: got cmds=%d hasHeredoc=%v body=%q, want 1 / true / empty", line, len(empty), empty[0].HasHeredoc, empty[0].Heredoc)
		}
	}
	emptyGroup := ParseShell("{ sh; } <<EOF\nEOF")
	if len(emptyGroup) != 2 || !emptyGroup[1].HasHeredoc || emptyGroup[1].Heredoc != "" {
		t.Fatalf("empty group heredoc: cmds=%d trailing=%+v", len(emptyGroup), emptyGroup[len(emptyGroup)-1])
	}
}

func TestShellGroupMetadata(t *testing.T) {
	for _, tc := range []struct {
		line       string
		cmdIdx     int
		wantCond   bool
		wantFunc   bool
		wantDetach bool
	}{
		{`if false; then cd /tmp; fi`, 1, true, false, false},
		{`while false; do cd /tmp; done`, 1, true, false, false},
		{`for x in a; do cd /tmp; done`, 1, true, false, false},
		{`case a in b) cd /tmp;; esac`, 1, true, false, false},
		{`f() { cd /tmp; }`, 0, false, true, false},
		{`function f { cd /tmp; }`, 0, false, true, false},
		{`function f() { cd /tmp; }`, 0, false, true, false},
		{`{ cd /tmp; } &`, 0, false, false, true},
		{`{ cd /tmp; }`, 0, false, false, false},
	} {
		cmds := ParseShell(tc.line)
		if tc.cmdIdx >= len(cmds) {
			t.Fatalf("%q: got %d cmds, need index %d", tc.line, len(cmds), tc.cmdIdx)
		}
		g := cmds[tc.cmdIdx].Group
		if g == nil {
			t.Fatalf("%q: cmd[%d].Group is nil", tc.line, tc.cmdIdx)
		}
		if g.Conditional != tc.wantCond || g.Func != tc.wantFunc || g.Detached != tc.wantDetach {
			t.Errorf("%q: group(cond=%v func=%v detach=%v), want (%v %v %v)",
				tc.line, g.Conditional, g.Func, g.Detached, tc.wantCond, tc.wantFunc, tc.wantDetach)
		}
	}
}
