package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func swapHookExe(t *testing.T, exe string) {
	t.Helper()
	old := hookExe
	hookExe = func() string { return exe }
	t.Cleanup(func() { hookExe = old })
}

func runHarnessHook(t *testing.T, c *cli, harnessName, kind string, payload any, noPrompts bool) string {
	t.Helper()
	a := harness.ByName(harnessName)
	if a == nil {
		t.Fatalf("unknown harness %q", harnessName)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	hookRun(c, a, kind, bytes.NewReader(b), &out, noPrompts)
	return out.String()
}
