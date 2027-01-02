package transcript

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func j(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type m = map[string]any

func ts(sec int) string {
	return time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC).Add(time.Duration(sec) * time.Second).Format("2006-01-02T15:04:05.000Z")
}

func assistant(id string, sec int, usage m, content ...m) string {
	r := m{"type": "assistant", "uuid": "u-" + id + fmt.Sprint(sec), "timestamp": ts(sec), "requestId": "req-" + id,
		"message": m{"id": id, "model": "model-a", "content": content, "usage": usage}}
	return j(r)
}

func toolUse(id, name string, input m) m {
	return m{"type": "tool_use", "id": id, "name": name, "input": input}
}

func result(id string, sec int, isErr bool, text string, tur any) string {
	r := m{"type": "user", "uuid": "r-" + id, "timestamp": ts(sec),
		"message": m{"content": []m{{"type": "tool_result", "tool_use_id": id, "is_error": isErr, "content": text}}}}
	if tur != nil {
		r["toolUseResult"] = tur
	}
	return j(r)
}

func parse(t *testing.T, file string, lines ...string) *Result {
	t.Helper()
	r, err := Parse(strings.NewReader(strings.Join(lines, "\n")+"\n"), file)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestModelCallDedupedByMessageAndUsageFromLastLine(t *testing.T) {
	r := parse(t, "main",
		assistant("m1", 1, m{"input_tokens": 3, "output_tokens": 1}, m{"type": "thinking"}),
		assistant("m1", 2, m{"input_tokens": 3, "output_tokens": 40, "cache_read_input_tokens": 100, "cache_creation_input_tokens": 10,
			"output_tokens_details": m{"thinking_tokens": 25}}, m{"type": "text", "text": "x"}),
		assistant("m2", 3, m{"input_tokens": 1, "output_tokens": 2}),
	)
	if len(r.ModelCalls) != 2 {
		t.Fatalf("calls = %d, want 2 (a streamed message is one call)", len(r.ModelCalls))
	}
	c := r.ModelCalls[0]
	if *c.Output != 40 || *c.Thinking != 25 || *c.CacheRead != 100 || *c.Context != 113 {
		t.Errorf("usage not from the last line: %+v", c)
	}
	if *c.At != *parseTS(ts(1)) || *c.EndAt != *parseTS(ts(2)) {
		t.Errorf("at/end_at = %v/%v", *c.At, *c.EndAt)
	}
}

func TestMissingFieldsAreNil(t *testing.T) {
	r := parse(t, "main", assistant("m1", 1, m{"output_tokens": 5}, toolUse("t1", "Read", m{"file_path": "/a/b.md"})))
	c := r.ModelCalls[0]
	if c.Input != nil || c.CacheRead != nil || c.Thinking != nil || c.CacheW5m != nil || c.Context != nil || c.ColdInferred != nil || c.GapMS != nil || c.StopReason != nil {
		t.Errorf("a missing value must be nil, not 0: %+v", c)
	}
	tc := r.ToolCalls[0]
	if tc.ResultAt != nil || tc.IsError != nil || tc.ExitCode != nil || tc.LinesAdded != nil || tc.ReadOffset != nil || tc.IsTest != nil {
		t.Errorf("a call with no result has nil result fields: %+v", tc)
	}
	r = parse(t, "main", j(m{"type": "assistant", "message": m{"id": "x", "model": "model-a"}}))
	if r.ModelCalls[0].At != nil {
		t.Errorf("a record with no time has a nil At")
	}
}

func TestUnknownRecordsCountedByType(t *testing.T) {
	r := parse(t, "main",
		j(m{"type": "brand-new-thing", "timestamp": ts(1)}),
		j(m{"type": "brand-new-thing"}),
		j(m{"type": "system", "subtype": "new_sub"}),
		j(m{"type": "attachment", "attachment": m{"type": "new_attach"}}),
		j(m{"type": "file-history-snapshot"}),
		"not json",
		j(m{"nothing": 1}),
	)
	want := map[string]int{"brand-new-thing": 2, "system/new_sub": 1, "attachment/new_attach": 1, "(unreadable)": 1, "(no type)": 1}
	for k, n := range want {
		if r.Unknown[k] != n {
			t.Errorf("Unknown[%q] = %d, want %d (all: %v)", k, r.Unknown[k], n, r.Unknown)
		}
	}
	if r.UnknownTotal() != 6 || r.Ignored["file-history-snapshot"] != 1 {
		t.Errorf("total %d ignored %v", r.UnknownTotal(), r.Ignored)
	}
	if r.Lines != 7 {
		t.Errorf("lines = %d", r.Lines)
	}
}

func TestSubAgentAttribution(t *testing.T) {
	sub := m{"type": "assistant", "isSidechain": true, "agentId": "ab12", "timestamp": ts(5),
		"message": m{"id": "sm1", "model": "model-b", "content": []m{toolUse("st1", "Bash", m{"command": "ls -la"})}, "usage": m{"output_tokens": 3}}}
	r := parse(t, "subagents/agent-ab12.jsonl", j(sub))
	c := r.ModelCalls[0]
	if c.Thread != "ab12" || !c.Sidechain || r.ToolCalls[0].Thread != "ab12" {
		t.Errorf("sub-agent rows must carry its thread: %+v", c)
	}
	r = parse(t, "subagents/agent-cd34.jsonl", assistant("sm2", 6, m{"output_tokens": 1}))
	if r.ModelCalls[0].Thread != "cd34" || !r.ModelCalls[0].Sidechain {
		t.Errorf("thread from file name: %+v", r.ModelCalls[0])
	}
	if len(r.Settings) != 0 {
		t.Errorf("a sub-agent's model is not the session's setting: %+v", r.Settings)
	}
	r = parse(t, "main", assistant("m1", 1, m{"output_tokens": 1}))
	if r.ModelCalls[0].Thread != MainThread || r.ModelCalls[0].Sidechain {
		t.Errorf("main thread: %+v", r.ModelCalls[0])
	}
}

func TestSpawnLinksResult(t *testing.T) {
	r := parse(t, "main",
		assistant("m1", 1, m{"output_tokens": 1}, toolUse("a1", "Agent", m{"subagent_type": "probe", "description": "look around", "run_in_background": true})),
		result("a1", 9, false, "done", m{"status": "completed", "agentId": "ab12", "resolvedModel": "model-b", "totalDurationMs": 8000, "totalTokens": 1234}),
	)
	if len(r.Spawns) != 1 {
		t.Fatalf("spawns = %d", len(r.Spawns))
	}
	s := r.Spawns[0]
	if *s.AgentType != "probe" || *s.AgentID != "ab12" || *s.Tokens != 1234 || *s.DurationMS != 8000 || !*s.Background || *s.Status != "completed" {
		t.Errorf("spawn = %+v", s)
	}
}

func TestCompactionAndTurns(t *testing.T) {
	r := parse(t, "main",
		j(m{"type": "user", "uuid": "p1", "timestamp": ts(1), "promptId": "pr1", "turnOrigin": "human", "message": m{"content": "hello there"},
			"turnPosition": m{"promptIndex": 0, "turnIndex": 0}}),
		assistant("m1", 2, m{"output_tokens": 1}),
		j(m{"type": "system", "subtype": "turn_duration", "timestamp": ts(3), "durationMs": 2000, "messageCount": 4}),
		j(m{"type": "system", "subtype": "compact_boundary", "uuid": "c1", "timestamp": ts(4),
			"compactMetadata": m{"trigger": "auto", "preTokens": 900, "postTokens": 100}}),
		j(m{"type": "user", "uuid": "p2", "timestamp": ts(5), "isCompactSummary": true, "message": m{"content": "summary"}}),
		j(m{"type": "user", "uuid": "p3", "timestamp": ts(6), "turnOrigin": "task_notification", "message": m{"content": "done"}}),
		j(m{"type": "user", "uuid": "p4", "timestamp": ts(7), "message": m{"content": "no origin recorded"}}),
	)
	if len(r.Turns) != 3 {
		t.Fatalf("turns = %d, want 3 (a compact summary is not a turn)", len(r.Turns))
	}
	t0 := r.Turns[0]
	if *t0.Origin != "human" || *t0.DurationMS != 2000 || *t0.Messages != 4 || *t0.PromptBytes != 11 || *t0.PromptID != "pr1" {
		t.Errorf("turn 0 = %+v", t0)
	}
	if *r.Turns[1].Origin != "task_notification" || r.Turns[2].Origin != nil {
		t.Errorf("origins: %v %v (a turn whose record says nothing is nil)", r.Turns[1].Origin, r.Turns[2].Origin)
	}
	if len(r.Compactions) != 1 {
		t.Fatalf("compactions = %d", len(r.Compactions))
	}
	c := r.Compactions[0]
	if *c.Trigger != "auto" || *c.PreTokens != 900 || *c.PostTokens != 100 || c.Dropped != nil {
		t.Errorf("compaction = %+v", c)
	}
	if got := *r.ModelCalls[0].TurnUID; got != "p1" {
		t.Errorf("model call turn = %q", got)
	}
}

func TestEditLineDeltas(t *testing.T) {
	r := parse(t, "main",
		assistant("m1", 1, m{"output_tokens": 1},
			toolUse("e1", "Edit", m{"file_path": "/r/a.go"}),
			toolUse("e2", "Write", m{"file_path": "/r/a_test.go"}),
			toolUse("e3", "Edit", m{"file_path": "/r/b.go"})),
		result("e1", 2, false, "ok", m{"type": "update", "filePath": "/r/a.go",
			"structuredPatch": []m{{"lines": []string{" ctx", "+one", "+two", "-gone", " ctx", "+three"}}}}),
		result("e2", 3, false, "ok", m{"type": "create", "filePath": "/r/a_test.go", "content": "a\nb\nc\n"}),
		result("e3", 4, true, "Exit code 2\nboom", nil),
	)
	by := map[string]ToolCall{}
	for _, c := range r.ToolCalls {
		by[c.ToolUseID] = c
	}
	if e := by["e1"]; *e.LinesAdded != 3 || *e.LinesRemoved != 1 || *e.IsTest {
		t.Errorf("e1 = +%v -%v test %v", *e.LinesAdded, *e.LinesRemoved, *e.IsTest)
	}
	if e := by["e2"]; *e.LinesAdded != 3 || *e.LinesRemoved != 0 || !*e.IsTest {
		t.Errorf("created file: lines are the content's, and it is a test: %+v", e)
	}
	e := by["e3"]
	if e.LinesAdded != nil || !*e.IsError || *e.ExitCode != 2 {
		t.Errorf("a failed edit has no line counts: %+v", e)
	}
}

func TestToolTargetsAndBashFacts(t *testing.T) {
	r := parse(t, "main",
		assistant("m1", 1, m{"output_tokens": 1},
			toolUse("r1", "Read", m{"file_path": "/r/docs/x.md", "offset": 10, "limit": 50}),
			toolUse("s1", "Skill", m{"skill": "review"}),
			toolUse("w1", "WebFetch", m{"url": "https://example.test/p?token=secret#frag"}),
			toolUse("b1", "Bash", m{"command": "go test ./... -run TestA -count=1 -v extra words here"}),
			toolUse("p1", "ExitPlanMode", m{"plan": "abcdef"}),
			toolUse("d1", "TodoWrite", m{"todos": []any{1, 2, 3}})),
		result("b1", 3, true, "Exit code 1\nFAIL", m{"interrupted": false}),
	)
	by := map[string]ToolCall{}
	for _, c := range r.ToolCalls {
		by[c.ToolUseID] = c
	}
	if c := by["r1"]; *c.ReadOffset != 10 || *c.ReadLimit != 50 || *c.Target != "/r/docs/x.md" {
		t.Errorf("read = %+v", c)
	}
	if *by["s1"].Target != "review" || *by["s1"].TargetKind != "skill" {
		t.Errorf("skill = %+v", by["s1"])
	}
	if got := *by["w1"].Target; got != "https://example.test/p" {
		t.Errorf("a URL keeps no query or fragment, got %q", got)
	}
	b := by["b1"]
	if *b.Target != "go test ./... -run TestA -count=1" || *b.ExitCode != 1 || !*b.IsError || *b.Interrupted {
		t.Errorf("bash = %+v", b)
	}
	if *by["p1"].PlanChars != 6 || *by["d1"].TodoItems != 3 {
		t.Errorf("plan/todo = %+v %+v", by["p1"], by["d1"])
	}
}

func TestInjectedFiles(t *testing.T) {
	r := parse(t, "main",
		j(m{"type": "attachment", "uuid": "a1", "timestamp": ts(1), "attachment": m{"type": "instructions",
			"files": []m{{"path": "/r/AGENTS.md", "type": "Project", "content": "12345"}, {"path": "/m/MEMORY.md", "type": "AutoMem", "content": "123"}}}}),
		j(m{"type": "attachment", "uuid": "a2", "timestamp": ts(2), "attachment": m{"type": "file", "filename": "/r/x.go",
			"content": m{"file": m{"content": "abcd", "numLines": 1}}}}),
		j(m{"type": "attachment", "uuid": "a3", "attachment": m{"type": "skill_listing", "content": "abc", "skillCount": 2}}),
		j(m{"type": "attachment", "uuid": "a4", "attachment": m{"type": "compact_file_reference", "filename": "/r/y.go"}}),
	)
	if len(r.Injected) != 5 {
		t.Fatalf("injected = %d", len(r.Injected))
	}
	if r.Injected[0].Uid == r.Injected[1].Uid {
		t.Errorf("two files of one record need distinct uids")
	}
	if *r.Injected[0].Bytes != 5 || *r.Injected[1].Bytes != 3 || *r.Injected[1].FileType != "AutoMem" {
		t.Errorf("instructions = %+v %+v", r.Injected[0], r.Injected[1])
	}
	if *r.Injected[2].Lines != 1 || *r.Injected[3].Count != 2 || r.Injected[4].Bytes != nil {
		t.Errorf("file/listing/reference = %+v %+v %+v", r.Injected[2], r.Injected[3], r.Injected[4])
	}
}

func TestColdCacheInferredFromGap(t *testing.T) {
	split := func(w5, w1 int) m {
		return m{"output_tokens": 1, "cache_creation_input_tokens": w5 + w1, "cache_read_input_tokens": 0,
			"cache_creation": m{"ephemeral_5m_input_tokens": w5, "ephemeral_1h_input_tokens": w1}}
	}
	plain := func(write int) m {
		return m{"output_tokens": 1, "cache_creation_input_tokens": write, "cache_read_input_tokens": 0}
	}
	t.Run("5 minute cache, split known", func(t *testing.T) {
		r := parse(t, "main", assistant("m1", 0, split(50, 0)), assistant("m2", 100, split(0, 0)), assistant("m3", 100+400, split(60, 0)), assistant("m4", 100+400+10, m{"output_tokens": 1}))
		c := r.ModelCalls
		if c[0].ColdInferred != nil || c[0].GapMS != nil {
			t.Errorf("the first call has no gap: %+v", c[0])
		}
		if *c[1].ColdInferred || !*c[2].ColdInferred || *c[2].GapMS != 400_000 {
			t.Errorf("cold: %v %v gap %v", *c[1].ColdInferred, *c[2].ColdInferred, *c[2].GapMS)
		}
		if c[3].ColdInferred != nil {
			t.Errorf("no cache figure: cannot be judged, got %v", *c[3].ColdInferred)
		}
	})
	t.Run("1 hour cache lives past 5 minutes", func(t *testing.T) {
		r := parse(t, "main", assistant("m1", 0, split(0, 50)), assistant("m2", 400, split(0, 60)), assistant("m3", 400+4000, plain(60)))
		c := r.ModelCalls
		if c[1].ColdInferred == nil || *c[1].ColdInferred {
			t.Errorf("400 s after a 1 hour write is not cold: %v", c[1].ColdInferred)
		}
		if c[2].ColdInferred == nil || !*c[2].ColdInferred {
			t.Errorf("4000 s after a 1 hour write is cold: %v", c[2].ColdInferred)
		}
	})
	t.Run("a read of all the previous call cached is warm", func(t *testing.T) {
		read := func(r, w int) m {
			return m{"output_tokens": 1, "cache_creation_input_tokens": w, "cache_read_input_tokens": r,
				"cache_creation": m{"ephemeral_5m_input_tokens": w, "ephemeral_1h_input_tokens": 0}}
		}
		r := parse(t, "main", assistant("m1", 0, read(0, 100)), assistant("m2", 400, read(100, 500)), assistant("m3", 800, read(50, 700)))
		c := r.ModelCalls
		if c[1].ColdInferred == nil || *c[1].ColdInferred {
			t.Errorf("the whole previous cache was read back, so it had not expired: %v", c[1].ColdInferred)
		}
		if c[2].ColdInferred == nil || !*c[2].ColdInferred {
			t.Errorf("only part of the previous cache was read after the gap: cold, got %v", c[2].ColdInferred)
		}
	})
	t.Run("split unknown", func(t *testing.T) {
		r := parse(t, "main", assistant("m1", 0, plain(50)), assistant("m2", 400, plain(60)), assistant("m3", 400+4000, plain(60)), assistant("m4", 400+4000+10, plain(60)))
		c := r.ModelCalls
		if c[1].ColdInferred != nil {
			t.Errorf("between 5 and 60 minutes with no split: undeterminable, got %v", *c[1].ColdInferred)
		}
		if c[2].ColdInferred == nil || !*c[2].ColdInferred {
			t.Errorf("over an hour is cold whichever cache it was: %v", c[2].ColdInferred)
		}
		if c[3].ColdInferred == nil || *c[3].ColdInferred {
			t.Errorf("10 s is warm whichever cache it was: %v", c[3].ColdInferred)
		}
	})
}

func TestSettingsTimelineAndUntimedRecord(t *testing.T) {
	r := parse(t, "main",
		assistant("m1", 1, m{"output_tokens": 1}),
		j(m{"type": "permission-mode", "permissionMode": "plan"}),
		j(m{"type": "permission-mode", "permissionMode": "plan"}),
		assistant("m2", 3, m{"output_tokens": 1}),
	)
	var plan *Setting
	for i := range r.Settings {
		if r.Settings[i].Name == "permission_mode" {
			plan = &r.Settings[i]
		}
	}
	if plan == nil || plan.At != nil || plan.NearAt == nil || *plan.NearAt != *parseTS(ts(1)) || plan.Value != "plan" {
		t.Fatalf("permission mode: %+v", plan)
	}
	n := 0
	for _, s := range r.Settings {
		if s.Name == "permission_mode" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("a repeated value is not a change: %d rows", n)
	}
}

func TestParseIsDeterministicAndLongLinesCounted(t *testing.T) {
	long := `{"type":"x","pad":"` + strings.Repeat("a", MaxLine+10) + `"}`
	lines := []string{assistant("m1", 1, m{"output_tokens": 1}), long, assistant("m2", 2, m{"output_tokens": 1})}
	a, b := parse(t, "main", lines...), parse(t, "main", lines...)
	if a.Unknown["(too long)"] != 1 || len(a.ModelCalls) != 2 {
		t.Errorf("too long: %v calls %d", a.Unknown, len(a.ModelCalls))
	}
	if j(a) != j(b) {
		t.Errorf("parsing the same bytes twice gave different results")
	}
}

// A message whose content array is malformed loses its tool calls or its
// prompt: the loss is counted by name, and a half-decoded user message is not
// recorded as a human prompt.
func TestUndecodedFieldsAreCounted(t *testing.T) {
	bad := j(m{"type": "assistant", "uuid": "u-bad", "timestamp": ts(1), "requestId": "req-bad",
		"message": m{"id": "mb", "model": "model-a", "usage": m{"output_tokens": 2},
			"content": []any{toolUse("tb", "Read", m{"file_path": "/a"}), 5}}})
	badUser := j(m{"type": "user", "uuid": "ub", "timestamp": ts(2), "promptId": "p1",
		"message": m{"content": []any{m{"type": "text", "text": "hello"}, 5}}})
	badLine := j(m{"type": "system", "subtype": "x", "uuid": "sl", "timestamp": 5})
	badInput := j(m{"type": "assistant", "uuid": "u-in", "timestamp": ts(3), "requestId": "req-in",
		"message": m{"id": "mi", "model": "model-a", "usage": m{"output_tokens": 2},
			"content": []m{toolUse("ti", "Read", m{"file_path": 7})}}})
	r := parse(t, "main", bad, badUser, badLine, badInput)
	for _, k := range []string{"undecoded/assistant_content", "undecoded/user_content", "undecoded/line_field", "undecoded/tool_input"} {
		if r.Ignored[k] != 1 {
			t.Errorf("%s = %d, want 1 (ignored: %v)", k, r.Ignored[k], r.Ignored)
		}
	}
	if len(r.Turns) != 0 {
		t.Errorf("a half-decoded user message became %d turn(s)", len(r.Turns))
	}
	if len(r.ModelCalls) != 2 {
		t.Errorf("the model calls still count, got %d", len(r.ModelCalls))
	}
}

func TestURLHeadDropsQueryFragmentAndUserinfo(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:pw@host.example/a/b?token=x#frag": "https://host.example/a/b",
		"https://host.example/a@b?x=1":                  "https://host.example/a@b",
		"http://u@host":                                 "http://host",
		"https://host.example/p":                        "https://host.example/p",
	} {
		if got := urlHead(in); got != want {
			t.Errorf("urlHead(%q) = %q, want %q", in, got, want)
		}
	}
}

