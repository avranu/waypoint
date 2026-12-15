package core

import (
	"math"
	"testing"
)

func TestAuditJobAttachesScoutForRunnerCLIAndSkipsGatewayAndNonAdversarial(t *testing.T) {
	repo := &stepRepo{Forge: &Forge{BaseURL: "https://git.example.com"}, Repo: "robin/app"}

	sonnet := AgentModel{CLI: "claude", Model: "sonnet"}
	a := &CodeAudit{
		Ref:          "feature",
		Base:         "main",
		Instructions: "Check token revocation and race conditions.",
		Focus:        []string{"security"},
		Helpers:      &AuditHelpers{Context: "Task WP-2400: wire scout"},
		roundContext: "Fallback round context",
	}

	job := auditJob(a, repo, sonnet)
	if job.Scout == nil {
		t.Fatal("expected claude/sonnet adversarial audit job to carry Scout config")
	}
	if job.Scout.Instructions != "Check token revocation and race conditions." {
		t.Fatalf("Scout.Instructions = %q", job.Scout.Instructions)
	}
	if len(job.Scout.Models) != 1 || job.Scout.Models[0] != "claude/haiku" || !job.Scout.Verify || !job.Scout.Dedup {
		t.Fatalf("unexpected Scout config: %+v", job.Scout)
	}
	if job.Scout.Context != "Task WP-2400: wire scout" || len(job.Scout.Focus) != 1 || job.Scout.Focus[0] != "security" {
		t.Fatalf("unexpected Scout context/focus: %+v", job.Scout)
	}
	if job.Scout.extraTimeout() != DefaultAuditScoutTimeoutSecs {
		t.Fatalf("extraTimeout = %d, want %d", job.Scout.extraTimeout(), DefaultAuditScoutTimeoutSecs)
	}

	// Review-round audits on runner CLIs also get Scout.
	rev := *a
	rev.Purpose = AuditReview
	if auditJob(&rev, repo, sonnet).Scout == nil {
		t.Fatal("expected AuditReview claude/sonnet job to carry Scout config")
	}

	// Gateway, cheap Haiku reviewer, and non-adversarial helper audits do not get Scout.
	if auditJob(a, repo, AgentModel{CLI: GatewayCLI, Model: "audit"}).Scout != nil {
		t.Fatal("gateway audit should not attach runner Scout")
	}
	if auditJob(a, repo, AgentModel{CLI: "claude", Model: "haiku"}).Scout != nil {
		t.Fatal("haiku reviewer should not fan out Haiku scout")
	}
	for _, purpose := range []string{AuditFootprint, AuditCheck, AuditObjective, AuditStageReview} {
		other := *a
		other.Purpose = purpose
		if auditJob(&other, repo, sonnet).Scout != nil {
			t.Errorf("purpose %q should not attach runner Scout", purpose)
		}
	}
}

