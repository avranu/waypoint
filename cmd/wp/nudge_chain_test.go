package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestChainStep(t *testing.T) {
	for _, c := range []struct{ tool, cmd, path, want string }{
		{"Bash", `grep -rn MergeReady internal/`, "", stepFind},
		{"Bash", `cd x && rg -n "func Merge" --type go`, "", stepFind},
		{"Bash", `git grep -n claimFor`, "", stepFind},
		{"Bash", `grep -rn Merge . | head -20`, "", stepFind},
		{"Bash", `sed -n '120,180p' internal/core/merge.go`, "", stepLook},
		{"Bash", `sed -n 40p cmd/wp/main.go`, "", stepLook},
		{"Bash", `grep -n "func " internal/core/merge.go`, "", stepLook},
		{"Bash", `head -50 cmd/wp/nudge.go`, "", stepLook},
		{"Bash", `cat docs/CLI.md`, "", stepLook},
		{"Read", "", "/x/y.go", stepLook},
		{"Grep", "MergeReady", "", stepFind},
		{"Grep", "MergeReady", "internal/core", stepFind},
		{"Grep", "MergeReady", "internal/", stepFind},
		{"Grep", "MergeReady", ".", stepFind},
		{"Grep", "func ", "internal/core/merge.go", stepLook},
		{"Grep", "check:", "Makefile", stepLook},
		{"Grep", "", "internal/", ""},
		{"Grep", "   ", "", ""},
		{"Glob", "**/*.go", "", stepFind},
		{"Glob", "*nudge*", "cmd/wp", stepFind},
		{"Glob", "[ab].go", "", stepFind},
		{"Glob", "{a,b}.go", "", stepFind},
		{"Glob", "src/{x,y}.ts", "", stepFind},
		{"Glob", "cmd/wp/nudge.go", "", stepLook},
		{"Glob", "Makefile", "", stepLook},
		{"Glob", "*.go", "internal/core/merge.go", stepLook},
		{"Glob", "", "cmd/wp", ""},
		{"Glob", "", "", ""},
		{"Bash", `wp code find MergeReady`, "", stepWP},
		{"Bash", `cd x; wp brief "how do merges work"`, "", stepWP},
		{"Bash", `grep -rn X . && wp code show merge.go`, "", stepWP},
		{"Bash", `go test ./...`, "", ""},
		{"Bash", `wp show WP-1 | grep foo`, "", ""},
		{"Bash", `sed -i 's/a/b/' x.go`, "", ""},
		{"Bash", `cat /dev/null`, "", ""},
		{"Bash", `git log | head -5`, "", ""},
		{"Read", "", "", ""},
		{"Edit", "", "/x/y.go", ""},
	} {
		if got := chainStep(c.tool, c.cmd, c.path); got != c.want {
			t.Errorf("%s %q %q: %q, want %q", c.tool, c.cmd, c.path, got, c.want)
		}
	}
}

// A transcript is told once, after its second search and fifth step; one
// that ran wp code first, a subagent of a told session, and calls outside a
// checkout are counted apart.
func TestChainNudge(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "internal", "core")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir()}
	run := func(session, agent, cwd string, steps ...string) []bool {
		var told []bool
		for _, s := range steps {
			told = append(told, c.chainNudge(&hookEventInput{SessionID: session, AgentID: agent}, cwd, s, true))
		}
		return told
	}
	got := run("s1", "", sub, stepFind, stepLook, stepLook, stepLook, stepFind, stepFind, stepLook)
	if want := []bool{false, false, false, false, true, false, false}; !equalBools(got, want) {
		t.Errorf("chain: %v, want %v", got, want)
	}
	if got := run("s1", "agent1", repo, stepFind, stepFind, stepLook, stepLook, stepLook); !got[4] {
		t.Errorf("a subagent's own chain: %v", got)
	}
	if got := run("s2", "", repo, stepWP, stepFind, stepFind, stepFind, stepLook, stepLook, stepLook); anyBool(got) {
		t.Errorf("after wp code: %v", got)
	}
	if got := run("s3", "", t.TempDir(), stepFind, stepFind, stepFind, stepLook, stepLook, stepLook); anyBool(got) {
		t.Errorf("outside a checkout: %v", got)
	}
	if got := run("../x", "", repo, stepFind, stepFind, stepFind, stepFind, stepFind); anyBool(got) {
		t.Errorf("unsafe session id: %v", got)
	}
	old := filepath.Join(c.dir, "nudge", "s1.json")
	past := time.Now().Add(-chainKeep - time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	run("s4", "", repo, stepFind)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old state kept: %v", err)
	}
}

