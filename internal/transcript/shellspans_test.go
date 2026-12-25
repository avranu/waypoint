package transcript

import "testing"

func TestParseShellWordAndHeredocSpans(t *testing.T) {
	in := `if curl '-u' "admin:pw" $(echo hi) https://example.com; then cat <<'EOF'
secret line
EOF
fi`
	cmds := ParseShell(in)
	if len(cmds) != 2 {
		t.Fatalf("got %d cmds, want 2", len(cmds))
	}
	c0 := cmds[0]
	if len(c0.Words) != 5 || len(c0.WordSpans) != 5 {
		t.Fatalf("cmd0 words=%v spans=%v", c0.Words, c0.WordSpans)
	}
	wantRaw := []string{"curl", `'-u'`, `"admin:pw"`, `$(echo hi)`, "https://example.com"}
	for i, want := range wantRaw {
		got := in[c0.WordSpans[i][0]:c0.WordSpans[i][1]]
		if got != want {
			t.Errorf("word[%d] span = %q, want %q", i, got, want)
		}
	}
	if len(c0.Subs) != 1 || len(c0.Subs[0]) != 1 {
		t.Fatalf("unexpected subs: %+v", c0.Subs)
	}
	sub := c0.Subs[0][0]
	if len(sub.WordSpans) != 2 || in[sub.WordSpans[0][0]:sub.WordSpans[0][1]] != "echo" || in[sub.WordSpans[1][0]:sub.WordSpans[1][1]] != "hi" {
		t.Errorf("sub spans = %v", sub.WordSpans)
	}

	c1 := cmds[1]
	if len(c1.HeredocSpans) != 1 {
		t.Fatalf("cmd1 heredoc spans = %v, want 1", c1.HeredocSpans)
	}
	if got := in[c1.HeredocSpans[0][0]:c1.HeredocSpans[0][1]]; got != "secret line\n" {
		t.Errorf("heredoc span = %q, want %q", got, "secret line\n")
	}

	hsIn := `curl -d @- <<< '{"password":"secret"}'`
	hsCmds := ParseShell(hsIn)
	if len(hsCmds) != 1 || len(hsCmds[0].HereStrings) != 1 || len(hsCmds[0].HereStringSpans) != 1 {
		t.Fatalf("herestring cmds = %+v", hsCmds)
	}
	if hsCmds[0].HereStrings[0] != `{"password":"secret"}` {
		t.Errorf("herestring = %q", hsCmds[0].HereStrings[0])
	}
	if got := hsIn[hsCmds[0].HereStringSpans[0][0]:hsCmds[0].HereStringSpans[0][1]]; got != `'{"password":"secret"}'` {
		t.Errorf("herestring span = %q", got)
	}
}

func TestParseShellSubSpans(t *testing.T) {
	in := `echo "lit \$(…) $(curl -u a:b h) ` + "`echo x`" + ` $((1 + $(id)))" <<< "$(echo hs)"`
	cmds := ParseShell(in)
	if len(cmds) != 1 {
		t.Fatalf("got %d cmds, want 1", len(cmds))
	}
	c := cmds[0]
	if len(c.SubSpans) != 4 {
		t.Fatalf("SubSpans = %+v, want 4", c.SubSpans)
	}
	wantSubs := []string{"$(curl -u a:b h)", "`echo x`", "$((1 + $(id)))", "$(echo hs)"}
	for i, want := range wantSubs {
		sp := c.SubSpans[i]
		if got := in[sp.Start:sp.End]; got != want {
			t.Errorf("SubSpans[%d] raw = %q, want %q", i, got, want)
		}
		word := c.Words[1]
		if i == 3 {
			word = c.HereStrings[0]
		}
		if sp.WordOff+len(ShellSubPlaceholder) > len(word) || word[sp.WordOff:sp.WordOff+len(ShellSubPlaceholder)] != ShellSubPlaceholder {
			t.Errorf("SubSpans[%d] WordOff=%d does not point to placeholder in %q", i, sp.WordOff, word)
		}
	}
	// Escaped literal "\$(…)" at WordOff 4 must not be recorded in SubSpans.
	if c.SubSpans[0].WordOff <= len("lit $(…)") {
		t.Errorf("SubSpans[0].WordOff = %d collided with literal placeholder", c.SubSpans[0].WordOff)
	}
}
