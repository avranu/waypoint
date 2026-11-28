package wplint

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestCoreOrderMatchesCoremapGroups keeps wplint's coreOrder and
// internal/coremap/groups.txt in sync so layer ordering cannot drift (WP-1962).
func TestCoreOrderMatchesCoremapGroups(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "coremap", "groups.txt"))
	if err != nil {
		t.Fatalf("read groups.txt: %v", err)
	}
	groupPos := map[string]int{}
	idx := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		groupPos[name] = idx
		idx++
	}
	lastPos := -1
	lastName := ""
	for _, dom := range coreOrder {
		pos, ok := groupPos[dom]
		if !ok {
			continue
		}
		if pos < lastPos {
			t.Errorf("coreOrder places %q after %q, contradicting internal/coremap/groups.txt (%d < %d)", dom, lastName, pos, lastPos)
		}
		lastPos, lastName = pos, dom
	}
	for _, extracted := range []string{"users", "email"} {
		if !slices.Contains(coreOrder, extracted) {
			t.Errorf("extracted domain %q missing from coreOrder", extracted)
		}
	}
}