func TestAuditScoutTelemetryPersistedAndSanitized(t *testing.T) {
	ae := newAgentEnv(t)

	// Request a claude/sonnet audit and verify the enqueued job carries Scout.
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project:      ae.p.Key,
		Instructions: "Check auth boundaries.",
		Models:       []string{"claude/sonnet"},
		Via:          "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.take()
	in := agentJobOf(t, claim)
	if in.Scout == nil || !in.Scout.Verify {
		t.Fatalf("enqueued claude/sonnet audit job missing Scout: %+v", in.Scout)
	}

	res := map[string]any{
		"answer": "(structured)",
		"structured": map[string]any{
			"summary": "Confirmed one auth bug from scout brief.",
			"findings": []any{
				map[string]any{
					"title":    "Missing role check",
					"path":     "internal/api/admin.go",
					"line":     42,
					"severity": "high",
					"problem":  "Handler skips admin check.",
					"confirm":  "Call endpoint as viewer.",
				},
			},
		},
		"tokens": map[string]any{"input": 3200, "output": 450, "cost_usd": 0.016},
		"scout": map[string]any{
			"bundle_id":         "20261214-120000-abc123",
			"status":            "done",
			"models":            []string{"claude/haiku"},
			"verify_model":      "opencode/deepseek-v4.1-flash-free",
			"agents_ran":        11,
			"slices_total":      8,
			"slices_ok":         8,
			"slices_clean":      6,
			"slices_finding":    2,
			"claims_total":      3,
			"quotes_verified":   14,
			"quotes_total":      15,
			"verified_findings": 1,
			"verify_confirmed":  1,
			"verify_contested":  1,
			"unverified_claims": 1,
			"duration_ms":       47000,
			"input_tokens":      22000,
			"output_tokens":     3400,
			"cache_read_tokens": 95000,
			"cost_usd":          0.0412,
		},
	}
	ae.finish(claim.ID, "done", res, "")

	got := ae.audit(a.ID)
	if got.Status != AuditDone || got.Scout == nil {
		t.Fatalf("audit = %s scout = %+v", got.Status, got.Scout)
	}
	if got.Scout.BundleID != "20261214-120000-abc123" || got.Scout.Status != "done" ||
		got.Scout.AgentsRan != 11 || got.Scout.SlicesOK != 8 || got.Scout.SlicesTotal != 8 ||
		got.Scout.VerifiedFindings != 1 || got.Scout.VerifyConfirmed != 1 || got.Scout.VerifyContested != 1 ||
		got.Scout.QuotesVerified != 14 || got.Scout.QuotesTotal != 15 ||
		got.Scout.VerifyModel != "opencode/deepseek-v4.1-flash-free" ||
		got.Scout.InputTokens != 22000 || got.Scout.OutputTokens != 3400 || got.Scout.CacheReadTokens != 95000 ||
		got.Scout.CostUSD < 0.0411 || got.Scout.CostUSD > 0.0413 {
		t.Fatalf("persisted Scout telemetry mismatch: %+v", got.Scout)
	}

	// Sanitization: bogus status is dropped; negative/NaN values are clamped.
	if scoutTelemetryOf(map[string]any{"scout": map[string]any{"status": "bogus"}}) != nil {
		t.Fatal("expected unknown status to be dropped")
	}
	sanitized := scoutTelemetryOf(map[string]any{"scout": map[string]any{
		"status":       "partial",
		"agents_ran":   -5,
		"cost_usd":     -2.5,
		"input_tokens": -100,
	}})
	if sanitized == nil || sanitized.AgentsRan != 0 || sanitized.CostUSD != 0 || sanitized.InputTokens != 0 {
		t.Fatalf("sanitized = %+v", sanitized)
	}
	if sanitizedNaN := scoutTelemetryOf(map[string]any{"scout": map[string]any{"status": "done", "cost_usd": math.NaN()}}); sanitizedNaN != nil {
		// json.Marshal refuses NaN, so the whole payload is dropped: no NaN
		// ever reaches the sign clamps.
		t.Fatalf("expected NaN payload to fail cleanly, got %+v", sanitizedNaN)
	}
}

