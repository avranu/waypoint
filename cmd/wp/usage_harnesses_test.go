package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolateHarnessEnv(t *testing.T, home string) {
	t.Helper()
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })
	for _, k := range []string{
		"CLAUDE_CONFIG_DIR",
		"ANTIGRAVITY_APPDATA_DIR",
		"ANTIGRAVITY_APP_DATA_DIR",
		"CODEX_HOME",
		"GEMINI_CLI_HOME",
		"WP_OPENCODE_DB",
		"XDG_DATA_HOME",
		"WAYPOINT_TRANSCRIPT",
		"WAYPOINT_SESSION",
		"ANTIGRAVITY_CONVERSATION_ID",
		"T3CODE_THREAD_ID",
		"GEMINI_SESSION_ID",
		"CODEX_THREAD_ID",
		"OPENCODE_SESSION_ID",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("HOME", home)
}

func writeTestAgyFixture(t *testing.T, home, convID, subID, cwd string, ts time.Time) (mainPath, subPath string) {
	t.Helper()
	brain := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "prov1", "antigravity-acp", "brain")
	mainPath = filepath.Join(brain, convID, ".system_generated", "logs", "transcript.jsonl")
	subPath = filepath.Join(brain, subID, ".system_generated", "logs", "transcript.jsonl")
	ts1 := ts.Format(time.RFC3339)
	ts2 := ts.Add(2 * time.Minute).Format(time.RFC3339)

	// Rewritten step_index 1 (last line wins) + step 2 with tool_calls (wp ship) + step 3 GENERIC exit_code:0.
	mainBody := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","created_at":"` + ts1 + `","content":"<USER_REQUEST><t3_code_instructions>boilerplate</t3_code_instructions><user_request>fix multi-harness usage</user_request></USER_REQUEST>"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"` + ts1 + `","model":"gemini-4-neon-high","input_tokens":10000,"cache_read_tokens":50000,"output_tokens":200,"thinking_tokens":100,"total_tokens":60300,"tool_calls":[{"name":"read_file","args":{"Path":"\"cmd/wp/usage_where.go\""}}]}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"` + ts1 + `","model":"gemini-4-neon-high","input_tokens":100000,"cache_read_tokens":400000,"output_tokens":2000,"thinking_tokens":1000,"total_tokens":503000,"tool_calls":[{"name":"read_file","args":{"Path":"\"cmd/wp/usage_where.go\""}},{"name":"run_command","args":{"CommandLine":"\"go test ./cmd/wp/...\""}}]}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"` + ts2 + `","model":"gemini-4-neon-high","input_tokens":50000,"cache_read_tokens":200000,"output_tokens":1000,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"wp ship -m done\""}}]}`,
		`{"step_index":3,"type":"GENERIC","status":"DONE","exit_code":0,"created_at":"` + ts2 + `"}`,
	}, "\n") + "\n"
	whWrite(t, mainPath, mainBody)

	subBody := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"` + ts2 + `","model":"gemini-3.8-flash","input_tokens":200000,"cache_read_tokens":0,"output_tokens":10000}` + "\n"
	whWrite(t, subPath, subBody)

	dbPath := filepath.Join(filepath.Dir(brain), "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text, workspace_uris text, parent_conversation_id text, agent_name text)`); err != nil {
		t.Fatal(err)
	}
	uris, _ := json.Marshal([]string{"file://" + cwd})
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, '', '')`, convID, "Fix WP-2852", string(uris)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, ?, 'research')`, subID, "Research parsers", string(uris), convID); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	return mainPath, subPath
}

func writeTestCodexFixture(t *testing.T, home, threadID, cwd string, ts time.Time) string {
	t.Helper()
	p := filepath.Join(home, ".codex", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-00-00-"+threadID+".jsonl")
	ts1 := ts.Format(time.RFC3339)
	ts2 := ts.Add(3 * time.Minute).Format(time.RFC3339)
	ts3 := ts.Add(4 * time.Minute).Format(time.RFC3339)
	// Includes a duplicate token_count event with identical total_token_usage that MUST NOT be double-counted.
	lines := []string{
		`{"timestamp":"` + ts1 + `","type":"session_meta","payload":{"id":"` + threadID + `","cwd":"` + cwd + `","cli_version":"0.2.0"}}`,
		`{"timestamp":"` + ts1 + `","type":"turn_context","payload":{"cwd":"` + cwd + `","model":"gpt-oss-120b","effort":"high"}}`,
		`{"timestamp":"` + ts1 + `","type":"event_msg","payload":{"type":"user_message","message":"investigate codex usage"}}`,
		`{"timestamp":"` + ts1 + `","type":"response_item","payload":{"type":"function_call","call_id":"call_1","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}"}}`,
		`{"timestamp":"` + ts1 + `","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500000,"cached_input_tokens":300000,"output_tokens":10000,"reasoning_output_tokens":2000,"total_tokens":510000},"total_token_usage":{"input_tokens":500000,"cached_input_tokens":300000,"output_tokens":10000,"reasoning_output_tokens":2000,"total_tokens":510000}}}}`,
		`{"timestamp":"` + ts2 + `","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500000,"cached_input_tokens":300000,"output_tokens":10000,"reasoning_output_tokens":2000,"total_tokens":510000},"total_token_usage":{"input_tokens":500000,"cached_input_tokens":300000,"output_tokens":10000,"reasoning_output_tokens":2000,"total_tokens":510000}}}}`,
		`{"timestamp":"` + ts3 + `","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200000,"cached_input_tokens":100000,"output_tokens":5000,"reasoning_output_tokens":0,"total_tokens":205000},"total_token_usage":{"input_tokens":700000,"cached_input_tokens":400000,"output_tokens":15000,"reasoning_output_tokens":2000,"total_tokens":715000}}}}`,
	}
	whWrite(t, p, strings.Join(lines, "\n")+"\n")
	return p
}

func writeTestOpenCodeV2Fixture(t *testing.T, home, mainID, subID, cwd string, ts time.Time) string {
	t.Helper()
	dbPath := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session_v2 (id text PRIMARY KEY, project_id text, parent_id text, slug text, directory text, title text, version text, agent text, model text, cost real DEFAULT 0, tokens_input integer DEFAULT 0, tokens_output integer DEFAULT 0, tokens_reasoning integer DEFAULT 0, tokens_cache_read integer DEFAULT 0, tokens_cache_write integer DEFAULT 0, time_created integer, time_updated integer)`,
		`CREATE TABLE session_message (id text PRIMARY KEY, session_id text, type text, seq integer, time_created integer, time_updated integer, data text)`,
		`CREATE TABLE session_part (message_id text, session_id text, ordinal integer, type text, call_id text, time_created integer, time_updated integer, data text)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t0 := ts.UnixMilli()
	t1 := ts.Add(2 * time.Minute).UnixMilli()
	if _, err := db.Exec(`INSERT INTO session_v2 (id, parent_id, directory, title, agent, model, time_created, time_updated) VALUES (?, '', ?, 'OpenCode main', 'build', '{"id":"claude-sonnet-5-5","providerID":"anthropic"}', ?, ?)`, mainID, cwd, t0, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_v2 (id, parent_id, directory, title, agent, model, time_created, time_updated) VALUES (?, ?, ?, 'OpenCode sub', 'explore', '{"id":"claude-haiku-5-5","providerID":"anthropic"}', ?, ?)`, subID, mainID, cwd, t1, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_message VALUES ('m_u1', ?, 'user', 1, ?, ?, '{"text":"audit opencode usage"}')`, mainID, t0, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_message VALUES ('m_a1', ?, 'assistant', 2, ?, ?, '{"model":{"id":"claude-sonnet-5-5","providerID":"anthropic"},"cost":0,"tokens":{"input":100000,"output":2000,"reasoning":1000,"cache":{"read":500000,"write":0}},"time":{"created":`+jsonInt(t0)+`,"completed":`+jsonInt(t1)+`}}')`, mainID, t0, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_part VALUES ('m_a1', ?, 1, 'tool', 'call_oc1', ?, ?, '{"type":"tool","name":"bash","state":{"status":"completed","input":{"command":"go test ./cmd/wp/..."}}}')`, mainID, t0, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_message VALUES ('m_s1', ?, 'assistant', 1, ?, ?, '{"model":{"id":"claude-haiku-5-5","providerID":"anthropic"},"cost":0,"tokens":{"input":200000,"output":5000,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":`+jsonInt(t1)+`,"completed":`+jsonInt(t1)+`}}')`, subID, t1, t1); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	return dbPath
}

func writeTestGeminiCLIFixture(t *testing.T, home, sessID, cwd string, ts time.Time) string {
	t.Helper()
	sum := sha256.Sum256([]byte(cwd))
	projDir := filepath.Join(home, ".gemini", "tmp", hex.EncodeToString(sum[:]))
	whWrite(t, filepath.Join(projDir, ".project_root"), cwd+"\n")
	p := filepath.Join(projDir, "chats", "session-2026-12-25-"+sessID+".json")
	doc := map[string]any{
		"sessionId":   sessID,
		"projectHash": hex.EncodeToString(sum[:]),
		"startTime":   ts.Format(time.RFC3339),
		"lastUpdated": ts.Add(3 * time.Minute).Format(time.RFC3339),
		"messages": []any{
			map[string]any{"id": "g1", "timestamp": ts.Format(time.RFC3339), "type": "user", "content": "check gemini cli usage"},
			map[string]any{
				"id":        "g2",
				"timestamp": ts.Add(2 * time.Minute).Format(time.RFC3339),
				"type":      "gemini",
				"model":     "gemini-4-carbon",
				"content":   "done",
				"toolCalls": []any{
					map[string]any{"id": "gt1", "name": "run_shell_command", "args": map[string]any{"command": "git status"}, "status": "success"},
				},
				"tokens": map[string]any{
					"input":    200000,
					"cached":   100000,
					"output":   1000,
					"thoughts": 500,
					"tool":     0,
					"total":    201500,
				},
			},
		},
	}
	b, _ := json.Marshal(doc)
	whWrite(t, p, string(b))
	return p
}

func TestReportUsageSupportsAllHarnessesWithoutClaudeDir(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	// Deliberately do NOT create ~/.claude/projects to reproduce WP-2852 live failure.
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-30 * time.Minute)

	writeTestAgyFixture(t, home, "conv-1111", "sub-2222", "/work/waypoint", ts)
	writeTestCodexFixture(t, home, "thread-3333", "/work/codexrepo", ts)
	writeTestOpenCodeV2Fixture(t, home, "ses_oc_4444", "ses_oc_sub_5555", "/work/ocrepo", ts)
	writeTestGeminiCLIFixture(t, home, "sess-6666", "/work/gemrepo", ts)

	var out bytes.Buffer
	c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("wp report usage --since 2h failed without ~/.claude/projects: %v", err)
	}
	var rep whReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out.String())
	}

	// Expected calls:
	// - Antigravity: 2 main steps (step 1 rewritten, step 2) + 1 subagent step = 3
	// - Codex: 2 unique token_count events (duplicate skipped) = 2
	// - OpenCode: 1 main assistant + 1 subagent assistant = 2
	// - Gemini CLI: 1 gemini message = 1
	// Total = 8 calls, 4 sessions (main + subagents grouped under their parent session).
	if rep.Calls != 8 {
		t.Fatalf("calls = %d, want 8 (models=%+v)", rep.Calls, rep.Models)
	}
	if rep.Sessions != 4 {
		t.Fatalf("sessions = %d, want 4", rep.Sessions)
	}

	// Verify exact list-price dollar math across all 4 harnesses:
	// Antigravity:
	//   step 1 (gemini-4-neon: 2.5/15/0.25): in=100k ($0.25) + cr=400k ($0.10) + out=3k ($0.045) = $0.395
	//   step 2 (gemini-4-neon): in=50k ($0.125) + cr=200k ($0.05) + out=1k ($0.015) = $0.190
	//   sub (gemini-3.8-flash: 0.3/2.5/0.03): in=200k ($0.06) + out=10k ($0.025) = $0.085
	//   subtotal = $0.670
	// Codex (gpt-oss-120b: 0.2/0.8/0.02):
	//   call 1: uncached=200k ($0.04) + cr=300k ($0.006) + out=10k ($0.008) = $0.054
	//   call 2: uncached=100k ($0.02) + cr=100k ($0.002) + out=5k ($0.004) = $0.026
	//   subtotal = $0.080
	// OpenCode:
	//   main (claude-sonnet-5-5: 2/10/0.1): in=100k ($0.20) + cr=500k ($0.05) + out=3k ($0.03) = $0.280
	//   sub (claude-haiku-5-5: 0.1/0.5/0.01, 5x long-context tier at 200k > 100k): (in=200k $0.02 + out=5k $0.0025) * 5 = $0.1125
	//   subtotal = $0.3925
	// Gemini CLI (gemini-4-carbon: 1.25/10/0.125):
	//   call 1: uncached=100k ($0.125) + cr=100k ($0.0125) + out=1.5k ($0.015) = $0.1525
	// Total = 0.670 + 0.080 + 0.3925 + 0.1525 = $1.295
	wantCost := 1.295
	if math.Abs(rep.Cost-wantCost) > 1e-6 {
		t.Fatalf("total cost = %.6f, want %.6f (harnesses=%+v models=%+v)", rep.Cost, wantCost, rep.Harnesses, rep.Models)
	}

	gotHarness := map[string]whGroupRow{}
	for _, h := range rep.Harnesses {
		gotHarness[h.Name] = h
	}
	for name, want := range map[string]float64{
		"antigravity": 0.670,
		"codex":       0.080,
		"opencode":    0.3925,
		"gemini-cli":  0.1525,
	} {
		if math.Abs(gotHarness[name].Cost-want) > 1e-6 {
			t.Errorf("harness %s cost = %.6f, want %.6f (row=%+v)", name, gotHarness[name].Cost, want, gotHarness[name])
		}
	}

	// Verify Antigravity wp ship detection carried into phase stats and prompt was unwrapped.
	if rep.Phase.Shipped != 1 || rep.Phase.Ships != 1 {
		t.Errorf("phase = %+v, want 1 shipped session with 1 ship from Antigravity", rep.Phase)
	}
	foundUnwrapped := false
	for _, top := range rep.Top {
		if top.Harness == "antigravity" && top.Prompt == "fix multi-harness usage" {
			foundUnwrapped = true
		}
	}
	if !foundUnwrapped {
		t.Errorf("expected unwrapped Antigravity prompt in Top sessions: %+v", rep.Top)
	}

	// Verify human text output renders harness breakdown cleanly.
	txt := whereText(&rep)
	for _, want := range []string{"By harness", "antigravity", "codex", "opencode", "gemini-cli"} {
		if !strings.Contains(txt, want) {
			t.Errorf("whereText missing %q:\n%s", want, txt)
		}
	}
}

func TestReportUsageAllFiveHarnessesAndDirIsolation(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-15 * time.Minute)

	// 1. Claude Code fixture
	var w whLines
	w.user(ts.Format(time.RFC3339), "fix claude bug")
	w.call(ts.Add(time.Minute).Format(time.RFC3339), "m1", "r1", "claude-sonnet-5-5", 1000)
	claudeRoot := filepath.Join(home, ".claude")
	whWrite(t, filepath.Join(claudeRoot, "projects", "-work-proj", "claude-sess-1.jsonl"), w.b.String())

	// 2. Non-Claude harnesses
	writeTestAgyFixture(t, home, "conv-a", "sub-a", "/work/waypoint", ts)
	writeTestCodexFixture(t, home, "thread-c", "/work/codexrepo", ts)
	writeTestGeminiCLIFixture(t, home, "sess-g", "/work/gemrepo", ts)

	// 3. OpenCode legacy schema (session/message/part)
	dbPath := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session (id text PRIMARY KEY, project_id text, parent_id text, slug text, directory text, title text, version text, agent text, model text, cost real DEFAULT 0, tokens_input integer DEFAULT 0, tokens_output integer DEFAULT 0, tokens_reasoning integer DEFAULT 0, tokens_cache_read integer DEFAULT 0, tokens_cache_write integer DEFAULT 0, time_created integer, time_updated integer)`,
		`CREATE TABLE message (id text PRIMARY KEY, session_id text, time_created integer, time_updated integer, data text)`,
		`CREATE TABLE part (id text PRIMARY KEY, message_id text, session_id text, time_created integer, time_updated integer, data text)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t0 := ts.UnixMilli()
	if _, err := db.Exec(`INSERT INTO session (id, directory, title, agent, model, time_created, time_updated) VALUES ('ses_legacy', '/work/legacy', 'Legacy OC', 'build', 'claude-haiku-5-5', ?, ?)`, t0, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message VALUES ('ml1', 'ses_legacy', ?, ?, '{"role":"assistant","modelID":"claude-haiku-5-5","providerID":"anthropic","tokens":{"input":100000,"output":2000,"reasoning":0,"cache":{"read":0,"write":0}}}')`, t0, t0); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Default scan (no --dir) sees all 5 harnesses.
	var out bytes.Buffer
	c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("default scan failed: %v", err)
	}
	var allRep whReport
	if err := json.Unmarshal(out.Bytes(), &allRep); err != nil {
		t.Fatal(err)
	}
	if len(allRep.Harnesses) != 5 {
		t.Fatalf("harnesses count = %d (%+v), want 5", len(allRep.Harnesses), allRep.Harnesses)
	}

	// Explicit --dir scans ONLY that Claude Code directory.
	out.Reset()
	if err := cmdReportUsage(c, []string{"--dir", claudeRoot, "--since", "2h", "--json"}); err != nil {
		t.Fatalf("--dir scan failed: %v", err)
	}
	var dirRep whReport
	if err := json.Unmarshal(out.Bytes(), &dirRep); err != nil {
		t.Fatal(err)
	}
	if dirRep.Sessions != 1 || dirRep.Calls != 1 || len(dirRep.Harnesses) != 1 || dirRep.Harnesses[0].Name != "claude" {
		t.Fatalf("--dir leaked non-claude harnesses: sessions=%d calls=%d harnesses=%+v", dirRep.Sessions, dirRep.Calls, dirRep.Harnesses)
	}

	// Legacy OpenCode session lookup works via --session too.
	out.Reset()
	if err := cmdReportUsage(c, []string{"--session", "ses_legacy", "--json"}); err != nil {
		t.Fatalf("legacy opencode --session failed: %v", err)
	}
	var legBurn burnReport
	if err := json.Unmarshal(out.Bytes(), &legBurn); err != nil {
		t.Fatal(err)
	}
	// claude-haiku-5-5 (0.1/0.5): 100k in ($0.01) + 2k out ($0.001) = $0.011
	if legBurn.Calls != 1 || math.Abs(legBurn.Cost-0.011) > 1e-6 {
		t.Fatalf("legacy opencode burn = %+v, want 1 call / $0.011", legBurn)
	}
}

