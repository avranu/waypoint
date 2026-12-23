package api

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestCITestsTextGivesTheFlakeReproCommand(t *testing.T) {
	out := ciTestsText(&core.CITests{Repo: "acme/app", Days: 14, Runs: 9, Tests: 3, Jobs: 2, View: "flaky",
		Flaky: []core.CIFlakyTest{{Package: "internal/x", Name: "TestFlaky/case one", Commits: 4, Flaky: 2, Score: 0.5, Fails: 2, Runs: 8}}})
	if !strings.Contains(out, "wp testsum --repeat 20 -- go test -run '^TestFlaky$' ./internal/x") {
		t.Errorf("no repro command:\n%s", out)
	}
	if got := flakyRepro(core.CIFlakyTest{Package: "tests/e2e", Name: "login works"}); got != "" {
		t.Errorf("a non-Go test got a go test command: %s", got)
	}
	if got := flakyRepro(core.CIFlakyTest{Package: "example.com/m/pkg", Name: "TestA"}); got == "" {
		t.Fatalf("an import path produced no repro command")
	} else if fields := strings.Fields(got); fields[len(fields)-1] != "example.com/m/pkg" {
		t.Errorf("an import path is kept as is: %s", got)
	}
}

// A test name is read from a CI log: a quote in it doesn't end the -run
// argument and leave the rest of the line to the shell.
func TestFlakyReproQuotesTheTestName(t *testing.T) {
	const name = "TestX'; touch pwned; echo '"
	got := flakyRepro(core.CIFlakyTest{Package: "internal/x", Name: name})
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(bin, "go")
	outFile := filepath.Join(dir, "argv")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+outFile+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(got)
	_, cmdStr, ok := strings.Cut(line, "-- ")
	if !ok {
		t.Fatalf("repro command missing '-- ': %q", got)
	}
	cmd := exec.Command("sh", "-c", cmdStr)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh %q failed: %v\n%s", cmdStr, err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Fatalf("shell injection executed: pwned created by %q", got)
	}
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("stub go did not run: %v", err)
	}
	wantRun := "^" + name + "$"
	args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	found := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-run" && args[i+1] == wantRun {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("go argv = %q, want -run %q", args, wantRun)
	}
}
