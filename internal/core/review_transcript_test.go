package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func ingestTestTranscript(t *testing.T, e *env, actor *Actor, machine, session, file, kind, jsonl string) {
	t.Helper()
	raw := []byte(jsonl)
	if !bytes.HasSuffix(raw, []byte("\n")) {
		raw = append(raw, '\n')
	}
	_, err := e.s.IngestTranscript(e.ctx, actor, TranscriptPieceIn{
		Machine:  machine,
		Session:  session,
		File:     file,
		Kind:     kind,
		FP:       "fp1",
		From:     0,
		To:       int64(len(raw)),
		Redacted: true,
		Gzip:     gzipBytes(t, raw),
	})
	if err != nil {
		t.Fatalf("IngestTranscript: %v", err)
	}
}

type captureCrossFamilyLLM struct {
	served   string
	response string
	calls    int
	excludes [][]string
	weakests []string
	prompts  []string
	models   []string
}

func (l *captureCrossFamilyLLM) Models(_ context.Context, _ *AIProvider) ([]AIModel, error) {
	return []AIModel{
		{ID: "review", Free: true},
		{ID: "free", Free: true},
		{ID: "deepseek/deepseek-v4.1-flash", Free: true},
	}, nil
}

func (l *captureCrossFamilyLLM) Complete(ctx context.Context, _ *AIProvider, model, _, prompt string, _ map[string]any) (json.RawMessage, string, error) {
	return l.record(ctx, model, prompt)
}

func (l *captureCrossFamilyLLM) CompleteWithFallbacks(ctx context.Context, _ *AIProvider, model string, _ []string, _, prompt string, _ map[string]any) (json.RawMessage, string, error) {
	return l.record(ctx, model, prompt)
}

func (l *captureCrossFamilyLLM) record(ctx context.Context, model, prompt string) (json.RawMessage, string, error) {
	l.calls++
	l.models = append(l.models, model)
	l.prompts = append(l.prompts, prompt)
	l.excludes = append(l.excludes, slices.Clone(gatewayExcludeOf(ctx)))
	if ga := gatewayAskOf(ctx); ga != nil {
		l.weakests = append(l.weakests, ga.weakest)
	} else {
		l.weakests = append(l.weakests, "")
	}
	return json.RawMessage(l.response), l.served, nil
}

func TestTranscriptTDDDeterministicGateAtPreflightShip(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()
	p := e.project(e.admin, "TDD", "kanban")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.test")})
	if err != nil {
		t.Fatalf("CreateForge: %v", err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "org/app", false); err != nil {
		t.Fatalf("AddProjectRepo: %v", err)
	}
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Fix auth check"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	// Register an agent session owned by admin with cli_id = "sess-no-red".
	now := e.s.nowMS()
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'claude', 'sess-no-red', 'devbox', '/repo', 'claude-opus-5-5', 'working', ?, ?)`,
		e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := res.LastInsertId()
	sessActor := &Actor{User: e.admin.User, Agent: "anthropic/claude-opus-5-5", Session: sessID}

	noRedJSONL := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"internal/core/auth.go"}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T08:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":"ok"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-09T08:00:02Z","message":{"content":[{"type":"tool_use","id":"t2","name":"Edit","input":{"file_path":"internal/core/auth_test.go"}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T08:00:03Z","message":{"content":[{"type":"tool_result","tool_use_id":"t2","is_error":false,"content":"ok"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-09T08:00:04Z","message":{"content":[{"type":"tool_use","id":"t3","name":"Bash","input":{"command":"go test ./internal/core"}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T08:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"t3","is_error":false,"content":"ok"}]}}`,
	}, "\n")
	ingestTestTranscript(t, e, e.admin, "devbox", "sess-no-red", "main", "main", noRedJSONL)

	pre, err := e.s.PreflightShip(e.ctx, sessActor, PreflightShipInput{
		Project: p.Key,
		Repo:    "org/app",
		Head:    "feat/auth",
		Issue:   iss.Key,
		Change: &ChangeFacts{
			Numstat: "10\t2\tinternal/core/auth.go\n20\t0\tinternal/core/auth_test.go\n",
		},
	})
	if err != nil {
		t.Fatalf("PreflightShip: %v", err)
	}
	var got *pipeline.DeterministicResult
	for i := range pre.Results {
		if pre.Results[i].Check == "tdd_transcript" {
			got = &pre.Results[i]
			break
		}
	}
	if got == nil {
		t.Fatalf("tdd_transcript result missing from PreflightShip: %+v", pre.Results)
	}
	if got.Verdict != pipeline.VerdictWarn {
		t.Fatalf("tdd_transcript verdict = %q, want warn (summary=%q)", got.Verdict, got.Summary)
	}
}