// Through the hook: the note comes as context on the fifth call.
func TestChainNudgeHook(t *testing.T) {
	interactiveSession(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir()}
	var last string
	for _, cmd := range []string{`grep -rn Foo .`, `sed -n 1,20p a.go`, `grep -rn Bar .`, `sed -n 5,9p b.go`, `sed -n 9,30p b.go`} {
		in, _ := json.Marshal(map[string]any{"session_id": "s", "hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": repo,
			"tool_input": map[string]string{"command": cmd}})
		var out bytes.Buffer
		hookClaudeNudge(c, bytes.NewReader(in), &out)
		last = out.String()
	}
	if !strings.Contains(last, "wp code find") || strings.Contains(last, "permissionDecision") {
		t.Errorf("hook output %q", last)
	}
	if c.state.Nudges[chainKind] == nil {
		t.Errorf("not counted: %+v", c.state.Nudges)
	}
}

func TestChainNudgeHookNativeSearchTools(t *testing.T) {
	interactiveSession(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	dotDir := filepath.Join(repo, "my.pkg")
	if err := os.Mkdir(dotDir, 0o700); err != nil {
		t.Fatal(err)
	}

	send := func(c *cli, sess, tool string, input map[string]any) string {
		in, _ := json.Marshal(map[string]any{
			"session_id":      sess,
			"hook_event_name": "PreToolUse",
			"tool_name":       tool,
			"cwd":             repo,
			"tool_input":      input,
		})
		var out bytes.Buffer
		hookClaudeNudge(c, bytes.NewReader(in), &out)
		return out.String()
	}

	// 1. Grep + Glob + Read chain triggers wp code nudge on the 5th step (including
	// a directory path whose basename contains a dot), and does not re-fire on the 6th.
	c := &cli{dir: t.TempDir()}
	calls := []struct {
		tool  string
		input map[string]any
	}{
		{"Grep", map[string]any{"pattern": "MergeReady", "path": dotDir}},
		{"Glob", map[string]any{"pattern": "**/*merge*.go"}},
		{"Read", map[string]any{"file_path": filepath.Join(repo, "a.go")}},
		{"Read", map[string]any{"file_path": filepath.Join(repo, "b.go")}},
		{"Grep", map[string]any{"pattern": "claimFor"}},
	}
	var outputs []string
	for _, call := range calls {
		outputs = append(outputs, send(c, "s-native", call.tool, call.input))
	}
	for i := range 4 {
		if outputs[i] != "" {
			t.Errorf("call %d fired early: %q", i+1, outputs[i])
		}
	}
	if !strings.Contains(outputs[4], "wp code find") || strings.Contains(outputs[4], "permissionDecision") {
		t.Errorf("5th call output = %q, want wp code find context without decision", outputs[4])
	}
	if c.state.Nudges[chainKind] == nil || c.state.Nudges[chainKind].Shown != 1 {
		t.Errorf("nudge count = %+v, want 1", c.state.Nudges[chainKind])
	}
	if again := send(c, "s-native", "Grep", map[string]any{"pattern": "another"}); again != "" {
		t.Errorf("6th call re-fired after done: %q", again)
	}

	// 2. Single-file Grep/Glob lookups, patternless Grep, and bare directory-listing
	// Glob calls do not count as repo-wide finds and must not false-fire.
	for i := range 6 {
		out := send(c, "s-singlefile", "Grep", map[string]any{
			"pattern": "func ",
			"path":    filepath.Join(repo, "a.go"),
		})
		if out != "" {
			t.Fatalf("single-file Grep %d false-fired: %q", i+1, out)
		}
		if out := send(c, "s-nopattern", "Grep", map[string]any{"glob": "*.go"}); out != "" {
			t.Fatalf("patternless Grep %d false-fired: %q", i+1, out)
		}
		if out := send(c, "s-listdir", "Glob", map[string]any{"DirectoryPath": repo}); out != "" {
			t.Fatalf("bare directory Glob %d false-fired: %q", i+1, out)
		}
		if out := send(c, "s-pathonly-glob", "Glob", map[string]any{"path": repo}); out != "" {
			t.Fatalf("path-only Glob %d false-fired: %q", i+1, out)
		}
		if out := send(c, "s-literal-glob", "Glob", map[string]any{"pattern": "cmd/wp/nudge.go"}); out != "" {
			t.Fatalf("literal-file Glob %d false-fired: %q", i+1, out)
		}
		if out := send(c, "s-makefile-glob", "Glob", map[string]any{"pattern": "Makefile"}); out != "" {
			t.Fatalf("literal Makefile Glob %d false-fired: %q", i+1, out)
		}
	}

	// 2b. Per-harness field aliases for Grep/Glob (Claude, OpenCode, Antigravity, Gemini)
	// trigger on directory searches and stay quiet on single-file targets.
	for _, tc := range []struct {
		name  string
		tool  string
		input map[string]any
		want  bool
	}{
		{"antigravity_grep_dir", "Grep", map[string]any{"Query": "MergeReady", "SearchPath": dotDir}, true},
		{"antigravity_grep_file", "Grep", map[string]any{"Query": "MergeReady", "SearchPath": filepath.Join(repo, "a.go")}, false},
		{"gemini_grep_dir", "Grep", map[string]any{"pattern": "MergeReady", "dir_path": repo}, true},
		{"gemini_glob_dir", "Glob", map[string]any{"pattern": "**/*.go", "dir_path": repo}, true},
		{"antigravity_find_by_name", "Glob", map[string]any{"Pattern": "*merge*", "SearchDirectory": repo}, true},
		{"glob_key_alias", "Glob", map[string]any{"glob": "*.go", "directory": repo}, true},
		{"nonexistent_dotted_grep", "Grep", map[string]any{"pattern": "MergeReady", "path": filepath.Join(repo, "missing.pkg")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tcCLI := &cli{dir: t.TempDir()}
			sess := "s-alias-" + tc.name
			var got string
			// Send the candidate call twice (so a stepFind reaches chainFinds=2) plus three Reads.
			for range 2 {
				if out := send(tcCLI, sess, tc.tool, tc.input); out != "" {
					got = out
				}
			}
			for range 3 {
				if out := send(tcCLI, sess, "Read", map[string]any{"file_path": filepath.Join(repo, "a.go")}); out != "" {
					got = out
				}
			}
			fired := strings.Contains(got, "wp code find")
			if fired != tc.want {
				t.Errorf("%s: fired=%v (%q), want %v", tc.name, fired, got, tc.want)
			}
		})
	}

	// 3. A single repo-wide Grep plus Reads (< chainFinds=2) must not fire.
	if out := send(c, "s-onefind", "Grep", map[string]any{"pattern": "MergeReady"}); out != "" {
		t.Fatalf("first Grep fired: %q", out)
	}
	for i := range 5 {
		if out := send(c, "s-onefind", "Read", map[string]any{"file_path": filepath.Join(repo, "a.go")}); out != "" {
			t.Fatalf("read %d after single Grep fired: %q", i+1, out)
		}
	}

	// 4. Running `wp code` suppresses subsequent Grep/Glob/Read chain nudges.
	if out := send(c, "s-after-wp", "Bash", map[string]any{"command": "wp code find MergeReady"}); out != "" {
		t.Fatalf("wp code find fired: %q", out)
	}
	for _, call := range calls {
		if out := send(c, "s-after-wp", call.tool, call.input); out != "" {
			t.Fatalf("chain after wp code fired on %s: %q", call.tool, out)
		}
	}

	// 5. expSearchNudge arm "off" suppresses the nudge even for Grep/Glob chains.
	cOff := &cli{dir: t.TempDir()}
	cOff.state.Claims = map[string]*claim{
		repo: {Key: "WP-1", Session: "s-arm-off", Arms: map[string]string{expSearchNudge: "off"}},
	}
	for _, call := range calls {
		if out := send(cOff, "s-arm-off", call.tool, call.input); out != "" {
			t.Fatalf("expSearchNudge=off fired on %s: %q", call.tool, out)
		}
	}

	// 6. Claude hook matcher stays derived from the same tool list as isNudgeTool.
	for _, tool := range strings.Split(nudgeToolMatcher, "|") {
		if !isNudgeTool(tool) {
			t.Errorf("nudgeToolMatcher includes %q which isNudgeTool rejects", tool)
		}
	}
}

func TestChainStepWhitespaceDirAndGlobSearchDir(t *testing.T) {
	repo := t.TempDir()
	// c12614: whitespace-padded directory name must stay a directory, not be trimmed into a dotted filename.
	wsDir := filepath.Join(repo, " my.pkg ")
	if err := os.Mkdir(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pat, path, ok := extractSearchArgs("Grep", json.RawMessage(`{"pattern":"MergeReady","path":" my.pkg "}`))
	if !ok || pat != "MergeReady" || path != " my.pkg " {
		t.Fatalf("extractSearchArgs = (%q, %q, %v), want exact path with whitespace", pat, path, ok)
	}
	if got := chainStepIn("Grep", pat, path, repo); got != stepFind {
		t.Errorf("Grep on whitespace-padded dir %q: got %q, want %q", path, got, stepFind)
	}

	// c12615: literal Glob patterns resolve against the search directory, not cwd.
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "LICENSE"), []byte("root"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := chainStepIn("Glob", "LICENSE", sub, repo); got != stepFind {
		t.Errorf("Glob LICENSE in sub (only root LICENSE exists): got %q, want %q", got, stepFind)
	}
	if err := os.WriteFile(filepath.Join(sub, "LICENSE"), []byte("sub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := chainStepIn("Glob", "LICENSE", sub, repo); got != stepLook {
		t.Errorf("Glob LICENSE in sub (sub/LICENSE exists): got %q, want %q", got, stepLook)
	}
	if got := chainStepIn("Glob", "LICENSE", "sub", repo); got != stepLook {
		t.Errorf("Glob LICENSE in relative sub (sub/LICENSE exists): got %q, want %q", got, stepLook)
	}
}

func TestAddHookOptsPreservesSharedGroupMatcher(t *testing.T) {
	settings := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{
					"matcher": "Bash|Read|Monitor",
					"hooks": []any{
						map[string]any{"type": "command", "command": "/usr/local/bin/wp hook claude-nudge", "timeout": 2},
						map[string]any{"type": "command", "command": "/usr/local/bin/my-user-hook", "timeout": 5},
					},
				},
			},
		},
	}
	changed, err := addHookOpts(settings, "PreToolUse", "/usr/local/bin/wp hook claude-nudge", hookNudge, hookOpts{matcher: nudgeToolMatcher, timeout: hookNudgeTimeout})
	if err != nil {
		t.Fatalf("addHookOpts: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true when matcher upgraded")
	}
	groups := settings["hooks"].(map[string]any)["PreToolUse"].([]any)
	if len(groups) != 2 {
		t.Fatalf("got %d PreToolUse groups, want 2: %#v", len(groups), groups)
	}
	orig := groups[0].(map[string]any)
	if orig["matcher"] != "Bash|Read|Monitor" {
		t.Errorf("user hook group matcher = %v, want Bash|Read|Monitor", orig["matcher"])
	}
	origHooks := orig["hooks"].([]any)
	if len(origHooks) != 1 || origHooks[0].(map[string]any)["command"] != "/usr/local/bin/my-user-hook" {
		t.Errorf("user hook group hooks = %#v, want only user hook", origHooks)
	}
	moved := groups[1].(map[string]any)
	if moved["matcher"] != nudgeToolMatcher {
		t.Errorf("waypoint group matcher = %v, want %s", moved["matcher"], nudgeToolMatcher)
	}
	movedHooks := moved["hooks"].([]any)
	if len(movedHooks) != 1 || movedHooks[0].(map[string]any)["command"] != "/usr/local/bin/wp hook claude-nudge" {
		t.Errorf("waypoint group hooks = %#v, want only claude-nudge", movedHooks)
	}
}