// A tool whose input has a non-string content (an MCP tool's content list) is
// not an undecoded field: nothing is lost, as only the Write tool reads it.
func TestNonStringContentInToolInputIsNotUndecoded(t *testing.T) {
	rec := j(m{"type": "assistant", "uuid": "u-mcp", "timestamp": ts(1), "requestId": "req-mcp",
		"message": m{"id": "mm", "model": "model-a", "usage": m{"output_tokens": 2},
			"content": []m{toolUse("tm", "mcp__x__y", m{"content": []any{m{"type": "text"}}})}}})
	r := parse(t, "main", rec)
	if r.Ignored["undecoded/tool_input"] != 0 {
		t.Errorf("ignored: %v", r.Ignored)
	}
	if len(r.ToolCalls) != 1 {
		t.Errorf("tool calls %d, want 1", len(r.ToolCalls))
	}
}

// A Write whose content is no text is counted undecoded, and the script it
// saved writes what is not known: running it is not a call that wrote
// nothing (c7406).
func TestWriteWithNonStringContent(t *testing.T) {
	r := parse(t, "main",
		withCwd(assistant("m1", 1, m{"output_tokens": 1}, toolUse("w1", "Write", m{"file_path": "/r/e.py", "content": "open('/r/a.go','w').write('x')"})), "/r"),
		withCwd(assistant("m2", 2, m{"output_tokens": 1}, toolUse("w2", "Write", m{"file_path": "/r/e.py", "content": []any{m{"type": "text"}}})), "/r"),
		withCwd(assistant("m3", 3, m{"output_tokens": 1}, toolUse("b1", "Bash", m{"command": "python3 /r/e.py"})), "/r"),
	)
	if r.Ignored["undecoded/write_content"] != 1 {
		t.Errorf("ignored: %v", r.Ignored)
	}
	for _, c := range r.ToolCalls {
		if c.ToolUseID == "b1" && c.ShellWrite != nil {
			t.Errorf("running a script whose text was not read: shell write %v, want unknown", *c.ShellWrite)
		}
	}
}