func TestCrossFamilyTranscriptReviewProducesAuditFindingsAndExcludesAuthorFamily(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()

	llm := &captureCrossFamilyLLM{
		served: "deepseek/deepseek-v4.1-flash",
		response: `{
			"summary": "Missing TDD red phase, deferred Sonnet task, and an untested assumption.",
			"findings": [
				{
					"category": "tdd",
					"title": "Tests were never verified to fail without the fix",
					"path": "internal/core/auth.go",
					"line": 12,
					"severity": "medium",
					"problem": "Production code was edited before tests and tests only ever passed.",
					"evidence": "Timeline: [1] Edit internal/core/auth.go -> [3] go test PASS.",
					"confirm": "Revert auth.go change and confirm TestAuth fails.",
					"actionable_by_sonnet": false
				},
				{
					"category": "deferred_work",
					"title": "Deferred pagination helper without filing a task",
					"path": "internal/core/auth.go",
					"line": 40,
					"severity": "low",
					"problem": "Agent noted pagination edge case could be handled later without filing a task.",
					"evidence": "[2] reasoning: 'let us defer pagination for later'",
					"confirm": "Complete pagination here or file a scoped Sonnet task.",
					"actionable_by_sonnet": true
				},
				{
					"category": "untested_assumptions",
					"title": "Assumed token cache is always non-nil without verifying",
					"path": "internal/core/auth.go",
					"line": 18,
					"severity": "medium",
					"problem": "Agent assumed cache is initialized in all callers without checking or testing nil cache.",
					"evidence": "[2] reasoning: 'Assuming cache is always initialized'",
					"confirm": "Add a unit test calling AuthCheck with nil cache.",
					"actionable_by_sonnet": false
				},
				{
					"category": "reasoning_gaps",
					"title": "Ignored race between reload and check",
					"path": "internal/core/auth.go",
					"line": 22,
					"severity": "high",
					"problem": "Agent concluded mutex was unnecessary despite concurrent map writes.",
					"evidence": "[2] reasoning: 'no lock needed here'",
					"confirm": "Run go test -race with concurrent reload and check.",
					"actionable_by_sonnet": false
				},
				{
					"category": "poor_architecture",
					"title": "Copied legacy global mutable map instead of using Service field",
					"path": "internal/core/auth.go",
					"line": 5,
					"severity": "medium",
					"problem": "Agent noticed the legacy global map was messy and copied the pattern instead of fixing it.",
					"evidence": "[2] reasoning: 'existing pattern uses a global map so I will mirror it'",
					"confirm": "Move state onto Service struct.",
					"actionable_by_sonnet": false
				}
			]
		}`,
	}
	e.s.LLM = llm

	// Configure LLM gateway with routes, routing, and exclude extensions.
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    "https://gw.example.test",
		APIKey:     "k",
		Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude, GatewayFallbacks},
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}

	p := e.project(e.admin, "TR", "kanban")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.test")})
	if err != nil {
		t.Fatalf("CreateForge: %v", err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "org/app", false); err != nil {
		t.Fatalf("AddProjectRepo: %v", err)
	}
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Harden auth"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	now := e.s.nowMS()
	sRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'claude', 'sess-claude-1', 'devbox', '/repo', 'claude-opus-5-5', 'working', ?, ?)`,
		e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := sRes.LastInsertId()

	runRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'claude', ?)`,
		iss.ID, sessID, now-60000)
	if err != nil {
		t.Fatalf("insert agent_run: %v", err)
	}
	runID, _ := runRes.LastInsertId()

	wlRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'claude', '{"repo":"org/app","branch":"feat/auth","paths":["internal/core/auth.go","internal/core/auth_test.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, runID, now, now)
	if err != nil {
		t.Fatalf("insert work_log: %v", err)
	}
	roundID, _ := wlRes.LastInsertId()

	ts := func(offsetSec int64) string {
		return time.UnixMilli(now - offsetSec*1000).UTC().Format(time.RFC3339)
	}
	transcriptJSONL := strings.Join([]string{
		`{"type":"assistant","timestamp":"` + ts(40) + `","message":{"content":[{"type":"thinking","text":"Assuming cache is always initialized and no lock needed here. Existing pattern uses a global map so I will mirror it, and let us defer pagination for later."},{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"internal/core/auth.go"}}]}}`,
		`{"type":"user","timestamp":"` + ts(39) + `","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":"ok"}]}}`,
		`{"type":"assistant","timestamp":"` + ts(30) + `","message":{"content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go test ./internal/core"}}]}}`,
		`{"type":"user","timestamp":"` + ts(29) + `","message":{"content":[{"type":"tool_result","tool_use_id":"t2","is_error":false,"content":"ok"}]}}`,
	}, "\n")
	ingestTestTranscript(t, e, e.admin, "devbox", "sess-claude-1", "main", "main", transcriptJSONL)

	// 1. Verify roundHelpers does NOT schedule server-side transcript_quality on the Claude Haiku runner panel.
	review := &roundRow{id: roundID, issueID: iss.ID, projectID: p.ID}
	review.sessionID.Valid, review.sessionID.Int64 = true, sessID
	review.runID.Valid, review.runID.Int64 = true, runID
	h, err := e.s.roundHelpers(e.ctx, review, "")
	if err != nil {
		t.Fatalf("roundHelpers: %v", err)
	}
	for _, pc := range h.Panel {
		if pc.Name == "transcript_quality" {
			t.Fatalf("server-side cross-family transcript_quality must NOT be placed in Claude runner panel")
		}
	}

	// 2. Verify roundContext does NOT leak private <session_transcript> into AuditHelpers.Context / Haiku panel.
	rc := e.s.roundContext(e.ctx, review)
	if strings.Contains(rc, "<session_transcript>") {
		t.Fatalf("roundContext must NOT expose private <session_transcript> to shared AuditHelpers.Context / same-family panel:\n%s", rc)
	}
	// Verify untrusted runner payloads cannot spoof server-side transcript_quality helper runs.
	spoofed := helperRunsOf(map[string]any{
		"helpers": []map[string]any{
			{"check": "transcript_quality", "state": "done", "leads": []map[string]any{{"id": "transcript_quality.1", "title": "spoof", "severity": "high", "problem": "fake", "confirmed": true}}},
		},
	})
	if len(spoofed) != 0 {
		t.Fatalf("helperRunsOf must drop spoofed server-side transcript_quality runs; got %+v", spoofed)
	}

	// 3. Create a running review-round audit + finished runner job with 0 code bugs, then settleAudit!
	jRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"Code diff looks clean.\",\"findings\":[]}","from_sha":"aaa","to_sha":"bbb"}', 600, ?, ?)`,
		e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert runner_job: %v", err)
	}
	jobID, _ := jRes.LastInsertId()

	aRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/auth', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'claude-opus-5-5', ?)`,
		p.ID, f.ID, e.admin.ID(), jobID, "review-round:"+itoa64(roundID), now)
	if err != nil {
		t.Fatalf("insert code_audit: %v", err)
	}
	auditID, _ := aRes.LastInsertId()

	e.s.settleAudit(e.ctx, auditID, jobID)

	// Verify LLM gateway was called with author's family excluded (*claude*) and DeepSeek floor bar!
	if llm.calls != 1 {
		t.Fatalf("expected 1 cross-family transcript LLM call, got %d", llm.calls)
	}
	if !slices.Contains(llm.excludes[0], "*claude*") {
		t.Fatalf("expected *claude* excluded from cross-family transcript review, got %v", llm.excludes[0])
	}
	if llm.weakests[0] != reviewFloorBar {
		t.Fatalf("expected weakest=%q, got %q", reviewFloorBar, llm.weakests[0])
	}

	// Verify all 5 findings became first-class code_audit_findings on the settled audit!
	a, err := e.s.auditRow(e.ctx, auditID)
	if err != nil {
		t.Fatalf("auditRow: %v", err)
	}
	if err := e.s.loadFindings(e.ctx, a); err != nil {
		t.Fatalf("loadFindings: %v", err)
	}
	if len(a.Findings) != 5 {
		t.Fatalf("expected 5 transcript findings on settled audit, got %d: %+v", len(a.Findings), a.Findings)
	}
	for _, fnd := range a.Findings {
		if !strings.HasPrefix(fnd.Lead, "transcript_quality.") || fnd.Verdict != VerdictConfirmed {
			t.Fatalf("unexpected finding provenance: %+v", fnd)
		}
	}
	if src := PanelSource(a.Findings[0]); !strings.Contains(src, "Cross-family transcript review") {
		t.Fatalf("PanelSource = %q, want Cross-family transcript review", src)
	}

	// Verify audit_helper_runs & quality_check_runs recorded the cross-family model.
	var hState, hModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT state, model FROM audit_helper_runs WHERE audit_id = ? AND check_name = 'transcript_quality'`, auditID).Scan(&hState, &hModel); err != nil {
		t.Fatalf("audit_helper_runs missing transcript_quality: %v", err)
	}
	if hState != "done" || hModel != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("audit_helper_runs = (%q, %q), want (done, deepseek/deepseek-v4.1-flash)", hState, hModel)
	}

	var qVerdict, qModel string
	var qConfirmed int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT verdict, model, confirmed_count FROM quality_check_runs WHERE audit_id = ? AND check_name = 'transcript_quality'`, auditID).Scan(&qVerdict, &qModel, &qConfirmed); err != nil {
		t.Fatalf("quality_check_runs missing transcript_quality: %v", err)
	}
	if qVerdict != pipeline.VerdictFail || qModel != "deepseek/deepseek-v4.1-flash" || qConfirmed != 5 {
		t.Fatalf("quality_check_runs = (%q, %q, %d), want (fail, deepseek/deepseek-v4.1-flash, 5)", qVerdict, qModel, qConfirmed)
	}

	// Verify planFromFindings delivers these findings in grokReviewPrompt (round does NOT end empty!).
	plan, err := e.s.planFromFindings(e.ctx, review, a, nil, now)
	if err != nil {
		t.Fatalf("planFromFindings: %v", err)
	}
	if plan.done || !strings.Contains(plan.prompt, "Tests were never verified to fail without the fix") {
		t.Fatalf("expected adversarial review prompt to include transcript findings; done=%v prompt=%q", plan.done, plan.prompt)
	}
	if strings.Contains(plan.prompt, "Checked against the code by Claude Haiku") || !strings.Contains(plan.prompt, "Verified by cross-family transcript review") {
		t.Fatalf("transcript findings must be attributed to cross-family transcript review, not Claude Haiku:\n%s", plan.prompt)
	}

	// Verify round 2 in the same run skips transcript_quality after round 1 answered (no infinite loop).
	wlRes2, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'claude', '{"repo":"org/app","branch":"feat/auth","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, runID, now+1000, now+1000)
	if err != nil {
		t.Fatalf("insert round 2 work_log: %v", err)
	}
	round2ID, _ := wlRes2.LastInsertId()
	jRes2, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"Clean round 2.\",\"findings\":[]}","from_sha":"bbb","to_sha":"ccc"}', 600, ?, ?)`,
		e.admin.ID(), now+1000, now+1000)
	if err != nil {
		t.Fatalf("insert round 2 runner_job: %v", err)
	}
	job2ID, _ := jRes2.LastInsertId()
	aRes2, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/auth', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'claude-opus-5-5', ?)`,
		p.ID, f.ID, e.admin.ID(), job2ID, "review-round:"+itoa64(round2ID), now+1000)
	audit2ID, _ := aRes2.LastInsertId()
	e.s.settleAudit(e.ctx, audit2ID, job2ID)
	if llm.calls != 1 {
		t.Fatalf("round 2 must skip transcript_quality once round 1 answered; llm.calls = %d, want 1", llm.calls)
	}
}