// Proves that when attempt 1 (claude/sonnet) runs scout and then fails/falls
// back to attempt 2 (claude/haiku without scout, or another CLI reusing the
// bundle), attempt 1's scout telemetry and spend are persisted across requeue
// and never overwritten with nil, and a CLI retry gets ReuseBundleID (WP-2400).
func TestAuditScoutTelemetrySurvivesFallbackAndSetsReuseBundleID(t *testing.T) {
	ae := newAgentEnv(t)

	// Chain: claude/sonnet -> claude/haiku (no scout on haiku).
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project:      ae.p.Key,
		Instructions: "Audit fallback preservation.",
		Models:       []string{"claude/sonnet", "claude/haiku"},
		Via:          "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim1 := ae.take()
	// Attempt 1 runs scout, then Sonnet hits a usage limit and fails.
	ae.finish(claim1.ID, "failed", map[string]any{
		"scout": map[string]any{
			"bundle_id":         "20261214-180000-keepme",
			"status":            "done",
			"models":            []string{"claude/haiku"},
			"agents_ran":        7,
			"slices_total":      5,
			"slices_ok":         5,
			"verified_findings": 2,
			"verify_confirmed":  2,
			"cost_usd":          0.031,
		},
	}, "hit your usage limit")

	// Attempt 2 (claude/haiku) runs without scout and succeeds.
	ae.work()
	claim2 := ae.take()
	in2 := agentJobOf(t, claim2)
	if in2.Scout != nil {
		t.Fatalf("haiku fallback should not attach Scout: %+v", in2.Scout)
	}
	ae.finish(claim2.ID, "done", map[string]any{
		"answer":     "(structured)",
		"structured": map[string]any{"summary": "Haiku fallback answered.", "findings": []any{}},
	}, "")

	got := ae.audit(a.ID)
	if got.Status != AuditDone || got.Scout == nil {
		t.Fatalf("expected attempt 1 scout telemetry preserved after fallback; status=%s scout=%+v", got.Status, got.Scout)
	}
	if got.Scout.BundleID != "20261214-180000-keepme" || got.Scout.AgentsRan != 7 || got.Scout.CostUSD < 0.0309 {
		t.Fatalf("lost attempt 1 scout telemetry: %+v", got.Scout)
	}

	// Chain: claude/sonnet -> claude/opus: retry must pass ReuseBundleID instead of paying again.
	a2, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project:      ae.p.Key,
		Instructions: "Audit reuse bundle.",
		Models:       []string{"claude/sonnet", "claude/opus"},
		Via:          "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	c1 := ae.take()
	ae.finish(c1.ID, "failed", map[string]any{
		"scout": map[string]any{
			"bundle_id":         "20261214-180100-reuse1",
			"status":            "done",
			"models":            []string{"claude/haiku"},
			"agents_ran":        6,
			"slices_total":      5,
			"slices_ok":         5,
			"verified_findings": 1,
			"verify_confirmed":  1,
			"cost_usd":          0.025,
		},
	}, "hit your usage limit")

	ae.work()
	c2 := ae.take()
	inReuse := agentJobOf(t, c2)
	if inReuse.Scout == nil || inReuse.Scout.ReuseBundleID != "20261214-180100-reuse1" {
		t.Fatalf("expected fallback attempt to set ReuseBundleID, got %+v", inReuse.Scout)
	}
	// Attempt 2 reports Reused: true and succeeds; original telemetry must stay intact.
	ae.finish(c2.ID, "done", map[string]any{
		"answer":     "(structured)",
		"structured": map[string]any{"summary": "Opus answered with reused bundle.", "findings": []any{}},
		"scout": map[string]any{
			"bundle_id": "20261214-180100-reuse1",
			"status":    "done",
			"reused":    true,
		},
	}, "")
	got2 := ae.audit(a2.ID)
	if got2.Status != AuditDone || got2.Scout == nil || got2.Scout.AgentsRan != 6 || got2.Scout.CostUSD < 0.0249 {
		t.Fatalf("expected original scout telemetry preserved on reused attempt: %+v", got2.Scout)
	}
}