func TestNestedMemoryAndReplMode(t *testing.T) {
	r := parse(t, "main",
		assistant("m1", 1, m{"output_tokens": 1}),
		j(m{"type": "repl-mode", "replMode": true}),
		j(m{"type": "repl-mode", "replMode": true}),
		j(m{"type": "repl-mode", "replMode": false}),
		j(m{"type": "repl-mode"}),
		j(m{"type": "repl-mode", "agentId": "sub1", "replMode": true}),
		j(m{"type": "attachment", "uuid": "nm1", "timestamp": ts(2), "attachment": m{
			"type": "nested_memory", "path": "/r/sub/CLAUDE.md", "displayPath": "CLAUDE.md",
			"content": m{"path": "/r/sub/CLAUDE.md", "type": "Project", "content": "hello world", "contentDiffersFromDisk": false},
		}}),
		j(m{"type": "attachment", "uuid": "nm2", "timestamp": ts(3), "attachment": m{
			"type": "nested_memory", "displayPath": "AGENTS.md",
			"content": m{"type": "Project"},
		}}),
		j(m{"type": "attachment", "uuid": "nm3", "timestamp": ts(4), "attachment": m{
			"type": "nested_memory", "path": "/r/bad/CLAUDE.md", "content": 7,
		}}),
	)
	if r.UnknownTotal() != 0 {
		t.Fatalf("unexpected unknown records: %v", r.Unknown)
	}
	var repl []Setting
	for _, s := range r.Settings {
		if s.Name == "repl_mode" {
			repl = append(repl, s)
		}
	}
	if len(repl) != 2 || repl[0].Value != "true" || repl[0].Prev != nil || repl[0].NearAt == nil || *repl[0].NearAt != *parseTS(ts(1)) ||
		repl[1].Value != "false" || repl[1].Prev == nil || *repl[1].Prev != "true" {
		t.Fatalf("repl_mode settings = %+v", repl)
	}
	if r.Ignored["repl-mode"] != 2 {
		t.Errorf("repl-mode ignored (missing value + subagent) = %d, want 2", r.Ignored["repl-mode"])
	}
	if len(r.Injected) != 3 {
		t.Fatalf("injected = %d, want 3", len(r.Injected))
	}
	nm1 := r.Injected[0]
	if nm1.Kind != "nested_memory" || nm1.FileType == nil || *nm1.FileType != "Project" ||
		nm1.Name == nil || *nm1.Name != "/r/sub/CLAUDE.md" || nm1.Bytes == nil || *nm1.Bytes != 11 {
		t.Errorf("nm1 = %+v", nm1)
	}
	nm2 := r.Injected[1]
	if nm2.Kind != "nested_memory" || nm2.Name == nil || *nm2.Name != "AGENTS.md" || nm2.Bytes != nil {
		t.Errorf("nm2 = %+v", nm2)
	}
	if r.Ignored["undecoded/nested_memory"] != 1 {
		t.Errorf("undecoded/nested_memory = %d, want 1 (ignored %v)", r.Ignored["undecoded/nested_memory"], r.Ignored)
	}
}