func TestReportUsageSessionSupportsAllHarnesses(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-20 * time.Minute)

	writeTestAgyFixture(t, home, "conv-1111", "sub-2222", "/work/waypoint", ts)
	writeTestCodexFixture(t, home, "thread-3333", "/work/codexrepo", ts)
	writeTestOpenCodeV2Fixture(t, home, "ses_oc_4444", "ses_oc_sub_5555", "/work/ocrepo", ts)
	gemPath := writeTestGeminiCLIFixture(t, home, "sess-6666", "/work/gemrepo", ts)

	runSession := func(args ...string) burnReport {
		t.Helper()
		var out bytes.Buffer
		c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(c, append([]string{"--json"}, args...)); err != nil {
			t.Fatalf("cmdReportUsage(%v): %v", args, err)
		}
		var rep burnReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal burnReport(%v): %v\n%s", args, err, out.String())
		}
		return rep
	}

	// 1. Antigravity: bare UUID AND agy- prefixed ID, including child subagent from conversation_summaries.db.
	for _, id := range []string{"conv-1111", "agy-conv-1111"} {
		rep := runSession("--session", id)
		if rep.Calls != 3 || len(rep.Agents) != 2 || math.Abs(rep.Cost-0.670) > 1e-6 {
			t.Errorf("antigravity --session %s: calls=%d agents=%d cost=%.6f (want 3, 2, 0.670)", id, rep.Calls, len(rep.Agents), rep.Cost)
		}
	}

	// 2. Codex: native thread ID AND codex- prefixed ID, deduplicating repeated token_count.
	for _, id := range []string{"thread-3333", "codex-thread-3333"} {
		rep := runSession("--session", id)
		if rep.Calls != 2 || math.Abs(rep.Cost-0.080) > 1e-6 {
			t.Errorf("codex --session %s: calls=%d cost=%.6f (want 2, 0.080)", id, rep.Calls, rep.Cost)
		}
	}

	// 3. OpenCode v2: bare session ID AND opencode- prefixed ID, including child subagent session.
	for _, id := range []string{"ses_oc_4444", "opencode-ses_oc_4444"} {
		rep := runSession("--session", id)
		if rep.Calls != 2 || len(rep.Agents) != 2 || math.Abs(rep.Cost-0.3925) > 1e-6 {
			t.Errorf("opencode --session %s: calls=%d agents=%d cost=%.6f (want 2, 2, 0.3925)", id, rep.Calls, len(rep.Agents), rep.Cost)
		}
	}

	// 4. Gemini CLI: session ID, gemini- prefixed ID, AND direct .json path.
	for _, id := range []string{"sess-6666", "gemini-sess-6666", gemPath} {
		rep := runSession("--session", id)
		if rep.Calls != 1 || math.Abs(rep.Cost-0.1525) > 1e-6 {
			t.Errorf("gemini-cli --session %s: calls=%d cost=%.6f (want 1, 0.1525)", id, rep.Calls, rep.Cost)
		}
	}

	// 5. Auto-detect current session by cwd when no --session ID is passed.
	c := &cli{}
	for _, tc := range []struct {
		name, cwd, wantSub string
	}{
		{"antigravity", "/work/waypoint", "conv-1111"},
		{"codex", "/work/codexrepo", "thread-3333"},
		{"opencode", "/work/ocrepo", "ses_oc_4444"},
		{"gemini-cli", "/work/gemrepo", "sess-6666"},
	} {
		got, err := c.currentTranscript("", tc.cwd)
		if err != nil || !strings.Contains(got, tc.wantSub) {
			t.Errorf("currentTranscript(cwd=%s [%s]) = %q, %v; want substring %q", tc.cwd, tc.name, got, err, tc.wantSub)
		}
	}

	// 6. ANTIGRAVITY_CONVERSATION_ID env auto-detection wins over cwd.
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-1111")
	if got, err := c.currentTranscript("", "/work/unrelated"); err != nil || !strings.Contains(got, "conv-1111") {
		t.Errorf("ANTIGRAVITY_CONVERSATION_ID auto-detect = %q, %v; want conv-1111", got, err)
	}
}

