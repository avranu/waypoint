package transcript

import (
	"bytes"
	"math/rand"
	"os/exec"
	"strings"
	"testing"
)

// $'…' reads as bash reads it: each case, fixed and generated, is decoded by
// bash itself and by ParseShell, and the bytes must agree (c7321, c7396).
func TestAnsiQuoteMatchesBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	cases := []string{
		`\x72m`, `\162\155`, `\U00000072m`, `\x2fetc\x2fx`, `\xg`, `\q`, `é`, `\cA`, `\ca`, `\c?`, `\c?x`, `\c[`, `\c\\`, `\c\x`,
		`a\0b`, `a\x00b\x41`, `\1012`, `\777`, `\8`, `\x414`, `é`, `\uD800`, `\uDFFF`, `\U110000`, `\U00200000`, `\U7FFFFFFF`,
		`\UFFFFFFFF`, `\x`, `\u`, `\U`, `\C`, `\'\x41`, `\e[0m`, `\E`, `\?`, `\"`, `\a\b\f\n\r\t\v`,
	}
	// No lone backslash, and no \c before a backslash: either would escape
	// the quote that closes the case.
	pieces := []string{`\x`, `\u`, `\U`, `\c`, `\'`, `\0`, `\\`, `\n`, `0`, `7`, `8`, `1`, `f`, `F`, `a`, `G`, `?`, `é`, `/`, ` `, `"`}
	r := rand.New(rand.NewSource(1))
	for range 400 {
		var b strings.Builder
		prev := ""
		for n := 1 + r.Intn(8); n > 0; n-- {
			p := pieces[r.Intn(len(pieces))]
			if prev == `\c` && p[0] == '\\' {
				p = "a"
			}
			b.WriteString(p)
			prev = p
		}
		b.WriteString("z") // so no backslash escapes the closing quote
		cases = append(cases, b.String())
	}
	var script strings.Builder
	for _, c := range cases {
		script.WriteString("printf '%s\\0' $'" + c + "'\n")
	}
	cmd := exec.Command(bash, "--norc", "--noprofile")
	cmd.Stdin = strings.NewReader(script.String())
	cmd.Env = []string{"LC_ALL=C.UTF-8", "PATH=/usr/bin:/bin"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash: %v: %s", err, stderr.String())
	}
	got := bytes.Split(out, []byte{0})
	if len(got) != len(cases)+1 {
		t.Fatalf("bash gave %d values for %d cases", len(got)-1, len(cases))
	}
	if string(got[20]) != "é" {
		t.Skipf("bash's locale is not UTF-8 here: \\u00e9 is %q", got[20])
	}
	for i, c := range cases {
		cmds := ParseShell("echo $'" + c + "'")
		if len(cmds) != 1 || len(cmds[0].Words) != 2 {
			t.Errorf("$'%s': parsed %+v", c, cmds)
			continue
		}
		if w := cmds[0].Words[1]; w != string(got[i]) {
			t.Errorf("$'%s' = %q, bash %q", c, w, got[i])
		}
	}
}