func TestNewClaudeCodeRecordTypesAreIgnoredNotUnknown(t *testing.T) {
	lines := []string{
		j(m{"type": "data-flow-records", "v": 1, "records": []any{}, "snapshot": true}),
		j(m{"type": "derived-from", "v": 1, "sessions": []m{{"type": "claude_code_session", "id": "s1", "via": "compact"}}}),
		j(m{"type": "system", "subtype": "model_refusal_no_fallback", "timestamp": ts(1)}),
		j(m{"type": "system", "subtype": "api_error", "timestamp": ts(2)}),
	}
	attTypes := []string{
		"structured_output", "poll_events", "silent_turn_reminder", "read_truncation_notice",
		"task_reminder", "async_hook_response", "repl_mcp_needs_auth", "repl_mcp_servers",
		"critical_system_reminder", "auto_mode_exit", "session_cron_carry", "hook_non_blocking_error",
		"skill_mention", "ultra_effort_enter", "ultra_effort_exit", "plan_mode_exit",
	}
	for i, at := range attTypes {
		lines = append(lines, j(m{"type": "attachment", "uuid": fmt.Sprintf("a%d", i), "timestamp": ts(3 + i), "attachment": m{"type": at}}))
	}
	r := parse(t, "main", lines...)
	if r.UnknownTotal() != 0 {
		t.Fatalf("unknown = %v, want empty", r.Unknown)
	}
	for _, k := range []string{"data-flow-records", "derived-from", "system/api_error"} {
		if r.Ignored[k] != 1 {
			t.Errorf("Ignored[%q] = %d, want 1", k, r.Ignored[k])
		}
	}
	if len(r.SafetyBlocks) != 1 || r.SafetyBlocks[0].Kind != "model_refusal_no_fallback" {
		t.Errorf("SafetyBlocks = %+v, want 1 model_refusal_no_fallback row", r.SafetyBlocks)
	}
	for _, at := range attTypes {
		if r.Ignored["attachment/"+at] != 1 {
			t.Errorf("Ignored[%q] = %d, want 1", "attachment/"+at, r.Ignored["attachment/"+at])
		}
	}
}