func TestReportUsageAdversarialEdgeCases(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-10 * time.Minute)
	tsStr := ts.Format(time.RFC3339)

	// 1. Claude transcript whose first prompt mentions "token_count" & "session_meta"
	//    must NOT be misclassified as Codex by --session.
	var cw whLines
	cw.user(tsStr, `check why "token_count" and "session_meta" failed in parser`)
	cw.call(ts.Add(time.Minute).Format(time.RFC3339), "cm1", "cr1", "claude-sonnet-5-5", 1000)
	claudePath := filepath.Join(home, ".claude", "projects", "-work-proj", "claude-keywords.jsonl")
	whWrite(t, claudePath, cw.b.String())

	runBurn := func(args ...string) burnReport {
		t.Helper()
		var out bytes.Buffer
		c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(c, append([]string{"--json"}, args...)); err != nil {
			t.Fatalf("cmdReportUsage(%v): %v", args, err)
		}
		var rep burnReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal burn(%v): %v\n%s", args, err, out.String())
		}
		return rep
	}

	if rep := runBurn("--session", "claude-keywords"); rep.Calls != 1 || rep.Cost <= 0 {
		t.Fatalf("Claude transcript mentioning token_count misclassified: %+v", rep)
	}

	// 2. Direct Gemini CLI .jsonl path (out-of-tree) + unknown model not priced as gemini-4-carbon.
	gemJSONL := filepath.Join(t.TempDir(), "custom-chat.jsonl")
	whWrite(t, gemJSONL, strings.Join([]string{
		`{"sessionId":"gem-jsonl-1","cwd":"/work/gemjsonl"}`,
		`{"id":"m1","timestamp":"` + tsStr + `","type":"user","content":"hello jsonl"}`,
		`{"id":"m2","timestamp":"` + ts.Add(time.Minute).Format(time.RFC3339) + `","type":"gemini","tokens":{"input":100000,"cached":0,"output":1000,"thoughts":0,"total":101000}}`,
	}, "\n")+"\n")
	if rep := runBurn("--session", gemJSONL); rep.Calls != 1 || rep.Cost != 0 {
		t.Fatalf("direct Gemini JSONL: calls=%d cost=%.6f, want 1 call / $0 (unpriced unknown model)", rep.Calls, rep.Cost)
	}

	// 3. Exported OpenCode JSONL passed directly to --session.
	ocJSONL := filepath.Join(t.TempDir(), "exported-oc.jsonl")
	whWrite(t, ocJSONL, strings.Join([]string{
		`{"type":"opencode_session","id":"ses_exp1","directory":"/work/exp","title":"Exported","model":"claude-haiku-5-5","time_created":` + jsonInt(ts.UnixMilli()) + `}`,
		`{"type":"opencode_message","id":"em1","session_id":"ses_exp1","time_created":` + jsonInt(ts.UnixMilli()) + `,"data":{"role":"user"}}`,
		`{"type":"opencode_part","id":"ep1","message_id":"em1","session_id":"ses_exp1","data":{"type":"text","text":"prompt in part"}}`,
		`{"type":"opencode_message","id":"em2","session_id":"ses_exp1","time_created":` + jsonInt(ts.Add(time.Minute).UnixMilli()) + `,"data":{"role":"assistant","modelID":"claude-haiku-5-5","providerID":"anthropic","tokens":{"input":50000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}}}}`,
	}, "\n")+"\n")
	if rep := runBurn("--session", ocJSONL); rep.Calls != 1 || math.Abs(rep.Cost-0.0055) > 1e-6 {
		t.Fatalf("exported OpenCode JSONL: calls=%d cost=%.6f, want 1 / 0.0055", rep.Calls, rep.Cost)
	}

	// 4. Custom non-.db WP_OPENCODE_DB + stale session.time_updated + CostHint scan/burn parity
	//    + failed wp ship not counted as shipped + prompt text in legacy part table.
	customDB := filepath.Join(t.TempDir(), "opencode.sqlite3")
	t.Setenv("WP_OPENCODE_DB", customDB)
	db, err := sql.Open("sqlite", customDB)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session (id text PRIMARY KEY, project_id text, parent_id text, slug text, directory text, title text, version text, agent text, model text, cost real DEFAULT 0, tokens_input integer DEFAULT 0, tokens_output integer DEFAULT 0, tokens_reasoning integer DEFAULT 0, tokens_cache_read integer DEFAULT 0, tokens_cache_write integer DEFAULT 0, time_created integer, time_updated integer)`,
		`CREATE TABLE message (id text PRIMARY KEY, session_id text, time_created integer, time_updated integer, data text)`,
		`CREATE TABLE part (id text PRIMARY KEY, message_id text, session_id text, time_created integer, time_updated integer, data text)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	oldMS := now.Add(-5 * 24 * time.Hour).UnixMilli()
	newMS := ts.UnixMilli()
	// Session row has stale time_updated (5 days ago), but message row is 10m ago!
	if _, err := db.Exec(`INSERT INTO session (id, directory, title, agent, model, time_created, time_updated) VALUES ('ses_stale', '/work/stale', 'Old Title', 'build', 'claude-unknown-9', ?, ?)`, oldMS, oldMS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message VALUES ('sm_u', 'ses_stale', ?, ?, '{"role":"user"}')`, newMS, newMS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO part VALUES ('sp_u', 'sm_u', 'ses_stale', ?, ?, '{"type":"text","text":"real prompt from part"}')`, newMS, newMS); err != nil {
		t.Fatal(err)
	}
	// Unlisted model with CostHint = $0.50 -> BOTH scan and burn must report $0.50!
	if _, err := db.Exec(`INSERT INTO message VALUES ('sm_a', 'ses_stale', ?, ?, '{"role":"assistant","modelID":"claude-unknown-9","cost":0.50,"tokens":{"input":100000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}}}')`, newMS+1000, newMS+1000); err != nil {
		t.Fatal(err)
	}
	// Failed wp ship must NOT count as shipped.
	if _, err := db.Exec(`INSERT INTO part VALUES ('sp_t', 'sm_a', 'ses_stale', ?, ?, '{"type":"tool","tool":"bash","state":{"status":"error","error":"exit 1","input":{"command":"wp ship -m broken"}}}')`, newMS+1000, newMS+1000); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 5. Codex: shell argv ["bash","-lc","wp ship -m fail"] (exit 1 -> not shipped),
	//    apply_patch raw text, and last-only token_count followed by total-only token_count (no double count).
	codexEdge := filepath.Join(home, ".codex", "sessions", "2026", "12", "25", "rollout-edge-cx1.jsonl")
	whWrite(t, codexEdge, strings.Join([]string{
		`{"timestamp":"` + tsStr + `","type":"session_meta","payload":{"id":"cx1","cwd":"/work/cxedge"}}`,
		`{"timestamp":"` + tsStr + `","type":"turn_context","payload":{"cwd":"/work/cxedge","model":"gpt-oss-120b"}}`,
		`{"timestamp":"` + tsStr + `","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"wp ship -m fail\"]}"}}`,
		`{"timestamp":"` + tsStr + `","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Exit code: 1\nfailed"}}`,
		`{"timestamp":"` + tsStr + `","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100000,"cached_input_tokens":0,"output_tokens":1000,"total_tokens":101000}}}}`,
		`{"timestamp":"` + ts.Add(time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150000,"cached_input_tokens":0,"output_tokens":2000,"total_tokens":152000}}}}`,
	}, "\n")+"\n")

	// Verify CostHint parity: burn on ses_stale == $0.50 (not vendor-dearest fallback $1.05).
	staleBurn := runBurn("--session", "ses_stale")
	if staleBurn.Calls != 1 || math.Abs(staleBurn.Cost-0.50) > 1e-6 {
		t.Fatalf("CostHint burn parity failed: calls=%d cost=%.6f assumed=%v (want 1 / 0.50)", staleBurn.Calls, staleBurn.Cost, staleBurn.AssumedPrices)
	}

	// Verify Codex last-only -> total-only delta = 150k in + 2k out total (NOT 250k in + 3k out!).
	// gpt-oss-120b (0.2/0.8): 150k in ($0.03) + 2k out ($0.0016) = $0.0316.
	cxBurn := runBurn("--session", "cx1")
	if cxBurn.Calls != 2 || math.Abs(cxBurn.Cost-0.0316) > 1e-6 {
		t.Fatalf("Codex last-only->total-only burn: calls=%d cost=%.6f (want 2 / 0.0316)", cxBurn.Calls, cxBurn.Cost)
	}

	// Verify window scan sees ses_stale (despite stale session.time_updated), keeps $0.50 CostHint,
	// extracts prompt from part, and counts 0 ships (both failed).
	var out bytes.Buffer
	c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("window scan failed: %v", err)
	}
	var rep whReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Phase.Shipped != 0 || rep.Phase.Ships != 0 {
		t.Errorf("failed wp ships must not count as shipped: phase=%+v", rep.Phase)
	}
	foundStalePrompt := false
	for _, top := range rep.Top {
		if top.Harness == "opencode" && top.Prompt == "real prompt from part" && math.Abs(top.Cost-0.50) < 1e-6 {
			foundStalePrompt = true
		}
	}
	if !foundStalePrompt {
		t.Errorf("stale-updated OpenCode session missing or wrong prompt/cost in Top: %+v", rep.Top)
	}

	// 6. Path-traversal conversation_id in Antigravity conversation_summaries.db is ignored.
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	mainAgy := filepath.Join(brain, "safe-main", ".system_generated", "logs", "transcript.jsonl")
	whWrite(t, mainAgy, `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"`+tsStr+`","model":"gemini-4-neon-high","input_tokens":1000,"output_tokens":100}`+"\n")
	adb, err := sql.Open("sqlite", filepath.Join(filepath.Dir(brain), "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adb.Exec(`CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text, workspace_uris text, parent_conversation_id text, agent_name text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := adb.Exec(`INSERT INTO conversation_summaries VALUES ('../escape', 'bad', '[]', 'safe-main', 'evil')`); err != nil {
		t.Fatal(err)
	}
	_ = adb.Close()
	if subs := antigravitySubagentFiles(mainAgy); len(subs) != 0 {
		t.Fatalf("path-traversal childID was not rejected: %+v", subs)
	}
}

