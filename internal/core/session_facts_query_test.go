package core

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/transcript"
	"git.jmann.me/claude/waypoint/internal/transcript/wire"
)

// TestSessionEventsPruningPreservesDurablePromptAndSubagentRows proves that
// Stop-time pruning past sessionEventsKept (1500) never deletes prompt,
// typed_kind, or subagent rows while trimming regular tool/update rows.
func TestSessionEventsPruningPreservesDurablePromptAndSubagentRows(t *testing.T) {
	e := newEnv(t)
	ag := agentActor(e.admin, "anthropic/claude-code")
	start, err := e.s.SessionHook(e.ctx, ag, []HookEvent{hook("box", "long-sess", "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	sid := start.Session
	now := e.clockNow().UnixMilli()

	// Insert durable prompt, typed_kind, and subagent rows at the very start of the session.
	for i, row := range []struct{ kind, tk, detail string }{
		{"prompt", "", "initial human prompt"},
		{"prompt", TypedKickoff, "autopilot kickoff"},
		{"prompt", TypedReview, "autopilot review"},
		{"subagent", "", "start Explore"},
		{"update", TypedMessage, "relayed note"},
	} {
		if _, err := e.s.db.W.Exec(`INSERT INTO session_events(session_id, kind, detail, typed_kind, created_at) VALUES (?, ?, ?, ?, ?)`,
			sid, row.kind, row.detail, row.tk, now+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	// Insert > sessionEventsKept (1500) ordinary non-exempt rows.
	tx, err := e.s.db.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range sessionEventsKept + 120 {
		if _, err := tx.Exec(`INSERT INTO session_events(session_id, kind, detail, typed_kind, created_at) VALUES (?, 'tool', ?, '', ?)`,
			sid, fmt.Sprintf("tool-%d", i), now+100+int64(i)); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Trigger Stop hook, which runs the session_events trim.
	e.setClock(e.clockNow().Add(time.Minute))
	if _, err := e.s.SessionHook(e.ctx, ag, []HookEvent{hook("box", "long-sess", "Stop", nil)}); err != nil {
		t.Fatal(err)
	}

	// Verify all 5 durable rows survived while ordinary tool rows were trimmed.
	var durableCount, toolCount int
	if err := e.s.db.R.QueryRow(`SELECT COUNT(*) FROM session_events WHERE session_id = ? AND (kind IN ('prompt', 'subagent') OR typed_kind != '')`, sid).Scan(&durableCount); err != nil {
		t.Fatal(err)
	}
	if durableCount != 5 {
		t.Fatalf("durable prompt/typed_kind/subagent rows = %d, want 5", durableCount)
	}
	if err := e.s.db.R.QueryRow(`SELECT COUNT(*) FROM session_events WHERE session_id = ? AND kind = 'tool'`, sid).Scan(&toolCount); err != nil {
		t.Fatal(err)
	}
	if toolCount > sessionEventsKept+1 {
		t.Fatalf("ordinary tool rows = %d, want <= %d after trim", toolCount, sessionEventsKept+1)
	}

	// Now exceed sessionDurableEventsKept with prompt rows and verify Stop-time
	// pruning bounds durable rows while preserving the earliest sessionPromptHeadKept
	// prompt rows (for ClassifySessionKind) and the newest durable rows (c12420).
	tx2, err := e.s.db.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range sessionDurableEventsKept + 150 {
		if _, err := tx2.Exec(`INSERT INTO session_events(session_id, kind, detail, typed_kind, created_at) VALUES (?, 'prompt', ?, '', ?)`,
			sid, fmt.Sprintf("prompt-%d", i), now+10000+int64(i)); err != nil {
			_ = tx2.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	e.setClock(e.clockNow().Add(time.Minute))
	if _, err := e.s.SessionHook(e.ctx, ag, []HookEvent{hook("box", "long-sess", "Stop", nil)}); err != nil {
		t.Fatal(err)
	}
	var promptCount int
	if err := e.s.db.R.QueryRow(`SELECT COUNT(*) FROM session_events WHERE session_id = ? AND kind = 'prompt'`, sid).Scan(&promptCount); err != nil {
		t.Fatal(err)
	}
	maxExpected := sessionDurableEventsKept + sessionPromptHeadKept + 1
	if promptCount > maxExpected {
		t.Fatalf("prompt rows = %d, want <= %d after durable trim", promptCount, maxExpected)
	}
	var headDetail string
	if err := e.s.db.R.QueryRow(`SELECT detail FROM session_events WHERE session_id = ? AND kind = 'prompt' ORDER BY id ASC LIMIT 1`, sid).Scan(&headDetail); err != nil {
		t.Fatal(err)
	}
	if headDetail != "initial human prompt" {
		t.Fatalf("earliest prompt lost after durable trim: got %q, want %q", headDetail, "initial human prompt")
	}
}

// TestMultiHarnessFactsDerivationPrefixLookupAndCrossQuery proves:
// 1. Pre-derivation SessionFacts prefix lookup (agy-, opencode-, codex-%-<uuid>) reports FilesWaiting accurately.
// 2. DeriveSessionFacts derives Claude, Antigravity (including subagents), Codex (including session_meta subagents), and OpenCode (including subagents) with canonical SessionKind.
// 3. QuerySessionFacts filters and groups across harnesses and enforces ACLs + HidesCommandText().
func TestMultiHarnessFactsDerivationPrefixLookupAndCrossQuery(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	e.setClock(base)

	// Record an agent_session for Claude human session and Antigravity review session.
	ag := agentActor(e.admin, "anthropic/claude-code")
	if _, err := e.s.SessionHook(e.ctx, ag, []HookEvent{
		hook("box1", "claude-human-1", "SessionStart", func(h *HookEvent) { h.Repo = "acme/app" }),
		hook("box1", "claude-human-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "investigate facts" }),
	}); err != nil {
		t.Fatal(err)
	}
	resRev, err := e.s.SessionHook(e.ctx, ag, []HookEvent{
		hook("box1", "agy-main-1", "SessionStart", func(h *HookEvent) { h.Repo = "acme/app" }),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`INSERT INTO session_events(session_id, kind, detail, typed_kind, created_at) VALUES (?, 'prompt', 'review prompt', ?, ?)`,
		resRev.Session, TypedReview, base.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	ingest := func(sess, file, kind, body string) {
		t.Helper()
		gz := gzipTestBytes(t, []byte(body))
		r, err := e.s.IngestTranscript(e.ctx, e.admin, TranscriptPieceIn{
			Machine: "box1", Session: sess, File: file, Kind: kind,
			FP: "fp-" + sess + "#0", From: 0, To: int64(len(body)), Redacted: true, Gzip: gz,
		})
		if err != nil || r.Status != "stored" {
			t.Fatalf("IngestTranscript(%s): %+v, %v", sess, r, err)
		}
	}

	// 1. Claude human session with Bash, by_script Edit, and invoked skill
	ingest("claude-human-1", "main", "main", strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-25T10:00:00Z","cwd":"/repo","message":{"role":"user","content":"investigate facts"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-25T10:00:01Z","message":{"id":"cm1","model":"claude-opus-5-5","usage":{"input_tokens":100,"output_tokens":30},"content":[{"type":"tool_use","id":"ct1","name":"Bash","input":{"command":"secret-cmd --flag"}},{"type":"tool_use","id":"ct2","name":"Skill","input":{"skill":"pr-workflow"}}]}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-12-25T10:00:02Z","message":{"id":"cm2","model":"<synthetic>","content":[{"type":"tool_use","id":"ct3","name":"Edit","input":{"file_path":"a.go"}}]}}`,
	}, "\n")+"\n")

	// 2. Antigravity main review session (with step_index rewrite + SKILL.md read)
	ingest("agy-agy-main-1", "antigravity/transcript_full.jsonl", "antigravity", strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-25T10:00:00Z","content":"review pr"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","input_tokens":500,"output_tokens":40,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}}]}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:02Z","model":"gemini-4-neon-high","input_tokens":800,"output_tokens":60,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}},{"name":"read_file","args":{"Path":"\"/home/u/.gemini/config/skills/pr-workflow/SKILL.md\""}}]}`,
	}, "\n")+"\n")

	// 3. Antigravity subagent (must classify as subagent, never human)
	ingest("agy-sub-77", "antigravity/transcript_full.jsonl", "antigravity_subagent",
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-25T10:00:00Z","content":"subagent prompt"}`+"\n")

	// 4. Codex subagent via session_meta + UUID filename
	codexUUID := "019d792c-3d21-7a91-b3c1-111122223333"
	ingest("codex-rollout-2026-12-25-"+codexUUID, "codex/main.jsonl", "codex", strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"` + codexUUID + `","cwd":"/repo","source":{"subagent":{"parent_thread_id":"p1"}}}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:01Z","payload":{"type":"function_call","call_id":"cx1","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}"}}`,
	}, "\n")+"\n")

	// 5. OpenCode subagent (parent_id != '')
	ingest("opencode-ses_oc99", "opencode/session.jsonl", "opencode_subagent", strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_oc99","parent_id":"ses_parent","directory":"/repo","time_created":1766656800000}`,
		`{"type":"opencode_message","id":"om1","session_id":"ses_oc99","time_created":1766656800000,"time_updated":1766656800000,"data":{"role":"assistant","modelID":"gpt-5","tokens":{"input":200,"output":25}}}`,
		`{"type":"opencode_part","id":"op1","message_id":"om1","session_id":"ses_oc99","time_created":1766656800000,"time_updated":1766656800000,"data":{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"main.go"}}}}`,
	}, "\n")+"\n")

	// BEFORE DeriveSessionFacts runs: verify pre-derivation prefix lookup reports FilesWaiting accurately!
	for _, canonicalID := range []string{"agy-main-1", codexUUID, "ses_oc99"} {
		sf, err := e.s.SessionFacts(e.ctx, e.admin, FactsQuery{Session: canonicalID})
		if err != nil {
			t.Fatalf("pre-derivation SessionFacts(%q) failed: %v", canonicalID, err)
		}
		if sf.Status.FilesArchived != 1 || sf.Status.FilesWaiting != 1 || sf.Status.FilesDerived != 0 {
			t.Fatalf("pre-derivation SessionFacts(%q) status = %+v, want 1 archived / 1 waiting / 0 derived", canonicalID, sf.Status)
		}
	}

	// Now advance clock past factsQuiet and derive all 5 sessions.
	e.setClock(base.Add(factsQuiet + time.Minute))
	run, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if run.Derived != 5 || run.Failed != 0 {
		t.Fatalf("DeriveSessionFacts = %+v, want 5 derived, 0 failed", run)
	}

	// Query grouped by session_kind.
	byKind, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{GroupBy: "session_kind"})
	if err != nil {
		t.Fatal(err)
	}
	if byKind.Totals.Sessions != 5 || byKind.Coverage.FilesDerived != 5 || byKind.Coverage.FilesWaiting != 0 {
		t.Fatalf("byKind totals=%+v cov=%+v", byKind.Totals, byKind.Coverage)
	}
	kindCounts := map[string]int{}
	for _, g := range byKind.Groups {
		kindCounts[g.Key] = g.Sessions
	}
	if kindCounts[SessionKindHuman] != 1 || kindCounts[SessionKindReview] != 1 || kindCounts[SessionKindSubagent] != 3 {
		t.Fatalf("session_kind counts = %+v, want human=1 review=1 subagent=3", kindCounts)
	}

	// Query filtered by skill=pr-workflow grouped by harness (matches Claude + Antigravity!).
	bySkill, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{Skill: "pr-workflow", GroupBy: "harness"})
	if err != nil {
		t.Fatal(err)
	}
	if bySkill.Totals.Sessions != 2 {
		t.Fatalf("skill=pr-workflow sessions = %d, want 2 (claude + antigravity): %+v", bySkill.Totals.Sessions, bySkill.Sessions)
	}

	// Query filtered by by_script=true (matches only Claude session with <synthetic> Edit).
	wantScript := true
	byScript, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{ByScript: &wantScript})
	if err != nil {
		t.Fatal(err)
	}
	if byScript.Totals.Sessions != 1 || byScript.Sessions[0].CanonicalSession != "claude-human-1" {
		t.Fatalf("by_script=true = %+v", byScript.Sessions)
	}

	// Verify HidesCommandText(): admin person sees Bash TopToolTarget, agent does not!
	adminRes, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{Harness: "claude"})
	if err != nil || len(adminRes.Sessions) != 1 || !strings.Contains(adminRes.Sessions[0].TopToolTarget, "secret-cmd") {
		t.Fatalf("person QuerySessionFacts should see command target, got %+v err=%v", adminRes, err)
	}
	agentTok := &Actor{
		User:        e.admin.User,
		Agent:       "anthropic/claude-code",
		Permissions: permissionSet([]Permission{PermUsageRead, PermTranscriptsRead}),
	}
	agentRes, err := e.s.QuerySessionFacts(e.ctx, agentTok, CrossSessionFactsQuery{Harness: "claude"})
	if err != nil || len(agentRes.Sessions) != 1 {
		t.Fatalf("agent QuerySessionFacts: %+v err=%v", agentRes, err)
	}
	if strings.Contains(agentRes.Sessions[0].TopToolTarget, "secret-cmd") {
		t.Fatalf("agent with HidesCommandText() saw command target: %q", agentRes.Sessions[0].TopToolTarget)
	}

	// Verify strict ACL refusals:
	// 1. Missing PermTranscriptsRead -> forbidden
	noPerm := &Actor{User: e.admin.User, Permissions: permissionSet([]Permission{PermUsageRead})}
	if _, err := e.s.QuerySessionFacts(e.ctx, noPerm, CrossSessionFactsQuery{}); err == nil {
		t.Fatal("expected forbidden without PermTranscriptsRead")
	}
	// 2. Automation actor -> forbidden
	autoActor := &Actor{User: e.admin.User, Automation: &kernel.AutomationRef{ID: 1, Name: "bot"}, Permissions: permissionSet([]Permission{PermUsageRead, PermTranscriptsRead})}
	if _, err := e.s.QuerySessionFacts(e.ctx, autoActor, CrossSessionFactsQuery{}); err == nil {
		t.Fatal("expected forbidden for automation actor")
	}
	// 3. Runner job / scoped token -> forbidden
	jobActor := &Actor{User: e.admin.User, RunnerJob: 99, Permissions: permissionSet([]Permission{PermUsageRead, PermTranscriptsRead})}
	if _, err := e.s.QuerySessionFacts(e.ctx, jobActor, CrossSessionFactsQuery{}); err == nil {
		t.Fatal("expected forbidden for runner job token")
	}
	scopedActor := &Actor{User: e.admin.User, Scope: map[int64]int{1: RoleEditor}, Permissions: permissionSet([]Permission{PermUsageRead, PermTranscriptsRead})}
	if _, err := e.s.QuerySessionFacts(e.ctx, scopedActor, CrossSessionFactsQuery{}); err == nil {
		t.Fatal("expected forbidden for scoped runner token")
	}
	// 4. Cross-user agent token -> forbidden
	bob := e.user("bob", false)
	if _, err := e.s.QuerySessionFacts(e.ctx, agentTok, CrossSessionFactsQuery{User: bob.User.Username}); err == nil {
		t.Fatal("expected forbidden for agent reading another user")
	}
	if _, err := e.s.QuerySessionFacts(e.ctx, agentTok, CrossSessionFactsQuery{User: "all"}); err == nil {
		t.Fatal("expected forbidden for agent reading user=all")
	}
	// 5. Admin's agent shell naming a nonexistent user must get ErrForbidden (not ErrNotFound user enumeration).
	agentShell := &Actor{
		User:        e.admin.User,
		AgentEnv:    "claude",
		Permissions: permissionSet([]Permission{PermUsageRead, PermTranscriptsRead}),
	}
	if _, err := e.s.QuerySessionFacts(e.ctx, agentShell, CrossSessionFactsQuery{User: "nonexistent-user-xyz"}); err == nil || !strings.Contains(err.Error(), "leaving out --user") {
		t.Fatalf("admin agent shell reading nonexistent user = %v, want forbidden", err)
	}
	// 6. --tool filter must match by_script=1 tool calls (Edit on claude-human-1 ran via <synthetic>),
	//    and group_by=tool sums must match out.Totals.ToolCalls and out.Totals.ByScriptCalls.
	editRes, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{Tool: "Edit", Harness: "claude", GroupBy: "tool"})
	if err != nil || editRes.Totals.Sessions != 1 || editRes.Sessions[0].CanonicalSession != "claude-human-1" {
		t.Fatalf("Tool=Edit should match by_script=1 call on claude-human-1, got %+v err=%v", editRes, err)
	}
	var sumToolCalls, sumByScript int
	for _, g := range editRes.Groups {
		sumToolCalls += g.ToolCalls
		sumByScript += g.ByScriptCalls
	}
	if sumToolCalls != editRes.Totals.ToolCalls || sumByScript != editRes.Totals.ByScriptCalls {
		t.Fatalf("group_by=tool sums (%d, %d) != Totals (%d, %d): groups=%+v",
			sumToolCalls, sumByScript, editRes.Totals.ToolCalls, editRes.Totals.ByScriptCalls, editRes.Groups)
	}
}

