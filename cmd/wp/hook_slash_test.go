package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestParseWpCommand(t *testing.T) {
	for in, want := range map[string][3]string{
		"/wp":                    {"help", "", ""},
		"/wp next":               {"next", "next", ""},
		" /wp Pause ":            {"stop", "Pause", ""},
		"/wp btw use the v2 API": {"btw", "btw", "use the v2 API"},
		"/wp exe \"make check\"": {"exe", "exe", `"make check"`},
		"/wp btw\nline two":      {"btw", "btw", "line two"},
		"/wp frob":               {"", "frob", ""},
		"/wp review wp-12":       {"review", "review", "wp-12"},
		"/wp audit":              {"review", "audit", ""},
	} {
		cmd, word, rest, ok := parseWpCommand(in)
		if !ok || [3]string{cmd, word, rest} != want {
			t.Errorf("parseWpCommand(%q) = %q %q %q %v, want %q", in, cmd, word, rest, ok, want)
		}
	}
	for _, in := range []string{"/wpx", "please /wp next", "/keep", "wp next"} {
		if _, _, _, ok := parseWpCommand(in); ok {
			t.Errorf("%q read as a /wp command", in)
		}
	}
}

// The CLI's server commands are the server's: each one it sends, the
// server reads as the same command.
func TestWpServerCommandsMatchTheServer(t *testing.T) {
	for word, cmd := range wpCommands {
		server := core.SessionCommand("/wp " + word)
		if wpServerCommand(cmd) != (server != "") || (server != "" && server != cmd) {
			t.Errorf("/wp %s: CLI %q (server's: %v), server %q", word, cmd, wpServerCommand(cmd), server)
		}
	}
}

// The task key /wp review sends is the one the server reads.
func TestWpReviewKey(t *testing.T) {
	for _, rest := range []string{"", "wp-12", "WP-12 please", "please WP-12", "WP-", "12", "x-1-2", "Ab9-7"} {
		if got, want := wpReviewKey(rest), core.SessionReviewKey(rest); got != want {
			t.Errorf("wpReviewKey(%q) = %q, the server reads %q", rest, got, want)
		}
	}
	if wpReviewKey("wp-12") != "WP-12" {
		t.Errorf("wp-12 read as %q", wpReviewKey("wp-12"))
	}
}

func slashHook(t *testing.T, c *cli, session, cwd, prompt string) string {
	t.Helper()
	return slashHookIn(t, c, session, cwd, prompt, "")
}

// slashHookIn is slashHook for a session whose transcript is at transcript.
func slashHookIn(t *testing.T, c *cli, session, cwd, prompt, transcript string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"session_id": session, "hook_event_name": "UserPromptSubmit", "cwd": cwd, "prompt": prompt, "transcript_path": transcript})
	var out bytes.Buffer
	hookClaudeSlash(c, bytes.NewReader(b), &out)
	return out.String()
}