func TestReportUsagePanelBoundariesAndErrors(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-10 * time.Minute)
	tsStr := ts.Format(time.RFC3339)

	// 1. All harness roots missing -> explicit error; empty non-Claude root present -> clean 0-call report.
	t.Run("missing_vs_empty_harness_roots", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)
		var out bytes.Buffer
		c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err == nil || !strings.Contains(err.Error(), "no local transcripts found") {
			t.Fatalf("all-missing roots err = %v, want 'no local transcripts found'", err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".codex", "sessions"), 0o750); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
			t.Fatalf("empty non-Claude root failed: %v", err)
		}
		var rep whReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Calls != 0 || rep.Sessions != 0 {
			t.Fatalf("empty non-Claude root report = %+v, want 0 calls / 0 sessions", rep)
		}
	})

	// 2. Codex reasoning heuristic (excluded vs included vs output=0) and decreasing cumulative reset.
	t.Run("codex_reasoning_and_reset_totals", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)
		p := filepath.Join(home, ".codex", "sessions", "2026", "12", "25", "rollout-reset-cx2.jsonl")
		whWrite(t, p, strings.Join([]string{
			`{"timestamp":"` + tsStr + `","type":"session_meta","payload":{"id":"cx2","cwd":"/work/cx2"}}`,
			`{"timestamp":"` + tsStr + `","type":"turn_context","payload":{"cwd":"/work/cx2","model":"gpt-oss-120b"}}`,
			// Call 1: total == in + out + reasoning -> reasoning excluded from output -> billable out = 1000 + 500 = 1500.
			`{"timestamp":"` + tsStr + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100000,"cached_input_tokens":0,"output_tokens":1000,"reasoning_output_tokens":500,"total_tokens":101500}}}}`,
			// Call 2: decreasing total (counter reset) without last_token_usage, with output=0 & reasoning=2000 -> billable out = 2000.
			`{"timestamp":"` + ts.Add(time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":50000,"cached_input_tokens":0,"output_tokens":0,"reasoning_output_tokens":2000,"total_tokens":52000}}}}`,
			// Call 3: monotonic advance with reasoning already included in output (total == in + out) -> delta in=50k, out=1000 (not 1400).
			`{"timestamp":"` + ts.Add(2*time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100000,"cached_input_tokens":0,"output_tokens":1000,"reasoning_output_tokens":2400,"total_tokens":101000}}}}`,
		}, "\n")+"\n")
		var out bytes.Buffer
		c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(c, []string{"--session", "cx2", "--json"}); err != nil {
			t.Fatalf("codex reset burn failed: %v", err)
		}
		var rep burnReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatal(err)
		}
		// gpt-oss-120b (0.2/0.8 per 1M):
		//   Call 1: in=100k ($0.02), out=1.5k ($0.0012) = $0.0212
		//   Call 2: in=50k ($0.01), out=2k ($0.0016) = $0.0116
		//   Call 3: in=50k ($0.01), out=1k ($0.0008) = $0.0108
		// Total = $0.0436
		if rep.Calls != 3 || math.Abs(rep.Cost-0.0436) > 1e-6 {
			t.Fatalf("codex reset/reasoning burn: calls=%d cost=%.6f, want 3 / 0.0436", rep.Calls, rep.Cost)
		}
	})

	// 3. Gemini CLI error paths (malformed, empty, oversized) and summary-only fallback vs message tokens.
	t.Run("gemini_errors_and_summary_fallback", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)
		chats := filepath.Join(home, ".gemini", "tmp", "proj1", "chats")
		badPath := filepath.Join(chats, "session-bad.json")
		whWrite(t, badPath, `{not valid json`)
		emptyPath := filepath.Join(chats, "session-empty.json")
		whWrite(t, emptyPath, "   \n")
		// Summary-only headless JSON: fires fallback once.
		sumPath := filepath.Join(chats, "session-sum.json")
		whWrite(t, sumPath, `{"sessionId":"gem-sum","lastUpdated":"`+tsStr+`","model":"gemini-3.8-flash","tokens":{"input":100000,"cached":0,"output":2000,"thoughts":0,"total":102000}}`)
		// Both messages AND top-level tokens: must NOT double-count top-level tokens.
		bothPath := filepath.Join(chats, "session-both.json")
		whWrite(t, bothPath, `{"sessionId":"gem-both","lastUpdated":"`+tsStr+`","model":"gemini-3.8-flash","tokens":{"input":100000,"cached":0,"output":2000,"total":102000},"messages":[{"id":"m1","timestamp":"`+tsStr+`","type":"gemini","model":"gemini-3.8-flash","tokens":{"input":100000,"cached":0,"output":2000,"total":102000}}]}`)

		var out bytes.Buffer
		c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(c, []string{"--session", badPath, "--json"}); err == nil {
			t.Fatal("malformed Gemini JSON should error in --session")
		}
		out.Reset()
		if err := cmdReportUsage(c, []string{"--session", emptyPath, "--json"}); err != nil {
			t.Fatalf("empty Gemini JSON should not error: %v", err)
		}
		out.Reset()
		if err := cmdReportUsage(c, []string{"--session", sumPath, "--json"}); err != nil {
			t.Fatalf("summary-only Gemini JSON failed: %v", err)
		}
		var sumRep burnReport
		if err := json.Unmarshal(out.Bytes(), &sumRep); err != nil {
			t.Fatal(err)
		}
		// gemini-3.8-flash (0.3/2.5): 100k in ($0.03) + 2k out ($0.005) = $0.035
		if sumRep.Calls != 1 || math.Abs(sumRep.Cost-0.035) > 1e-6 {
			t.Fatalf("summary-only Gemini burn: calls=%d cost=%.6f, want 1 / 0.035", sumRep.Calls, sumRep.Cost)
		}
		out.Reset()
		if err := cmdReportUsage(c, []string{"--session", bothPath, "--json"}); err != nil {
			t.Fatalf("messages+summary Gemini JSON failed: %v", err)
		}
		var bothRep burnReport
		if err := json.Unmarshal(out.Bytes(), &bothRep); err != nil {
			t.Fatal(err)
		}
		if bothRep.Calls != 1 || math.Abs(bothRep.Cost-0.035) > 1e-6 {
			t.Fatalf("messages+summary Gemini double-counted: calls=%d cost=%.6f, want 1 / 0.035", bothRep.Calls, bothRep.Cost)
		}

		// Window scan reports malformed JSON in unreadable_files while still counting valid ones.
		out.Reset()
		if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
			t.Fatalf("window scan with malformed Gemini JSON failed: %v", err)
		}
		var wh whReport
		if err := json.Unmarshal(out.Bytes(), &wh); err != nil {
			t.Fatal(err)
		}
		if wh.NotKnown.UnreadableCnt != 1 || wh.Calls != 2 {
			t.Fatalf("window scan malformed Gemini: unreadable=%d calls=%d, want 1 / 2", wh.NotKnown.UnreadableCnt, wh.Calls)
		}

		// Oversized Gemini JSON file returns explicit exceeds-bytes error.
		oldMax := maxGeminiJSONBytes
		maxGeminiJSONBytes = 32
		t.Cleanup(func() { maxGeminiJSONBytes = oldMax })
		if err := cmdReportUsage(c, []string{"--session", sumPath, "--json"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized Gemini JSON err = %v, want exceeds error", err)
		}
	})

	// 4. Legacy OpenCode ref non-SQLite rejection + newestHarnessSessionAtCwd 64-file Codex cap and early-break.
	t.Run("opencode_legacy_ref_and_codex_cwd_cap", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)

		notDB := filepath.Join(t.TempDir(), "fake.db")
		whWrite(t, notDB, "plain text not sqlite")
		if _, _, ok := parseOpenCodeSessionRef(notDB + "#ses_1"); ok {
			t.Fatal("parseOpenCodeSessionRef accepted non-SQLite legacy ref")
		}
		realDB := writeTestOpenCodeV2Fixture(t, home, "ses_real", "ses_real_sub", "/work/ocref", ts)
		if p, sid, ok := parseOpenCodeSessionRef(realDB + "#ses_real"); !ok || p != realDB || sid != "ses_real" {
			t.Fatalf("parseOpenCodeSessionRef(real sqlite) = (%q, %q, %v)", p, sid, ok)
		}

		// Create 65 newer unrelated Codex files and 1 older target Codex file (66th):
		// the 64-file bound must stop before reading the 66th file.
		oldTarget := filepath.Join(home, ".codex", "sessions", "2026", "12", "25", "rollout-target.jsonl")
		whWrite(t, oldTarget, `{"timestamp":"`+tsStr+`","type":"session_meta","payload":{"id":"cx-old","cwd":"/work/capped"}}`+"\n")
		oldTime := now.Add(-3 * time.Hour)
		_ = os.Chtimes(oldTarget, oldTime, oldTime)
		for i := range 65 {
			fp := filepath.Join(home, ".codex", "sessions", "2026", "12", "25", "rollout-other-"+jsonInt(int64(i))+".jsonl")
			whWrite(t, fp, `{"timestamp":"`+tsStr+`","type":"session_meta","payload":{"id":"cx-o","cwd":"/work/other"}}`+"\n")
			mt := now.Add(-time.Duration(i+1) * time.Minute)
			_ = os.Chtimes(fp, mt, mt)
		}
		if got := newestHarnessSessionAtCwd("/work/capped"); got != "" {
			t.Fatalf("66th Codex file should be past 64-file cap, got %q", got)
		}

		// Early break: a newer Claude transcript for /work/race wins over an older Codex transcript.
		raceCwd := "/work/race"
		cxRace := filepath.Join(home, ".codex", "sessions", "2026", "12", "25", "rollout-race.jsonl")
		whWrite(t, cxRace, `{"timestamp":"`+tsStr+`","type":"session_meta","payload":{"id":"cx-race","cwd":"`+raceCwd+`"}}`+"\n")
		_ = os.Chtimes(cxRace, now.Add(-30*time.Minute), now.Add(-30*time.Minute))
		clRace := filepath.Join(home, ".claude", "projects", projectDirName(raceCwd), "cl-race.jsonl")
		whWrite(t, clRace, `{"type":"user","timestamp":"`+tsStr+`","cwd":"`+raceCwd+`","message":{"role":"user","content":"hi"}}`+"\n")
		_ = os.Chtimes(clRace, now.Add(-1*time.Minute), now.Add(-1*time.Minute))
		if got := newestHarnessSessionAtCwd(raceCwd); got != clRace {
			t.Fatalf("newestHarnessSessionAtCwd(%s) = %q, want newer Claude %q", raceCwd, got, clRace)
		}
	})

	// 5. Post-fix review regressions: family-inherited CostHint + assumed_prices, fresh OpenCode
	//    subagent subtree under stale parent, cross-harness session ID collision, zero-byte
	//    OpenCode DB clean 0-call report, and corrupt OpenCode DB surfaced as unreadable.
	t.Run("review_round2_regressions", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)

		// (a) Zero-byte OpenCode DB counts as initialized harness root -> clean 0-call report.
		zeroDB := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
		whWrite(t, zeroDB, "")
		var out bytes.Buffer
		c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
			t.Fatalf("zero-byte OpenCode DB should not error: %v", err)
		}

		// (b) Corrupt OpenCode DB surfaces in unreadable_files both with a valid SQLite
		//     header + garbage body AND with a damaged/truncated magic header (audit 6258.2).
		for _, body := range []string{"SQLite format 3\x00corrupt-garbage-bytes", "truncated"} {
			whWrite(t, zeroDB, body)
			out.Reset()
			if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
				t.Fatalf("window scan on corrupt OpenCode DB (%q) failed: %v", body, err)
			}
			var corruptRep whReport
			if err := json.Unmarshal(out.Bytes(), &corruptRep); err != nil {
				t.Fatal(err)
			}
			if corruptRep.NotKnown.UnreadableCnt != 1 {
				t.Fatalf("corrupt OpenCode DB (%q) unreadable_count = %d, want 1", body, corruptRep.NotKnown.UnreadableCnt)
			}
		}

		// (c) Family-inherited model (claude-opus-5-6 -> claude-opus-5-5):
		//     - with CostHint=9.99: honors recorded $9.99 (assumed=[]),
		//     - with CostHint=0: uses family price and reports assumed_prices in --session.
		//     Also fresh subagent under stale parent wins newestHarnessSessionAtCwd.
		_ = os.Remove(zeroDB)
		db, err := sql.Open("sqlite", zeroDB)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`CREATE TABLE session_v2 (id text PRIMARY KEY, project_id text, parent_id text, slug text, directory text, title text, version text, agent text, model text, cost real DEFAULT 0, tokens_input integer DEFAULT 0, tokens_output integer DEFAULT 0, tokens_reasoning integer DEFAULT 0, tokens_cache_read integer DEFAULT 0, tokens_cache_write integer DEFAULT 0, time_created integer, time_updated integer)`,
			`CREATE TABLE session_message (id text PRIMARY KEY, session_id text, type text, seq integer, time_created integer, time_updated integer, data text)`,
			`CREATE TABLE session_part (message_id text, session_id text, ordinal integer, type text, call_id text, time_created integer, time_updated integer, data text)`,
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		t1h := now.Add(-1 * time.Hour).UnixMilli()
		t3d := now.Add(-72 * time.Hour).UnixMilli()
		t1m := now.Add(-1 * time.Minute).UnixMilli()
		_, _ = db.Exec(`INSERT INTO session_v2 (id, parent_id, directory, title, time_created, time_updated) VALUES ('ses_A', '', '/work/subfresh', 'A', ?, ?)`, t1h, t1h)
		_, _ = db.Exec(`INSERT INTO session_v2 (id, parent_id, directory, title, time_created, time_updated) VALUES ('ses_B', '', '/work/subfresh', 'B', ?, ?)`, t3d, t3d)
		_, _ = db.Exec(`INSERT INTO session_v2 (id, parent_id, directory, title, time_created, time_updated) VALUES ('ses_Bsub', 'ses_B', '/work/subfresh', 'Bsub', ?, ?)`, t1m, t1m)
		_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_hint', 'ses_A', 'assistant', 1, ?, ?, '{"model":{"id":"claude-opus-5-6","providerID":"anthropic"},"cost":9.99,"tokens":{"input":100000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}}}')`, t1h, t1h)
		_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_fam', 'ses_Bsub', 'assistant', 1, ?, ?, '{"model":{"id":"claude-opus-5-6","providerID":"anthropic"},"cost":0,"tokens":{"input":100000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}}}')`, t1m, t1m)
		_ = db.Close()

		// Fresh subagent under stale parent -> root ses_B wins.
		if got := newestHarnessSessionAtCwd("/work/subfresh"); !strings.HasSuffix(got, "#ses_B") {
			t.Fatalf("newestHarnessSessionAtCwd(/work/subfresh) = %q, want #ses_B", got)
		}
		// ses_A with CostHint=9.99 on unlisted family version uses $9.99.
		out.Reset()
		if err := cmdReportUsage(c, []string{"--session", "ses_A", "--json"}); err != nil {
			t.Fatal(err)
		}
		var hintBurn burnReport
		if err := json.Unmarshal(out.Bytes(), &hintBurn); err != nil {
			t.Fatal(err)
		}
		if math.Abs(hintBurn.Cost-9.99) > 1e-6 || len(hintBurn.AssumedPrices) != 0 {
			t.Fatalf("family CostHint burn = %+v, want $9.99 with no assumed_prices", hintBurn)
		}
		// ses_B with CostHint=0 on claude-opus-5-6 uses family price AND reports assumed_prices.
		out.Reset()
		if err := cmdReportUsage(c, []string{"--session", "ses_B", "--json"}); err != nil {
			t.Fatal(err)
		}
		var famBurn burnReport
		if err := json.Unmarshal(out.Bytes(), &famBurn); err != nil {
			t.Fatal(err)
		}
		if len(famBurn.AssumedPrices) != 1 || !strings.Contains(famBurn.AssumedPrices[0], "claude-opus-5-6 as claude-opus-5-5") {
			t.Fatalf("family burn missing assumed_prices: %+v", famBurn)
		}

		// (d) Cross-harness session-ID collision ("dup1" in both Claude and Codex) stays 2 separate sessions.
		var w whLines
		w.user(tsStr, "claude dup")
		w.call(tsStr, "dm1", "dr1", "claude-sonnet-5-5", 1000)
		whWrite(t, filepath.Join(home, ".claude", "projects", "-work-cl", "dup1.jsonl"), w.b.String())
		writeTestCodexFixture(t, home, "dup1", "/work/cx", ts)
		out.Reset()
		if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
			t.Fatal(err)
		}
		var dupRep whReport
		if err := json.Unmarshal(out.Bytes(), &dupRep); err != nil {
			t.Fatal(err)
		}
		gotH := map[string]whGroupRow{}
		for _, h := range dupRep.Harnesses {
			gotH[h.Name] = h
		}
		if gotH["claude"].Sessions != 1 || gotH["codex"].Sessions != 1 {
			t.Fatalf("cross-harness session ID collision merged sessions: %+v", dupRep.Harnesses)
		}

		// (e) Admin-deleted tombstone model stays unpriced (assumed=true -> unpriced_models)
		//     and never falls through to CostHint (audit 6249.1); explicit $0 live row stays
		//     exact ($0, assumed=false) and beats CostHint (audit 6258.1).
		delPrices := []burnPrice{
			{Model: "gemini-4-neon", Deleted: true},
			{Model: "free-local-model", Input: 0, Output: 0, Deleted: false},
		}
		parts, assumed, _ := resolveHarnessCost(delPrices, "gemini-4-neon-high", 100000, 1000, 0, 0, 0, 5.0, false)
		if parts.total() != 0 || !assumed {
			t.Fatalf("deleted tombstone model: parts=%+v assumed=%v, want $0 / assumed=true", parts, assumed)
		}
		zeroParts, zeroAssumed, _ := resolveHarnessCost(delPrices, "free-local-model", 100000, 1000, 0, 0, 0, 5.0, false)
		if zeroParts.total() != 0 || zeroAssumed {
			t.Fatalf("explicit $0 live model: parts=%+v assumed=%v, want $0 / assumed=false", zeroParts, zeroAssumed)
		}

		// (f) Empty home with ANTIGRAVITY_APP_DATA_DIR discovers env-configured Antigravity
		//     transcripts and does NOT probe cwd-relative .gemini/.t3 paths (audit 6249.2).
		oldHome := harnessHomeFn
		harnessHomeFn = func() (string, error) { return "", nil }
		t.Cleanup(func() { harnessHomeFn = oldHome })
		if roots := antigravityBrainRoots(""); len(roots) != 0 {
			t.Fatalf("empty home with no env vars returned cwd-relative brain roots: %v", roots)
		}
		envAppData := t.TempDir()
		envAgy := filepath.Join(envAppData, "brain", "env-conv-1", ".system_generated", "logs", "transcript.jsonl")
		whWrite(t, envAgy, `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"`+tsStr+`","model":"gemini-4-neon-high","input_tokens":100000,"output_tokens":1000}`+"\n")
		t.Setenv("ANTIGRAVITY_APP_DATA_DIR", envAppData)
		gotEnvFiles := discoverAntigravityUsageFiles("", 2*time.Hour)
		if len(gotEnvFiles) != 1 || gotEnvFiles[0].Session != "env-conv-1" {
			t.Fatalf("discoverAntigravityUsageFiles with empty home + env = %+v, want env-conv-1", gotEnvFiles)
		}

		// (g) Depth>=2 Antigravity nested subagents (root -> child -> grandchild) group
		//     under root as 1 session in wp report usage, agreeing with --session root.
		nestHome := t.TempDir()
		isolateHarnessEnv(t, nestHome)
		nestBrain := filepath.Join(nestHome, ".gemini", "antigravity-cli", "brain")
		for _, spec := range []struct {
			id, model string
			in, out   int64
		}{
			{"nest-root", "gemini-4-neon-high", 100000, 1000},     // 0.25 + 0.015 = $0.265
			{"nest-child", "gemini-3.8-flash", 100000, 2000},      // 0.03 + 0.005 = $0.035
			{"nest-grandchild", "gemini-3.8-flash", 200000, 4000}, // 0.06 + 0.010 = $0.070
		} {
			p := filepath.Join(nestBrain, spec.id, ".system_generated", "logs", "transcript.jsonl")
			whWrite(t, p, `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"`+tsStr+`","model":"`+spec.model+`","input_tokens":`+jsonInt(spec.in)+`,"output_tokens":`+jsonInt(spec.out)+`}`+"\n")
		}
		ndb, err := sql.Open("sqlite", filepath.Join(filepath.Dir(nestBrain), "conversation_summaries.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ndb.Exec(`CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text, workspace_uris text, parent_conversation_id text, agent_name text)`); err != nil {
			t.Fatal(err)
		}
		_, _ = ndb.Exec(`INSERT INTO conversation_summaries VALUES ('nest-root', 'Root', '["file:///work/nest"]', '', '')`)
		_, _ = ndb.Exec(`INSERT INTO conversation_summaries VALUES ('nest-child', 'Child', '["file:///work/nest"]', 'nest-root', 'research')`)
		_, _ = ndb.Exec(`INSERT INTO conversation_summaries VALUES ('nest-grandchild', 'Grandchild', '["file:///work/nest"]', 'nest-child', 'scout')`)
		_ = ndb.Close()

		var nestOut bytes.Buffer
		nc := &cli{out: &nestOut, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(nc, []string{"--since", "2h", "--json"}); err != nil {
			t.Fatalf("nested antigravity window scan failed: %v", err)
		}
		var nestWh whReport
		if err := json.Unmarshal(nestOut.Bytes(), &nestWh); err != nil {
			t.Fatal(err)
		}
		if nestWh.Sessions != 1 || nestWh.Calls != 3 || math.Abs(nestWh.Cost-0.370) > 1e-6 {
			t.Fatalf("nested antigravity scan: sessions=%d calls=%d cost=%.6f, want 1 / 3 / 0.370", nestWh.Sessions, nestWh.Calls, nestWh.Cost)
		}
		nestOut.Reset()
		if err := cmdReportUsage(nc, []string{"--session", "nest-root", "--json"}); err != nil {
			t.Fatalf("nested antigravity --session failed: %v", err)
		}
		var nestBurn burnReport
		if err := json.Unmarshal(nestOut.Bytes(), &nestBurn); err != nil {
			t.Fatal(err)
		}
		if len(nestBurn.Agents) != 3 || nestBurn.Calls != 3 || math.Abs(nestBurn.Cost-0.370) > 1e-6 {
			t.Fatalf("nested antigravity burn: agents=%d calls=%d cost=%.6f, want 3 / 3 / 0.370", len(nestBurn.Agents), nestBurn.Calls, nestBurn.Cost)
		}
	})
}

