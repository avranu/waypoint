package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAntigravityConfinedDriverAndReadGuard(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "checkout")
	outside := filepath.Join(base, "secret.txt")
	inside := filepath.Join(work, "main.go")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(work, "leak.txt")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}

	oldGuard := agyReadGuard
	agyReadGuard = func() error { return nil }
	t.Cleanup(func() { agyReadGuard = oldGuard })

	d, err := (&runnerProc{}).buildDriver(t.Context(), agentJob{
		CLI:        "antigravity",
		Model:      "gemini-4-neon-high",
		Permission: "read",
		Confine:    true,
		Prompt:     "review PR",
	}, "", work)
	if err != nil {
		t.Fatalf("confined antigravity buildDriver failed: %v", err)
	}
	if d.env[runnerReadOnlyEnv] != "1" || d.env[runnerConfineRootEnv] == "" {
		t.Fatalf("expected confined env vars set, got %+v", d.env)
	}
	if _, err := os.Lstat(escapeLink); !os.IsNotExist(err) {
		t.Fatalf("expected escaping symlink to be removed, lstat err=%v", err)
	}

	t.Setenv(runnerReadOnlyEnv, "1")
	t.Setenv(runnerConfineRootEnv, d.env[runnerConfineRootEnv])
	c := &cli{dir: t.TempDir(), out: &bytes.Buffer{}, err: &bytes.Buffer{}}
	decide := func(tool string, args map[string]any) string {
		ev, _ := json.Marshal(map[string]any{
			"conversationId": "conv-confine-1",
			"hookEventName":  "PreToolUse",
			"cwd":            work,
			"toolCall":       map[string]any{"id": "call-1", "name": tool, "args": args},
		})
		var out bytes.Buffer
		hookAntigravityGuard(c, bytes.NewReader(ev), &out)
		var r struct {
			Decision string `json:"decision"`
		}
		_ = json.Unmarshal(out.Bytes(), &r)
		return r.Decision
	}

	if got := decide("view_file", map[string]any{"AbsolutePath": inside}); got == "deny" {
		t.Fatalf("inside checkout read denied: %q", got)
	}
	if got := decide("view_file", map[string]any{"AbsolutePath": outside}); got != "deny" {
		t.Fatalf("outside checkout read = %q, want deny", got)
	}
	if got := decide("view_file", map[string]any{"AbsolutePath": filepath.Join(work, "..", "secret.txt")}); got != "deny" {
		t.Fatalf("traversal read = %q, want deny", got)
	}
	if got := decide("find_by_name", map[string]any{"SearchDirectory": base}); got != "deny" {
		t.Fatalf("outside directory search = %q, want deny", got)
	}
	if got := decide("finish", map[string]any{"summary": "ok"}); got == "deny" {
		t.Fatalf("structured output finish denied: %q", got)
	}
}

func TestShipNeedsAgentBlocksUnexpectedUnarmedProblem(t *testing.T) {
	o := &openedPR{UnarmedReason: "pre-PR review held"}
	turn := shipTurn{clean: true}
	wrong := []string{"pull request is unarmed: pre-PR review held"}
	why := shipNeedsAgent(o, "", wrong, turn)
	if !strings.Contains(why, "warning") {
		t.Fatalf("shipNeedsAgent = %q, want warning blocking silent turn end", why)
	}
}