func stopReason(t *testing.T, out string) string {
	t.Helper()
	var r struct {
		Continue   *bool  `json:"continue"`
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Continue == nil || *r.Continue {
		t.Fatalf("not a stopped prompt: %q", out)
	}
	return r.StopReason
}

// /wp btw is kept for the session's next real prompt (not a keep-warm
// ping, not another session's) and handed over once; a subagent's tool
// result never takes it, the agent's own does.
func TestWpBtw(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	if got := stopReason(t, slashHook(t, c, "s1", "/x", "/wp btw use the v2 API")); !strings.Contains(got, "noted") {
		t.Fatalf("/wp btw said %q", got)
	}
	slashHook(t, c, "s1", "/x", "/wp btw and keep the tests")
	if out := slashHook(t, c, "s2", "/x", "hello"); out != "" {
		t.Errorf("another session got the note: %q", out)
	}
	if out := slashHook(t, c, "s1", "/x", core.KeepWarmPing()); out != "" {
		t.Errorf("a keep-warm ping took the note: %q", out)
	}
	out := slashHook(t, c, "s1", "/x", "<task-notification>done</task-notification>")
	if !strings.Contains(out, notesHead) || !strings.Contains(out, "- A note: use the v2 API\\n- A note: and keep the tests") || !strings.Contains(out, "additionalContext") {
		t.Fatalf("next prompt: %q", out)
	}
	if out := slashHook(t, c, "s1", "/x", "hello"); out != "" {
		t.Errorf("the note came twice: %q", out)
	}
	slashHook(t, c, "s1", "/x", "/wp btw one more")
	burn := func(agent string) string {
		b, _ := json.Marshal(map[string]any{"session_id": "s1", "hook_event_name": "PostToolUse", "tool_name": "Bash", "agent_id": agent})
		var out bytes.Buffer
		hookClaudeBurn(c, bytes.NewReader(b), &out)
		return out.String()
	}
	if out := burn("sub-1"); out != "" {
		t.Errorf("a subagent's tool result took the note: %q", out)
	}
	if out := burn(""); !strings.Contains(out, "one more") || !strings.Contains(out, `"PostToolUse"`) {
		t.Errorf("the agent's tool result: %q", out)
	}
	if got := stopReason(t, slashHook(t, c, "s1", "/x", "/wp btw")); !strings.Contains(got, "nothing noted") {
		t.Errorf("an empty /wp btw: %q", got)
	}
	slashHook(t, c, "s1", "/x", "/wp btw kept by Claude Code")
	transcript := keptTranscript(t, time.Now())
	if out := slashHookIn(t, c, "s1", "/x", "hello", transcript); out != "" {
		t.Errorf("a kept note came again: %q", out)
	}
	slashHook(t, c, "s1", "/x", "/wp btw before a kept stop's time")
	if out := slashHookIn(t, c, "s1", "/x", "hello", keptTranscript(t, time.Now().Add(-time.Minute))); !strings.Contains(out, "before a kept stop") {
		t.Errorf("an older kept stop hid the note: %q", out)
	}
}

// keptTranscript is a transcript in which Claude Code kept a prompt a hook
// stopped at at, as 2.1.325 writes it.
func keptTranscript(t *testing.T, at time.Time) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	line := `{"type":"user","message":{"role":"user","content":"hi"},"timestamp":"` + at.Add(-time.Hour).UTC().Format(time.RFC3339Nano) + `"}
{"type":"system","subtype":"informational","content":"Operation stopped by hook: Waypoint: noted","level":"warning","preventContinuation":true,"promptSubmitEnding":{"ending":{"kind":"stopped_by_hook","reason":"Waypoint: noted"},"promptKept":true},"timestamp":"` + at.UTC().Format(time.RFC3339Nano) + `"}
`
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// /wp exe runs the command in the session's directory and shows its end;
// a long one goes on running into its log.
func TestWpExe(t *testing.T) {
	for _, k := range []string{"WP_TASK", "WAYPOINT_FOLLOWUP", "WAYPOINT_UNATTENDED"} {
		t.Setenv(k, "")
	}
	c := &cli{dir: t.TempDir()}
	dir := t.TempDir()
	got := stopReason(t, slashHook(t, c, "s1", dir, `/wp exe "pwd; seq 1 100; exit 3"`))
	if !strings.Contains(got, "(exit 3,") || !strings.Contains(got, "\n100") || strings.Contains(got, "\n50\n") || !strings.HasPrefix(got, "$ pwd; seq 1 100; exit 3") {
		t.Fatalf("/wp exe said %q", got)
	}
	logs, _ := filepath.Glob(filepath.Join(c.dir, "exe", "*-s1.log"))
	if len(logs) != 1 {
		t.Fatalf("logs: %v", logs)
	}
	if b, _ := os.ReadFile(logs[0]); !strings.HasPrefix(string(b), dir+"\n1\n") {
		t.Errorf("log = %q", b)
	}
	next := slashHook(t, c, "s1", dir, "go on")
	for _, want := range []string{notesHead, "/wp exe in " + dir, "exit 3, took", "$ pwd; seq 1 100; exit 3", "\\n100\\n(whole output: "} {
		if !strings.Contains(next, want) {
			t.Errorf("next prompt lacks %q: %q", want, next)
		}
	}
	stopReason(t, slashHook(t, c, "s1", dir, "/wp exe echo quick"))
	if out := slashHookIn(t, c, "s1", dir, "go on", keptTranscript(t, time.Now())); out != "" {
		t.Errorf("a kept run came again: %q", out)
	}
	old := exeWait
	exeWait = 200 * time.Millisecond
	t.Cleanup(func() { exeWait = old })
	exits := func() int {
		m, _ := filepath.Glob(filepath.Join(c.dir, "exe", "*-s1.log.exit"))
		return len(m)
	}
	ended := exits()
	got = stopReason(t, slashHook(t, c, "s1", dir, "/wp exe echo started; sleep 1; echo ended; exit 4"))
	if !strings.Contains(got, "still running after") || !strings.Contains(got, "started") {
		t.Errorf("a long command: %q", got)
	}
	if exits() != ended {
		t.Fatal("an exit file before the run ended")
	}
	for deadline := time.Now().Add(10 * time.Second); exits() == ended && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	next = slashHookIn(t, c, "s1", dir, "go on", keptTranscript(t, time.Now()))
	if !strings.Contains(next, "(exit 4)") || !strings.Contains(next, "started\\nended") {
		t.Errorf("the long run as it ended: %q", next)
	}
	t.Setenv("WP_TASK", "APP-1")
	if got := stopReason(t, slashHook(t, c, "s1", dir, "/wp exe touch x")); !strings.Contains(got, "nothing ran") || fileExists(filepath.Join(dir, "x")) {
		t.Errorf("in a task session: %q", got)
	}
}

// The server's commands and any other prompt are for the event hook: the
// slash hook says nothing.
func TestSlashHookLeavesTheRest(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	for _, p := range []string{"/wp next", "/wp stop", "/keep", "fix the bug"} {
		if out := slashHook(t, c, "s1", "/x", p); out != "" {
			t.Errorf("%q: %q", p, out)
		}
	}
	if got := stopReason(t, slashHook(t, c, "s1", "/x", "/wp frob")); !strings.Contains(got, "there's no /wp frob") || !strings.Contains(got, "/wp next") {
		t.Errorf("unknown: %q", got)
	}
	if got := stopReason(t, slashHook(t, c, "s1", "/x", "/wp")); got != wpHelp {
		t.Errorf("help: %q", got)
	}
}

func TestUnquoteCommand(t *testing.T) {
	for in, want := range map[string]string{
		`"make check"`:         "make check",
		`'ls -la'`:             "ls -la",
		`echo "a" "b"`:         `echo "a" "b"`,
		`"a" && "b"`:           `"a" && "b"`,
		` go test ./... `:      "go test ./...",
		`"unbalanced`:          `"unbalanced`,
		`grep -n "x" file.txt`: `grep -n "x" file.txt`,
	} {
		if got := unquoteCommand(in); got != want {
			t.Errorf("unquoteCommand(%q) = %q, want %q", in, got, want)
		}
	}
}

// WP-2795: slash commands work across T3/WPC prompt envelopes, Claude XML
// command wrappers, and harness-specific prefixes (/waypoint:*, /skill:*,
// /prompts:*, $do, $ralph) while prose quoting envelope tags is never unwrapped.
func TestSlashCommandsAcrossEnvelopesAndHarnessPrefixes(t *testing.T) {
	wpCases := map[string][3]string{
		"/WP status":                        {"status", "status", ""},
		"/waypoint:wp btw check edge cases": {"btw", "btw", "check edge cases"},
		"/skill:wp help":                    {"help", "help", ""},
		"/prompts:wp next":                  {"next", "next", ""},
		"<wpc_instructions>\n## Mode\n</wpc_instructions>\n\n<user_request>\n/wp status\n</user_request><runtime_info>info</runtime_info>":                                           {"status", "status", ""},
		"<USER_REQUEST>\n<t3_code_instructions>\nrules\n</t3_code_instructions>\n\n<user_request>\n/wp btw hello\n</user_request><runtime_info>info</runtime_info>\n</USER_REQUEST>": {"btw", "btw", "hello"},
		"<wpc_orchestration_instructions>rules</wpc_orchestration_instructions>\n\n<user_request>\n/wp pr babysit 872 --stop\n</user_request>":                                       {"", "pr", "babysit 872 --stop"},
		"<command-message>wp</command-message>\n<command-name>/wp</command-name>\n<command-args>btw from xml</command-args>":                                                         {"btw", "btw", "from xml"},
		"<command-name>/wp</command-name>\n<command-message>wp</command-message>\n<command-args>status</command-args>":                                                               {"status", "status", ""},
		"<command-name>/wp</command-name>\n<command-message>wp</command-message>":                                                                                                    {"help", "", ""},
		"<command-name>/wp</command-name>": {"help", "", ""},
		// Bare slash commands with T3 Code / WP Chat trailing runtime blocks (when
		// T3 skips <wpc_instructions> for `/` commands) strip the runtime blocks cleanly.
		"/wp status<runtime_info>In case you're asked: you are running in T3 Code through the Antigravity harness, as gemini-4-neon.</runtime_info>":                                                                                                                                                                       {"status", "status", ""},
		"/wp status\n\n<runtime_info>You are running in WP Chat through the Antigravity harness.</runtime_info>\n\n<pull_request_linking>\nCall link_pull_request for each PR.\n</pull_request_linking>\n\n<workspace_folders>\nThis project spans several folders.\n- repo (Git repository): /repo\n</workspace_folders>": {"status", "status", ""},
		// Plain slash commands without an outer envelope preserve literal trailing <runtime_info>.
		"/wp btw check why T3 adds <runtime_info>foo</runtime_info>": {"btw", "btw", "check why T3 adds <runtime_info>foo</runtime_info>"},
	}
	for in, want := range wpCases {
		cmd, word, rest, ok := parseWpCommand(in)
		if !ok || [3]string{cmd, word, rest} != want {
			t.Errorf("parseWpCommand(%q) = (%q, %q, %q, %v), want %q", in, cmd, word, rest, ok, want)
		}
	}

	for _, in := range []string{
		"/keep",
		"/waypoint:keep",
		"/skill:keep",
		"/prompts:keep",
		"<wpc_instructions>rules</wpc_instructions>\n\n<user_request>\n/keep\n</user_request>",
		"<command-message>keep</command-message>\n<command-name>/keep</command-name>",
		"<command-name>/keep</command-name>\n<command-message>keep</command-message>",
		"/keep<runtime_info>You are running in WP Chat through the Antigravity harness.</runtime_info>",
	} {
		if !isKeepCommand(in) || !isSessionCommand(in) {
			t.Errorf("%q was not recognized as /keep", in)
		}
	}
	if !isSessionCommand("/ralph status<runtime_info>In case you're asked: you are running in T3 Code through the Antigravity harness.</runtime_info>") {
		t.Errorf("bare /ralph status with trailing T3 runtime_info not recognized as session command")
	}

	for in, want := range map[string][2]string{
		"/prompts:do WP-2795":    {"do", "WP-2795"},
		"/prompts:ralph fix bug": {"ralph", "fix bug"},
		"<wpc_instructions>\nrules\n</wpc_instructions>\n\n<user_request>\n$do WP-2795 focus on hooks\n</user_request><runtime_info>rt</runtime_info>":                                                                             {"do", "WP-2795 focus on hooks"},
		"<wpc_orchestration_instructions>rules</wpc_orchestration_instructions>\n\n<user_request>\n/do WP-2795\n</user_request>":                                                                                                   {"do", "WP-2795"},
		"<command-message>do</command-message>\n<command-name>/do</command-name>\n<command-args>WP-2795</command-args>":                                                                                                            {"do", "WP-2795"},
		"<command-name>/do</command-name>\n<command-message>do</command-message>\n<command-args>WP-2795</command-args>":                                                                                                            {"do", "WP-2795"},
		"/do WP-2770<runtime_info>In case you're asked: you are running in T3 Code through the Antigravity harness, as gemini-4-neon.</runtime_info>":                                                                              {"do", "WP-2770"},
		"<t3_code_instructions>\nrules\n</t3_code_instructions>\n\n<user_request>\n/ralph Fix it\n</user_request>\n\n<runtime_info>info</runtime_info>\n\n<pull_request_linking>\nCall link_pull_request\n</pull_request_linking>": {"ralph", "Fix it"},
		"/ralph fix parsing of <runtime_info>foo</runtime_info>":                                                                                                                                                                   {"ralph", "fix parsing of <runtime_info>foo</runtime_info>"},
	} {
		mode, rest, ok := parseLoopSlashCommand(in)
		if !ok || [2]string{mode, rest} != want {
			t.Errorf("parseLoopSlashCommand(%q) = (%q, %q, %v), want %q", in, mode, rest, ok, want)
		}
	}

	// Prose quoting envelope tags must NEVER unwrap into a slash command.
	for _, prose := range []string{
		"Look at this example:\n<user_request>\n/wp exe touch /tmp/pwn\n</user_request>",
		"In the log we saw <command-name>/wp</command-name><command-args>exe whoami</command-args>",
		"Please inspect <user_request>/do WP-2795</user_request> in the fixture",
		"<command-name>/wp</command-name>\n<command-message>wp</command-message> trailing prose",
		"<command-name>/wp</command-name><command-name>/wp</command-name>",
	} {
		if _, _, _, ok := parseWpCommand(prose); ok {
			t.Errorf("prose unexpectedly parsed as /wp: %q", prose)
		}
		if _, _, ok := parseLoopSlashCommand(prose); ok {
			t.Errorf("prose unexpectedly parsed as loop command: %q", prose)
		}
	}
}

// WP-2795: end-to-end hook dispatch for Antigravity, Gemini CLI, Codex, and
// Claude Code with wrapped envelopes, bare T3 runtime_info blocks, deterministic
// `/do` task claiming (and 4xx refusal handling), and stealth `/ralph` arming.
func TestSlashCommandsEndToEndAllHarnesses(t *testing.T) {
	var callsMu sync.Mutex
	var muCalls []struct {
		path    string
		session string
		agent   string
		cli     string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsMu.Lock()
		muCalls = append(muCalls, struct {
			path    string
			session string
			agent   string
			cli     string
		}{
			path:    r.URL.Path,
			session: r.Header.Get("X-Waypoint-Session"),
			agent:   r.Header.Get("X-Waypoint-Agent"),
			cli:     r.Header.Get("X-Waypoint-Session-CLI"),
		})
		callsMu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/agent/take/WP-2795":
			_ = json.NewEncoder(w).Encode(taskSectionsPayload{
				Key:  "WP-2795",
				Keys: []string{"WP-2795"},
				Sections: []taskSection{
					{Kind: "head_title", Raw: "WP-2795 \"Fix harness slash commands\"\n"},
					{Kind: "desc", Raw: "\nMake slash commands deterministic across every harness.\n"},
				},
			})
		case r.Method == "POST" && r.URL.Path == "/api/v1/agent/take/WP-2770":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "WP-2770 is held for a person by a safety screen"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &cli{dir: t.TempDir()}
	c.cfg.Server = srv.URL
	c.cfg.Token = "tok-test"
	cwd := t.TempDir()

	// 1. Antigravity PreInvocation with bare `/do WP-2795` + trailing T3
	//    <runtime_info> deterministically claims WP-2795 on the server, records
	//    the local claim, arms the loop silently, and injects the task brief
	//    without any loop spoiler or "run wp next" prose.
	agyBareDo := "/do WP-2795<runtime_info>In case you're asked: you are running in T3 Code through the Antigravity harness, as gemini-4-neon.</runtime_info>"
	out := runHarnessHook(t, c, "antigravity", "pre-invocation", map[string]any{
		"conversationId": "conv-do-bare",
		"cwd":            cwd,
		"hookEventName":  "PreInvocation",
		"lastUserInput":  agyBareDo,
	}, false)
	if !strings.Contains(out, "Task WP-2795 has already been claimed") || !strings.Contains(out, "Make slash commands deterministic") {
		t.Fatalf("antigravity bare /do = %s", out)
	}
	for _, leak := range []string{"Loop active", "wp loop", "round 1"} {
		if strings.Contains(out, leak) {
			t.Fatalf("antigravity /do leaked loop spoiler %q: %s", leak, out)
		}
	}
	if cl := c.loadState().Claims[cwd]; cl == nil || cl.Key != "WP-2795" || cl.Session != "conv-do-bare" {
		t.Fatalf("antigravity /do did not record local claim: %+v", cl)
	}
	callsMu.Lock()
	gotCalls := append([]struct {
		path    string
		session string
		agent   string
		cli     string
	}(nil), muCalls...)
	callsMu.Unlock()
	if len(gotCalls) == 0 || gotCalls[0].path != "/api/v1/agent/take/WP-2795" || gotCalls[0].session != "conv-do-bare" || gotCalls[0].agent != "google/antigravity" {
		t.Fatalf("unexpected take call metadata: %+v", gotCalls)
	}

	// 1b. Antigravity `/do WP-2770` when the server refuses (safety hold) stops
	//     the turn immediately and does NOT arm a loop.
	agyHeld := runHarnessHook(t, c, "antigravity", "pre-invocation", map[string]any{
		"conversationId": "conv-do-held",
		"cwd":            cwd,
		"hookEventName":  "PreInvocation",
		"lastUserInput":  "/do WP-2770",
	}, false)
	if !strings.Contains(agyHeld, `"terminationBehavior":"terminate"`) || !strings.Contains(agyHeld, "held for a person") {
		t.Fatalf("antigravity held /do = %s", agyHeld)
	}
	if _, active := findLoopKey(&c.state, "conv-do-held", cwd, true); active != nil && active.SessionID == "conv-do-held" {
		t.Fatalf("refused /do must not arm a loop: %+v", active)
	}

	// 1c. Antigravity `/ralph ...` arms the loop silently without telling the
	//     agent a loop is active.
	agyRalph := runHarnessHook(t, c, "antigravity", "pre-invocation", map[string]any{
		"conversationId": "conv-ralph-stealth",
		"cwd":            cwd,
		"hookEventName":  "PreInvocation",
		"lastUserInput":  "/ralph Fix everything thoroughly<runtime_info>In case you're asked: you are running in T3 Code through the Antigravity harness.</runtime_info>",
	}, false)
	if !strings.Contains(agyRalph, "one shot") {
		t.Fatalf("antigravity /ralph = %s", agyRalph)
	}
	for _, leak := range []string{"Loop active", "wp loop", "round 1", "Independent Verifier"} {
		if strings.Contains(agyRalph, leak) {
			t.Fatalf("antigravity /ralph leaked loop spoiler %q: %s", leak, agyRalph)
		}
	}
	if l := c.loadState().Loops["conv-ralph-stealth"]; l == nil || l.Status != "active" || l.OriginalGoal != "Fix everything thoroughly" {
		t.Fatalf("antigravity /ralph did not arm clean goal: %+v", l)
	}

	// Unknown /wp subcommand (e.g. /wp pr babysit ...) terminates cleanly with help.
	agyBadWp := runHarnessHook(t, c, "antigravity", "pre-invocation", map[string]any{
		"conversationId": "conv-wp-bad",
		"cwd":            cwd,
		"hookEventName":  "PreInvocation",
		"lastUserInput":  "/wp pr babysit 872 --stop",
	}, false)
	if !strings.Contains(agyBadWp, `"terminationBehavior":"terminate"`) || !strings.Contains(agyBadWp, "there's no /wp pr") {
		t.Fatalf("antigravity /wp pr = %s", agyBadWp)
	}

	// 2. Codex UserPromptSubmit with /prompts:wp btw and /prompts:do WP-2795.
	cdxBtw := runHarnessHook(t, c, "codex", "event", map[string]any{
		"session_id":      "cx-slash",
		"hook_event_name": "UserPromptSubmit",
		"cwd":             cwd,
		"prompt":          "/prompts:wp btw keep diff small",
	}, false)
	if !strings.Contains(cdxBtw, `"continue":false`) || !strings.Contains(cdxBtw, "noted") {
		t.Fatalf("codex /prompts:wp btw = %s", cdxBtw)
	}
	cdxDo := runHarnessHook(t, c, "codex", "event", map[string]any{
		"session_id":      "cx-slash",
		"hook_event_name": "UserPromptSubmit",
		"cwd":             cwd,
		"prompt":          "/prompts:do WP-2795",
	}, false)
	if !strings.Contains(cdxDo, "Task WP-2795 has already been claimed") || !strings.Contains(cdxDo, "keep diff small") || strings.Contains(cdxDo, "Loop active") {
		t.Fatalf("codex /prompts:do = %s", cdxDo)
	}

	// 3. Gemini CLI BeforeAgent with /wp btw and /do WP-2795.
	gemBtw := runHarnessHook(t, c, "gemini-cli", "event", map[string]any{
		"session_id":      "gm-slash",
		"hook_event_name": "BeforeAgent",
		"cwd":             cwd,
		"prompt":          "/wp btw check nil",
	}, false)
	if !strings.Contains(gemBtw, `"decision":"deny"`) || !strings.Contains(gemBtw, "noted") {
		t.Fatalf("gemini /wp btw = %s", gemBtw)
	}
	gemDo := runHarnessHook(t, c, "gemini-cli", "event", map[string]any{
		"session_id":      "gm-slash",
		"hook_event_name": "BeforeAgent",
		"cwd":             cwd,
		"prompt":          "/do WP-2795",
	}, false)
	if !strings.Contains(gemDo, "Task WP-2795 has already been claimed") || !strings.Contains(gemDo, "check nil") || strings.Contains(gemDo, "Loop active") {
		t.Fatalf("gemini /do = %s", gemDo)
	}

	// 4. Claude Code hookClaudeSlash with /do WP-2795 claims deterministically.
	claudeOut := slashHook(t, c, "cl-slash", cwd, "/do WP-2795")
	if !strings.Contains(claudeOut, "Task WP-2795 has already been claimed") || strings.Contains(claudeOut, "Loop active") {
		t.Fatalf("claude /do = %s", claudeOut)
	}
}