func TestReconciledMultiHarnessContracts(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-10 * time.Minute)
	tsMS := ts.UnixMilli()
	tsStr := ts.Format(time.RFC3339)

	// (a) Antigravity subagent paths (kind="antigravity_subagent" from harnessFileOfPath)
	//     must still be accepted by antigravityUsageFileOfPath and classified by harnessOfTranscriptPath.
	t.Run("antigravity_subagent_usage_and_classification", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)

		brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
		rootCompact := filepath.Join(brain, "conv-root", ".system_generated", "logs", "transcript.jsonl")
		subCompact := filepath.Join(brain, "conv-child", ".system_generated", "logs", "transcript.jsonl")
		subFull := filepath.Join(brain, "conv-child", ".system_generated", "logs", "transcript_full.jsonl")
		grandFull := filepath.Join(brain, "conv-grand", ".system_generated", "logs", "transcript_full.jsonl")
		for _, p := range []string{rootCompact, subCompact, subFull, grandFull} {
			whWrite(t, p, `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"`+tsStr+`","model":"gemini-3.8-flash","input_tokens":10000,"output_tokens":500}`+"\n")
		}
		db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(brain), "conversation_summaries.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text, workspace_uris text, parent_conversation_id text, agent_name text)`); err != nil {
			t.Fatal(err)
		}
		_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES ('conv-root', 'Root', '["file:///work/proj"]', '', '')`)
		_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES ('conv-child', 'Child', '["file:///work/proj"]', 'conv-root', 'research')`)
		_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES ('conv-grand', 'Grand', '["file:///work/proj"]', 'conv-child', 'scout')`)
		_ = db.Close()

		hf, ok := harnessFileOfPath(subFull)
		if !ok || hf.Kind != "antigravity_subagent" {
			t.Fatalf("harnessFileOfPath(subFull) = (%+v, %v), want kind=antigravity_subagent", hf, ok)
		}
		af, ok := antigravityUsageFileOfPath(subFull)
		if !ok || af.Path != subCompact || af.Session != "conv-root" || af.Kind != "research" || af.Main || af.Harness != "antigravity" {
			t.Fatalf("antigravityUsageFileOfPath(subFull) = (%+v, %v), want canonical compact subagent under conv-root", af, ok)
		}
		gf, ok := antigravityUsageFileOfPath(grandFull)
		if !ok || gf.Path != grandFull || gf.Session != "conv-root" || gf.Kind != "scout" || gf.Main {
			t.Fatalf("antigravityUsageFileOfPath(grandFull) = (%+v, %v), want grandchild under conv-root", gf, ok)
		}
		for _, p := range []string{subFull, subCompact, grandFull} {
			if got := harnessOfTranscriptPath(p); got != "antigravity" {
				t.Fatalf("harnessOfTranscriptPath(%s) = %q, want antigravity", p, got)
			}
		}
	})

	// (b) Append-only OpenCode v2 delta JSONL (opencode_session_init + top-level role/msg_type/part_type
	//     + appended duplicate message/part IDs) must classify as opencode and settle last-wins-by-ID
	//     without double-counting tokens or duplicating tool calls.
	t.Run("opencode_session_init_append_only_v2_last_wins", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)

		p := filepath.Join(t.TempDir(), "archived-oc-delta.jsonl")
		lines := []string{
			`{"type":"opencode_session_init","id":"ses_v2_delta","directory":"/work/oc-v2","time_created":` + jsonInt(tsMS) + `}`,
			`{"type":"opencode_session_meta","id":"ses_v2_delta","directory":"/work/oc-v2","title":"Delta V2 Title","model":"gpt-5","time_updated":` + jsonInt(tsMS+500) + `}`,
			`{"type":"opencode_message","id":"m_user","session_id":"ses_v2_delta","role":"user","msg_type":"user","time_created":` + jsonInt(tsMS) + `,"time_updated":` + jsonInt(tsMS) + `,"data":{"text":"fix delta dedupe"}}`,
			`{"type":"opencode_message","id":"m_asst1","session_id":"ses_v2_delta","role":"assistant","msg_type":"assistant","time_created":` + jsonInt(tsMS+1000) + `,"time_updated":` + jsonInt(tsMS+1000) + `,"data":{"model":{"id":"gemini-4-neon-high","providerID":"google"},"tokens":{"input":10000,"output":100,"reasoning":50,"cache":{"read":0,"write":0}}}}`,
			`{"type":"opencode_part","id":"m_asst1:0","message_id":"m_asst1","session_id":"ses_v2_delta","ordinal":0,"part_type":"tool","time_created":` + jsonInt(tsMS+1100) + `,"time_updated":` + jsonInt(tsMS+1100) + `,"data":{"name":"bash","state":{"status":"pending","input":{"command":"go test ./cmd/wp"}}}}`,
			`{"type":"opencode_message","id":"m_asst2","session_id":"ses_v2_delta","msg_type":"assistant","time_created":` + jsonInt(tsMS+2000) + `,"time_updated":` + jsonInt(tsMS+2000) + `,"data":{"model":{"id":"gemini-3.8-flash","providerID":"google"},"tokens":{"input":100000,"output":2000,"reasoning":0,"cache":{"read":0,"write":0}}}}`,
			// Appended updates for m_asst1 and m_asst1:0 (must overwrite earlier rows in place, not duplicate).
			`{"type":"opencode_message","id":"m_asst1","session_id":"ses_v2_delta","role":"assistant","msg_type":"assistant","time_created":` + jsonInt(tsMS+1000) + `,"time_updated":` + jsonInt(tsMS+3000) + `,"data":{"model":{"id":"gemini-4-neon-high","providerID":"google"},"tokens":{"input":100000,"output":1000,"reasoning":2000,"cache":{"read":50000,"write":0}}}}`,
			`{"type":"opencode_part","id":"m_asst1:0","message_id":"m_asst1","session_id":"ses_v2_delta","ordinal":0,"part_type":"tool","time_created":` + jsonInt(tsMS+1100) + `,"time_updated":` + jsonInt(tsMS+3100) + `,"data":{"name":"bash","state":{"status":"completed","input":{"command":"go test ./cmd/wp"},"metadata":{"exit":0}}}}`,
		}
		whWrite(t, p, strings.Join(lines, "\n")+"\n")

		if got := harnessOfTranscriptPath(p); got != "opencode" {
			t.Fatalf("harnessOfTranscriptPath(opencode_session_init) = %q, want opencode", got)
		}

		var got []harnessCall
		if err := parseOpenCodeJSONLFile(usageFile{Path: p, Harness: "opencode", Main: true}, func(hc harnessCall) {
			got = append(got, hc)
		}); err != nil {
			t.Fatalf("parseOpenCodeJSONLFile failed: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("parseOpenCodeJSONLFile emitted %d calls, want 2: %+v", len(got), got)
		}
		// Order preserved: m_asst1 first (with final settled tokens & 1 completed Bash tool), m_asst2 second.
		c0 := got[0]
		if c0.Session != "ses_v2_delta" || c0.Cwd != "/work/oc-v2" || c0.Prompt != "fix delta dedupe" || c0.Desc != "Delta V2 Title" {
			t.Fatalf("call[0] metadata = %+v", c0)
		}
		if c0.Input != 100000 || c0.Output != 3000 || c0.CR != 50000 {
			t.Fatalf("call[0] tokens = (in=%d out=%d cr=%d), want (100000, 3000, 50000)", c0.Input, c0.Output, c0.CR)
		}
		if len(c0.Tools) != 1 || c0.Tools[0].Name != "Bash" || c0.Tools[0].Outcome != "ok" {
			t.Fatalf("call[0] tools = %+v, want 1 completed Bash tool", c0.Tools)
		}
		c1 := got[1]
		if c1.Input != 100000 || c1.Output != 2000 || c1.Model != "google/gemini-3.8-flash" {
			t.Fatalf("call[1] = %+v, want google/gemini-3.8-flash 100000/2000", c1)
		}

		// End-to-end --session against the delta JSONL file must match settled non-duplicated totals.
		var out bytes.Buffer
		c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
		if err := cmdReportUsage(c, []string{"--session", p, "--json"}); err != nil {
			t.Fatalf("--session on opencode_session_init JSONL failed: %v", err)
		}
		var rep burnReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatal(err)
		}
		// m_asst1 (gemini-4-neon): 100k*2.5/1M + 3k*15/1M + 50k*0.25/1M = 0.25 + 0.045 + 0.0125 = 0.3075
		// m_asst2 (gemini-3.8-flash): 100k*0.3/1M + 2k*2.5/1M = 0.03 + 0.005 = 0.035
		wantCost := 0.3425
		if rep.Calls != 2 || math.Abs(rep.Cost-wantCost) > 1e-6 {
			t.Fatalf("--session opencode delta: calls=%d cost=%.6f, want 2 / %.6f", rep.Calls, rep.Cost, wantCost)
		}
	})

	// (c) Corrupt OpenCode DB propagates SQLite errors in both wp report usage and archiveOpenCode
	//     (counting unreadable_file per ADR145 Rule 5 rather than silently treating it as empty).
	t.Run("corrupt_opencode_db_report_and_archive", func(t *testing.T) {
		home := t.TempDir()
		isolateHarnessEnv(t, home)

		corruptDB := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
		for _, body := range []string{"SQLite format 3\x00corrupt-garbage-bytes", "not-a-sqlite-db"} {
			whWrite(t, corruptDB, body)

			// 1. wp report usage surfaces corrupt DB in unreadable_files.
			var out bytes.Buffer
			c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
			if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
				t.Fatalf("wp report usage on corrupt DB (%q) failed: %v", body, err)
			}
			var rep whReport
			if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
				t.Fatal(err)
			}
			if rep.NotKnown.UnreadableCnt != 1 {
				t.Fatalf("wp report usage corrupt DB (%q) unreadable_count = %d, want 1", body, rep.NotKnown.UnreadableCnt)
			}

			// 2. archiveOpenCode counts unreadable_file instead of silently returning.
			a := &archiver{
				c:        &cli{dir: t.TempDir()},
				st:       archiveState{Files: map[string]*archiveFileState{}, OpenCode: map[string]*archiveOpenCodeState{}, Dropped: map[string]int64{}},
				res:      &archiveResult{Dropped: map[string]int64{}},
				deadline: time.Now().Add(30 * time.Second),
			}
			a.archiveOpenCode(usageSyncOptions{}, 2*time.Hour)
			if a.st.Dropped["unreadable_file"] != 1 || a.res.Dropped["unreadable_file"] != 1 {
				t.Fatalf("archiveOpenCode corrupt DB (%q) dropped[unreadable_file] = (st=%d, res=%d), want (1, 1)", body, a.st.Dropped["unreadable_file"], a.res.Dropped["unreadable_file"])
			}
		}
	})
}

func TestAntigravitySubagentBurnTextNoCorruption(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	ts := time.Now().UTC().Add(-5 * time.Minute)
	ts1 := ts.Format(time.RFC3339)
	ts2 := ts.Add(10 * time.Second).Format(time.RFC3339)
	ts3 := ts.Add(20 * time.Second).Format(time.RFC3339)

	rootPath := filepath.Join(brain, "agy-root-conv", ".system_generated", "logs", "transcript.jsonl")
	subPath := filepath.Join(brain, "agy-sub-conv", ".system_generated", "logs", "transcript.jsonl")

	// Root has 2 steps (~400 bytes); subagent has 1 shorter step (~180 bytes).
	// gemini-4-neon-high: $2.50/MTok in, $15/MTok out -> step1=$0.265, step2=$0.265 -> root=$0.530
	// gemini-3.8-flash:   $0.30/MTok in, $2.50/MTok out -> sub=$0.035
	rootLines := strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"` + ts1 + `","model":"gemini-4-neon-high","input_tokens":100000,"output_tokens":1000,"response":"first root planner response with extra text to exceed subagent length"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"` + ts2 + `","model":"gemini-4-neon-high","input_tokens":100000,"output_tokens":1000,"response":"second root planner response with extra text to exceed subagent length"}`,
	}, "\n") + "\n"
	subLines := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"` + ts2 + `","model":"gemini-3.8-flash","input_tokens":100000,"output_tokens":2000}` + "\n"
	whWrite(t, rootPath, rootLines)
	whWrite(t, subPath, subLines)

	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(brain), "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text, workspace_uris text, parent_conversation_id text, agent_name text)`); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES ('agy-root-conv', 'Root', '["file:///work/app"]', '', '')`)
	_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES ('agy-sub-conv', 'Sub', '["file:///work/app"]', 'agy-root-conv', 'research')`)
	_ = db.Close()

	stateDir := t.TempDir()
	c := &cli{dir: stateDir}

	// 1. Root runs a PostToolUse hook.
	c.burnText(&hookEventInput{SessionID: "agy-root-conv", TranscriptPath: rootPath})
	var st burnState
	if err := readJSON(c.burnPath("agy-root-conv"), &st); err != nil {
		t.Fatalf("read burnState after root hook: %v", err)
	}
	wantCost := 0.530 + 0.035
	if got := st.Tree.totals().Cost; math.Abs(got-wantCost) > 1e-6 {
		t.Fatalf("after root hook: cost=%.6f, want %.6f", got, wantCost)
	}

	// 2. Subagent runs a PostToolUse hook with hook_dispatch's rewritten fields:
	//    SessionID=root, AgentID=sub, TranscriptPath=subPath.
	c.burnText(&hookEventInput{SessionID: "agy-root-conv", AgentID: "agy-sub-conv", TranscriptPath: subPath})
	st = burnState{}
	if err := readJSON(c.burnPath("agy-root-conv"), &st); err != nil {
		t.Fatalf("read burnState after subagent hook: %v", err)
	}
	if st.TranscriptPath != rootPath {
		t.Fatalf("st.TranscriptPath clobbered to %q, want %q", st.TranscriptPath, rootPath)
	}
	if st.Tree.Agents["main"] == nil || st.Tree.Agents["main"].Calls != 2 || math.Abs(st.Tree.Agents["main"].Cost-0.530) > 1e-6 {
		t.Fatalf("Agents[main] corrupted after subagent hook: %+v", st.Tree.Agents["main"])
	}
	if st.Tree.Agents["agy-sub-conv"] == nil || st.Tree.Agents["agy-sub-conv"].Calls != 1 || math.Abs(st.Tree.Agents["agy-sub-conv"].Cost-0.035) > 1e-6 {
		t.Fatalf("Agents[sub] unexpected after subagent hook: %+v", st.Tree.Agents["agy-sub-conv"])
	}
	if got := st.Tree.totals().Cost; math.Abs(got-wantCost) > 1e-6 {
		t.Fatalf("after subagent hook: total cost=%.6f, want %.6f (double-counted?)", got, wantCost)
	}

	// 3. Root appends a 3rd step and fires PostToolUse again: all 3 root steps + 1 sub step intact.
	rootLines += `{"step_index":3,"type":"PLANNER_RESPONSE","created_at":"` + ts3 + `","model":"gemini-4-neon-high","input_tokens":100000,"output_tokens":1000}` + "\n"
	whWrite(t, rootPath, rootLines)
	c.burnText(&hookEventInput{SessionID: "agy-root-conv", TranscriptPath: rootPath})
	st = burnState{}
	if err := readJSON(c.burnPath("agy-root-conv"), &st); err != nil {
		t.Fatalf("read burnState after root step 3: %v", err)
	}
	if st.Tree.Agents["main"].Calls != 3 || math.Abs(st.Tree.Agents["main"].Cost-0.795) > 1e-6 {
		t.Fatalf("Agents[main] after step 3: %+v, want 3 calls / $0.795", st.Tree.Agents["main"])
	}
	if got := st.Tree.totals().Cost; math.Abs(got-(0.795+0.035)) > 1e-6 {
		t.Fatalf("total cost after step 3: %.6f, want %.6f", got, 0.795+0.035)
	}

	// 4. Subagent fires BEFORE root transcript exists on disk: must not occupy "main" or set TranscriptPath.
	earlySubPath := filepath.Join(brain, "early-sub", ".system_generated", "logs", "transcript.jsonl")
	whWrite(t, earlySubPath, subLines)
	c.burnText(&hookEventInput{SessionID: "early-root", AgentID: "early-sub", TranscriptPath: earlySubPath})
	st = burnState{}
	if err := readJSON(c.burnPath("early-root"), &st); err != nil {
		t.Fatalf("read burnState for early subagent: %v", err)
	}
	if st.TranscriptPath != "" {
		t.Fatalf("early subagent set st.TranscriptPath=%q, want empty", st.TranscriptPath)
	}
	if st.Tree.Agents["main"] != nil {
		t.Fatalf("early subagent clobbered Agents[main]: %+v", st.Tree.Agents["main"])
	}
	if st.Tree.Agents["early-sub"] == nil || st.Tree.Agents["early-sub"].Calls != 1 {
		t.Fatalf("early subagent missing from Agents[early-sub]: %+v", st.Tree.Agents)
	}
}