func TestPerToolInputDecodingAndCoercedTypes(t *testing.T) {
	// Use raw JSON strings for rd2 and ag2 so the malformed coerced field comes
	// BEFORE sibling fields (map marshaling would sort keys alphabetically).
	rawLine := `{"type":"assistant","uuid":"u-raw","timestamp":"` + ts(2) + `","requestId":"req-raw","message":{"id":"m2","model":"model-a","usage":{"output_tokens":1},"content":[` +
		`{"type":"tool_use","id":"rd2","name":"Read","input":{"offset":[1,140],"file_path":"/r/b.go","limit":"50"}},` +
		`{"type":"tool_use","id":"ag2","name":"Agent","input":{"run_in_background":"yes","subagent_type":"probe","description":"scan"}},` +
		`{"type":"tool_use","id":"rd3","name":"Read","input":{"limit":"abc","file_path":"/r/c.go"}},` +
		`{"type":"tool_use","id":"mcp2","name":"mcp__x__y","input":[1,2]},` +
		`{"type":"tool_use","id":"mcp3","name":"mcp__x__y"}` +
		`]}}`
	r := parse(t, "main",
		assistant("m1", 1, m{"output_tokens": 1},
			// Tools that do not read offset/limit/model/path/todos must not fail on colliding field types.
			toolUse("so1", "StructuredOutput", m{"offset": "762", "limit": "32", "model": m{"id": "x"}, "todos": m{"a": 1}}),
			toolUse("mcp1", "mcp__t3__configure", m{"path": []string{"a"}, "query": m{"q": 1}, "limit": "10"}),
			// Stringified bool/int accepted by Claude Code on Agent, Bash, and Read.
			toolUse("ag1", "Agent", m{"subagent_type": "probe", "description": "scan", "run_in_background": "true"}),
			toolUse("sh1", "Bash", m{"command": "echo hi", "run_in_background": "false"}),
			toolUse("rd1", "Read", m{"file_path": "/r/a.go", "offset": "10", "limit": "50"}),
		),
		rawLine,
	)
	// rd2 (list offset), ag2 ("yes" bool), rd3 ("abc" limit), mcp2 (array input), mcp3 (missing input) = 5.
	if r.Ignored["undecoded/tool_input"] != 5 {
		t.Fatalf("undecoded/tool_input = %d, want 5 (ignored %v)", r.Ignored["undecoded/tool_input"], r.Ignored)
	}
	by := map[string]ToolCall{}
	for _, tc := range r.ToolCalls {
		by[tc.ToolUseID] = tc
	}
	if b := by["ag1"].Background; b == nil || !*b {
		t.Errorf("Agent string run_in_background: tool Background = %v, want true", b)
	}
	if b := by["sh1"].Background; b == nil || *b {
		t.Errorf("Bash string run_in_background=false: tool Background = %v, want false", b)
	}
	if len(r.Spawns) != 2 || r.Spawns[0].Background == nil || !*r.Spawns[0].Background {
		t.Errorf("Agent spawns = %+v", r.Spawns)
	}
	if ag2 := r.Spawns[1]; ag2.Background != nil || ag2.AgentType == nil || *ag2.AgentType != "probe" || ag2.Purpose == nil || *ag2.Purpose != "scan" {
		t.Errorf("Agent bad run_in_background must keep sibling fields and nil Background: %+v", ag2)
	}
	if rd := by["rd1"]; rd.ReadOffset == nil || *rd.ReadOffset != 10 || rd.ReadLimit == nil || *rd.ReadLimit != 50 {
		t.Errorf("Read string offset/limit: %+v", rd)
	}
	if rd := by["rd2"]; rd.ReadOffset != nil || rd.Target == nil || *rd.Target != "/r/b.go" || rd.ReadLimit == nil || *rd.ReadLimit != 50 {
		t.Errorf("Read bad offset must keep file_path and limit while leaving offset nil: %+v", rd)
	}
	if rd := by["rd3"]; rd.ReadLimit != nil || rd.Target == nil || *rd.Target != "/r/c.go" {
		t.Errorf("Read non-numeric limit must keep file_path and leave limit nil: %+v", rd)
	}
}

