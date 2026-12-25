package core

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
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
		hook("box1", "claude-human-1", "SessionStart", func(h *HookEvent) { h.Repo = "Jess/waypoint" }),
		hook("box1", "claude-human-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "investigate facts" }),
	}); err != nil {
		t.Fatal(err)
	}
	resRev, err := e.s.SessionHook(e.ctx, ag, []HookEvent{
		hook("box1", "agy-main-1", "SessionStart", func(h *HookEvent) { h.Repo = "Jess/waypoint" }),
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
}