func TestWhereLimitIncidentsScopedByHarness(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)

	t0 := time.Now().UTC().Truncate(time.Second).Add(-20 * time.Minute)
	resetUnix := t0.Add(4 * time.Hour).Unix()

	// Case 1: Claude seven_day limit (isUsingOverage: false) at T0, followed by
	// an Antigravity call at T0+10s and NO later Claude call.
	var cw whLines
	cw.user(t0.Add(-5*time.Second).Format(time.RFC3339), "go")
	cw.limitErr(t0.Format(time.RFC3339), "lim1", "You've hit your weekly limit", weeklyOff(resetUnix))
	whWrite(t, filepath.Join(home, ".claude", "projects", "-work-app", "claude-s1.jsonl"), cw.b.String())

	agyPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "agy-s1", ".system_generated", "logs", "transcript.jsonl")
	whWrite(t, agyPath, `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"`+t0.Add(10*time.Second).Format(time.RFC3339)+`","model":"gemini-4-neon-high","input_tokens":100000,"output_tokens":1000}`+"\n")

	var out bytes.Buffer
	c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage (lockout isolation): %v", err)
	}
	var rep whReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Limits.Incidents) != 1 {
		t.Fatalf("want 1 incident, got %+v", rep.Limits.Incidents)
	}
	in := rep.Limits.Incidents[0]
	if in.Harness != "claude" || in.LockoutSeconds != nil || in.ResumedEarly || in.Lockout != "no successful call before the window ended" {
		t.Fatalf("Antigravity call leaked into Claude lockout: %+v", in)
	}

	// Case 2: Claude limit with isUsingOverage: true at T0, Antigravity call at T0+10s ($0.265),
	// Claude call at T0+20s (sonnet 5k in @ $3/MTok = $0.015), plus two unclassified limit errors
	// from Antigravity and Codex at T0+30s / T0+35s with no intervening calls.
	home2 := t.TempDir()
	isolateHarnessEnv(t, home2)
	var cw2 whLines
	cw2.user(t0.Add(-5*time.Second).Format(time.RFC3339), "go")
	cw2.limitErr(t0.Format(time.RFC3339), "lim2", "You've hit your weekly limit", map[string]any{
		"status": "rejected", "resetsAt": resetUnix, "rateLimitType": "seven_day",
		"overageStatus": "allowed", "isUsingOverage": true,
	})
	cw2.call(t0.Add(20*time.Second).Format(time.RFC3339), "m2", "r2", "claude-sonnet-5-5", 5000)
	whWrite(t, filepath.Join(home2, ".claude", "projects", "-work-app", "claude-s2.jsonl"), cw2.b.String())

	agyPath2 := filepath.Join(home2, ".gemini", "antigravity-cli", "brain", "agy-s2", ".system_generated", "logs", "transcript.jsonl")
	whWrite(t, agyPath2, strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"` + t0.Add(10*time.Second).Format(time.RFC3339) + `","model":"gemini-4-neon-high","input_tokens":100000,"output_tokens":1000}`,
		`{"step_index":2,"type":"ERROR_MESSAGE","created_at":"` + t0.Add(30*time.Second).Format(time.RFC3339) + `","content":"You have hit your usage limit"}`,
	}, "\n")+"\n")

	codexPath := filepath.Join(home2, ".codex", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-00-00-codex-lim.jsonl")
	whWrite(t, codexPath, strings.Join([]string{
		`{"timestamp":"` + t0.Add(35*time.Second).Format(time.RFC3339) + `","type":"session_meta","payload":{"id":"codex-lim","cwd":"/work/app"}}`,
		`{"timestamp":"` + t0.Add(35*time.Second).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"error","message":"You have hit your usage limit"}}`,
	}, "\n")+"\n")

	out.Reset()
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage (overage + unclassified split): %v", err)
	}
	rep = whReport{}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Limits.Incidents) != 3 {
		t.Fatalf("want 3 separate per-harness incidents (claude, antigravity, codex), got %d: %+v", len(rep.Limits.Incidents), rep.Limits.Incidents)
	}
	byHarness := map[string]whIncident{}
	for _, inc := range rep.Limits.Incidents {
		byHarness[inc.Harness] = inc
	}
	cl, ok := byHarness["claude"]
	if !ok {
		t.Fatalf("missing claude incident: %+v", rep.Limits.Incidents)
	}
	if cl.LockoutSeconds == nil || math.Abs(*cl.LockoutSeconds-20) > 1e-6 {
		t.Fatalf("claude lockout_seconds = %v, want 20 (not Antigravity's 10)", cl.LockoutSeconds)
	}
	// Claude call is 5000 input + 50 output on claude-sonnet-5-5 ($3/MTok in, $15/MTok out) = $0.01575.
	// Antigravity call is $0.265 and must NOT be included.
	if cl.SpendMayBeExtra == nil || *cl.SpendMayBeExtra >= 0.1 {
		t.Fatalf("claude spend_after_may_be_extra_usage = %v, want only Claude spend (<$0.10, excluding Antigravity $0.265)", cl.SpendMayBeExtra)
	}
	if byHarness["antigravity"].Records != 1 || byHarness["codex"].Records != 1 {
		t.Fatalf("unclassified incidents merged across harnesses: agy=%+v codex=%+v", byHarness["antigravity"], byHarness["codex"])
	}
}

func TestWhereNonClaudeRunnerJobClassification(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	ts := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)

	// Antigravity session in a cleaned-up runner job worktree.
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	agyPath := filepath.Join(brain, "agy-job-1", ".system_generated", "logs", "transcript.jsonl")
	whWrite(t, agyPath, `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"`+ts+`","model":"gemini-4-neon-high","input_tokens":100000,"output_tokens":1000}`+"\n")
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(brain), "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id text PRIMARY KEY, title text, workspace_uris text, parent_conversation_id text, agent_name text)`); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES ('agy-job-1', 'Job', '["file:///home/user/.cache/waypoint/runner/work/job1234-56789"]', '', '')`)
	_ = db.Close()

	// Codex session in a runner git checkout.
	codexPath := filepath.Join(home, ".codex", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-00-00-codex-git.jsonl")
	whWrite(t, codexPath, strings.Join([]string{
		`{"timestamp":"` + ts + `","type":"session_meta","payload":{"id":"codex-git","cwd":"/home/user/.cache/waypoint/runner/git/waypoint"}}`,
		`{"timestamp":"` + ts + `","type":"event_msg","payload":{"type":"token_count","info":{"model":"gpt-5.4","last_token_usage":{"input_tokens":10000,"output_tokens":100,"total_tokens":10100}}}}`,
	}, "\n")+"\n")

	var out bytes.Buffer
	c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage: %v", err)
	}
	var rep whReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	projects := map[string]whGroupRow{}
	for _, p := range rep.Projects {
		projects[p.Name] = p
	}
	if projects["runner jobs"].Sessions != 1 {
		t.Fatalf("Antigravity runner job not classified under project 'runner jobs': %+v", rep.Projects)
	}
	launches := map[string]whGroupRow{}
	for _, l := range rep.Launches {
		launches[l.Name] = l
	}
	if launches["runner job"].Sessions != 1 {
		t.Fatalf("Antigravity runner job not classified under launch 'runner job': %+v", rep.Launches)
	}
	if launches["runner checkout"].Sessions != 1 {
		t.Fatalf("Codex runner checkout not classified under launch 'runner checkout': %+v", rep.Launches)
	}
}

