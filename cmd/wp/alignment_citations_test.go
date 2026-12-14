package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckLocalCitations(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "..notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "foo.go"), []byte("package pkg\n\nfunc Foo() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "..notes", "x.go"), []byte("package notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	msg := "Updated pkg/foo.go:2 and pkg/foo.go:99, plus pkg/missing.go:5 and ..notes/x.go:1.\n" +
		"Ignore https://example.com:8443/foo.go:1, host.io:443, ../outside.go:1, and /other/repo/foo.go:10.\n" +
		"```\nfake/inside_fence.go:42\n```\n"

	got := checkLocalCitations(dir, msg)
	byKey := map[string]hookCitationCheck{}
	for _, c := range got {
		byKey[c.Path] = c
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 citations (foo:2, foo:99, missing:5, ..notes/x.go:1), got %+v", got)
	}
	if c, ok := byKey["pkg/missing.go"]; !ok || c.Exists {
		t.Fatalf("missing.go citation wrong: %+v", c)
	}
	if c, ok := byKey["..notes/x.go"]; !ok || !c.Exists || c.TotalLines != 1 {
		t.Fatalf("..notes/x.go citation wrong: %+v", c)
	}
	if _, bad := byKey["fake/inside_fence.go"]; bad {
		t.Fatal("fenced code block citation should have been ignored")
	}
}
