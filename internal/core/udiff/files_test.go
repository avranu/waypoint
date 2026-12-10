package udiff

import (
	"slices"
	"testing"
)

func TestFilterFiles(t *testing.T) {
	sec := func(p string) string {
		return "diff --git a/" + p + " b/" + p + "\n--- a/" + p + "\n+++ b/" + p + "\n@@ -1 +1 @@\n-x\n+y\n"
	}
	diff := sec("main.go") + sec(".forgejo/scripts/gotest-shard.sh") + sec("web/a.ts") + sec(".forgejo/workflows/ci.yml")
	rename := "diff --git a/old.yml b/.forgejo/workflows/new.yml\nsimilarity index 90%\nrename from old.yml\nrename to .forgejo/workflows/new.yml\n"
	quoted := "diff --git \"a/.github/workflows/\\303\\251.yml\" \"b/.github/workflows/\\303\\251.yml\"\n--- \"a/.github/workflows/\\303\\251.yml\"\n+++ \"b/.github/workflows/\\303\\251.yml\"\n@@ -1 +1 @@\n-safe\n+evil\n"
	spaced := sec(".github/workflows/a b/c.yml")
	for _, tc := range []struct {
		name, diff string
		files      []string
		want       string
	}{
		{"keeps only the named files", diff, []string{".forgejo/scripts/gotest-shard.sh", ".forgejo/workflows/ci.yml"}, sec(".forgejo/scripts/gotest-shard.sh") + sec(".forgejo/workflows/ci.yml")},
		{"none named", diff, []string{"other"}, ""},
		{"text before the first header is dropped", "junk\n" + sec("a"), []string{"a"}, sec("a")},
		{"a rename is kept by its new path", sec("x") + rename, []string{".forgejo/workflows/new.yml"}, rename},
		{"a rename is kept by its old path", rename, []string{"old.yml"}, rename},
		{"no trailing newline", "diff --git a/a b/a\n+y", []string{"a"}, "diff --git a/a b/a\n+y"},
		{"git C-quoted non-ASCII path", sec("main.go") + quoted, []string{".github/workflows/é.yml"}, quoted},
		{"path containing space-b-slash", sec("main.go") + spaced, []string{".github/workflows/a b/c.yml"}, spaced},
		{"mixed harmless plus quoted and spaced", sec(".github/workflows/ci.yml") + quoted + spaced + sec("app.go"), []string{".github/workflows/ci.yml", ".github/workflows/é.yml", ".github/workflows/a b/c.yml"}, sec(".github/workflows/ci.yml") + quoted + spaced},
	} {
		if got := FilterFiles(tc.diff, tc.files); got != tc.want {
			t.Errorf("%s:\n%q\nwant\n%q", tc.name, got, tc.want)
		}
	}
}

func TestFilterFilesMatched(t *testing.T) {
	sec := func(p string) string {
		return "diff --git a/" + p + " b/" + p + "\n@@ -1 +1 @@\n-a\n+b\n"
	}
	quoted := "diff --git \"a/.github/workflows/\\303\\251.yml\" \"b/.github/workflows/\\303\\251.yml\"\n@@ -1 +1 @@\n-a\n+b\n"
	kept, matched := FilterFilesMatched(sec("main.go")+quoted+sec(".github/workflows/a b/c.yml"), []string{".github/workflows/é.yml", ".github/workflows/a b/c.yml", ".github/workflows/missing.yml"})
	if kept != quoted+sec(".github/workflows/a b/c.yml") {
		t.Fatalf("kept = %q", kept)
	}
	want := []string{".github/workflows/é.yml", ".github/workflows/a b/c.yml"}
	if !slices.Equal(matched, want) {
		t.Fatalf("matched = %v, want %v", matched, want)
	}
}

func TestHeaderPaths(t *testing.T) {
	for _, tc := range []struct {
		body, wantA, wantB string
	}{
		{`a/foo.go b/foo.go`, "foo.go", "foo.go"},
		{`"a/.github/workflows/\303\251.yml" "b/.github/workflows/\303\251.yml"`, ".github/workflows/é.yml", ".github/workflows/é.yml"},
		{`a/.github/workflows/a b/c.yml b/.github/workflows/a b/c.yml`, ".github/workflows/a b/c.yml", ".github/workflows/a b/c.yml"},
		{`a/old.yml "b/.github/\303\251.yml"`, "old.yml", ".github/é.yml"},
	} {
		a, b := HeaderPaths(tc.body)
		if a != tc.wantA || b != tc.wantB {
			t.Errorf("HeaderPaths(%q) = (%q, %q), want (%q, %q)", tc.body, a, b, tc.wantA, tc.wantB)
		}
	}
}

// A rename into a path holding " b/" is matched by its new path, though the
// header splits at the last " b/" otherwise (review c9510).
func TestFilterFilesRenameIntoPathWithSpaceB(t *testing.T) {
	f := ".github/workflows/a b/c.yml"
	diff := "diff --git a/old.yml b/" + f + "\nsimilarity index 90%\nrename from old.yml\nrename to " + f + "\n"
	got, matched := FilterFilesMatched(diff, []string{f})
	if got != diff || len(matched) != 1 || matched[0] != f {
		t.Errorf("kept %q, matched %v", got, matched)
	}
	if _, matched := FilterFilesMatched(diff, []string{"old.yml"}); len(matched) != 1 {
		t.Errorf("old path not matched: %v", matched)
	}
}