func TestOpenCodeZeroTokenAssistantErrorReported(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	ts := time.Now().UTC().Add(-10 * time.Minute)
	tsMS := ts.UnixMilli()

	dbPath := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE session_v2 (id text PRIMARY KEY, project_id text, parent_id text, slug text, directory text, title text, version text, agent text, model text, cost real DEFAULT 0, tokens_input integer DEFAULT 0, tokens_output integer DEFAULT 0, tokens_reasoning integer DEFAULT 0, tokens_cache_read integer DEFAULT 0, tokens_cache_write integer DEFAULT 0, time_created integer, time_updated integer)`,
		`CREATE TABLE session_message (id text PRIMARY KEY, session_id text, type text, seq integer, time_created integer, time_updated integer, data text)`,
		`CREATE TABLE session_part (message_id text, session_id text, ordinal integer, type text, call_id text, time_created integer, time_updated integer, data text)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO session_v2 (id, parent_id, directory, title, agent, model, time_created, time_updated) VALUES ('oc-err-1', '', '/work/app', 'Err Test', 'build', '', ?, ?)`, tsMS, tsMS+2000); err != nil {
		t.Fatal(err)
	}
	// Assistant limit error with explicit zero-valued tokens object.
	if _, err := db.Exec(`INSERT INTO session_message VALUES ('m1', 'oc-err-1', 'assistant', 1, ?, ?, ?)`, tsMS+1000, tsMS+1000,
		fmt.Sprintf(`{"error":{"name":"APIError","data":{"message":"You have hit your usage limit"}},"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":%d,"completed":%d}}`, tsMS+1000, tsMS+1000)); err != nil {
		t.Fatal(err)
	}
	// Assistant non-limit API error with explicit zero-valued tokens object.
	if _, err := db.Exec(`INSERT INTO session_message VALUES ('m2', 'oc-err-1', 'assistant', 2, ?, ?, ?)`, tsMS+2000, tsMS+2000,
		fmt.Sprintf(`{"error":{"name":"APIError","data":{"message":"upstream 502 bad gateway"}},"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":%d,"completed":%d}}`, tsMS+2000, tsMS+2000)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage: %v", err)
	}
	var rep whReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Limits.Incidents) != 1 || rep.Limits.Incidents[0].Harness != "opencode" {
		t.Fatalf("OpenCode zero-token assistant limit error dropped: %+v", rep.Limits)
	}
	if rep.Limits.OtherErrs["opencode_error"] != 1 {
		t.Fatalf("OpenCode zero-token assistant non-limit error dropped: %+v", rep.Limits.OtherErrs)
	}

	// Also verify exported OpenCode JSONL emits zero-token assistant errors.
	jsonlPath := filepath.Join(t.TempDir(), "oc-export.jsonl")
	whWrite(t, jsonlPath, strings.Join([]string{
		fmt.Sprintf(`{"type":"opencode_session","id":"oc-jsonl-1","directory":"/work/app","title":"JSONL","time_created":%d,"time_updated":%d}`, tsMS, tsMS+1000),
		fmt.Sprintf(`{"type":"opencode_message","id":"m1","time_created":%d,"time_updated":%d,"data":{"role":"assistant","error":{"name":"APIError","data":{"message":"You have hit your usage limit"}},"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":%d,"completed":%d}}}`, tsMS+1000, tsMS+1000, tsMS+1000, tsMS+1000),
	}, "\n")+"\n")
	var got []harnessCall
	if err := parseOpenCodeJSONLFile(usageFile{Path: jsonlPath, Session: "oc-jsonl-1", Harness: "opencode", Main: true}, func(hc harnessCall) {
		got = append(got, hc)
	}); err != nil {
		t.Fatalf("parseOpenCodeJSONLFile: %v", err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Error, "usage limit") {
		t.Fatalf("parseOpenCodeJSONLFile dropped zero-token assistant error: %+v", got)
	}
}

func TestCodexTextOnlyTurnResetsLastTool(t *testing.T) {
	ts := time.Now().UTC().Add(-10 * time.Minute)
	f := filepath.Join(t.TempDir(), "rollout-2026-12-25T10-00-00-codex-trig.jsonl")
	lines := []string{
		`{"timestamp":"` + ts.Format(time.RFC3339) + `","type":"session_meta","payload":{"id":"codex-trig","cwd":"/work/app"}}`,
		`{"timestamp":"` + ts.Add(1*time.Second).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"user_message","message":"inspect repo"}}`,
		`{"timestamp":"` + ts.Add(2*time.Second).Format(time.RFC3339) + `","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{\"cmd\":\"git status\"}"}}`,
		`{"timestamp":"` + ts.Add(3*time.Second).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"model":"gpt-5.4","total_token_usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050}}}}`,
		`{"timestamp":"` + ts.Add(4*time.Second).Format(time.RFC3339) + `","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Exit code: 0\nok"}}`,
		// Turn 2: calls Read (must be triggered by Bash, NOT its own Read).
		`{"timestamp":"` + ts.Add(5*time.Second).Format(time.RFC3339) + `","type":"response_item","payload":{"type":"function_call","call_id":"c2","name":"read_file","arguments":"{\"path\":\"main.go\"}"}}`,
		`{"timestamp":"` + ts.Add(6*time.Second).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"model":"gpt-5.4","total_token_usage":{"input_tokens":2000,"output_tokens":100,"total_tokens":2100}}}}`,
		// Turn 3: text-only (no tools), triggered by Read.
		`{"timestamp":"` + ts.Add(7*time.Second).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"model":"gpt-5.4","total_token_usage":{"input_tokens":3000,"output_tokens":150,"total_tokens":3150}}}}`,
		// Turn 4: text-only again (no tools) — must be "continuation", NOT stale "tool result: Read".
		`{"timestamp":"` + ts.Add(8*time.Second).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"model":"gpt-5.4","total_token_usage":{"input_tokens":4000,"output_tokens":200,"total_tokens":4200}}}}`,
	}
	whWrite(t, f, strings.Join(lines, "\n")+"\n")

	var calls []harnessCall
	if err := parseCodexHarnessFile(usageFile{Path: f, Session: "codex-trig", Harness: "codex", Main: true}, func(hc harnessCall) {
		calls = append(calls, hc)
	}); err != nil {
		t.Fatalf("parseCodexHarnessFile: %v", err)
	}
	wantTrigs := []string{"typed prompt", "tool result: Bash", "tool result: Read", "continuation"}
	if len(calls) != len(wantTrigs) {
		t.Fatalf("got %d calls, want %d: %+v", len(calls), len(wantTrigs), calls)
	}
	for i, want := range wantTrigs {
		if calls[i].Trigger != want {
			t.Errorf("call[%d].Trigger = %q, want %q", i, calls[i].Trigger, want)
		}
	}
}

func TestSessionBurnReportsUnpricedModels(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	ts := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339)

	// 1. Codex session with unlisted gpt-5.4: --session text & JSON must surface unpriced_models.
	codexP := filepath.Join(home, ".codex", "sessions", "2026", "12", "28", "rollout-2026-12-28T10-00-00-cx-unpriced.jsonl")
	whWrite(t, codexP, strings.Join([]string{
		`{"timestamp":"` + ts + `","type":"session_meta","payload":{"id":"cx-unpriced","cwd":"/work/app"}}`,
		`{"timestamp":"` + ts + `","type":"event_msg","payload":{"type":"token_count","info":{"model":"gpt-5.4","last_token_usage":{"input_tokens":50000,"output_tokens":1000,"total_tokens":51000}}}}`,
	}, "\n")+"\n")

	var textOut bytes.Buffer
	cText := &cli{out: &textOut, dir: t.TempDir()}
	if err := cmdReportUsage(cText, []string{"--session", "cx-unpriced"}); err != nil {
		t.Fatalf("cmdReportUsage --session text: %v", err)
	}
	if !strings.Contains(textOut.String(), "no price is listed for gpt-5.4: left out of dollar totals") {
		t.Fatalf("--session text omitted unpriced model warning:\n%s", textOut.String())
	}

	var jsonOut bytes.Buffer
	cJSON := &cli{out: &jsonOut, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(cJSON, []string{"--session", "cx-unpriced", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage --session json: %v", err)
	}
	var rep burnReport
	if err := json.Unmarshal(jsonOut.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Cost != 0 || len(rep.UnpricedModels) != 1 || rep.UnpricedModels[0] != "gpt-5.4" {
		t.Fatalf("burnReport = %+v, want Cost=0 and UnpricedModels=[gpt-5.4]", rep)
	}

	// 2. Codex session with no model ("unknown") also reports unpriced_models.
	codexUnk := filepath.Join(home, ".codex", "sessions", "2026", "12", "28", "rollout-2026-12-28T10-01-00-cx-nomodel.jsonl")
	whWrite(t, codexUnk, strings.Join([]string{
		`{"timestamp":"` + ts + `","type":"session_meta","payload":{"id":"cx-nomodel","cwd":"/work/app"}}`,
		`{"timestamp":"` + ts + `","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10000,"output_tokens":500,"total_tokens":10500}}}}`,
	}, "\n")+"\n")
	jsonOut.Reset()
	if err := cmdReportUsage(cJSON, []string{"--session", "cx-nomodel", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage --session cx-nomodel: %v", err)
	}
	rep = burnReport{}
	if err := json.Unmarshal(jsonOut.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.UnpricedModels) != 1 || rep.UnpricedModels[0] != "unknown" {
		t.Fatalf("burnReport for unnamed model = %+v, want UnpricedModels=[unknown]", rep)
	}

	// 3. Unlisted free model stays $0 without unpriced_models warning, while an
	//    unlisted non-free model on Claude/Antigravity path reports unpriced_models.
	tree := newBurnTree()
	tree.recordHarnessCall(harnessCall{
		Key: "free-1", Session: "s-free", AgentID: "main", Kind: "main", Main: true,
		Harness: "opencode", Model: "opencode/deepseek-v4.1-flash-free", Input: 10000, Output: 500,
	}, nil)
	freeRep := tree.report("free")
	if freeRep.Cost != 0 || len(freeRep.UnpricedModels) != 0 {
		t.Fatalf("free model reported as unpriced: %+v", freeRep)
	}

	claudeTree := newBurnTree()
	claudeTree.price(nil, "acme-unpriced-1")
	claudeRep := claudeTree.report("claude")
	if len(claudeRep.UnpricedModels) != 1 || claudeRep.UnpricedModels[0] != "acme-unpriced-1" {
		t.Fatalf("burnTree.price missed unpriced model: %+v", claudeRep)
	}
}

