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
		// Two different unquoted paths split more than one way once one
		// holds " b/": the header alone names neither (review c9510).
		{`a/old.yml b/.github/workflows/a b/c.yml`, "", ""},
		{`a/x b/y`, "", ""},
	} {
		a, b := headerPaths(tc.body)
		if a != tc.wantA || b != tc.wantB {
			t.Errorf("headerPaths(%q) = (%q, %q), want (%q, %q)", tc.body, a, b, tc.wantA, tc.wantB)
		}
	}
}

// Sections reads each file's paths from the lines git writes one path on,
// so a path holding " b/" is read whole whichever way its header splits
// (review c9510). The diffs are as git 2.x writes them, tabs included.
func TestSectionsPaths(t *testing.T) {
	for _, tc := range []struct {
		name, diff, old, new string
		add, del             int
	}{
		{"rename into a spaced dir", "diff --git a/old.yml b/.github/workflows/a b/c.yml\nsimilarity index 50%\nrename from old.yml\nrename to .github/workflows/a b/c.yml\nindex 7898192..58f424c 100644\n--- a/old.yml\n+++ b/.github/workflows/a b/c.yml\t\n@@ -1 +1,2 @@\n a\n+z\n", "old.yml", ".github/workflows/a b/c.yml", 1, 0},
		{"rename from a spaced name into one", "diff --git a/sp ace.txt b/a b/x.txt\nsimilarity index 100%\nrename from sp ace.txt\nrename to a b/x.txt\n", "sp ace.txt", "a b/x.txt", 0, 0},
		{"new file under a spaced dir", "diff --git a/a b/x.txt b/a b/x.txt\nnew file mode 100644\nindex 0000000..8a08eba\n--- /dev/null\n+++ b/a b/x.txt\t\n@@ -0,0 +1,2 @@\n+q\n+r\n", "", "a b/x.txt", 2, 0},
		{"deleted file", "diff --git a/sp ace.txt b/sp ace.txt\ndeleted file mode 100644\n--- a/sp ace.txt\t\n+++ /dev/null\n@@ -1 +0,0 @@\n-q\n", "sp ace.txt", "", 0, 1},
		{"binary under a spaced dir", "diff --git a/a b/bin x b/a b/bin x\nnew file mode 100644\nGIT binary patch\nliteral 5\nMcmZQzOv=my00M6TI{*Lx\n\n", "a b/bin x", "a b/bin x", 0, 0},
		{"quoted paths", "diff --git \"a/\\303\\251.yml\" \"b/\\303\\251.yml\"\n--- \"a/\\303\\251.yml\"\n+++ \"b/\\303\\251.yml\"\n@@ -1 +1 @@\n-+++ x\n+--- y\n", "é.yml", "é.yml", 1, 1},
		{"ambiguous header with nothing else", "diff --git a/x b/y b/z\nold mode 100644\n", "", "", 0, 0},
	} {
		secs := Sections("junk\n" + tc.diff)
		if len(secs) != 1 {
			t.Errorf("%s: %d sections", tc.name, len(secs))
			continue
		}
		s := secs[0]
		if s.Old != tc.old || s.New != tc.new || s.Added != tc.add || s.Removed != tc.del || s.Text != tc.diff {
			t.Errorf("%s: got old %q new %q +%d -%d text %q", tc.name, s.Old, s.New, s.Added, s.Removed, s.Text)
		}
	}
}

// A name that only one wrong split of a header gives is not matched: a
// rename of "sp ace.txt" into "a b/x.txt" doesn't hold "x.txt", and a held
// file that has no section of its own is reported unmatched (review c9510).
func TestFilterFilesNoWrongSplitMatch(t *testing.T) {
	diff := "diff --git a/sp ace.txt b/a b/x.txt\nsimilarity index 100%\nrename from sp ace.txt\nrename to a b/x.txt\n"
	if got, matched := FilterFilesMatched(diff, []string{"x.txt", "sp ace.txt b/a"}); got != "" || len(matched) != 0 {
		t.Errorf("kept %q, matched %v", got, matched)
	}
	if _, matched := FilterFilesMatched(diff, []string{"a b/x.txt"}); len(matched) != 1 {
		t.Errorf("new path not matched: %v", matched)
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