// TestParseNewClaudeCodeRecordTypes proves WP-2516: api-request-route,
// attachment/context_sections, attachment/auto_mode_rules, and
// attachment/pdf_reference (including field variants and empty/malformed
// payloads) are understood with zero unknown records and ParserVersion >= 8.
func TestParseNewClaudeCodeRecordTypes(t *testing.T) {
	if ParserVersion < 8 {
		t.Fatalf("ParserVersion = %d, want >= 8", ParserVersion)
	}
	r := parse(t, "main",
		j(m{"type": "api-request-route", "provider": "anthropic", "credential": "login", "sessionId": "a35c2908-bb7c-4930-b85c-c6d1d2479cb5"}),
		j(m{"type": "attachment", "uuid": "cs1", "timestamp": ts(1), "isSidechain": false, "attachment": m{
			"type": "context_sections",
			"sections": []m{
				{"name": "Memory", "text": "hello memory"},
				{"name": "Skills", "text": "skill list"},
			},
		}}),
		j(m{"type": "attachment", "uuid": "cs-empty", "timestamp": ts(2), "attachment": m{
			"type":     "context_sections",
			"sections": []m{},
		}}),
		j(m{"type": "attachment", "uuid": "cs-bad", "timestamp": ts(3), "attachment": m{
			"type":     "context_sections",
			"sections": "not-an-array",
		}}),
		j(m{"type": "attachment", "uuid": "am1", "timestamp": ts(4), "isSidechain": false, "attachment": m{
			"type": "auto_mode_rules",
			"text": "In auto mode an automated check reviews tool calls, so a denied call can come from that check and not from the user.",
		}}),
		j(m{"type": "attachment", "uuid": "pdf1", "timestamp": ts(5), "attachment": m{
			"type":     "pdf_reference",
			"filePath": "/docs/spec.pdf",
		}}),
		j(m{"type": "attachment", "uuid": "pdf2", "timestamp": ts(6), "attachment": m{
			"type":     "pdf_reference",
			"filename": "/docs/from-filename.pdf",
		}}),
		j(m{"type": "attachment", "uuid": "pdf3", "timestamp": ts(7), "attachment": m{
			"type": "pdf_reference",
			"path": "/docs/from-path.pdf",
		}}),
		j(m{"type": "attachment", "uuid": "pdf4", "timestamp": ts(8), "attachment": m{
			"type": "pdf_reference",
		}}),
	)
	if r.UnknownTotal() != 0 {
		t.Fatalf("unexpected unknown records: %v", r.Unknown)
	}
	if r.Ignored["api-request-route"] != 1 {
		t.Errorf("api-request-route ignored = %d, want 1", r.Ignored["api-request-route"])
	}
	if r.Ignored["attachment/auto_mode_rules"] != 1 {
		t.Errorf("attachment/auto_mode_rules ignored = %d, want 1", r.Ignored["attachment/auto_mode_rules"])
	}
	if r.Ignored["attachment/context_sections"] != 1 {
		t.Errorf("attachment/context_sections ignored (empty only) = %d, want 1", r.Ignored["attachment/context_sections"])
	}
	if r.Ignored["undecoded/context_sections"] != 1 {
		t.Errorf("undecoded/context_sections = %d, want 1", r.Ignored["undecoded/context_sections"])
	}
	if len(r.Injected) != 6 {
		t.Fatalf("Injected = %+v, want 6 entries (2 context_sections + 4 pdf_reference)", r.Injected)
	}
	if r.Injected[0].Kind != "context_sections" || r.Injected[0].Name == nil || *r.Injected[0].Name != "Memory" || r.Injected[0].Bytes == nil || *r.Injected[0].Bytes != 12 {
		t.Errorf("context_sections[0] = %+v", r.Injected[0])
	}
	if r.Injected[1].Kind != "context_sections" || r.Injected[1].Name == nil || *r.Injected[1].Name != "Skills" || r.Injected[1].Bytes == nil || *r.Injected[1].Bytes != 10 {
		t.Errorf("context_sections[1] = %+v", r.Injected[1])
	}
	wantPDF := []*string{ptr("/docs/spec.pdf"), ptr("/docs/from-filename.pdf"), ptr("/docs/from-path.pdf"), nil}
	for i, want := range wantPDF {
		got := r.Injected[2+i]
		if got.Kind != "pdf_reference" {
			t.Errorf("pdf[%d].Kind = %q, want pdf_reference", i, got.Kind)
		}
		if (got.Name == nil) != (want == nil) || (want != nil && *got.Name != *want) {
			t.Errorf("pdf[%d].Name = %v, want %v", i, got.Name, want)
		}
	}
}