func TestHarnessFailedRepliesKeepTriggerAndError(t *testing.T) {
	home := t.TempDir()
	isolateHarnessEnv(t, home)
	base := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	baseMS := base.UnixMilli()

	// 1. OpenCode DB:
	//    - m_u1: user prompt
	//    - m_a1: assistant with tokens + bash tool
	//    - m_a2: zero-token assistant with error (must NOT reset lastTool=Bash)
	//    - m_a3: assistant with tokens -> must have Trigger="tool result: Bash"
	//    - m_u2: user prompt
	//    - m_a4 (t+5s): zero-token assistant with rate limit error (starts incident)
	//    - m_a5 (t+10s): partial-token assistant WITH rate limit error -> MUST emit error,
	//      price its tokens, keep trigger="typed prompt", AND NOT end lockout at t+10s!
	//    - m_a6 (t+20s): successful retry assistant with tokens -> Trigger="typed prompt",
	//      lockout ends at t+20s (15s after t+5s, single incident with 2 records).
	dbPath := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE session_v2 (id text PRIMARY KEY, project_id text, parent_id text, slug text, directory text, title text, version text, agent text, model text, cost real DEFAULT 0, tokens_input integer DEFAULT 0, tokens_output integer DEFAULT 0, tokens_reasoning integer DEFAULT 0, tokens_cache_read integer DEFAULT 0, tokens_cache_write integer DEFAULT 0, time_created integer, time_updated integer)`,
		`CREATE TABLE session_message (id text PRIMARY KEY, session_id text, type text, seq integer, time_created integer, time_updated integer, data text)`,
		`CREATE TABLE session_part (message_id text, session_id text, ordinal integer, type text, call_id text, time_created integer, time_updated integer, data text)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = db.Exec(`INSERT INTO session_v2 (id, parent_id, directory, title, agent, model, time_created, time_updated) VALUES ('oc-fail', '', '/work/app', 'Fail Test', 'build', '', ?, ?)`, baseMS, baseMS+20000)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_u1', 'oc-fail', 'user', 1, ?, ?, '{"text":"run tests"}')`, baseMS, baseMS)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_a1', 'oc-fail', 'assistant', 2, ?, ?, '{"model":{"id":"claude-sonnet-5-5"},"tokens":{"input":100000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":`+jsonInt(baseMS+1000)+`,"completed":`+jsonInt(baseMS+1000)+`}}')`, baseMS+1000, baseMS+1000)
	_, _ = db.Exec(`INSERT INTO session_part VALUES ('m_a1', 'oc-fail', 1, 'tool', 'c1', ?, ?, '{"type":"tool","name":"bash","state":{"status":"completed","input":{"command":"go test"}}}')`, baseMS+1000, baseMS+1000)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_a2', 'oc-fail', 'assistant', 3, ?, ?, '{"error":{"name":"APIError","message":"upstream 502"},"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":`+jsonInt(baseMS+2000)+`,"completed":`+jsonInt(baseMS+2000)+`}}')`, baseMS+2000, baseMS+2000)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_a3', 'oc-fail', 'assistant', 4, ?, ?, '{"model":{"id":"claude-sonnet-5-5"},"tokens":{"input":100000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":`+jsonInt(baseMS+3000)+`,"completed":`+jsonInt(baseMS+3000)+`}}')`, baseMS+3000, baseMS+3000)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_u2', 'oc-fail', 'user', 5, ?, ?, '{"text":"continue"}')`, baseMS+4000, baseMS+4000)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_a4', 'oc-fail', 'assistant', 6, ?, ?, '{"error":{"name":"APIError","message":"You have hit your usage limit"},"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":`+jsonInt(baseMS+5000)+`,"completed":`+jsonInt(baseMS+5000)+`}}')`, baseMS+5000, baseMS+5000)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_a5', 'oc-fail', 'assistant', 7, ?, ?, '{"model":{"id":"claude-sonnet-5-5"},"error":{"name":"APIError","message":"You have hit your usage limit"},"tokens":{"input":100000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":`+jsonInt(baseMS+10000)+`,"completed":`+jsonInt(baseMS+10000)+`}}')`, baseMS+10000, baseMS+10000)
	_, _ = db.Exec(`INSERT INTO session_message VALUES ('m_a6', 'oc-fail', 'assistant', 8, ?, ?, '{"model":{"id":"claude-sonnet-5-5"},"tokens":{"input":100000,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":`+jsonInt(baseMS+20000)+`,"completed":`+jsonInt(baseMS+20000)+`}}')`, baseMS+20000, baseMS+20000)
	_ = db.Close()

	var ocCalls []harnessCall
	if err := parseOpenCodeDB(dbPath, "oc-fail", 0, func(hc harnessCall) { ocCalls = append(ocCalls, hc) }); err != nil {
		t.Fatalf("parseOpenCodeDB: %v", err)
	}
	var pricedTrigs []string
	var partialErrFound bool
	for _, hc := range ocCalls {
		if hc.Input+hc.Output+hc.CR+hc.CW5+hc.CW1 > 0 {
			pricedTrigs = append(pricedTrigs, hc.Trigger)
			if hc.Error != "" && strings.Contains(hc.Error, "usage limit") {
				partialErrFound = true
			}
		}
	}
	wantOCTrigs := []string{"typed prompt", "tool result: Bash", "typed prompt", "typed prompt"}
	if strings.Join(pricedTrigs, "|") != strings.Join(wantOCTrigs, "|") {
		t.Fatalf("OpenCode triggers = %v, want %v", pricedTrigs, wantOCTrigs)
	}
	if !partialErrFound {
		t.Fatalf("OpenCode partial-token assistant error was dropped: %+v", ocCalls)
	}

	// Verify window report: 1 limit incident with 2 records, lockout 15s (t+5s -> t+20s,
	// NOT split or ended by the errored partial-token call at t+10s), and all 4 priced calls counted.
	var out bytes.Buffer
	c := &cli{out: &out, dir: t.TempDir(), asJSON: true}
	if err := cmdReportUsage(c, []string{"--since", "2h", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage: %v", err)
	}
	var rep whReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Calls != 4 {
		t.Fatalf("window calls = %d, want 4 (including partial-token errored call)", rep.Calls)
	}
	if len(rep.Limits.Incidents) != 1 {
		t.Fatalf("limit incidents = %+v, want 1 merged incident", rep.Limits.Incidents)
	}
	inc := rep.Limits.Incidents[0]
	if inc.Records != 2 || inc.LockoutSeconds == nil || math.Abs(*inc.LockoutSeconds-15) > 0.1 {
		t.Fatalf("incident = %+v, want Records=2 and LockoutSeconds=15", inc)
	}
	if rep.Limits.OtherErrs["opencode_error"] != 1 {
		t.Fatalf("other_api_errors = %+v, want opencode_error=1", rep.Limits.OtherErrs)
	}
	// Verify --session burn also prices all 4 calls (including partial-token errored call).
	out.Reset()
	if err := cmdReportUsage(c, []string{"--session", "oc-fail", "--json"}); err != nil {
		t.Fatalf("cmdReportUsage --session: %v", err)
	}
	var burnRep burnReport
	if err := json.Unmarshal(out.Bytes(), &burnRep); err != nil {
		t.Fatal(err)
	}
	if burnRep.Calls != 4 {
		t.Fatalf("--session calls = %d, want 4", burnRep.Calls)
	}

	// 2. OpenCode JSONL: partial-token error + zero-token error preserves trigger.
	jsonlPath := filepath.Join(t.TempDir(), "oc-partial.jsonl")
	whWrite(t, jsonlPath, strings.Join([]string{
		fmt.Sprintf(`{"type":"opencode_session","id":"oc-j","directory":"/work/app","title":"J","time_created":%d,"time_updated":%d}`, baseMS, baseMS+3000),
		fmt.Sprintf(`{"type":"opencode_message","id":"u1","time_created":%d,"time_updated":%d,"data":{"role":"user","text":"hello"}}`, baseMS, baseMS),
		fmt.Sprintf(`{"type":"opencode_message","id":"a1","time_created":%d,"time_updated":%d,"data":{"role":"assistant","modelID":"claude-sonnet-5-5","error":{"name":"APIError","message":"You have hit your usage limit"},"tokens":{"input":1000,"output":50,"reasoning":0,"cache":{"read":0,"write":0}}}}`, baseMS+1000, baseMS+1000),
		fmt.Sprintf(`{"type":"opencode_message","id":"a2","time_created":%d,"time_updated":%d,"data":{"role":"assistant","modelID":"claude-sonnet-5-5","tokens":{"input":1000,"output":50,"reasoning":0,"cache":{"read":0,"write":0}}}}`, baseMS+2000, baseMS+2000),
	}, "\n")+"\n")
	var jCalls []harnessCall
	if err := parseOpenCodeJSONLFile(usageFile{Path: jsonlPath, Session: "oc-j", Harness: "opencode", Main: true}, func(hc harnessCall) {
		jCalls = append(jCalls, hc)
	}); err != nil {
		t.Fatalf("parseOpenCodeJSONLFile: %v", err)
	}
	if len(jCalls) != 2 || !strings.Contains(jCalls[0].Error, "usage limit") || jCalls[1].Trigger != "typed prompt" {
		t.Fatalf("OpenCode JSONL partial error / trigger failed: %+v", jCalls)
	}

	// 3. Antigravity PLANNER_RESPONSE with BOTH error and non-zero tokens keeps error and trigger.
	agyPath := filepath.Join(t.TempDir(), "agy-partial.jsonl")
	whWrite(t, agyPath, strings.Join([]string{
		`{"step_index":1,"type":"USER_INPUT","created_at":"` + base.Format(time.RFC3339) + `","content":"fix bug"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"` + base.Add(2*time.Second).Format(time.RFC3339) + `","model":"gemini-4-neon-high","input_tokens":5000,"output_tokens":100,"error":"You have hit your usage limit"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","created_at":"` + base.Add(10*time.Second).Format(time.RFC3339) + `","model":"gemini-4-neon-high","input_tokens":5000,"output_tokens":200}`,
	}, "\n")+"\n")
	var agyCalls []harnessCall
	if err := parseAntigravityHarnessFile(usageFile{Path: agyPath, Session: "agy-p", Harness: "antigravity", Main: true}, func(hc harnessCall) {
		agyCalls = append(agyCalls, hc)
	}); err != nil {
		t.Fatalf("parseAntigravityHarnessFile: %v", err)
	}
	if len(agyCalls) != 2 || !strings.Contains(agyCalls[0].Error, "usage limit") || agyCalls[0].Input != 5000 || agyCalls[1].Trigger != "typed prompt" {
		t.Fatalf("Antigravity partial error / trigger failed: %+v", agyCalls)
	}

	// 4. Gemini CLI error and nil-token records preserve trigger (user prompt & tool result).
	gemPath := filepath.Join(t.TempDir(), "session-gem-trig.json")
	whWrite(t, gemPath, `{
		"sessionId":"gem-trig","projectRoot":"/work/app","model":"gemini-4-neon",
		"messages":[
			{"id":"g1","type":"user","timestamp":"`+base.Format(time.RFC3339)+`","content":"check status"},
			{"id":"g2","type":"error","timestamp":"`+base.Add(1*time.Second).Format(time.RFC3339)+`","content":"temporary 503"},
			{"id":"g3","type":"info","timestamp":"`+base.Add(2*time.Second).Format(time.RFC3339)+`","content":"retrying"},
			{"id":"g4","type":"gemini","timestamp":"`+base.Add(3*time.Second).Format(time.RFC3339)+`","tokens":{"input":1000,"output":50},"toolCalls":[{"id":"t1","name":"run_shell_command","args":{"command":"ls"},"status":"success"}]},
			{"id":"g5","type":"error","timestamp":"`+base.Add(4*time.Second).Format(time.RFC3339)+`","content":"rate limit"},
			{"id":"g6","type":"gemini","timestamp":"`+base.Add(5*time.Second).Format(time.RFC3339)+`","tokens":{"input":1200,"output":60}}
		]
	}`)
	var gemCalls []harnessCall
	if err := parseGeminiCLIHarnessFile(usageFile{Path: gemPath, Session: "gem-trig", Harness: "gemini-cli", Main: true}, func(hc harnessCall) {
		gemCalls = append(gemCalls, hc)
	}); err != nil {
		t.Fatalf("parseGeminiCLIHarnessFile: %v", err)
	}
	var gemTrigs []string
	for _, hc := range gemCalls {
		if hc.Input+hc.Output+hc.CR > 0 {
			gemTrigs = append(gemTrigs, hc.Trigger)
		}
	}
	if strings.Join(gemTrigs, "|") != "typed prompt|tool result: Bash" {
		t.Fatalf("Gemini triggers after error/nil-token records = %v, want [typed prompt, tool result: Bash]", gemTrigs)
	}
}

func TestWhereTextLimitEventsShowHarness(t *testing.T) {
	sc := &whScan{
		calls: map[string]*whCall{}, sessions: map[string]*whSession{},
		limitSeen: map[string]bool{}, apiErrors: map[string]int{},
		scriptTool: map[string]int{}, shipIDs: map[string]whShip{},
		since: 1000, end: 100000,
	}
	sc.applyHarnessCall(harnessCall{Session: "cx-1", Harness: "codex", Main: true, TS: 2000, Error: "You have hit your usage limit"}, nil)
	sc.applyHarnessCall(harnessCall{Session: "oc-1", Harness: "opencode", Main: true, TS: 3000, Error: "You have hit your usage limit"}, nil)
	text := whereText(sc.report(5))
	if !strings.Contains(text, "[codex] session cx-1:") {
		t.Errorf("whereText omitted [codex] harness on limit event:\n%s", text)
	}
	if !strings.Contains(text, "[opencode] session oc-1:") {
		t.Errorf("whereText omitted [opencode] harness on limit event:\n%s", text)
	}
}

func TestCostHintPartsAttribution(t *testing.T) {
	// 1. Unlisted model with multiple token buckets (Output + CR) and CostHint=1.5:
	//    must NOT book everything as Input; goes to Unattributed with total == 1.5.
	sc := &whScan{
		calls: map[string]*whCall{}, sessions: map[string]*whSession{},
		limitSeen: map[string]bool{}, apiErrors: map[string]int{},
		scriptTool: map[string]int{}, shipIDs: map[string]whShip{},
		since: 1000, end: 100000,
	}
	sc.applyHarnessCall(harnessCall{
		Key: "oc-hint-1", Session: "oc-s", AgentID: "main", Kind: "main", Main: true,
		Harness: "opencode", File: "db#oc-s", TS: 2000, Model: "acme-unlisted-v1",
		Input: 0, Output: 100000, CR: 500000, CostHint: 1.5,
	}, nil)
	rep := sc.report(5)
	if math.Abs(rep.Cost-1.5) > 1e-9 || rep.Parts.Input != 0 || rep.Parts.Output != 0 || rep.Parts.Read != 0 || math.Abs(rep.Parts.Unattributed-1.5) > 1e-9 {
		t.Fatalf("unlisted CostHint parts = %+v (cost=%.4f), want Unattributed=1.5 and Input/Output/Read=0", rep.Parts, rep.Cost)
	}
	txt := whereText(rep)
	if !strings.Contains(txt, "unattributed $1.50") {
		t.Fatalf("whereText missing unattributed cost part:\n%s", txt)
	}

	// 2. Single non-zero token bucket (Output only) attributes 100% to Output.
	singleParts, assumed, _ := resolveHarnessCost(nil, "acme-unlisted-v1", 0, 100000, 0, 0, 0, 1.5, false)
	if assumed || math.Abs(singleParts.Output-1.5) > 1e-9 || singleParts.Input != 0 || singleParts.Unattributed != 0 {
		t.Fatalf("single-bucket CostHint parts = %+v assumed=%v, want Output=1.5", singleParts, assumed)
	}

	// 3. Unlisted version of a known family scales proportionally across buckets.
	famParts, famAssumed, _ := resolveHarnessCost(nil, "claude-opus-5-6", 100000, 10000, 0, 0, 500000, 2.0, false)
	if famAssumed || math.Abs(famParts.total()-2.0) > 1e-9 || famParts.Unattributed != 0 || famParts.Input <= 0 || famParts.Output <= 0 || famParts.Read <= 0 {
		t.Fatalf("family CostHint parts = %+v assumed=%v, want proportional split summing to 2.0", famParts, famAssumed)
	}
}

func TestRunnerWorkTreeUnderCustomCacheDir(t *testing.T) {
	for _, p := range []string{
		"/data/wp/runner/work/job1-warm-p2-3",
		"/data/wpcache/work/job1-2",
		"/data/wpcache/work/job12-obj-999",
		"/data/wpcache/work/job42-98765/subdir",
	} {
		if got := whLaunch("antigravity", p, "", ""); got != "runner job" {
			t.Errorf("whLaunch(%q) = %q, want runner job", p, got)
		}
		if got := whProject(p, "antigravity"); got != "runner jobs" {
			t.Errorf("whProject(%q) = %q, want runner jobs", p, got)
		}
	}
	for _, p := range []string{
		"/home/user/work/job-board",
		"/home/user/work/job1-notes",
		"/home/user/projects/app",
	} {
		if got := whLaunch("antigravity", p, "", ""); got != "interactive or unknown" {
			t.Errorf("whLaunch(%q) = %q, want interactive or unknown", p, got)
		}
	}
}