// TestSessionFactsPerHarnessVersionMainKindEventTimeAndIndexes proves:
// 1. Existing Claude files at ParserVersion=8 are NOT re-derived when DeriveSessionFacts runs.
// 2. A Claude human session with subagents/agent-1.jsonl still classifies as "human" (never "subagent").
// 3. Since/Until filter by actual session event timestamps (first_at/last_at), not derived_at.
// 4. Codex prefix lookup enforces UUID boundary so short strings cannot over-match.
// 5. backfillSessionFactFileMetadata populates legacy NULL metadata rows and uses the partial index.
func TestSessionFactsPerHarnessVersionMainKindEventTimeAndIndexes(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	e.setClock(base)

	ag := agentActor(e.admin, "anthropic/claude-code")
	if _, err := e.s.SessionHook(e.ctx, ag, []HookEvent{
		hook("box1", "claude-parent-1", "SessionStart", func(h *HookEvent) { h.Repo = "acme/app" }),
		hook("box1", "claude-parent-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "do work" }),
	}); err != nil {
		t.Fatal(err)
	}

	ingest := func(sess, file, kind, body string) {
		t.Helper()
		r, err := e.s.IngestTranscript(e.ctx, e.admin, TranscriptPieceIn{
			Machine: "box1", Session: sess, File: file, Kind: kind,
			FP: "fp-" + sess + "-" + file + "#0", From: 0, To: int64(len(body)), Redacted: true, Gzip: gzipTestBytes(t, []byte(body)),
		})
		if err != nil || r.Status != "stored" {
			t.Fatalf("IngestTranscript(%s/%s): %+v %v", sess, file, r, err)
		}
	}

	// Main file with an old January 2026 event timestamp + subagent file under the SAME session.
	ingest("claude-parent-1", "main", "main",
		`{"type":"user","uuid":"u1","timestamp":"2026-01-15T10:00:00Z","message":{"role":"user","content":"january work"}}`+"\n")
	ingest("claude-parent-1", "subagents/agent-1.jsonl", "Explore",
		`{"type":"user","uuid":"u2","timestamp":"2026-01-15T10:01:00Z","isSidechain":true,"agentId":"1","message":{"role":"user","content":"sub work"}}`+"\n")
	// Codex file with short suffix "-1" to verify UUID boundary check.
	ingest("codex-rollout-2026-12-25-1", "codex/main.jsonl", "codex",
		`{"type":"response_item","timestamp":"2026-12-25T10:00:00Z","payload":{"type":"message","role":"user","content":"december work"}}`+"\n")

	e.setClock(base.Add(factsQuiet + time.Minute))
	run, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || run.Derived != 3 {
		t.Fatalf("first derive = %+v err=%v, want 3", run, err)
	}

	// 1. Verify Claude derived at ParserVersion=8 and Codex at WireParserVersion=9,
	//    and a second DeriveSessionFacts run re-derives ZERO files.
	var claudeVer, codexVer int
	if err := e.s.db.R.QueryRow(`SELECT parser_version FROM session_fact_files WHERE session = 'claude-parent-1' AND file = 'main'`).Scan(&claudeVer); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRow(`SELECT parser_version FROM session_fact_files WHERE session = 'codex-rollout-2026-12-25-1'`).Scan(&codexVer); err != nil {
		t.Fatal(err)
	}
	if claudeVer != 8 || codexVer != 9 {
		t.Fatalf("parser versions: claude=%d codex=%d, want 8 and 9", claudeVer, codexVer)
	}
	run2, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || run2.Waiting != 0 || run2.Derived != 0 {
		t.Fatalf("second derive should do zero work, got %+v err=%v", run2, err)
	}

	// 2. Claude session with subagents/agent-1.jsonl MUST classify as "human", NOT "subagent".
	humanRes, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{Harness: "claude"})
	if err != nil || len(humanRes.Sessions) != 1 || humanRes.Sessions[0].SessionKind != SessionKindHuman {
		t.Fatalf("claude session with subagent misclassified: %+v err=%v", humanRes, err)
	}

	// 3. Since=2026-12-01 excludes the January session even though derived_at is 2026-12-25!
	dec1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	decRes, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{Since: &dec1})
	if err != nil {
		t.Fatal(err)
	}
	if decRes.Totals.Sessions != 1 || decRes.Sessions[0].Harness != "codex" {
		t.Fatalf("Since=2026-12-01 should include only December codex session (not January claude session derived in Dec): %+v", decRes.Sessions)
	}

	// 4. Short non-UUID "1" must NOT over-match codex-rollout-2026-12-25-1.
	if _, err := e.s.SessionFacts(e.ctx, e.admin, FactsQuery{Session: "1"}); err == nil {
		t.Fatal("short non-UUID '1' should not match codex-rollout-2026-12-25-1")
	}

	// 5. backfillSessionFactFileMetadata fills legacy NULL metadata rows and uses partial index.
	if _, err := e.s.db.W.Exec(`UPDATE session_fact_files SET canonical_session = NULL, harness = NULL, session_kind = NULL, first_at = NULL, last_at = NULL WHERE session = 'claude-parent-1' AND file = 'main'`); err != nil {
		t.Fatal(err)
	}
	if err := e.s.backfillSessionFactFileMetadata(e.ctx, 50); err != nil {
		t.Fatal(err)
	}
	var gotCanon, gotHarness, gotKind string
	var gotFirst, gotLast int64
	if err := e.s.db.R.QueryRow(`SELECT canonical_session, harness, session_kind, first_at, last_at FROM session_fact_files WHERE session = 'claude-parent-1' AND file = 'main'`).Scan(&gotCanon, &gotHarness, &gotKind, &gotFirst, &gotLast); err != nil {
		t.Fatal(err)
	}
	if gotCanon != "claude-parent-1" || gotHarness != "claude" || gotKind != SessionKindHuman || gotFirst <= 0 || gotLast <= 0 {
		t.Fatalf("backfill metadata = (%q, %q, %q, %d, %d)", gotCanon, gotHarness, gotKind, gotFirst, gotLast)
	}

	// Verify EXPLAIN QUERY PLAN uses partial index for backfill and fact_*_uid index for fact queries.
	var detail string
	rows, err := e.s.db.R.Query(`EXPLAIN QUERY PLAN SELECT f.user_id FROM session_fact_files f WHERE f.canonical_session IS NULL OR f.harness IS NULL OR f.session_kind IS NULL LIMIT 200`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a, b, c int
		var d string
		_ = rows.Scan(&a, &b, &c, &d)
		detail += d + "\n"
	}
	_ = rows.Close()
	if !strings.Contains(detail, "idx_session_fact_files_needs_meta") {
		t.Fatalf("backfill query did not use idx_session_fact_files_needs_meta:\n%s", detail)
	}
	for _, tc := range []struct {
		table string
		idx   string
	}{
		{"fact_tool_calls", "fact_tool_calls_uid"},
		{"fact_turns", "fact_turns_uid"},
		{"fact_model_calls", "fact_model_calls_uid"},
		{"fact_injected_files", "fact_injected_files_uid"},
		{"fact_compactions", "fact_compactions_uid"},
		{"fact_spawns", "fact_spawns_uid"},
	} {
		var factPlan string
		frows, err := e.s.db.R.Query(`EXPLAIN QUERY PLAN SELECT user_id, machine, session FROM ` + tc.table + ` WHERE session IN ('claude-parent-1') AND user_id IN (1)`)
		if err != nil {
			t.Fatal(err)
		}
		for frows.Next() {
			var a, b, c int
			var d string
			_ = frows.Scan(&a, &b, &c, &d)
			factPlan += d + "\n"
		}
		_ = frows.Close()
		if !strings.Contains(factPlan, tc.idx) || strings.Contains(factPlan, "SCAN "+tc.table) {
			t.Fatalf("%s query should seek via %s (no full-table scan):\n%s", tc.table, tc.idx, factPlan)
		}
	}

	// 6. Bumping one harness's parser version re-derives ONLY that harness.
	oldCodexVer := transcript.ParserVersions["codex"]
	transcript.ParserVersions["codex"] = oldCodexVer + 1
	t.Cleanup(func() { transcript.ParserVersions["codex"] = oldCodexVer })
	runCodexOnly, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runCodexOnly.Waiting != 1 || runCodexOnly.Derived != 1 {
		t.Fatalf("bumping codex parser version should re-derive ONLY 1 codex file, got %+v err=%v", runCodexOnly, err)
	}

	// 7. Re-deriving a file when agent_sessions/usage_sessions no longer carry
	//    a repo must NOT clobber an existing non-empty session_fact_files.repo with NULL.
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET repo = '' WHERE cli_id = 'claude-parent-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE session_fact_files SET attempted_to = 0 WHERE session = 'claude-parent-1' AND file = 'main'`); err != nil {
		t.Fatal(err)
	}
	runReUpsert, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runReUpsert.Derived != 1 {
		t.Fatalf("re-derive claude-parent-1 = %+v err=%v", runReUpsert, err)
	}
	var keptRepo string
	if err := e.s.db.R.QueryRow(`SELECT coalesce(repo, '') FROM session_fact_files WHERE session = 'claude-parent-1' AND file = 'main'`).Scan(&keptRepo); err != nil {
		t.Fatal(err)
	}
	if keptRepo != "acme/app" {
		t.Fatalf("re-upsert clobbered known repo: got %q, want %q", keptRepo, "acme/app")
	}

	// 8. factsCountsSQL (FactsUnknown) and factsWaitingSQL (DeriveSessionFacts)
	//    must classify parser versions identically when harness is NULL (pre-backfill)
	//    or disagrees with file path prefix (c12357).
	// Case A: codex/main.jsonl with harness=NULL (pre-backfill) at Codex's current parser_version
	// must be counted by FactsUnknown AND NOT considered stale by DeriveSessionFacts.
	if _, err := e.s.db.W.Exec(`UPDATE session_fact_files SET harness = NULL, unknown = '{"codex_prebackfill_rec": 3}' WHERE session = 'codex-rollout-2026-12-25-1'`); err != nil {
		t.Fatal(err)
	}
	unk, err := e.s.FactsUnknown(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if unk["codex_prebackfill_rec"] != 3 {
		t.Fatalf("FactsUnknown missed pre-backfill codex row with harness=NULL: %+v", unk)
	}
	runNullHarness, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runNullHarness.Waiting != 0 {
		t.Fatalf("pre-backfill codex row at current version should not be stale: %+v err=%v", runNullHarness, err)
	}

	// Case B: file='main' whose stored harness='codex' with parser_version=8 (Claude's version,
	// lower than Codex's version 9) must be seen as STALE by DeriveSessionFacts (matching
	// FactsUnknown excluding it as stale), not skipped as current Claude v8.
	if _, err := e.s.db.W.Exec(`UPDATE session_fact_files SET harness = 'codex', parser_version = ?, unknown = '{"stale_disagree_rec": 2}' WHERE session = 'claude-parent-1' AND file = 'main'`, transcript.ParserVersionFor(wire.HarnessClaude)); err != nil {
		t.Fatal(err)
	}
	unk2, err := e.s.FactsUnknown(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if unk2["stale_disagree_rec"] != 0 {
		t.Fatalf("FactsUnknown should treat harness=codex at v8 as stale: %+v", unk2)
	}
	runDisagree, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runDisagree.Waiting != 1 || runDisagree.Derived != 1 {
		t.Fatalf("DeriveSessionFacts should see harness=codex at v8 on file=main as stale (waiting=1, derived=1), got %+v err=%v", runDisagree, err)
	}

	// 9. recordFactFailure must resolve harness & parser_version using piece kind
	//    (matching deriveFactFile) so a failed non-Claude file whose path has no
	//    harness prefix is not re-queued on every run before factsRetry (c12425).
	if _, err := e.s.db.W.Exec(`INSERT INTO transcript_pieces (user_id, machine, session, file, kind, gen, fp, from_off, to_off, raw_bytes, stored_bytes, sha256, redacted, path, created_at)
		VALUES (?, 'box', 'codex-hole-sess', 'custom-codex.jsonl', 'codex', 0, 'fp1', 100, 200, 100, 50, 'deadbeef', 1, 'missing/hole.gz', ?)`,
		e.admin.ID(), base.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	runFail1, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runFail1.Waiting != 1 || runFail1.Failed != 1 {
		t.Fatalf("first derive of broken codex piece = %+v err=%v, want waiting=1 failed=1", runFail1, err)
	}
	var failHarness string
	var failVer int
	if err := e.s.db.R.QueryRow(`SELECT coalesce(harness, ''), parser_version FROM session_fact_files WHERE session = 'codex-hole-sess' AND file = 'custom-codex.jsonl'`).Scan(&failHarness, &failVer); err != nil {
		t.Fatal(err)
	}
	if failHarness != wire.HarnessCodex || failVer != transcript.ParserVersionFor(wire.HarnessCodex) {
		t.Fatalf("failed codex row = (harness=%q, ver=%d), want (%q, %d)", failHarness, failVer, wire.HarnessCodex, transcript.ParserVersionFor(wire.HarnessCodex))
	}
	runFail2, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runFail2.Waiting != 0 {
		t.Fatalf("second derive right after failure must not re-queue failed codex file: %+v err=%v", runFail2, err)
	}

	// 10. Antigravity compact transcript.jsonl derived BEFORE transcript_full.jsonl
	//     (e.g. due to quiet window or factsRunBytes budget) must be atomically
	//     superseded when transcript_full.jsonl is derived later (6229.8).
	agyCompact := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":10,"tool_calls":[{"name":"view_file","args":{"AbsolutePath":"\"/work/compact.go\""}}]}` + "\n"
	agyFull := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","input_tokens":500,"output_tokens":90,"tool_calls":[{"name":"view_file","args":{"AbsolutePath":"/work/full.go"}}]}` + "\n"
	ingest("agy-supersede-1", "antigravity/transcript.jsonl", "antigravity_compact", agyCompact)
	e.setClock(e.clockNow().Add(factsQuiet + time.Minute))
	runCompact, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runCompact.Derived != 1 {
		t.Fatalf("compact-only derive = %+v err=%v", runCompact, err)
	}
	ingest("agy-supersede-1", "antigravity/transcript_full.jsonl", "antigravity", agyFull)
	e.setClock(e.clockNow().Add(factsQuiet + time.Minute))
	runFull, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runFull.Derived != 1 || runFull.Rows == 0 {
		t.Fatalf("full derive after compact must supersede compact rows (derived=1, rows>0), got %+v err=%v", runFull, err)
	}
	var gotIn int64
	var gotFile string
	if err := e.s.db.R.QueryRow(`SELECT input_tokens, file FROM fact_model_calls WHERE session = 'agy-supersede-1'`).Scan(&gotIn, &gotFile); err != nil {
		t.Fatal(err)
	}
	if gotIn != 500 || gotFile != "antigravity/transcript_full.jsonl" {
		t.Fatalf("compact shadowed full: got (input=%d, file=%q), want (500, antigravity/transcript_full.jsonl)", gotIn, gotFile)
	}

	// 11. QuerySessionFacts --harness filter for non-Claude harnesses must match
	//     pre-backfill rows with harness IS NULL via file prefix fallback (c12450).
	if _, err := e.s.db.W.Exec(`UPDATE session_fact_files SET harness = NULL WHERE session = 'agy-supersede-1' AND file = 'antigravity/transcript_full.jsonl'`); err != nil {
		t.Fatal(err)
	}
	agyRes, err := e.s.QuerySessionFacts(e.ctx, e.admin, CrossSessionFactsQuery{Harness: wire.HarnessAntigravity})
	if err != nil {
		t.Fatal(err)
	}
	foundAgy := false
	for _, s := range agyRes.Sessions {
		if s.Session == "agy-supersede-1" {
			foundAgy = true
			break
		}
	}
	if !foundAgy {
		t.Fatalf("QuerySessionFacts(Harness=antigravity) missed row with harness=NULL: %+v", agyRes.Sessions)
	}

	// 12. backfillSessionFactFileMetadata must infer wireSub from stored
	//     thread='subagent' fact rows so backfilled Codex subagent sessions
	//     preserve session_kind='subagent' (c12451).
	codexSubWire := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566779900","source":{"subagent":{"thread_spawn":{"parent_thread_id":"root-1"}}}}}`,
		`{"type":"event_msg","timestamp":"2026-12-25T10:00:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":50,"output_tokens":10}}}}`,
	}, "\n") + "\n"
	ingest("codex-019d792c-3d21-7a91-b3c1-445566779900", "codex/main.jsonl", "codex", codexSubWire)
	e.setClock(e.clockNow().Add(factsQuiet + time.Minute))
	if _, err := e.s.DeriveSessionFacts(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE session_fact_files SET session_kind = NULL WHERE session = 'codex-019d792c-3d21-7a91-b3c1-445566779900'`); err != nil {
		t.Fatal(err)
	}
	if err := e.s.backfillSessionFactFileMetadata(e.ctx, 50); err != nil {
		t.Fatal(err)
	}
	var bfKind string
	if err := e.s.db.R.QueryRow(`SELECT coalesce(session_kind, '') FROM session_fact_files WHERE session = 'codex-019d792c-3d21-7a91-b3c1-445566779900'`).Scan(&bfKind); err != nil {
		t.Fatal(err)
	}
	if bfKind != SessionKindSubagent {
		t.Fatalf("backfilled codex subagent session_kind = %q, want %q", bfKind, SessionKindSubagent)
	}

	// 13. recordFactFailure must keep existing stored harness AND compute
	//     parser_version from that same resolved harness so the two never disagree (c12453).
	if _, err := e.s.db.W.Exec(`INSERT INTO transcript_pieces (user_id, machine, session, file, kind, gen, fp, from_off, to_off, raw_bytes, stored_bytes, sha256, redacted, path, created_at)
		VALUES (?, 'box', 'stored-harness-fail', 'main', '', 0, 'fp1', 100, 200, 100, 50, 'deadbeef', 1, 'missing/hole2.gz', ?)`,
		e.admin.ID(), base.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`INSERT INTO session_fact_files (user_id, machine, session, file, gen, parser_version, attempted_to, harness)
		VALUES (?, 'box', 'stored-harness-fail', 'main', 0, ?, 50, 'codex')`,
		e.admin.ID(), transcript.ParserVersionFor(wire.HarnessClaude)); err != nil {
		t.Fatal(err)
	}
	runFailStored, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runFailStored.Failed != 1 {
		t.Fatalf("derive stored-harness-fail = %+v err=%v", runFailStored, err)
	}
	var shHarness string
	var shVer int
	if err := e.s.db.R.QueryRow(`SELECT coalesce(harness, ''), parser_version FROM session_fact_files WHERE session = 'stored-harness-fail'`).Scan(&shHarness, &shVer); err != nil {
		t.Fatal(err)
	}
	if shHarness != wire.HarnessCodex || shVer != transcript.ParserVersionFor(wire.HarnessCodex) {
		t.Fatalf("recordFactFailure split-brain: harness=%q ver=%d, want (%q, %d)", shHarness, shVer, wire.HarnessCodex, transcript.ParserVersionFor(wire.HarnessCodex))
	}

	// 14. ClassifySessionKind must check agent_sessions.runner_job so hooked
	//     audit/review/agent runner jobs are not misclassified as 'human' (6229.3).
	var auditJobID int64
	if err := e.s.db.W.QueryRow(`INSERT INTO runner_jobs (owner_id, kind, title, state, input, timeout, source, source_id, created_at)
		VALUES (?, ?, 'audit pr', 'running', '{}', 600, 'audit', '1', ?) RETURNING id`,
		e.admin.ID(), JobAudit, base.UnixMilli()).Scan(&auditJobID); err != nil {
		t.Fatal(err)
	}
	runnerActor := agentActor(e.admin, "anthropic/claude-code")
	runnerActor.RunnerJob = auditJobID
	if _, err := e.s.SessionHook(e.ctx, runnerActor, []HookEvent{
		hook("box", "hooked-audit-sess", "SessionStart", nil),
		hook("box", "hooked-audit-sess", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "audit this diff" }),
	}); err != nil {
		t.Fatal(err)
	}
	gotAuditKind, err := e.s.ClassifySessionKind(e.ctx, e.s.db.R, e.admin.ID(), "box", "hooked-audit-sess", "hooked-audit-sess", "main", "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuditKind != SessionKindReview {
		t.Fatalf("hooked JobAudit session classified as %q, want %q", gotAuditKind, SessionKindReview)
	}

	// 15. Claude subagent files under subagents/ whose piece kind matches a
	//     non-Claude harness name (e.g. "codex" or "antigravity") must be
	//     classified consistently as Claude across DeriveSessionFacts,
	//     FactsUnknown, and deriveFactFile even when harness IS NULL (c12556).
	for _, kind := range []string{"codex", "antigravity", "opencode"} {
		sess := "claude-sub-named-" + kind
		ingest(sess, "subagents/agent-1.jsonl", kind,
			`{"type":"user","uuid":"u1","timestamp":"2026-12-25T10:00:00Z","isSidechain":true,"agentId":"1","message":{"role":"user","content":"sub"}}`+"\n")
	}
	e.setClock(e.clockNow().Add(factsQuiet + time.Minute))
	runSubs, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runSubs.Derived != 3 {
		t.Fatalf("derive subagents named after harnesses = %+v err=%v, want derived=3", runSubs, err)
	}
	for _, kind := range []string{"codex", "antigravity", "opencode"} {
		sess := "claude-sub-named-" + kind
		var h string
		var ver int
		if err := e.s.db.R.QueryRow(`SELECT coalesce(harness, ''), parser_version FROM session_fact_files WHERE session = ?`, sess).Scan(&h, &ver); err != nil {
			t.Fatal(err)
		}
		if h != wire.HarnessClaude || ver != transcript.ParserVersionFor(wire.HarnessClaude) {
			t.Fatalf("subagent %s stored (harness=%q, ver=%d), want (claude, %d)", sess, h, ver, transcript.ParserVersionFor(wire.HarnessClaude))
		}
		if _, err := e.s.db.W.Exec(`UPDATE session_fact_files SET harness = NULL, unknown = '{"sub_kind_check": 1}' WHERE session = ?`, sess); err != nil {
			t.Fatal(err)
		}
	}
	// Pre-backfill NULL-harness subagent rows at Claude v8 must NOT be re-queued
	// as stale AND must be counted by FactsUnknown.
	runSubsAgain, err := e.s.DeriveSessionFacts(e.ctx)
	if err != nil || runSubsAgain.Waiting != 0 || runSubsAgain.Derived != 0 {
		t.Fatalf("pre-backfill Claude subagent rows with non-Claude kind names should not be stale: %+v err=%v", runSubsAgain, err)
	}
	unkSubs, err := e.s.FactsUnknown(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if unkSubs["sub_kind_check"] != 3 {
		t.Fatalf("FactsUnknown sub_kind_check = %d, want 3 (all: %+v)", unkSubs["sub_kind_check"], unkSubs)
	}
}