func TestCrossFamilyTranscriptReviewDropsSameFamilyJudgmentFindings(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()

	// Simulate a provider that ignored exclude and answered with a Claude model for a Claude-authored session.
	llm := &captureCrossFamilyLLM{
		served: "anthropic/claude-sonnet-5-5",
		response: `{
			"summary": "Mixed findings.",
			"findings": [
				{
					"category": "tdd",
					"title": "TDD missing",
					"path": "internal/core/auth.go",
					"line": 1,
					"severity": "medium",
					"problem": "No red phase.",
					"evidence": "Timeline shows no failing test.",
					"confirm": "Verify failure without fix.",
					"actionable_by_sonnet": false
				},
				{
					"category": "reasoning_gaps",
					"title": "Same-family reasoning critique must be rejected",
					"path": "internal/core/auth.go",
					"line": 2,
					"severity": "high",
					"problem": "Claude judging Claude reasoning.",
					"evidence": "transcript",
					"confirm": "check",
					"actionable_by_sonnet": false
				},
				{
					"category": "untested_assumptions",
					"title": "Same-family assumption critique must be rejected",
					"path": "internal/core/auth.go",
					"line": 3,
					"severity": "medium",
					"problem": "Claude judging Claude assumptions.",
					"evidence": "transcript",
					"confirm": "check",
					"actionable_by_sonnet": false
				},
				{
					"category": "poor_architecture",
					"title": "Same-family arch critique must be rejected",
					"path": "internal/core/auth.go",
					"line": 4,
					"severity": "medium",
					"problem": "Claude judging Claude architecture.",
					"evidence": "transcript",
					"confirm": "check",
					"actionable_by_sonnet": false
				}
			]
		}`,
	}
	e.s.LLM = llm
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    "https://gw.example.test",
		APIKey:     "k",
		Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude},
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}

	p := e.project(e.admin, "SF", "kanban")
	f, _ := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.test")})
	_, _ = e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "org/app", false)
	iss, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Test family guard"})

	now := e.s.nowMS()
	sRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'claude', 'sess-sf-1', 'devbox', '/repo', 'claude-opus-5-5', 'working', ?, ?)`, e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := sRes.LastInsertId()
	wlRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, 'claude', '{"repo":"org/app","branch":"feat/sf","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, now, now)
	roundID, _ := wlRes.LastInsertId()

	ingestTestTranscript(t, e, e.admin, "devbox", "sess-sf-1", "main", "main",
		`{"type":"assistant","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"internal/core/auth.go"}}]}}`+"\n"+
			`{"type":"user","timestamp":"2026-12-09T08:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":"ok"}]}}`+"\n")

	jRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert runner_job: %v", err)
	}
	jobID, _ := jRes.LastInsertId()
	aRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/sf', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'claude-opus-5-5', ?)`,
		p.ID, f.ID, e.admin.ID(), jobID, "review-round:"+itoa64(roundID), now)
	if err != nil {
		t.Fatalf("insert code_audit: %v", err)
	}
	auditID, _ := aRes.LastInsertId()

	e.s.settleAudit(e.ctx, auditID, jobID)

	a, _ := e.s.auditRow(e.ctx, auditID)
	_ = e.s.loadFindings(e.ctx, a)
	if len(a.Findings) != 1 || !strings.Contains(a.Findings[0].Title, "TDD missing") {
		t.Fatalf("same-family judgment bullets (3,4,5) must be dropped, keeping only TDD; got %+v", a.Findings)
	}
	var sfState string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT state FROM audit_helper_runs WHERE audit_id = ? AND check_name = 'transcript_quality'`, auditID).Scan(&sfState); err != nil {
		t.Fatalf("read audit_helper_runs: %v", err)
	}
	if sfState != "partial" {
		t.Fatalf("same-family degraded run must record state='partial' (never clean 'done'), got %q", sfState)
	}
}

func TestTranscriptReviewDeterministicTDDFallbackWithoutLLM(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()

	p := e.project(e.admin, "DT", "kanban")
	f, _ := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.test")})
	_, _ = e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "org/app", false)
	iss, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Test deterministic fallback"})

	now := e.s.nowMS()
	sRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'claude', 'sess-det-1', 'devbox', '/repo', 'claude-opus-5-5', 'working', ?, ?)`, e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := sRes.LastInsertId()
	wlRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, 'claude', '{"repo":"org/app","branch":"feat/det","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, now, now)
	roundID, _ := wlRes.LastInsertId()

	// Edit code + pass test without any failing test run; no LLM gateway configured.
	ingestTestTranscript(t, e, e.admin, "devbox", "sess-det-1", "main", "main",
		`{"type":"assistant","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"internal/core/auth.go"}}]}}`+"\n"+
			`{"type":"user","timestamp":"2026-12-09T08:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":"ok"}]}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-09T08:00:02Z","message":{"content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go test ./internal/core"}}]}}`+"\n"+
			`{"type":"user","timestamp":"2026-12-09T08:00:03Z","message":{"content":[{"type":"tool_result","tool_use_id":"t2","is_error":false,"content":"ok"}]}}`+"\n")

	jRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert runner_job: %v", err)
	}
	jobID, _ := jRes.LastInsertId()
	aRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/det', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'claude-opus-5-5', ?)`,
		p.ID, f.ID, e.admin.ID(), jobID, "review-round:"+itoa64(roundID), now)
	if err != nil {
		t.Fatalf("insert code_audit: %v", err)
	}
	auditID, _ := aRes.LastInsertId()

	e.s.settleAudit(e.ctx, auditID, jobID)

	a, _ := e.s.auditRow(e.ctx, auditID)
	_ = e.s.loadFindings(e.ctx, a)
	if len(a.Findings) != 1 || !strings.Contains(a.Findings[0].Title, "TDD not employed") {
		t.Fatalf("expected deterministic TDD finding without LLM gateway; got %+v", a.Findings)
	}
}