// Proves Audit 4611.5: when settleAudit runs the unlocked transcript-quality
// review and reloads the audit row, prior attempt scout telemetry is merged
// (preserving spend and counts across fallbacks/reuses) rather than overwritten.
func TestAuditScoutTelemetrySurvivesTranscriptQualityReview(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.TranscriptDir = t.TempDir()

	p := e.project(e.admin, "RS", "kanban")
	f, _ := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.test")})
	_, _ = e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "org/app", false)
	iss, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Scout transcript merge"})
	now := e.s.nowMS()

	e.s.LLM = &captureCrossFamilyLLM{
		served:   "deepseek/deepseek-v4.1-flash",
		response: `{"summary":"Transcript clean","findings":[]}`,
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    "https://gw.example.test",
		APIKey:     "k",
		Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude},
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}

	sRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli, cli_id, machine, cwd, model, state, started_at, last_seen_at)
		VALUES (?, 'antigravity', 'conv-scout-tr', 'devbox', '/repo', 'gemini-4-neon', 'working', ?, ?)`, e.admin.ID(), now, now)
	sessID, _ := sRes.LastInsertId()
	runRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'antigravity', ?)`, iss.ID, sessID, now-60000)
	runID, _ := runRes.LastInsertId()

	ingestTestTranscript(t, e, e.admin, "devbox", "agy-conv-scout-tr", "antigravity/transcript_full.jsonl", "antigravity",
		`{"type":"PLANNER_RESPONSE","step_index":1,"timestamp":"2026-12-09T08:00:00Z","thinking":"Checking auth handler","tool_calls":[{"name":"edit_file","args":{"Path":"\"internal/core/auth.go\""}}]}`+"\n")

	wlRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, agent, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'pending', ?, ?, 'antigravity', '{"repo":"org/app","branch":"feat/scout-tr","paths":["internal/core/auth.go"]}', ?, ?)`,
		iss.ID, p.ID, sessID, runID, now, now)
	roundID, _ := wlRes.LastInsertId()

	// Job finishes with no "scout" key (e.g. Haiku fallback after Sonnet's attempt 1 already paid for scout).
	jRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, cli, state, input, result, timeout, created_at, finished_at)
		VALUES (?, 'audit', 'claude', 'done', '{}', '{"answer":"{\"summary\":\"ok\",\"findings\":[]}"}', 600, ?, ?)`, e.admin.ID(), now, now)
	jobID, _ := jRes.LastInsertId()

	priorScout := scoutJSON(&AuditScoutTelemetry{
		BundleID:         "20261214-210000-prior1",
		Status:           "done",
		Models:           []string{"claude/haiku"},
		AgentsRan:        9,
		SlicesTotal:      6,
		SlicesOK:         6,
		VerifiedFindings: 2,
		CostUSD:          0.042,
	})
	aRes, _ := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, models, slot, job_id, request_key, purpose, author_model, scout, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat/scout-tr', 'running', '["claude/haiku"]', 0, ?, ?, 'review', 'gemini-4-neon', ?, ?)`,
		p.ID, f.ID, e.admin.ID(), jobID, "review-round:"+itoa64(roundID), priorScout, now)
	auditID, _ := aRes.LastInsertId()

	windowRan := false
	e.s.transcriptReviewWindow = func(id int64, relocked bool) {
		if id == auditID && !relocked {
			windowRan = true
		}
	}
	e.s.settleAudit(e.ctx, auditID, jobID)
	e.s.transcriptReviewWindow = nil
	if !windowRan {
		t.Fatalf("expected transcript quality review reload path to run")
	}

	got, err := e.s.auditRow(e.ctx, auditID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditDone || got.Scout == nil {
		t.Fatalf("expected prior scout telemetry preserved through transcript review; status=%s scout=%+v", got.Status, got.Scout)
	}
	if got.Scout.BundleID != "20261214-210000-prior1" || got.Scout.AgentsRan != 9 || got.Scout.CostUSD < 0.0419 {
		t.Fatalf("transcript review reload lost prior scout telemetry: %+v", got.Scout)
	}
}

