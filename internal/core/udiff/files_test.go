package udiff

import "testing"

func TestFilterFiles(t *testing.T) {
	sec := func(p string) string {
		return "diff --git a/" + p + " b/" + p + "\n--- a/" + p + "\n+++ b/" + p + "\n@@ -1 +1 @@\n-x\n+y\n"
	}
	diff := sec("main.go") + sec(".forgejo/scripts/gotest-shard.sh") + sec("web/a.ts") + sec(".forgejo/workflows/ci.yml")
	rename := "diff --git a/old.yml b/.forgejo/workflows/new.yml\nsimilarity index 90%\nrename from old.yml\nrename to .forgejo/workflows/new.yml\n"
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
	} {
		if got := FilterFiles(tc.diff, tc.files); got != tc.want {
			t.Errorf("%s:\n%q\nwant\n%q", tc.name, got, tc.want)
		}
	}
}
