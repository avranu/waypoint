package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/scout"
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
	outsideDir := filepath.Join(base, "secret_dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldGuard := agyReadGuard
	agyReadGuard = func() error { return nil }
	t.Cleanup(func() { agyReadGuard = oldGuard })

	if !slices.Contains(runnerFeatureList(), core.FeatureConfineAntigravity) {
		t.Fatalf("runnerFeatureList missing %q when agyReadGuard succeeds", core.FeatureConfineAntigravity)
	}
	if err := checkScoutConfinement([]scout.ModelSpec{{CLI: "antigravity", Model: "gemini-4-neon-high"}}, true); err != nil {
		t.Fatalf("checkScoutConfinement refused antigravity when agyReadGuard succeeded: %v", err)
	}
	agyReadGuard = func() error { return errors.New("hooks not installed") }
	if slices.Contains(runnerFeatureList(), core.FeatureConfineAntigravity) {
		t.Fatalf("runnerFeatureList advertised %q when agyReadGuard failed", core.FeatureConfineAntigravity)
	}
	if err := checkScoutConfinement([]scout.ModelSpec{{CLI: "antigravity", Model: "gemini-4-neon-high"}}, true); err == nil || !strings.Contains(err.Error(), "cannot be confined") {
		t.Fatalf("checkScoutConfinement = %v, want cannot be confined when agyReadGuard failed", err)
	}
	agyReadGuard = func() error { return nil }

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

	// Legitimate in-checkout calls allowed.
	if got := decide("view_file", map[string]any{"AbsolutePath": inside}); got == "deny" {
		t.Fatalf("inside checkout read denied: %q", got)
	}
	if got := decide("grep_search", map[string]any{"SearchPath": work, "Query": "../foo"}); got == "deny" {
		t.Fatalf("legitimate in-checkout grep_search denied: %q", got)
	}
	if got := decide("find_by_name", map[string]any{"SearchDirectory": work, "Pattern": "*.go"}); got == "deny" {
		t.Fatalf("legitimate in-checkout find_by_name denied: %q", got)
	}
	if got := decide("finish", map[string]any{"summary": "ok"}); got == "deny" {
		t.Fatalf("structured output finish denied: %q", got)
	}

	// Fail-closed security checks: every traversal, missing path, pattern/include
	// escape, unlisted path key, slice escape, or FollowSymlinks must be denied.
	denyCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"outside view_file", "view_file", map[string]any{"AbsolutePath": outside}},
		{"traversal view_file", "view_file", map[string]any{"AbsolutePath": filepath.Join(work, "..", "secret.txt")}},
		{"outside find_by_name", "find_by_name", map[string]any{"SearchDirectory": base}},
		{"grep_search missing path", "grep_search", map[string]any{"Query": "secret"}},
		{"find_by_name missing path with traversal Pattern", "find_by_name", map[string]any{"Pattern": "../../secret.txt"}},
		{"find_by_name absolute Pattern", "find_by_name", map[string]any{"SearchDirectory": work, "Pattern": "/etc/passwd"}},
		{"grep_search traversal Includes", "grep_search", map[string]any{"SearchPath": work, "Query": "x", "Includes": []any{"../../secret.txt"}}},
		{"grep_search outside Paths slice", "grep_search", map[string]any{"Paths": []any{outside}, "Query": "x"}},
		{"read_file unlisted File key", "read_file", map[string]any{"File": outside}},
		{"view_file parameter smuggling Path+AbsolutePath", "view_file", map[string]any{"Path": inside, "AbsolutePath": outside}},
		{"read_file parameter smuggling Path+AbsolutePath", "read_file", map[string]any{"Path": inside, "AbsolutePath": outside}},
		{"view_file parameter smuggling file_path+AbsolutePath", "view_file", map[string]any{"file_path": inside, "AbsolutePath": outside}},
		{"glob FollowSymlinks true", "find_by_name", map[string]any{"SearchDirectory": work, "FollowSymlinks": true}},
		{"grep unknown key outside path", "grep_search", map[string]any{"SearchPath": work, "Query": "x", "ExtraTarget": outside}},
		{"grep unknown key relative symlink path", "grep_search", map[string]any{"SearchPath": work, "Query": "x", "ExtraTarget": "escape_dir/secret.txt"}},
		{"grep unknown key bare relative symlink", "grep_search", map[string]any{"SearchPath": work, "Query": "x", "ExtraTarget": "escape_dir"}},
		{"grep unknown key bare relative symlink with whitespace", "grep_search", map[string]any{"SearchPath": work, "Query": "x", "ExtraTarget": "escape dir"}},
		{"view_file dangling symlink escaping checkout", "view_file", map[string]any{"AbsolutePath": filepath.Join(work, "dangling_escape")}},
		{"view_file outside path nested in DocumentOptions", "view_file", map[string]any{"AbsolutePath": inside, "DocumentOptions": map[string]any{"Path": outside}}},
		{"unknown tool run_command denied", "run_command", map[string]any{"CommandLine": "cat /etc/passwd"}},
		// The OS follows escape_dir before "..", so these are outside the
		// checkout although they clean to a path inside it.
		{"view_file dot-dot after escaping symlink", "view_file", map[string]any{"AbsolutePath": work + "/escape_dir/../main.go"}},
		{"view_file relative dot-dot after escaping symlink", "view_file", map[string]any{"AbsolutePath": "escape_dir/../main.go"}},
	}
	// Plant escaping symlinks AFTER buildDriver to prove the hook itself resolves
	// relative, whitespace, and dangling symlinks (Audit 7213.14, 7296.3, 7296.10).
	if err := os.Symlink(outsideDir, filepath.Join(work, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(work, "escape dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "future-secret.txt"), filepath.Join(work, "dangling_escape")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range denyCases {
		if got := decide(tc.tool, tc.args); got != "deny" {
			t.Errorf("%s (%s): decision = %q, want deny", tc.name, tc.tool, got)
		}
	}
	// Direct default-deny check on confineReadPathAllowed for unknown tool names (Audit 7296.9).
	rawUnknown, _ := json.Marshal(map[string]any{"Path": inside})
	if ok, _ := confineReadPathAllowed(work, "run_command", rawUnknown); ok {
		t.Fatalf("confineReadPathAllowed allowed unknown tool run_command (7296.9)")
	}
}

func TestPROpenUnarmedMergeInvariants(t *testing.T) {
	// Exercise shipWork end-to-end against a mock server to verify ByHand
	// branch holds, manual-merge repos, and Armed=false responses (WP-2999).
	runCase := func(t *testing.T, prState string, wipAuto bool, openUnarmed string, mergeResp map[string]any) string {
		t.Helper()
		dir := t.TempDir()
		for _, a := range [][]string{{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
			cmd := exec.Command("git", a...)
			cmd.Dir = dir
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", a, err, b)
			}
		}
		t.Chdir(dir)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == "POST" && r.URL.Path == "/api/v1/pulls/42/merge":
				_ = json.NewEncoder(w).Encode(mergeResp)
			case r.Method == "POST" && r.URL.Path == "/api/v1/pulls/42/babysit":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 9, "state": "watching"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		old := reopenPR
		reopenPR = func(*cli, prOpenFlags) (*openedPR, []byte, error) {
			return &openedPR{
				key:           "WP-9",
				UnarmedReason: openUnarmed,
				Pull: &prDetail{
					ID:      42,
					Number:  42,
					Repo:    "org/app",
					URL:     "https://git.example/org/app/pulls/42",
					State:   prState,
					HeadRef: "wp/test",
					WipAuto: wipAuto,
				},
			}, []byte(`{}`), nil
		}
		t.Cleanup(func() { reopenPR = old })

		var out, errBuf bytes.Buffer
		c := &cli{
			dir: t.TempDir(),
			cfg: Config{Server: srv.URL, Token: "tok"},
			out: &out,
			err: &errBuf,
		}
		fs := flag.NewFlagSet("ship", flag.ContinueOnError)
		f := addPROpenFlags(fs)
		so := addShipFlags(fs)
		if err := fs.Parse([]string{"--no-move", "--no-wait"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.shipWork(f, so, "", false, []string{"WP-9"}, true); err != nil {
			t.Fatalf("shipWork error: %v", err)
		}
		return out.String()
	}

	// 1. Non-draft PR blocked by branchUnarmedBlock -> must warn pull request is unarmed.
	out1 := runCase(t, "open", false, "", map[string]any{
		"by_hand": true,
		"reasons": []string{"pre-PR review skipped for low quota: a person reviews and arms or merges it"},
	})
	if !strings.Contains(out1, "Warning: pull request is unarmed:") {
		t.Fatalf("non-draft branchUnarmedBlock missing unarmed warning:\n%s", out1)
	}

	// 2. WipAuto draft in a legitimate manual-merge repo -> must NOT emit spurious warning.
	out2 := runCase(t, "draft", true, "", map[string]any{
		"by_hand": true,
		"reasons": []string{"org/app merges by hand (Merge automatically is off): a person merges it"},
	})
	if strings.Contains(out2, "Warning: pull request is unarmed:") {
		t.Fatalf("manual-merge repo WipAuto draft emitted spurious unarmed warning:\n%s", out2)
	}
	if !strings.Contains(out2, "not armed: org/app merges by hand") {
		t.Fatalf("expected manual-merge note, got:\n%s", out2)
	}

	// 3. Merge endpoint returns neither armed nor by_hand -> must NOT report armed, must warn.
	out3 := runCase(t, "open", false, "", map[string]any{
		"armed":   false,
		"by_hand": false,
	})
	if !strings.Contains(out3, "Warning: pull request is unarmed:") {
		t.Fatalf("merge armed=false/by_hand=false missing unarmed warning:\n%s", out3)
	}

	// 4. by_hand:true with empty reasons or 'Merge automatically'-only reason -> treated as
	//    manual-merge policy with no spurious unarmed warning (Audit 7296.8).
	out4 := runCase(t, "open", false, "", map[string]any{
		"by_hand": true,
		"reasons": []string{},
	})
	if strings.Contains(out4, "Warning: pull request is unarmed:") {
		t.Fatalf("by_hand:true with empty reasons emitted spurious unarmed warning:\n%s", out4)
	}
	out5 := runCase(t, "open", false, "", map[string]any{
		"by_hand": true,
		"reasons": []string{"Merge automatically is off for this repository"},
	})
	if strings.Contains(out5, "Warning: pull request is unarmed:") {
		t.Fatalf("by_hand:true with Merge automatically reason emitted spurious unarmed warning:\n%s", out5)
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