// Proves Audit 4611.1 & 4611.10: fresh scout retry on another runner accumulates
// prior spend instead of dropping it, failed/0-slice bundles are not reused, and
// isCheapAuditReviewer matches Haiku case-insensitively.
func TestAuditScoutMergeAccumulationAndReuseGates(t *testing.T) {
	prev := &AuditScoutTelemetry{
		BundleID:          "b1",
		Status:            "done",
		AgentsRan:         5,
		SlicesTotal:       4,
		SlicesOK:          4,
		InputTokens:       1000,
		OutputTokens:      200,
		CacheReadTokens:   5000,
		CostUSD:           0.02,
		BudgetEstimateUSD: 0.01,
		DurationMS:        12000,
		Estimated:         true,
	}
	fresh := &AuditScoutTelemetry{
		BundleID:          "b2",
		Status:            "done",
		AgentsRan:         6,
		SlicesTotal:       4,
		SlicesOK:          4,
		VerifiedFindings:  3,
		InputTokens:       1500,
		OutputTokens:      300,
		CacheReadTokens:   6000,
		CostUSD:           0.03,
		BudgetEstimateUSD: 0.005,
		DurationMS:        15000,
		Unpriced:          true,
	}
	merged := mergeScoutTelemetry(prev, fresh)
	if merged.BundleID != "b2" || merged.VerifiedFindings != 3 {
		t.Fatalf("expected fresh run's bundle and findings, got %+v", merged)
	}
	if merged.AgentsRan != 11 || merged.InputTokens != 2500 || merged.OutputTokens != 500 || merged.CacheReadTokens != 11000 {
		t.Fatalf("expected accumulated agents and tokens across fresh retry, got %+v", merged)
	}
	if merged.CostUSD < 0.0499 || merged.BudgetEstimateUSD < 0.0149 || merged.DurationMS != 27000 {
		t.Fatalf("expected accumulated spend and duration across fresh retry, got %+v", merged)
	}
	if !merged.Estimated || !merged.Unpriced {
		t.Fatalf("expected cost quality flags preserved, got %+v", merged)
	}

	// A later partial run with zero agents must not erase the earlier spend.
	empty := &AuditScoutTelemetry{BundleID: "b3", Status: "partial"}
	if kept := mergeScoutTelemetry(prev, empty); kept != prev {
		t.Fatalf("zero-agent partial retry overwrote earlier telemetry: %+v", kept)
	}

	// Audit 4645.1: a fresh retry that spent agents but failed, or finished
	// with no good slice, keeps the earlier good bundle's identity and counts
	// (so a later attempt can still reuse it) while adding its spend.
	for _, bad := range []*AuditScoutTelemetry{
		{BundleID: "b4", Status: "failed", AgentsRan: 3, InputTokens: 100, CostUSD: 0.01, DurationMS: 1000},
		{BundleID: "b5", Status: "partial", AgentsRan: 3, SlicesOK: 0, InputTokens: 100, CostUSD: 0.01, DurationMS: 1000},
		{BundleID: "b6", Status: "done", AgentsRan: 3, SlicesOK: 0, InputTokens: 100, CostUSD: 0.01, DurationMS: 1000},
	} {
		got := mergeScoutTelemetry(prev, bad)
		if got.BundleID != "b1" || got.Status != "done" || got.SlicesOK != 4 {
			t.Fatalf("%s retry replaced the earlier good bundle: %+v", bad.BundleID, got)
		}
		if got.AgentsRan != 8 || got.InputTokens != 1100 || got.CostUSD < 0.0299 || got.DurationMS != 13000 {
			t.Fatalf("%s retry's spend not accumulated: %+v", bad.BundleID, got)
		}
		cfg := auditScoutFor(&CodeAudit{Purpose: AuditReview, Scout: got}, AgentModel{CLI: "claude", Model: "sonnet"})
		if cfg == nil || cfg.ReuseBundleID != "b1" {
			t.Fatalf("%s retry hid the good bundle from reuse: %+v", bad.BundleID, cfg)
		}
	}
	// With no reusable earlier bundle, the fresh run's identity still wins.
	failedPrev := &AuditScoutTelemetry{BundleID: "f1", Status: "failed", AgentsRan: 2}
	if got := mergeScoutTelemetry(failedPrev, fresh); got.BundleID != "b2" || got.AgentsRan != 8 {
		t.Fatalf("fresh run after a failed one: %+v", got)
	}

	// Failed or 0-ok-slice bundles must not set ReuseBundleID.
	for _, sc := range []*AuditScoutTelemetry{
		{BundleID: "fail1", Status: "failed", SlicesOK: 0},
		{BundleID: "zero1", Status: "done", SlicesOK: 0},
		{BundleID: "skip1", Status: "skipped", SlicesOK: 3},
	} {
		cfg := auditScoutFor(&CodeAudit{Purpose: AuditReview, Scout: sc}, AgentModel{CLI: "claude", Model: "sonnet"})
		if cfg == nil || cfg.ReuseBundleID != "" {
			t.Fatalf("expected empty ReuseBundleID for %+v, got %+v", sc, cfg)
		}
	}

	// Case-insensitive Haiku detection.
	if !isCheapAuditReviewer(AgentModel{CLI: "claude", Model: "  Haiku "}) ||
		!isCheapAuditReviewer(AgentModel{CLI: "claude", Model: "claude-HAIKU-5-5"}) {
		t.Fatalf("expected case-insensitive haiku detection")
	}
	if isCheapAuditReviewer(AgentModel{CLI: "claude", Model: "sonnet"}) ||
		isCheapAuditReviewer(AgentModel{CLI: "codex", Model: "haiku"}) {
		t.Fatalf("non-claude-haiku wrongly classified as cheap reviewer")
	}
}
