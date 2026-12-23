package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func triageGit(t *testing.T, args ...string) {
	t.Helper()
	all := append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)
	if out, err := exec.Command("git", all...).CombinedOutput(); err != nil { // #nosec G204 -- test's own arguments
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// changeFacts reads the branch from git: what wp ship tells review triage.
func TestChangeFacts(t *testing.T) {
	dir := gitRepo(t, "git@example.com:nobody/nothing.git")
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package a\n\n// old\n")
	triageGit(t, "add", ".")
	triageGit(t, "commit", "-q", "-m", "first")
	triageGit(t, "update-ref", "refs/remotes/origin/main", "HEAD")
	triageGit(t, "checkout", "-q", "-b", "wp-1")

	if got := changeFacts("main"); got != nil {
		t.Fatalf("no change yet: %v", got)
	}
	if got := changeFacts("no-such-branch"); got != nil {
		t.Fatalf("no base: %v", got)
	}

	write("a.go", "package a\n\n// new\n")
	write("README.md", "hello\n")
	write("é.go", "// new\n")
	triageGit(t, "add", ".")
	triageGit(t, "commit", "-q", "-m", "second")
	got := changeFacts("main")
	if got == nil || got["commits"] != 1 || got["clipped"] != nil {
		t.Fatalf("%v", got)
	}
	numstat, _ := got["numstat"].(string)
	diff, _ := got["diff"].(string)
	if !strings.Contains(numstat, "1\t1\ta.go") || !strings.Contains(numstat, "1\t0\tREADME.md") || !strings.Contains(diff, "@@ -3 +3 @@") || !strings.Contains(diff, "-// old") ||
		!strings.Contains(numstat, "1\t0\té.go") || !strings.Contains(diff, "+++ b/é.go") {
		t.Fatalf("numstat %q, diff %q", numstat, diff)
	}

	// A binary file's bytes stay out of the diff, however big (audit 2467.8);
	// a text file .gitattributes calls binary stays in it.
	write("big.png", "\x89PNG\r\n\x1a\n"+strings.Repeat("\x00\xff\n+not code\n", maxChangeDiff/8))
	write("small.bin", "\xff\xfe\n+not code either\n")
	write(".gitattributes", "*.bin binary\n*.env binary\n")
	write("x.env", "NAME=value\n")
	triageGit(t, "add", ".")
	triageGit(t, "commit", "-q", "-m", "binaries")
	got = changeFacts("main")
	diff, _ = got["diff"].(string)
	if got["clipped"] != nil || strings.Contains(diff, "not code") || strings.Count(diff, "Binary files differ") != 2 ||
		!strings.Contains(diff, "+NAME=value") || !strings.Contains(diff, "-// old") {
		t.Fatalf("binary files: clipped %v, diff %d bytes: %.600q", got["clipped"], len(diff), diff)
	}

	write("a.go", "package a\n\n// "+strings.Repeat("x", maxChangeDiff)+"\n")
	triageGit(t, "add", ".")
	triageGit(t, "commit", "-q", "-m", "third")
	got = changeFacts("main")
	if got == nil || got["clipped"] != true || got["diff"] != nil {
		t.Fatalf("clipped: %d keys", len(got))
	}

	for i := range maxChangeDiff/240 + 1 {
		write(fmt.Sprintf("%04d%s", i, strings.Repeat("f", 240)), "x\n")
	}
	triageGit(t, "add", ".")
	triageGit(t, "commit", "-q", "-m", "fourth")
	if got := changeFacts("main"); got != nil {
		t.Fatalf("too many files: %d keys", len(got))
	}
}

func TestCLIWorklogTriage(t *testing.T) {
	e := newEnv(t)
	e.login()
	var tr struct {
		Days  int          `json:"days"`
		Total triageTotals `json:"total"`
	}
	if out := e.wp("worklog", "triage", "--days", "7", "--json"); json.Unmarshal([]byte(out), &tr) != nil || tr.Days != 7 || tr.Total.Assessed != 0 {
		t.Fatalf("%s", out)
	}
	if out, code := e.run("worklog", "triage", "--days", "0"); code != 2 || !strings.Contains(out, "--days") || !strings.Contains(out, "365") {
		t.Fatalf("%d %s", code, out)
	}
	if out := e.wp("worklog", "triage", "--json", "--rows"); !strings.Contains(out, `"version"`) {
		t.Fatalf("%s", out)
	}
}
