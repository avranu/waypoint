package prtitle

import (
	"strings"
	"testing"
)

func TestIsOpaqueBranch(t *testing.T) {
	cases := []struct {
		branch string
		opaque bool
	}{
		// Opaque generated branch names.
		{"t3/89eb73d0", true},
		{"t3/9cf9b276", true},
		{"t3/56e88f6b", true},
		{"t3/4f479820", true},
		{"t3/deadbeef", true},
		{"t3/abcdef", true},
		{"T3/89EB73D0", true},
		{"t3/1f5b7da3-92fda71c", true},
		{"t3/89eb73d0-2", true},
		{"t3/t3-1f5b7da3-92fda71c5fdc23cc", true},
		{"t3-1f5b7da3-92fda71c5fdc23cc", true},
		{"refs/heads/t3/89eb73d0", true},
		{"origin/t3/89eb73d0", true},
		{"89eb73d0", true},
		{"deadbeef", true},
		{"4f4798", true},
		{"a1b2c3d", true},
		{"550e8400-e29b-41d4-a716-446655440000", true},
		{"123456", true},
		{"42", true},
		{"worktree-abc123", true},
		{"worktree-wp-12", true},
		{"worktree-agent-a1b2c3d4", true},
		{"claude/worktree-abc123", true},
		{"claude/worktree-agent-deadbeef", true},
		{"agent-1234", true},
		{"agent-a1b2c3d4", true},
		{"claude/agent-a1b2c3d4", true},
		{"claude/agent-1234", true},
		{"codex/89eb73d0", true},
		{"", true},
		{"---", true},
		{"claude/happy-turing-1a2b3c", true},
		{"codex/task-1a2b3c", true},

		// Descriptive non-opaque branch names.
		{"fix-redirect", false},
		{"feat/add-login", false},
		{"feat/agent-dashboard", false},
		{"fix/worktree-cleanup", false},
		{"agent-queue/fix-starvation", false},
		{"worktree-tools/fix-lock", false},
		{"t3/add-fee", false},
		{"t3/fix-login", false},
		{"t3-integration", false},
		{"fix/facade", false},
		{"decade", false},
		{"defaced", false},
		{"scratch", false},
		{"no-key-9", false},
		{"stack-child", false},
		{"feat/v2-api", false},
		{"feat/add-cafe-2", false},
		{"fix/dead-beef-1", false},
	}
	for _, tc := range cases {
		if got := IsOpaqueBranch(tc.branch); got != tc.opaque {
			t.Errorf("IsOpaqueBranch(%q) = %v, want %v", tc.branch, got, tc.opaque)
		}
	}
}

func TestHumanBranchAndTitleHelpers(t *testing.T) {
	if got := HumanBranch("feat/add_dark-mode"); got != "Add dark mode" {
		t.Errorf("HumanBranch = %q, want %q", got, "Add dark mode")
	}
	if got := HumanBranch("feat/foo--bar"); got != "Foo bar" {
		t.Errorf("HumanBranch collapsed = %q, want %q", got, "Foo bar")
	}
	if got := HumanBranch("---"); got != "Changes" {
		t.Errorf("HumanBranch punctuation = %q, want Changes", got)
	}
	if got := FirstTitleLine("\n\n  First real line\nSecond line"); got != "First real line" {
		t.Errorf("FirstTitleLine = %q", got)
	}
	long := strings.Repeat("x", 250)
	if got := FirstTitleLine(long); len([]rune(got)) != MaxRunes || !strings.HasSuffix(got, "…") {
		t.Errorf("FirstTitleLine(long) len=%d got=%q", len([]rune(got)), got)
	}
	if IsMergeCommitSubject("Merge duplicate job listings") {
		t.Error("false positive merge detection on descriptive commit subject")
	}
	if !IsMergeCommitSubject("Merge branch 'main' into t3/89eb73d0") {
		t.Error("missed git merge branch subject")
	}
	commits := []string{
		"Merge branch 'main' into t3/89eb73d0\n\nAuto merge",
		"wip",
		"fixup! Add salary filter",
		"Add salary range filter\n\nFilter listings by min/max.",
		"Add tests",
	}
	if got := FirstCommitTitle(commits); got != "Add salary range filter" {
		t.Errorf("FirstCommitTitle = %q, want %q", got, "Add salary range filter")
	}
	if got := FirstCommitTitle(commits[:2]); got != "wip" {
		t.Errorf("FirstCommitTitle(merge, wip) = %q, want wip", got)
	}
	if got := FirstCommitTitle(commits[:1]); got != "" {
		t.Errorf("FirstCommitTitle(merge) = %q, want empty", got)
	}
}