func TestSafetyBlocksAndSilentDowngrades(t *testing.T) {
	r := parse(t, "main",
		// 1. Assistant refusal via stop_reason="refusal".
		j(m{
			"type":      "assistant",
			"uuid":      "u-refusal",
			"timestamp": ts(10),
			"message": m{
				"id":          "m-refusal",
				"model":       "claude-opus-5-6",
				"stop_reason": "refusal",
				"content":     []m{{"type": "text", "text": "I cannot assist with that request."}},
				"usage":       m{"output_tokens": 12},
			},
		}),
		// 2. System model_refusal_no_fallback event.
		j(m{
			"type":      "system",
			"subtype":   "model_refusal_no_fallback",
			"uuid":      "u-sys-refusal",
			"timestamp": ts(20),
			"model":     "claude-opus-5-6",
			"content":   "Model refusal with no fallback available",
		}),
		// 3. Safety api_error (should be captured) vs transient rate limit api_error (should NOT be captured as safety block).
		j(m{
			"type":      "system",
			"subtype":   "api_error",
			"uuid":      "u-api-safety",
			"timestamp": ts(30),
			"error":     m{"type": "content_filter", "message": "Output blocked by content filtering policy"},
		}),
		j(m{
			"type":      "system",
			"subtype":   "api_error",
			"uuid":      "u-api-rate",
			"timestamp": ts(35),
			"error":     m{"type": "rate_limit_error", "message": "429 too many requests"},
		}),
		// 4. Silent provider downgrade: requestedModel != message.model.
		j(m{
			"type":           "assistant",
			"uuid":           "u-silent-dg",
			"timestamp":      ts(40),
			"requestedModel": "claude-opus-5-6",
			"message": m{
				"id":          "m-silent-dg",
				"model":       "claude-opus-4-8",
				"stop_reason": "end_turn",
				"content":     []m{{"type": "text", "text": "Continuing work."}},
				"usage":       m{"output_tokens": 20},
			},
		}),
	)

	if r.UnknownTotal() != 0 {
		t.Fatalf("unexpected unknown records: %v", r.Unknown)
	}
	if len(r.SafetyBlocks) != 4 {
		t.Fatalf("SafetyBlocks = %d (%+v), want 4 (refusal, model_refusal_no_fallback, safety api_error, silent downgrade)", len(r.SafetyBlocks), r.SafetyBlocks)
	}

	byKind := map[string]SafetyBlock{}
	for _, b := range r.SafetyBlocks {
		byKind[b.Kind] = b
	}
	if b, ok := byKind["stop_reason_refusal"]; !ok || b.Model != "claude-opus-5-6" {
		t.Errorf("stop_reason_refusal block = %+v (ok=%v)", b, ok)
	}
	if b, ok := byKind["model_refusal_no_fallback"]; !ok || b.Model != "claude-opus-5-6" {
		t.Errorf("model_refusal_no_fallback block = %+v (ok=%v)", b, ok)
	}
	if b, ok := byKind["api_error_safety"]; !ok || b.Detail == "" {
		t.Errorf("api_error_safety block = %+v (ok=%v)", b, ok)
	}
	if b, ok := byKind["model_mismatch"]; !ok || b.RequestedModel != "claude-opus-5-6" || b.Model != "claude-opus-4-8" {
		t.Errorf("model_mismatch block = %+v (ok=%v)", b, ok)
	}
}

