package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/transcriptreview"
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
	mu       sync.Mutex
	served   string
	response string
	err      error
	blockCh  chan struct{}
	entered  chan struct{}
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
	l.mu.Lock()
	l.calls++
	l.models = append(l.models, model)
	l.prompts = append(l.prompts, prompt)
	l.excludes = append(l.excludes, slices.Clone(gatewayExcludeOf(ctx)))
	if ga := gatewayAskOf(ctx); ga != nil {
		l.weakests = append(l.weakests, ga.weakest)
	} else {
		l.weakests = append(l.weakests, "")
	}
	entered := l.entered
	blockCh := l.blockCh
	retErr := l.err
	resp := l.response
	served := l.served
	l.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if blockCh != nil {
		<-blockCh
	}
	if retErr != nil {
		return nil, "", retErr
	}
	return json.RawMessage(resp), served, nil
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
	// Verify untrusted runner payloads cannot spoof server-side transcript_quality helper runs
	// OR smuggle a transcript_quality.1 lead inside a non-server check run (3780.13).
	spoofed := helperRunsOf(map[string]any{
		"helpers": []map[string]any{
			{"check": "transcript_quality", "state": "done", "leads": []map[string]any{{"id": "transcript_quality.1", "title": "spoof", "severity": "high", "problem": "fake", "confirmed": true}}},
			{"check": "goals", "state": "done", "leads": []map[string]any{{"id": "transcript_quality.1", "title": "smuggled", "severity": "high", "problem": "fake", "confirmed": true}}},
		},
	})
	if len(spoofed) != 1 || spoofed[0].Check != "goals" || len(spoofed[0].Leads) != 0 {
		t.Fatalf("helperRunsOf must drop spoofed transcript_quality run AND strip transcript_quality leads from non-server runs; got %+v", spoofed)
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
		if !strings.HasPrefix(fnd.Lead, "transcript_quality.") {
			t.Fatalf("unexpected finding provenance: %+v", fnd)
		}
		if fnd.Verdict != "" {
			t.Fatalf("transcript findings must NOT stamp Verdict without a second verify pass (3780.1); got %+v", fnd)
		}
	}
	if src := PanelSource(a.Findings[0]); !strings.Contains(src, "Cross-family transcript review") {
		t.Fatalf("PanelSource = %q, want Cross-family transcript review", src)
	}

	// Verify audit_helper_runs & quality_check_runs recorded the cross-family model
	// with Confirmed=false (no fake second-read confirmation, 3780.1).
	var hState, hModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT state, model FROM audit_helper_runs WHERE audit_id = ? AND check_name = 'transcript_quality'`, auditID).Scan(&hState, &hModel); err != nil {
		t.Fatalf("audit_helper_runs missing transcript_quality: %v", err)
	}
	if hState != "done" || hModel != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("audit_helper_runs = (%q, %q), want (done, deepseek/deepseek-v4.1-flash)", hState, hModel)
	}

	var qVerdict, qModel string
	var qRaised, qConfirmed int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT verdict, model, findings_count, confirmed_count FROM quality_check_runs WHERE audit_id = ? AND check_name = 'transcript_quality'`, auditID).Scan(&qVerdict, &qModel, &qRaised, &qConfirmed); err != nil {
		t.Fatalf("quality_check_runs missing transcript_quality: %v", err)
	}
	if qVerdict != pipeline.VerdictFail || qModel != "deepseek/deepseek-v4.1-flash" || qRaised != 5 || qConfirmed != 0 {
		t.Fatalf("quality_check_runs = (%q, %q, raised=%d, confirmed=%d), want (fail, deepseek/deepseek-v4.1-flash, raised=5, confirmed=0)", qVerdict, qModel, qRaised, qConfirmed)
	}

	// Verify planFromFindings delivers these findings in grokReviewPrompt (round does NOT end empty!)
	// without falsely claiming a Claude Haiku or verified second pass (3780.1).
	plan, err := e.s.planFromFindings(e.ctx, review, a, nil, now)
	if err != nil {
		t.Fatalf("planFromFindings: %v", err)
	}
	if plan.done || !strings.Contains(plan.prompt, "Tests were never verified to fail without the fix") {
		t.Fatalf("expected adversarial review prompt to include transcript findings; done=%v prompt=%q", plan.done, plan.prompt)
	}
	if strings.Contains(plan.prompt, "Checked against the code by Claude Haiku") || strings.Contains(plan.prompt, "Verified by cross-family transcript review") {
		t.Fatalf("transcript findings must not falsely claim a second verify pass:\n%s", plan.prompt)
	}
	if !strings.Contains(plan.prompt, "Found by: Cross-family transcript review (transcript_quality)") {
		t.Fatalf("expected Cross-family transcript review attribution:\n%s", plan.prompt)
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
	aRes2, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/auth', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'claude-opus-5-5', ?)`,
		p.ID, f.ID, e.admin.ID(), job2ID, "review-round:"+itoa64(round2ID), now+1000)
	if err != nil {
		t.Fatalf("insert round 2 code_audits: %v", err)
	}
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
	// The gate must be there and skipped: a missing gate would pass a loop
	// that only checks the results it finds (PR #756 review).
	unredGate := -1
	for i, r := range pre.Results {
		if r.Check == "tdd_transcript" {
			unredGate = i
		}
	}
	if unredGate < 0 {
		t.Fatalf("tdd_transcript result missing from PreflightShip on an unredacted transcript: %+v", pre.Results)
	}
	if r := pre.Results[unredGate]; r.Verdict != pipeline.VerdictSkipped {
		t.Fatalf("unredacted transcript must be ignored (tdd_transcript verdict=%q, want skipped; summary=%q)", r.Verdict, r.Summary)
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
		`{"type":"user","timestamp":"2026-12-09T08:00:03Z","message":{"content":[{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":"Exit code 1\n--- FAIL: TestAuth"}]}}`,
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

func TestTranscriptReviewAudit3780Regressions(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()

	p := e.project(e.admin, "R3", "kanban")
	f, _ := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.test")})
	_, _ = e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "org/app", false)
	iss, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Audit 3780 regressions"})
	now := e.s.nowMS()

	// 1. 3780.2 & 3780.25: Concurrent settleAudit while unlocked LLM call is running must NOT prematurely
	// end the audit without transcript findings.
	blockCh := make(chan struct{})
	entered := make(chan struct{}, 1)
	llm := &captureCrossFamilyLLM{
		served:   "deepseek/deepseek-v4.1-flash",
		blockCh:  blockCh,
		entered:  entered,
		response: `{"summary":"Found gap","findings":[{"category":"reasoning_gaps","title":"Concurrent settle preserved finding","path":"internal/core/auth.go","line":7,"severity":"high","problem":"Reasoning gap.","evidence":"Assuming lock is unnecessary","confirm":"Check lock","actionable_by_sonnet":false}]}`,
	}
	e.s.LLM = llm
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    "https://gw.example.test",
		APIKey:     "k",
		Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude},
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}

	sRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'antigravity', 'conv-3780', 'devbox', '/repo', 'gemini-4-neon', 'working', ?, ?)`, e.admin.ID(), now, now)
	sessID, _ := sRes.LastInsertId()
	runRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'antigravity', ?)`, iss.ID, sessID, now-60000)
	runID, _ := runRes.LastInsertId()

	// Also verifies 3780.17d: non-Claude "agy-" prefix session lookup!
	ingestTestTranscript(t, e, e.admin, "devbox", "agy-conv-3780", "antigravity/transcript_full.jsonl", "antigravity",
		`{"type":"PLANNER_RESPONSE","step_index":1,"timestamp":"2026-12-09T08:00:00Z","thinking":"Assuming lock is unnecessary here","tool_calls":[{"name":"edit_file","args":{"Path":"\"internal/core/auth.go\""}}]}`+"\n")

	wlRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'antigravity', '{"repo":"org/app","branch":"feat/3780","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, runID, now, now)
	round1ID, _ := wlRes.LastInsertId()
	jRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now, now)
	job1ID, _ := jRes.LastInsertId()
	aRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/3780', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'gemini-4-neon', ?)`,
		p.ID, f.ID, e.admin.ID(), job1ID, "review-round:"+itoa64(round1ID), now)
	audit1ID, _ := aRes.LastInsertId()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		e.s.settleAudit(e.ctx, audit1ID, job1ID)
	}()
	<-entered
	// Concurrent second settleAudit (as CheckAudits every minute would do) must NOT prematurely close audit1ID!
	e.s.settleAudit(e.ctx, audit1ID, job1ID)
	curMid, _ := e.s.auditRow(e.ctx, audit1ID)
	if curMid.Status != AuditRunning {
		t.Fatalf("concurrent settleAudit prematurely ended audit while transcript LLM was in flight: status=%q", curMid.Status)
	}
	close(blockCh)
	wg.Wait()

	curDone, _ := e.s.auditRow(e.ctx, audit1ID)
	_ = e.s.loadFindings(e.ctx, curDone)
	if curDone.Status != AuditDone || len(curDone.Findings) != 1 || !strings.Contains(curDone.Findings[0].Title, "Concurrent settle preserved finding") {
		t.Fatalf("expected audit done with preserved transcript finding; status=%q findings=%+v", curDone.Status, curDone.Findings)
	}
	// 3780.8: Grounded evidence substring ("Assuming lock is unnecessary") must be labeled matched in digest.
	if !strings.Contains(curDone.Findings[0].Problem, "Transcript evidence (matched in digest):") {
		t.Fatalf("expected grounded evidence label; got %q", curDone.Findings[0].Problem)
	}

	// 1b. Audit 3987.3: between the review returning and the audit lock being
	// taken again, a concurrent settle must still see the audit as settling.
	// The seam runs in that window and settles the audit the way CheckAudits
	// would; it must leave the audit running for the first settle to finish.
	llm.blockCh, llm.entered = nil, nil
	runWinRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'antigravity', ?)`, iss.ID, sessID, now-60000)
	runWin, _ := runWinRes.LastInsertId()
	wlWin, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'antigravity', '{"repo":"org/app","branch":"feat/window","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, runWin, now+5, now+5)
	roundWin, _ := wlWin.LastInsertId()
	jWin, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now+5, now+5)
	jobWin, _ := jWin.LastInsertId()
	aWin, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/window', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'gemini-4-neon', ?)`,
		p.ID, f.ID, e.admin.ID(), jobWin, "review-round:"+itoa64(roundWin), now+5)
	auditWin, _ := aWin.LastInsertId()
	windowRan := false
	e.s.transcriptReviewWindow = func(id int64, relocked bool) {
		if id != auditWin || relocked || windowRan {
			return
		}
		windowRan = true
		done := make(chan struct{})
		go func() { // another goroutine, as CheckAudits is: the seam's own runs unlocked
			defer close(done)
			e.s.settleAudit(e.ctx, auditWin, jobWin)
		}()
		<-done
		if mid, _ := e.s.auditRow(e.ctx, auditWin); mid.Status != AuditRunning {
			t.Errorf("a settle between the transcript review and the re-lock ended the audit without its findings: status=%q", mid.Status)
		}
	}
	e.s.settleAudit(e.ctx, auditWin, jobWin)
	e.s.transcriptReviewWindow = nil
	if !windowRan {
		t.Fatalf("the transcript review never ran for the window audit")
	}
	winDone, _ := e.s.auditRow(e.ctx, auditWin)
	_ = e.s.loadFindings(e.ctx, winDone)
	if winDone.Status != AuditDone || len(winDone.Findings) != 1 {
		t.Fatalf("window audit: want done with its transcript finding; status=%q findings=%+v", winDone.Status, winDone.Findings)
	}

	// 1c. Audit 4018.2: once the audit lock is held again and before the
	// review's run is recorded, a sibling audit of the same round must not
	// run the review a second time: the round's guard stays up until the
	// run is recorded.
	runSibRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'antigravity', ?)`, iss.ID, sessID, now-60000)
	runSib, _ := runSibRes.LastInsertId()
	wlSib, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'antigravity', '{"repo":"org/app","branch":"feat/sibling","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, runSib, now+7, now+7)
	roundSib, _ := wlSib.LastInsertId()
	sibAudit := func(key string) (auditID, jobID int64) {
		jr, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
			VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now+7, now+7)
		if err != nil {
			t.Fatalf("insert sibling job: %v", err)
		}
		jobID, _ = jr.LastInsertId()
		ar, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
			VALUES (?, ?, ?, 'org/app', 'branch', 'feat/sibling', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'gemini-4-neon', ?)`,
			p.ID, f.ID, e.admin.ID(), jobID, key, now+7)
		if err != nil {
			t.Fatalf("insert sibling audit: %v", err)
		}
		auditID, _ = ar.LastInsertId()
		return auditID, jobID
	}
	keyPrimary, keySonnet, _ := roundAuditKeys(roundSib)
	auditPrimary, jobPrimary := sibAudit(keyPrimary)
	auditSonnet, jobSonnet := sibAudit(keySonnet)
	llm.mu.Lock()
	callsBeforeSib := llm.calls
	llm.mu.Unlock()
	sibRan := false
	e.s.transcriptReviewWindow = func(id int64, relocked bool) {
		if id != auditPrimary || !relocked || sibRan {
			return
		}
		sibRan = true
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.s.settleAudit(e.ctx, auditSonnet, jobSonnet)
		}()
		<-done
	}
	e.s.settleAudit(e.ctx, auditPrimary, jobPrimary)
	e.s.transcriptReviewWindow = nil
	if !sibRan {
		t.Fatalf("the transcript review never ran for the sibling round's primary audit")
	}
	llm.mu.Lock()
	sibCalls := llm.calls - callsBeforeSib
	llm.mu.Unlock()
	var sibRuns int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM audit_helper_runs h JOIN code_audits a ON a.id = h.audit_id
		WHERE a.request_key IN (?, ?) AND h.check_name = ?`, keyPrimary, keySonnet, transcriptQualityCheckName).Scan(&sibRuns); err != nil {
		t.Fatalf("count transcript_quality runs: %v", err)
	}
	if sibCalls != 1 || sibRuns != 1 {
		t.Fatalf("one round's transcript review ran %d model call(s) and recorded %d run(s), want 1 and 1", sibCalls, sibRuns)
	}

	// 2. 3780.3 & 3780.17b & 3780.27: LLM error + failing TDD records state='partial' on Round 1,
	// panelFindingFinder skips 'deterministic/tdd', and Round 2 does NOT re-run or re-raise it!
	llmErr := &captureCrossFamilyLLM{err: errors.New("gateway 503")}
	e.s.LLM = llmErr
	runRes2, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'antigravity', ?)`, iss.ID, sessID, now-60000)
	run2ID, _ := runRes2.LastInsertId()
	wlErr1, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'antigravity', '{"repo":"org/app","branch":"feat/err","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, run2ID, now+10, now+10)
	rErr1, _ := wlErr1.LastInsertId()
	jErr1, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now+10, now+10)
	jobErr1, _ := jErr1.LastInsertId()
	aErr1, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/err', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'gemini-4-neon', ?)`,
		p.ID, f.ID, e.admin.ID(), jobErr1, "review-round:"+itoa64(rErr1), now+10)
	auditErr1, _ := aErr1.LastInsertId()
	e.s.settleAudit(e.ctx, auditErr1, jobErr1)

	var errState, errMsg string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT state, error FROM audit_helper_runs WHERE audit_id = ? AND check_name = 'transcript_quality'`, auditErr1).Scan(&errState, &errMsg); err != nil {
		t.Fatalf("read partial error run: %v", err)
	}
	if errState != "partial" || !strings.Contains(errMsg, "cross-family LLM failed") {
		t.Fatalf("LLM error + failing TDD = (%q, %q), want (partial, cross-family LLM failed...)", errState, errMsg)
	}
	// 3780.27: panelFindingFinder ignores deterministic/tdd instead of returning an unranked model.
	finder, ferr := panelFindingFinder(e.ctx, e.s.db.R, auditErr1, "review-round:"+itoa64(rErr1), []string{transcriptQualityCheckName})
	if ferr != nil || !finder.Known() {
		t.Fatalf("panelFindingFinder must skip deterministic/tdd and stay ranked; got finder=%+v err=%v", finder, ferr)
	}

	// Round 2 in run2ID must NOT re-run or re-raise the partial deterministic TDD finding (3780.3)!
	callsBeforeR2 := llmErr.calls
	wlErr2, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'antigravity', '{"repo":"org/app","branch":"feat/err","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, run2ID, now+20, now+20)
	rErr2, _ := wlErr2.LastInsertId()
	jErr2, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'gateway', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now+20, now+20)
	jobErr2, _ := jErr2.LastInsertId()
	aErr2, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/err', 'running', '["gateway/audit"]', 0, ?, ?, 'review', 'gemini-4-neon', ?)`,
		p.ID, f.ID, e.admin.ID(), jobErr2, "review-round:"+itoa64(rErr2), now+20)
	auditErr2, _ := aErr2.LastInsertId()
	e.s.settleAudit(e.ctx, auditErr2, jobErr2)
	if llmErr.calls != callsBeforeR2 {
		t.Fatalf("round 2 must not re-run transcript_quality after partial round 1; calls=%d want %d", llmErr.calls, callsBeforeR2)
	}
	aR2, _ := e.s.auditRow(e.ctx, auditErr2)
	_ = e.s.loadFindings(e.ctx, aR2)
	if len(aR2.Findings) != 0 {
		t.Fatalf("round 2 must not re-raise unfixable deterministic TDD finding; got %+v", aR2.Findings)
	}

	// 3. 3780.17a: filterCrossFamilyFindings unverifiedGeneric branch drops judgment categories when !providerHasExclude.
	filt, deg := filterCrossFamilyFindings([]transcriptreview.Finding{
		{Category: transcriptreview.CatTDD, Title: "keep"},
		{Category: transcriptreview.CatReasoningGaps, Title: "drop"},
	}, "claude", gatewayReviewRoute, false)
	if !deg || len(filt) != 1 || filt[0].Category != transcriptreview.CatTDD {
		t.Fatalf("unverifiedGeneric route without exclude must drop judgment categories; got deg=%v filt=%+v", deg, filt)
	}

	// 4. 3780.17c: User-ID scoping prevents another user's archived transcript with colliding cli_id from leaking.
	other := e.user("otheruser", false)
	sOther, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'antigravity', 'conv-3780', 'devbox', '/repo', 'gemini-4-neon', 'working', ?, ?)`, other.ID(), now, now)
	otherSessID, _ := sOther.LastInsertId()
	if _, ok := e.s.loadTranscriptDigest(e.ctx, transcriptSessionRef{userID: other.ID(), cli: "antigravity", cliID: "conv-3780"}, 4096); ok {
		t.Fatalf("user %d must not read admin's archived transcript with colliding cli_id (sess %d)", other.ID(), otherSessID)
	}

	// 5. 3780.12: reviewHealthIssues uses server-side guidance (not Haiku) and skips second-read confirmation alarm.
	probs := reviewHealthIssues(nil, nil, []AgainHelperStat{{
		// Above healthMinRuns/healthMinLeads, so a Haiku check with these
		// counts would raise both the doesn't-run and rarely-confirmed alarms.
		Check:    transcriptQualityCheckName,
		Runs:     healthMinRuns + 10,
		Skipped:  healthMinRuns,
		Answered: healthMinRuns + 10,
		Raised:   healthMinLeads * 2,
	}}, nil)
	// Most runs skipped must raise the server-side alarm; without it the
	// loop below would pass on no issues at all (PR #756 review).
	serverSideAlarm := false
	for _, pr := range probs {
		if strings.Contains(pr.title, "Haiku") || strings.Contains(pr.title, "rarely confirmed") {
			t.Fatalf("transcript_quality health alarm must not claim Haiku or rarely-confirmed second read: %+v", pr)
		}
		if strings.Contains(pr.title, "server-side check "+transcriptQualityCheckName) {
			serverSideAlarm = true
		}
	}
	if !serverSideAlarm {
		t.Fatalf("reviewHealthIssues raised no server-side transcript_quality alarm for most runs skipped: %+v", probs)
	}

	// 6. 3780.29: evalShipDeterministic(..., true) records tdd_transcript VerdictSkipped in quality_check_runs.
	_, err := e.s.evalShipDeterministic(e.ctx, e.admin, p.ID, "org/app", iss.Key, "feat/3780", "abc123", &ChangeFacts{Numstat: "5\t0\tinternal/core/auth.go\n"}, true)
	if err != nil {
		t.Fatalf("evalShipDeterministic: %v", err)
	}
	var skipVerdict string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT verdict FROM quality_check_runs WHERE project_id = ? AND check_name = 'tdd_transcript' ORDER BY id DESC LIMIT 1`, p.ID).Scan(&skipVerdict); err != nil {
		t.Fatalf("expected skipped tdd_transcript recorded in quality_check_runs: %v", err)
	}
	if skipVerdict != pipeline.VerdictSkipped {
		t.Fatalf("recorded tdd_transcript verdict = %q, want skipped", skipVerdict)
	}
}