func TestCrossFamilyTranscriptReviewFailsClosedOnUnknownAuthorAndIgnoresUnredacted(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()

	llm := &captureCrossFamilyLLM{
		served:   "deepseek/deepseek-v4.1-flash",
		response: `{"summary":"should never be called","findings":[]}`,
	}
	e.s.LLM = llm
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    "https://gw.example.test",
		APIKey:     "k",
		Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude},
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}

	p := e.project(e.admin, "FC", "kanban")
	f, _ := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.test")})
	_, _ = e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "org/app", false)
	iss, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Test fail-closed guards"})

	now := e.s.nowMS()

	// Part 1: Unredacted transcript pieces must never be read into TDD snapshot or review prompts.
	sUnred, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'claude', 'sess-unredacted', 'devbox', '/repo', 'claude-opus-5-5', 'working', ?, ?)`, e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert unredacted session: %v", err)
	}
	unredSessID, _ := sUnred.LastInsertId()
	raw := []byte(`{"type":"assistant","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"internal/core/auth.go"}}]}}` + "\n")
	if _, err := e.s.IngestTranscript(e.ctx, e.admin, TranscriptPieceIn{
		Machine:  "devbox",
		Session:  "sess-unredacted",
		File:     "main",
		Kind:     "main",
		FP:       "fp1",
		From:     0,
		To:       int64(len(raw)),
		Redacted: false,
		Gzip:     gzipBytes(t, raw),
	}); err != nil {
		t.Fatalf("IngestTranscript unredacted: %v", err)
	}
	unredActor := &Actor{User: e.admin.User, Agent: "anthropic/claude-opus-5-5", Session: unredSessID}
	pre, err := e.s.PreflightShip(e.ctx, unredActor, PreflightShipInput{
		Project: p.Key,
		Repo:    "org/app",
		Head:    "feat/unred",
		Issue:   iss.Key,
		Change:  &ChangeFacts{Numstat: "10\t0\tinternal/core/auth.go\n"},
	})
	if err != nil {
		t.Fatalf("PreflightShip unredacted: %v", err)
	}
	for _, r := range pre.Results {
		if r.Check == "tdd_transcript" && r.Verdict != pipeline.VerdictSkipped {
			t.Fatalf("unredacted transcript must be ignored (tdd_transcript verdict=%q, want skipped; summary=%q)", r.Verdict, r.Summary)
		}
	}

	// Part 2: Unknown author model family must fail closed (0 LLM calls, state='skipped' when TDD passed).
	sUnk, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'custom', 'sess-unknown-fam', 'devbox', '/repo', 'mystery-local-7b', 'working', ?, ?)`, e.admin.ID(), now, now)
	if err != nil {
		t.Fatalf("insert unknown-family session: %v", err)
	}
	unkSessID, _ := sUnk.LastInsertId()
	tddPassJSONL := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"internal/core/auth_test.go"}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T08:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":"ok"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-09T08:00:02Z","message":{"content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go test ./internal/core"}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T08:00:03Z","message":{"content":[{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":"--- FAIL: TestAuth"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-09T08:00:04Z","message":{"content":[{"type":"tool_use","id":"t3","name":"Edit","input":{"file_path":"internal/core/auth.go"}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T08:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"t3","is_error":false,"content":"ok"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-09T08:00:06Z","message":{"content":[{"type":"tool_use","id":"t4","name":"Bash","input":{"command":"go test ./internal/core"}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T08:00:07Z","message":{"content":[{"type":"tool_result","tool_use_id":"t4","is_error":false,"content":"ok"}]}}`,
	}, "\n")
	ingestTestTranscript(t, e, e.admin, "devbox", "sess-unknown-fam", "main", "main", tddPassJSONL)

	wlRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, 'custom', '{"repo":"org/app","branch":"feat/unk","paths":["internal/core/auth.go","internal/core/auth_test.go"]}', ?, ?)`,
		iss.ID, p.ID, unkSessID, now, now)
	roundID, _ := wlRes.LastInsertId()
	jRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now, now)
	jobID, _ := jRes.LastInsertId()
	aRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/unk', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'mystery-local-7b', ?)`,
		p.ID, f.ID, e.admin.ID(), jobID, "review-round:"+itoa64(roundID), now)
	auditID, _ := aRes.LastInsertId()

	e.s.settleAudit(e.ctx, auditID, jobID)

	if llm.calls != 0 {
		t.Fatalf("unknown author family must fail closed with 0 LLM calls, got %d", llm.calls)
	}
	var state string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT state FROM audit_helper_runs WHERE audit_id = ? AND check_name = 'transcript_quality'`, auditID).Scan(&state); err != nil {
		t.Fatalf("read audit_helper_runs: %v", err)
	}
	if state != "skipped" {
		t.Fatalf("unknown author family helper state = %q, want skipped", state)
	}
}