// An entry of ours that runs on all tools (no matcher) must not stay stuck
// in a matched group from an older install — otherwise the downgrade-stop
// PreToolUse hook never sees the tools outside the old matcher.
func TestAddHookOptsWithoutMatcherDetachesFromMatchedGroup(t *testing.T) {
	legacyGroup := func(userHook bool) map[string]any {
		inner := []any{
			map[string]any{"type": "command", "command": "/usr/local/bin/wp hook claude-nudge", "timeout": 2},
		}
		if userHook {
			inner = append(inner, map[string]any{"type": "command", "command": "/usr/local/bin/my-user-hook", "timeout": 5})
		}
		return map[string]any{
			"matcher": "Bash|Read|Monitor",
			"hooks":   inner,
		}
	}
	newSettings := func(userHook bool) map[string]any {
		return map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{legacyGroup(userHook)},
			},
		}
	}

	t.Run("shared group keeps the user's hook matched and ours unmatched", func(t *testing.T) {
		settings := newSettings(true)
		changed, err := addHookOpts(settings, "PreToolUse", "/usr/local/bin/wp hook claude-nudge", hookNudge, hookOpts{timeout: hookNudgeTimeout})
		if err != nil {
			t.Fatalf("addHookOpts: %v", err)
		}
		if !changed {
			t.Fatal("expected changed=true when our hook leaves a matched group")
		}
		groups := settings["hooks"].(map[string]any)["PreToolUse"].([]any)
		if len(groups) != 2 {
			t.Fatalf("got %d PreToolUse groups, want 2: %#v", len(groups), groups)
		}
		orig := groups[0].(map[string]any)
		if orig["matcher"] != "Bash|Read|Monitor" {
			t.Errorf("user hook group matcher = %v, want Bash|Read|Monitor", orig["matcher"])
		}
		origHooks := orig["hooks"].([]any)
		if len(origHooks) != 1 || origHooks[0].(map[string]any)["command"] != "/usr/local/bin/my-user-hook" {
			t.Errorf("user hook group hooks = %#v, want only user hook", origHooks)
		}
		moved := groups[1].(map[string]any)
		if _, ok := moved["matcher"]; ok {
			t.Errorf("our group has matcher %v, want none (every tool)", moved["matcher"])
		}
		movedHooks := moved["hooks"].([]any)
		if len(movedHooks) != 1 || movedHooks[0].(map[string]any)["command"] != "/usr/local/bin/wp hook claude-nudge" {
			t.Errorf("our group hooks = %#v, want only claude-nudge", movedHooks)
		}
	})

	t.Run("group with only our hook loses its matcher in place", func(t *testing.T) {
		settings := newSettings(false)
		changed, err := addHookOpts(settings, "PreToolUse", "/usr/local/bin/wp hook claude-nudge", hookNudge, hookOpts{timeout: hookNudgeTimeout})
		if err != nil {
			t.Fatalf("addHookOpts: %v", err)
		}
		if !changed {
			t.Fatal("expected changed=true when the group's matcher is dropped")
		}
		groups := settings["hooks"].(map[string]any)["PreToolUse"].([]any)
		if len(groups) != 1 {
			t.Fatalf("got %d PreToolUse groups, want 1: %#v", len(groups), groups)
		}
		group := groups[0].(map[string]any)
		if _, ok := group["matcher"]; ok {
			t.Errorf("group still has matcher %v, want none (every tool)", group["matcher"])
		}
		hooks := group["hooks"].([]any)
		if len(hooks) != 1 || hooks[0].(map[string]any)["command"] != "/usr/local/bin/wp hook claude-nudge" {
			t.Errorf("group hooks = %#v, want only claude-nudge", hooks)
		}
	})

	t.Run("already unmatched is left alone", func(t *testing.T) {
		settings := map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"hooks": []any{
							map[string]any{"type": "command", "command": "/usr/local/bin/wp hook claude-nudge", "timeout": hookNudgeTimeout},
						},
					},
				},
			},
		}
		changed, err := addHookOpts(settings, "PreToolUse", "/usr/local/bin/wp hook claude-nudge", hookNudge, hookOpts{timeout: hookNudgeTimeout})
		if err != nil {
			t.Fatalf("addHookOpts: %v", err)
		}
		if changed {
			t.Fatal("expected changed=false for an already up-to-date unmatched install")
		}
	})
}

