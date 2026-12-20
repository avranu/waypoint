//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCopySkillDirSkipsSymlinksAndSpecialFiles(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	outside := filepath.Join(tmp, "secret.txt")
	if err := os.MkdirAll(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{
		filepath.Join(src, "SKILL.md"):       "skill\n",
		filepath.Join(src, ".git", "config"): "token\n",
		outside:                              "outside\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(src, "escape.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(src, ".git", "config"), filepath.Join(src, "notes.md")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(src, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	dst := filepath.Join(tmp, "dst", "skill")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copySkillDir(src, dst, "p", "c1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "SKILL.md")); err != nil || string(b) != "skill\n" {
		t.Fatalf("SKILL.md not copied: %q %v", b, err)
	}
	for _, n := range []string{"escape.md", "notes.md", "pipe", ".git"} {
		if _, err := os.Lstat(filepath.Join(dst, n)); err == nil {
			t.Errorf("%s must not be copied", n)
		}
	}
}

func TestCopySkillDirLeavesUserAuthoredDestination(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	dst := filepath.Join(tmp, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("kit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// dst has no ownership marker: a user's own skill.
	if err := os.WriteFile(filepath.Join(dst, "SKILL.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copySkillDir(src, dst, "p", "c1"); err == nil {
		t.Fatal("expected refusal to replace a user-authored skill")
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "SKILL.md")); string(b) != "mine\n" {
		t.Fatalf("user skill modified: %q", b)
	}
}
