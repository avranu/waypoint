package transcript

import (
	"strings"
	"testing"
)

func TestParseShellWordAndHeredocSpans(t *testing.T) {
	in := `if curl '-u' "admin:pw" $(echo hi) https://example.com; then cat <<'EOF'
secret line
EOF
fi`
	cmds, payloads := ParseShellPayloads(in)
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

	if len(payloads) != 1 || in[payloads[0].Start:payloads[0].End] != "secret line\n" {
		t.Errorf("heredoc payloads = %+v", payloads)
	}

	hsIn := `curl -d @- <<< '{"password":"secret"}'`
	_, hs := ParseShellPayloads(hsIn)
	if len(hs) != 1 || hs[0].Word != `{"password":"secret"}` || hsIn[hs[0].Start:hs[0].End] != `'{"password":"secret"}'` {
		t.Errorf("herestring payloads = %+v", hs)
	}

	// A redirect after a compound command's closer stands on no command.
	for _, in := range []string{
		"while read u; do :; done <<EOF\nsecret\nEOF",
		"{ cat; } <<EOF\nsecret\nEOF",
		"(cat) <<< secret",
		"if true; then cat; fi <<EOF\nsecret\nEOF",
	} {
		_, got := ParseShellPayloads(in)
		if len(got) != 1 || strings.TrimSpace(in[got[0].Start:got[0].End]) != "secret" {
			t.Errorf("ParseShellPayloads(%q) = %+v", in, got)
		}
	}
}

func TestParseShellSubSpans(t *testing.T) {
	in := `echo "lit \$(…) $(curl -u a:b h) ` + "`echo x`" + ` $((1 + $(id)))" <<< "$(echo hs)"`
	cmds, hs := ParseShellPayloads(in)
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
			word = hs[0].Word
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