func TestClassifierDenyDoesNotConsumeSearchChainNudge(t *testing.T) {
	interactiveSession(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	classifier := filepath.Join(t.TempDir(), "deny_grep.py")
	script := "import json, os, sys\nsys.stdin.read()\n" +
		"if os.environ.get('ALLOW_NEXT') == '1':\n" +
		"    print(json.dumps({'decision': 'auto_approve'}))\n" +
		"else:\n" +
		"    print(json.dumps({'decision': 'deny', 'reason': 'blocked grep'}))\n"
	if err := os.WriteFile(classifier, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_PERMISSION_CLASSIFIER", classifier)

	c := &cli{dir: t.TempDir()}
	run := func(tool string, input map[string]any) string {
		payload := map[string]any{
			"session_id":      "s-cls-deny",
			"hook_event_name": "BeforeTool",
			"tool_name":       tool,
			"cwd":             repo,
			"tool_input":      input,
		}
		return runHarnessHook(t, c, "gemini", "pre-tool", payload, false)
	}

	// Build chain to 1 find + 3 reads (4 calls), all allowed.
	t.Setenv("ALLOW_NEXT", "1")
	run("run_shell_command", map[string]any{"command": "grep -rn MergeReady internal/"})
	for _, f := range []string{"a.go", "b.go", "c.go"} {
		run("read_file", map[string]any{"file_path": filepath.Join(repo, f)})
	}
	// 5th call: Grep denied by classifier must NOT mark Done=true or queue a deferred note.
	t.Setenv("ALLOW_NEXT", "0")
	deniedOut := run("grep_search", map[string]any{"pattern": "claimFor", "dir_path": repo})
	if !strings.Contains(deniedOut, "deny") {
		t.Fatalf("expected classifier deny, got %q", deniedOut)
	}
	var st chainState
	if err := readJSON(c.chainPath("s-cls-deny", ""), &st); err != nil {
		t.Fatalf("read chain state after deny: %v", err)
	}
	if st.Done {
		t.Fatalf("denied Grep marked chain Done=true: %+v", st)
	}
	// Next allowed search must trigger the search-chain nudge (delivered on AfterTool for Gemini).
	t.Setenv("ALLOW_NEXT", "1")
	_ = run("run_shell_command", map[string]any{"command": "grep -rn claimFor internal/"})
	postOut := runHarnessHook(t, c, "gemini", "post-tool", map[string]any{
		"session_id":      "s-cls-deny",
		"hook_event_name": "AfterTool",
		"tool_name":       "run_shell_command",
		"cwd":             repo,
	}, false)
	if !strings.Contains(postOut, "wp code find") {
		t.Errorf("expected deferred search-chain nudge after allowed search, got %q", postOut)
	}

	// OpenCode KindPermission (cache-miss) must likewise run the classifier
	// before evalHookNudge so a denied native Grep never consumes the chain.
	t.Run("opencode_permission", func(t *testing.T) {
		cOC := &cli{dir: t.TempDir()}
		const sess = "s-oc-cls-deny"
		perm := func(action, tool string, resources []string, input map[string]any) string {
			return runHarnessHook(t, cOC, "opencode", "permission", map[string]any{
				"hook_event_name":      "PermissionEvaluate",
				"session_id":           sess,
				"cwd":                  repo,
				"tool_use_id":          "call-oc-perm",
				"permission_action":    action,
				"permission_resources": resources,
				"permission_effect":    "allow",
				"tool_name":            tool,
				"tool_input":           input,
				"from_cache":           false,
			}, false)
		}
		t.Setenv("ALLOW_NEXT", "1")
		perm("bash", "bash", []string{"grep -rn MergeReady internal/"}, map[string]any{"command": "grep -rn MergeReady internal/"})
		for _, f := range []string{"a.go", "b.go", "c.go"} {
			p := filepath.Join(repo, f)
			perm("read", "read", []string{p}, map[string]any{"filePath": p})
		}
		// 5th call denied by classifier: must NOT mark Done=true.
		t.Setenv("ALLOW_NEXT", "0")
		denied := perm("grep", "grep", []string{repo}, map[string]any{"pattern": "claimFor", "path": repo})
		if !strings.Contains(denied, `"decision":"deny"`) {
			t.Fatalf("expected opencode permission classifier deny, got %q", denied)
		}
		var stOC chainState
		if err := readJSON(cOC.chainPath(sess, ""), &stOC); err != nil {
			t.Fatalf("read opencode chain state after deny: %v", err)
		}
		if stOC.Done {
			t.Fatalf("denied opencode Grep marked chain Done=true: %+v", stOC)
		}
		// Next allowed search completes the chain and queues the deferred note for PostToolUse.
		t.Setenv("ALLOW_NEXT", "1")
		allowed := perm("grep", "grep", []string{repo}, map[string]any{"pattern": "claimFor", "path": repo})
		if !strings.Contains(allowed, `"decision":"allow"`) {
			t.Fatalf("expected opencode permission classifier allow, got %q", allowed)
		}
		postOC := runHarnessHook(t, cOC, "opencode", "post-tool", map[string]any{
			"session_id":      sess,
			"hook_event_name": "PostToolUse",
			"tool_name":       "grep",
			"tool_use_id":     "call-oc-perm",
			"cwd":             repo,
			"tool_response":   "ok",
		}, false)
		if !strings.Contains(postOC, "wp code find") {
			t.Errorf("expected deferred search-chain nudge on opencode PostToolUse, got %q", postOC)
		}
	})
}

func TestOpenCodePermissionCacheMissCountsNativeGrep(t *testing.T) {
	interactiveSession(t)
	t.Setenv("WP_PERMISSION_CLASSIFIER", "")
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir()}
	payload := map[string]any{
		"hook_event_name":      "PermissionEvaluate",
		"session_id":           "s-oc-perm",
		"cwd":                  repo,
		"tool_use_id":          "call-oc-grep",
		"permission_action":    "grep",
		"permission_resources": []string{repo},
		"permission_effect":    "allow",
		"tool_name":            "grep",
		"tool_input":           map[string]any{"pattern": "MergeReady", "path": repo},
		"from_cache":           false,
	}
	_ = runHarnessHook(t, c, "opencode", "permission", payload, false)
	var st chainState
	if err := readJSON(c.chainPath("s-oc-perm", ""), &st); err != nil {
		t.Fatalf("read chain state: %v", err)
	}
	if st.Finds != 1 {
		t.Errorf("chain Finds = %d, want 1", st.Finds)
	}
}

func TestOutlineHint(t *testing.T) {
	interactiveSession(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if h := outlineHint(filepath.Join(repo, "x", "merge.go"), repo); !strings.Contains(h, "wp code show x/merge.go") {
		t.Errorf("go file: %q", h)
	}
	// A big sed range names its file's outline too (it once passed no path).
	if kind, text := bigReadFor("Bash", repo, "", 0, "sed -n '100,600p' x/merge.go | head"); kind != "big-sed" || !strings.Contains(text, "wp code show x/merge.go") {
		t.Errorf("sed: %q %q", kind, text)
	}
	for _, cmd := range []string{`sed -n '100,600p' "x/merge.go"`, `sed -n '100,600p' -- x/merge.go`, `sed -n '100,600p' 'x/merge.go' > out.txt`} {
		if kind, text := bigReadFor("Bash", repo, "", 0, cmd); kind != "big-sed" || !strings.Contains(text, "wp code show x/merge.go") {
			t.Errorf("%s: %q %q", cmd, kind, text)
		}
	}
	for _, p := range []string{filepath.Join(repo, "out.log"), filepath.Join(repo, "notes.txt"), filepath.Join(t.TempDir(), "a.go"), ""} {
		if h := outlineHint(p, repo); h != "" {
			t.Errorf("%s: %q", p, h)
		}
	}
}

func TestOutlineHintOtherCheckout(t *testing.T) {
	repo, other := t.TempDir(), t.TempDir()
	for _, d := range []string{repo, other} {
		if err := os.Mkdir(filepath.Join(d, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if h := outlineHint(filepath.Join(other, "x.go"), repo); h != "" {
		t.Errorf("file in another checkout: %q", h)
	}
}

func equalBools(a, b []bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func anyBool(a []bool) bool {
	for _, b := range a {
		if b {
			return true
		}
	}
	return false
}