func TestParseSafetyBlocksDetectsConsecutiveModelDropWithoutRequestedModel(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"assistant","uuid":"u1","timestamp":"2026-12-23T01:00:00Z","message":{"id":"m1","model":"claude-opus-5-6","content":[{"type":"text","text":"start"}]}}`,
		`{"type":"assistant","uuid":"u2","isSidechain":true,"agentId":"sub-1","timestamp":"2026-12-23T01:00:01Z","message":{"id":"m2","model":"claude-haiku-5-5","content":[{"type":"text","text":"sidechain"}]}}`,
		`{"type":"assistant","uuid":"u3","timestamp":"2026-12-23T01:00:02Z","message":{"id":"m3","model":"claude-opus-4-8","content":[{"type":"text","text":"silent drop"}]}}`,
	}, "\n") + "\n"
	res, err := Parse(strings.NewReader(lines), "main")
	if err != nil {
		t.Fatal(err)
	}
	var mismatches []SafetyBlock
	for _, sb := range res.SafetyBlocks {
		if sb.Kind == "model_mismatch" {
			mismatches = append(mismatches, sb)
		}
	}
	if len(mismatches) != 1 || mismatches[0].RequestedModel != "claude-opus-5-6" || mismatches[0].Model != "claude-opus-4-8" {
		t.Fatalf("expected 1 main-thread 5.6->4.8 model_mismatch (ignoring sidechain), got %+v", mismatches)
	}
}