// Audit 3855.1: with no session of its own, the ship gate must not guess
// one. The latest session for the issue may only have run the tests, while
// the code and its red phase were in an earlier one.
func TestShipTDDGateJudgesOnlyTheShippingSession(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()
	p := e.project(e.admin, "TDS", "kanban")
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
	now := e.s.nowMS()
	for i, cliID := range []string{"sess-wrote-it", "sess-ran-tests"} {
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, issue_id, started_at, last_seen_at)
			VALUES (?, 'claude', ?, 'devbox', '/repo', 'claude-opus-5-5', 'working', ?, ?, ?)`,
			e.admin.ID(), cliID, iss.ID, now+int64(i), now+int64(i)); err != nil {
			t.Fatalf("insert session %s: %v", cliID, err)
		}
	}
	line := func(sec int, role, content string) string {
		return fmt.Sprintf(`{"type":%q,"timestamp":"2026-12-09T08:00:%02dZ","message":{"content":[%s]}}`, role, sec, content)
	}
	use := func(id, tool, input string) string {
		return fmt.Sprintf(`{"type":"tool_use","id":%q,"name":%q,"input":%s}`, id, tool, input)
	}
	result := func(id string, isErr bool, out string) string {
		return fmt.Sprintf(`{"type":"tool_result","tool_use_id":%q,"is_error":%t,"content":%q}`, id, isErr, out)
	}
	ingestTestTranscript(t, e, e.admin, "devbox", "sess-wrote-it", "main", "main", strings.Join([]string{
		line(0, "assistant", use("a1", "Edit", `{"file_path":"internal/core/auth_test.go"}`)), line(1, "user", result("a1", false, "ok")),
		line(2, "assistant", use("a2", "Bash", `{"command":"go test ./internal/core"}`)), line(3, "user", result("a2", true, "Exit code 1\n--- FAIL: TestAuth")),
		line(4, "assistant", use("a3", "Edit", `{"file_path":"internal/core/auth.go"}`)), line(5, "user", result("a3", false, "ok")),
		line(6, "assistant", use("a4", "Bash", `{"command":"go test ./internal/core"}`)), line(7, "user", result("a4", false, "ok")),
	}, "\n"))
	ingestTestTranscript(t, e, e.admin, "devbox", "sess-ran-tests", "main", "main", strings.Join([]string{
		line(10, "assistant", use("b1", "Edit", `{"file_path":"internal/core/auth.go"}`)), line(11, "user", result("b1", false, "ok")),
		line(12, "assistant", use("b2", "Bash", `{"command":"go test ./internal/core"}`)), line(13, "user", result("b2", false, "ok")),
	}, "\n"))

	pre, err := e.s.PreflightShip(e.ctx, e.admin, PreflightShipInput{
		Project: p.Key, Repo: "org/app", Head: "feat/auth", Issue: iss.Key,
		Change: &ChangeFacts{Numstat: "10\t2\tinternal/core/auth.go\n20\t0\tinternal/core/auth_test.go\n"},
	})
	if err != nil {
		t.Fatalf("PreflightShip: %v", err)
	}
	found := false
	for _, r := range pre.Results {
		if r.Check != "tdd_transcript" {
			continue
		}
		found = true
		if r.Verdict != pipeline.VerdictSkipped {
			t.Fatalf("a ship with no session of its own was judged on a guessed session: verdict=%q summary=%q", r.Verdict, r.Summary)
		}
	}
	if !found {
		t.Fatalf("tdd_transcript result missing from PreflightShip: %+v", pre.Results)
	}
}

// Audit 4091.10, 4091.11, PR #756 c9680, c9681: a round's transcript window
// starts at the session's first run on the issue, so a red phase before a
// pause is kept, and ends when the review was asked for, so later work in the
// same session is not judged as this change's.
func TestRoundTranscriptWindowSpansTheIssuesRunsUpToTheRequest(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()
	p := e.project(e.admin, "TW", "kanban")
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Harden auth"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	now := e.s.nowMS()
	sRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'claude', 'sess-window', 'devbox', '/repo', 'claude-opus-5-5', 'working', ?, ?)`, e.admin.ID(), now-900000, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := sRes.LastInsertId()
	run := func(started int64) int64 {
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'claude', ?)`, iss.ID, sessID, started)
		if err != nil {
			t.Fatalf("insert agent_run: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	run(now - 600000) // paused after the red phase
	laterRun := run(now - 60000)

	ts := func(offsetSec int64) string { return time.UnixMilli(now - offsetSec*1000).UTC().Format(time.RFC3339) }
	call := func(at int64, id, tool, input, result string, isErr bool) string {
		return `{"type":"assistant","timestamp":"` + ts(at) + `","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"` + tool + `","input":` + input + `}]}}` + "\n" +
			`{"type":"user","timestamp":"` + ts(at-1) + `","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","is_error":` + strconv.FormatBool(isErr) + `,"content":"` + result + `"}]}}` + "\n"
	}
	jsonl := call(500, "e1", "Edit", `{"file_path":"internal/core/auth_test.go"}`, "ok", false) +
		call(480, "t1", "Bash", `{"command":"go test ./internal/core"}`, "--- FAIL: TestAuth", true) +
		call(40, "e2", "Edit", `{"file_path":"internal/core/auth.go"}`, "ok", false) +
		call(30, "t2", "Bash", `{"command":"go test ./internal/core"}`, "ok", false) +
		call(5, "e3", "Edit", `{"file_path":"internal/core/billing.go"}`, "ok", false) // the next task, after the request
	ingestTestTranscript(t, e, e.admin, "devbox", "sess-window", "main", "main", jsonl)

	review := &roundRow{issueID: iss.ID, projectID: p.ID, createdAt: now - 20000}
	review.sessionID.Valid, review.sessionID.Int64 = true, sessID
	review.runID.Valid, review.runID.Int64 = true, laterRun
	ref := e.s.resolveRoundTranscriptSession(e.ctx, review)
	if ref == nil {
		t.Fatal("no session ref")
	}
	dig, ok := e.s.loadTranscriptDigest(e.ctx, *ref, transcriptreview.DefaultAuditDigestMaxBytes)
	if !ok {
		t.Fatal("no digest")
	}
	if dig.TDD.Status != transcriptreview.StatusVerifiedTDD {
		t.Fatalf("the red phase before the pause is in the window; got %+v", dig.TDD)
	}
	if len(dig.TDD.CodeFiles) != 1 || dig.TDD.CodeFiles[0] != "internal/core/auth.go" {
		t.Fatalf("work after the request is outside the window; code files %q", dig.TDD.CodeFiles)
	}
}
