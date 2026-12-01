package transcript

import (
	"slices"
	"testing"
)

// The parser keeps redirections apart, so a quoted word that looks like one
// is an argument and stays (c7466); chrt's priority is not the program (c7465).
func TestReadShellKeepsQuotedAngleWords(t *testing.T) {
	for cmd, want := range map[string][]string{
		`perl -pi -e '<STDIN>' a.go`:  {"perl", "-pi", "-e", "<STDIN>", "a.go"},
		`gofmt -w "<gen>.go" > out`:   {"gofmt", "-w", "<gen>.go"},
		`chrt -f 10 gofmt -w a.go`:    {"gofmt", "-w", "a.go"},
		`2>err gofmt -w '>' a.go <in`: {"gofmt", "-w", ">", "a.go"},
	} {
		got, _ := ReadShell(cmd, "/repo", map[string]string{}, &ShellScripts{}, false)
		if len(got) != 1 || !slices.Equal(got[0].Words, want) {
			t.Errorf("%s: %+v, want words %q", cmd, got, want)
		}
	}
}
