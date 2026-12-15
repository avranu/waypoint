package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPlanFromFindingsPromotesUnansweredRoundPanelLeads proves that when a
// round's primary audit produced confirmed Haiku panel leads (e.g. before its
// reviewing model hit rate-limit or failed) and a sibling reviewer (such as
// :sonnet) finishes without those panel runs, planFromFindings promotes and
// deduplicates the confirmed leads onto the finished audit rather than
// stranding them or closing the round clean (WP-2391, WP-1520).
func TestPlanFromFindingsPromotesUnansweredRoundPanelLeads(t *testing.T) {
	t.Run("merges deduplicated confirmed panel leads onto finished sibling and flips answered", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "Promote", "kanban")
		issue := fx.issue(fx.admin, IssueInput{Project: proj.Key, Title: "Add SandBase", Agent: "claude"})
		roundID := fx.exec(`INSERT INTO work_log(issue_id, project_id, kind, state, prompt, created_at, updated_at) VALUES (?, ?, 'review', 'pending', 'review', 1, 1)`, issue.ID, proj.ID)

		primID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, fmt.Sprintf("review-round:%d", roundID), AuditReview, fx.admin.User.ID)
		sibID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at, from_sha, to_sha, summary)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'done', 'claude/sonnet', ?, ?, ?, 2, 'aaaaaaa', 'bbbbbbb', '1 finding.')`,
			proj.ID, fmt.Sprintf("review-round:%d:sonnet", roundID), AuditReview, fx.admin.User.ID)

		// Sibling already found one issue (overlapping with claims.2 below).
		fx.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
			VALUES (?, 1, 'Missing timeout on SandBase request', 'internal/provider/sandbase.go', 40, 'medium', 'HTTP request to SandBase has no timeout configured so hung calls block forever', 'open')`, sibID)

		// Primary's failed attempt recorded confirmed Haiku panel leads (including
		// a cross-check duplicate on breaker.go:368 and an overlap with sibling's
		// finding on sandbase.go:40).
		panelRuns := []AuditHelperRun{
			{
				Check: "claims", State: "done", From: "aaaaaaa", To: "bbbbbbb", CostUSD: 0.05, MS: 1000,
				Leads: []PanelLead{
					{
						ID: "claims.1", Title: "SandBase daily rest ignores 00:00 UTC reset", Severity: "medium",
						Path: "internal/catalog/breaker.go", Line: 368, Problem: "Daily cap 429 rests for 1h instead of until 00:00 UTC midnight",
						Confirmed: true, ReadSeverity: "high", ReadTitle: "SandBase daily-cap 429 rests 1h instead of until 00:00 UTC",
						ReadPath: "internal/catalog/breaker.go", ReadLine: 368, ReadProblem: "breaker.go:368 caps routine quota rest at 1h instead of waiting until 00:00 UTC reset",
						Evidence: "breaker.go:368 uses maxQuotaCooldown=1h",
					},
					{
						ID: "claims.2", Title: "Missing timeout on SandBase request", Severity: "medium",
						Path: "internal/provider/sandbase.go", Line: 42, Problem: "HTTP request to SandBase has no timeout configured so hung calls block forever",
						Confirmed: true, ReadSeverity: "medium", ReadTitle: "Missing timeout on SandBase request",
						ReadPath: "internal/provider/sandbase.go", ReadLine: 42, ReadProblem: "HTTP request to SandBase has no timeout configured so hung calls block forever",
						Evidence: "sandbase.go:42 omits timeout",
					},
				},
			},
			{
				Check: "assumptions", State: "done", From: "aaaaaaa", To: "bbbbbbb", CostUSD: 0.04, MS: 900,
				Leads: []PanelLead{
					{
						// Duplicate of claims.1 from another check, lower severity.
						ID: "assumptions.1", Title: "SandBase daily-cap 429 rests 1h instead of until 00:00 UTC", Severity: "medium",
						Path: "internal/catalog/breaker.go", Line: 370, Problem: "breaker.go:368 caps routine quota rest at 1h instead of waiting until 00:00 UTC reset",
						Confirmed: true, ReadSeverity: "medium", ReadTitle: "SandBase daily-cap 429 rests 1h instead of until 00:00 UTC",
						ReadPath: "internal/catalog/breaker.go", ReadLine: 370, ReadProblem: "breaker.go:368 caps routine quota rest at 1h instead of waiting until 00:00 UTC reset",
						Evidence: "breaker.go:370 confirms 1h cap",
					},
					{
						ID: "assumptions.2", Title: "Silent rate-limit fallback in errors.go", Severity: "medium",
						Path: "internal/llm/errors.go", Line: 458, Problem: "errors.go:458 falls back silently when rate limit phrase misses",
						Confirmed: true, ReadSeverity: "medium", ReadTitle: "Silent rate-limit fallback in errors.go",
						ReadPath: "internal/llm/errors.go", ReadLine: 458, ReadProblem: "errors.go:458 falls back silently when rate limit phrase misses",
						Evidence: "errors.go:458 returns generic error",
					},
				},
			},
		}
		later := fx.s.now().Add(time.Hour)
		fx.s.requeueAudit(fx.ctx, &CodeAudit{ID: primID, Status: AuditRunning, HelperRuns: panelRuns}, 0, 1, &later)

		sib, err := fx.s.auditRow(fx.ctx, sibID)
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.s.loadFindings(fx.ctx, sib); err != nil {
			t.Fatal(err)
		}
		rr := &roundRow{id: roundID, issueID: issue.ID, projectID: proj.ID}
		plan, err := fx.s.planFromFindings(fx.ctx, rr, sib, nil, fx.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		if plan.done || plan.prompt == "" {
			t.Fatalf("expected non-empty review prompt with promoted findings, got %+v", plan)
		}

		// Reload sibling findings: 1 original + 2 distinct promoted panel findings = 3 total.
		if err := fx.s.loadFindings(fx.ctx, sib); err != nil {
			t.Fatal(err)
		}
		if len(sib.Findings) != 3 {
			t.Fatalf("sibling findings = %d, want 3 (1 original + 2 deduplicated promoted): %+v", len(sib.Findings), sib.Findings)
		}
		// Promoted breaker.go finding must merge both lead IDs and keep worst severity ("high").
		var foundBreaker, foundErrors bool
		for _, f := range sib.Findings {
			if f.Path == "internal/catalog/breaker.go" {
				foundBreaker = true
				if f.Severity != "high" || f.Verdict != VerdictConfirmed {
					t.Errorf("breaker finding = %+v, want severity=high verdict=confirmed", f)
				}
				ids := leadIDs(f.Lead)
				if !slices.Contains(ids, "claims.1") || !slices.Contains(ids, "assumptions.1") {
					t.Errorf("breaker finding leads = %q, want both claims.1 and assumptions.1 merged", f.Lead)
				}
			}
			if f.Path == "internal/llm/errors.go" {
				foundErrors = true
				if f.Verdict != VerdictConfirmed || f.Lead != "assumptions.2" {
					t.Errorf("errors finding = %+v, want confirmed assumptions.2", f)
				}
			}
		}
		if !foundBreaker || !foundErrors {
			t.Fatalf("missing promoted panel findings: breaker=%v errors=%v findings=%+v", foundBreaker, foundErrors, sib.Findings)
		}

		// Helper rows must be marked answered=1 so a second call is idempotent.
		var unanswered int
		_ = fx.s.db.R.QueryRowContext(fx.ctx, `SELECT count(*) FROM audit_helper_runs WHERE audit_id = ? AND answered = 0`, primID).Scan(&unanswered)
		if unanswered != 0 {
			t.Errorf("unanswered helper rows = %d, want 0", unanswered)
		}
		if _, err := fx.s.planFromFindings(fx.ctx, rr, sib, nil, fx.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		if err := fx.s.loadFindings(fx.ctx, sib); err != nil {
			t.Fatal(err)
		}
		if len(sib.Findings) != 3 {
			t.Fatalf("second planFromFindings duplicated findings: got %d, want 3", len(sib.Findings))
		}
	})

	t.Run("zero-finding sibling does not close round clean when confirmed panel leads exist", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "ZeroSib", "kanban")
		issue := fx.issue(fx.admin, IssueInput{Project: proj.Key, Title: "Fix", Agent: "claude"})
		roundID := fx.exec(`INSERT INTO work_log(issue_id, project_id, kind, state, prompt, created_at, updated_at) VALUES (?, ?, 'review', 'pending', 'review', 1, 1)`, issue.ID, proj.ID)

		primID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, fmt.Sprintf("review-round:%d", roundID), AuditReview, fx.admin.User.ID)
		sibID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at, from_sha, to_sha, summary)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'done', 'claude/sonnet', ?, ?, ?, 2, 'aaaaaaa', 'bbbbbbb', 'No findings.')`,
			proj.ID, fmt.Sprintf("review-round:%d:sonnet", roundID), AuditReview, fx.admin.User.ID)

		later := fx.s.now().Add(time.Hour)
		fx.s.requeueAudit(fx.ctx, &CodeAudit{ID: primID, Status: AuditRunning, HelperRuns: []AuditHelperRun{{
			Check: "efficacy", State: "done", From: "aaaaaaa", To: "bbbbbbb",
			Leads: []PanelLead{{
				ID: "efficacy.1", Title: "Quota pool ignores outside use", Severity: "high",
				Path: "internal/quota/pools.go", Line: 461, Problem: "pools.go:461 never learns outside usage",
				Confirmed: true, ReadSeverity: "high", Evidence: "pools.go:461 confirmed",
			}},
		}}}, 0, 1, &later)

		sib, _ := fx.s.auditRow(fx.ctx, sibID)
		_ = fx.s.loadFindings(fx.ctx, sib)
		rr := &roundRow{id: roundID, issueID: issue.ID, projectID: proj.ID}
		plan, err := fx.s.planFromFindings(fx.ctx, rr, sib, nil, fx.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		if plan.done {
			t.Fatalf("round closed clean despite confirmed Haiku panel lead!")
		}
		if !strings.Contains(plan.prompt, "Quota pool ignores outside use") {
			t.Fatalf("prompt missing promoted lead: %q", plan.prompt)
		}
	})

	t.Run("stale panel runs from an older head SHA are not promoted onto a newer head", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "StaleSHA", "kanban")
		issue := fx.issue(fx.admin, IssueInput{Project: proj.Key, Title: "Fix", Agent: "claude"})
		roundID := fx.exec(`INSERT INTO work_log(issue_id, project_id, kind, state, prompt, created_at, updated_at) VALUES (?, ?, 'review', 'pending', 'review', 1, 1)`, issue.ID, proj.ID)

		primID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, ?, 1, 'aaaaaaa', 'oldhead')`,
			proj.ID, fmt.Sprintf("review-round:%d", roundID), AuditReview, fx.admin.User.ID)
		sibID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at, from_sha, to_sha, summary)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'done', 'claude/sonnet', ?, ?, ?, 2, 'aaaaaaa', 'newhead', 'No findings.')`,
			proj.ID, fmt.Sprintf("review-round:%d:sonnet", roundID), AuditReview, fx.admin.User.ID)

		later := fx.s.now().Add(time.Hour)
		fx.s.requeueAudit(fx.ctx, &CodeAudit{ID: primID, Status: AuditRunning, HelperRuns: []AuditHelperRun{{
			Check: "goals", State: "done", From: "aaaaaaa", To: "1111111",
			Leads: []PanelLead{{ID: "goals.1", Title: "Old bug", Severity: "high", Path: "a.go", Line: 1, Problem: "old", Confirmed: true}},
		}}}, 0, 1, &later)

		sib, _ := fx.s.auditRow(fx.ctx, sibID)
		_ = fx.s.loadFindings(fx.ctx, sib)
		rr := &roundRow{id: roundID, issueID: issue.ID, projectID: proj.ID}
		plan, err := fx.s.planFromFindings(fx.ctx, rr, sib, nil, fx.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		if !plan.done {
			t.Fatalf("expected clean close when panel leads are from a different head SHA, got %+v", plan)
		}
	})
}

// TestPanelSynthesizerFallbackWhenGatewayRateLimitedWithConfirmedLeads proves
// that when an audit's Haiku panel finishes with confirmed leads and its
// reviewing model hits rate-limit/failure, it hands off to local claude/sonnet
// even if a sibling :sonnet audit already finished without those panel leads
// or the author was Claude — while NOT duplicating an actively running sibling
// (Audit #4473, WP-2391).
func TestPanelSynthesizerFallbackWhenGatewayRateLimitedWithConfirmedLeads(t *testing.T) {
	setup := func(t *testing.T) (*agentEnv, *Runner, func() *RunnerClaim) {
		t.Helper()
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		gatewayJob := func() *RunnerClaim {
			t.Helper()
			ae.finish(ae.takeOn(box).ID, "failed", map[string]any{}, "out of usage")
			ae.finish(ae.takeOn(box).ID, "failed", map[string]any{}, "out of usage")
			c := ae.takeOn(box)
			if job := agentJobOf(t, c); job.CLI != GatewayCLI {
				t.Fatalf("expected gateway job, got %+v", job)
			}
			return c
		}
		return ae, box, gatewayJob
	}

	confirmedHelpers := []any{map[string]any{
		"check": "claims", "state": "done", "from": "aaaaaaa", "to": "bbbbbbb", "cost_usd": 0.05, "ms": 1000,
		"leads": []any{map[string]any{
			"id": "claims.1", "title": "Daily cap rests 1h", "severity": "high",
			"path": "internal/catalog/breaker.go", "line": 368, "problem": "rests 1h not 00:00 UTC",
			"confirmed": true, "read_severity": "high", "evidence": "breaker.go:368",
		}},
	}}

	t.Run("hands off to claude/sonnet when sibling already finished without panel leads", func(t *testing.T) {
		ae, box, gatewayJob := setup(t)
		// Sibling :sonnet already finished with 0 panel runs (like Audit #4474).
		sib, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:501:sonnet", purpose: AuditReview,
			Models: []string{"claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sibJob := ae.takeOn(box)
		ae.finish(sibJob.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")

		// Primary audit runs on gateway/audit, confirms Haiku panel leads, and gateway hits rate_limit.
		prim, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:501", purpose: AuditReview,
			authorModel: "claude-sonnet-5-5", weakest: reviewFloorBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		gwJob := gatewayJob()
		ae.finish(gwJob.ID, "failed", map[string]any{
			"gateway_error": "rate_limit",
			"helpers":       confirmedHelpers,
		}, "openrouter fair-share pool exhausted")

		got := ae.audit(prim.ID)
		if !slices.Contains(got.Models, "claude/sonnet") {
			t.Fatalf("expected primary audit with confirmed panel leads to hand off to claude/sonnet despite done sibling #%d; models=%v status=%s attempts=%+v",
				sib.ID, got.Models, got.Status, got.Attempts)
		}
		if got.RetryAt != nil {
			t.Fatalf("expected immediate synthesizer handoff without backoff delay, got RetryAt=%v", got.RetryAt)
		}
		// Claiming the fallback job should pick up claude/sonnet right away.
		fb := ae.takeOn(box)
		var in AgentJob
		if err := json.Unmarshal(fb.Input, &in); err != nil {
			t.Fatal(err)
		}
		if in.CLI != "claude" || in.Model != "sonnet" {
			t.Fatalf("fallback job = %s/%s, want claude/sonnet", in.CLI, in.Model)
		}
		ae.finish(fb.ID, "done", map[string]any{"answer": "Done.", "structured": map[string]any{"summary": "Done.", "findings": []any{}}}, "")
	})

	t.Run("does not spawn duplicate claude/sonnet while sibling claude/sonnet is still running", func(t *testing.T) {
		ae, box, gatewayJob := setup(t)
		sib, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:502:sonnet", purpose: AuditReview,
			Models: []string{"claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sibJob := ae.takeOn(box) // still running!

		prim, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:502", purpose: AuditReview,
			authorModel: "claude-sonnet-5-5", weakest: reviewFloorBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		gwJob := gatewayJob()
		ae.finish(gwJob.ID, "failed", map[string]any{
			"gateway_error": "rate_limit",
			"helpers":       confirmedHelpers,
		}, "openrouter fair-share pool exhausted")

		got := ae.audit(prim.ID)
		if slices.Contains(got.Models, "claude/sonnet") {
			t.Fatalf("must not spawn duplicate claude/sonnet while sibling #%d is still running; models=%v", sib.ID, got.Models)
		}
		ae.finish(sibJob.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	})
}

// TestEndAuditPromotesConfirmedPanelLeadsWhenNoSynthesizerAvailable proves that
// when an audit has no pending review round waiting to fall back to ownWithPanel
// (e.g. a standalone/PR audit, or a round audit handed over to the PR after a
// sibling finished like Audit #4478) and its chain terminates failed/limited
// while holding confirmed Haiku panel leads, endAudit preserves those leads as
// deduplicated confirmed findings instead of stranding them in a failed audit
// with 0 findings (WP-2391, WP-1520).
func TestEndAuditPromotesConfirmedPanelLeadsWhenNoSynthesizerAvailable(t *testing.T) {
	t.Run("handed-over round audit promotes confirmed leads on terminal failure", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "FallbackPromote", "kanban")
		issue := fx.issue(fx.admin, IssueInput{Project: proj.Key, Title: "PR #492", Agent: "claude"})
		// Round already moved on (audit_note non-empty, state='done' — sibling finished first).
		roundID := fx.exec(`INSERT INTO work_log(issue_id, project_id, kind, state, prompt, audit_note, created_at, updated_at)
			VALUES (?, ?, 'review', 'done', 'review', 'Slow audit: handed over', 1, 1)`, issue.ID, proj.ID)

		aid := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, fmt.Sprintf("review-round:%d", roundID), AuditReview, fx.admin.User.ID)

		// Attempt 1 stored confirmed panel leads before requeueing.
		later := fx.s.now().Add(time.Hour)
		fx.s.requeueAudit(fx.ctx, &CodeAudit{ID: aid, Status: AuditRunning, HelperRuns: []AuditHelperRun{
			{
				Check: "claims", State: "done", From: "aaaaaaa", To: "bbbbbbb",
				Leads: []PanelLead{{
					ID: "claims.1", Title: "Pool drops outside usage", Severity: "medium",
					Path: "internal/quota/pools.go", Line: 461, Problem: "outside usage ignored in pool accounting",
					Confirmed: true, ReadSeverity: "high", Evidence: "pools.go:461 verified",
				}},
			},
			{
				Check: "efficacy", State: "done", From: "aaaaaaa", To: "bbbbbbb",
				Leads: []PanelLead{{
					// Duplicate of claims.1 from another check.
					ID: "efficacy.1", Title: "Pool drops outside usage", Severity: "medium",
					Path: "internal/quota/pools.go", Line: 463, Problem: "outside usage ignored in pool accounting",
					Confirmed: true, ReadSeverity: "medium", Evidence: "pools.go:463 verified",
				}},
			},
		}}, 2, 1, &later)
		fx.exec(`UPDATE code_audits SET status = 'running' WHERE id = ?`, aid)

		a, err := fx.s.auditRow(fx.ctx, aid)
		if err != nil {
			t.Fatal(err)
		}
		// Attempt 2 fails fatally (like Audit #4478's branch-not-found / exhausted chain).
		fx.s.endAudit(fx.ctx, a, AuditFailed, `can't find "t3/3955162c" in the repository`, nil)

		got, err := fx.s.auditRow(fx.ctx, aid)
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.s.loadFindings(fx.ctx, got); err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditDone {
			t.Fatalf("status = %q, want %q (confirmed panel leads promoted)", got.Status, AuditDone)
		}
		if len(got.Findings) != 1 {
			t.Fatalf("findings = %d, want 1 deduplicated confirmed finding: %+v", len(got.Findings), got.Findings)
		}
		f := got.Findings[0]
		if f.Severity != "high" || f.Verdict != VerdictConfirmed {
			t.Errorf("finding = %+v, want high confirmed", f)
		}
		ids := leadIDs(f.Lead)
		if !slices.Contains(ids, "claims.1") || !slices.Contains(ids, "efficacy.1") {
			t.Errorf("leads = %q, want claims.1 and efficacy.1 merged", f.Lead)
		}
		var unanswered int
		_ = fx.s.db.R.QueryRowContext(fx.ctx, `SELECT count(*) FROM audit_helper_runs WHERE audit_id = ? AND answered = 0`, aid).Scan(&unanswered)
		if unanswered != 0 {
			t.Errorf("unanswered helper runs = %d, want 0", unanswered)
		}
	})

	t.Run("pending review round audit stays failed so planByReviewer hands off to ownWithPanel", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "PendingOwn", "kanban")
		issue := fx.issue(fx.admin, IssueInput{Project: proj.Key, Title: "Pending", Agent: "claude"})
		roundID := fx.exec(`INSERT INTO work_log(issue_id, project_id, kind, state, prompt, created_at, updated_at)
			VALUES (?, ?, 'review', 'pending', 'review', 1, 1)`, issue.ID, proj.ID)
		aid := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, ?, 1)`,
			proj.ID, fmt.Sprintf("review-round:%d:sonnet", roundID), AuditReview, fx.admin.User.ID)

		a, _ := fx.s.auditRow(fx.ctx, aid)
		a.HelperRuns = []AuditHelperRun{{
			Check: "goals", State: "done", From: "aaaaaaa", To: "bbbbbbb",
			Leads: []PanelLead{{ID: "goals.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
		}}
		fx.s.endAudit(fx.ctx, a, AuditFailed, "claude exited with status 1", nil)
		got, _ := fx.s.auditRow(fx.ctx, aid)
		if got.Status != AuditFailed {
			t.Fatalf("pending round :sonnet audit status = %q, want %q so planByReviewer runs ownWithPanel", got.Status, AuditFailed)
		}
	})
}

// TestPlanByReviewerDeliversPanelLeadsWhenReviewerRefused proves that when no
// Claude reviewer could be started (rv == nil), planByReviewer still passes
// confirmed Haiku panel leads to ownWithPanel instead of silently dropping them
// (WP-2391).
func TestPlanByReviewerDeliversPanelLeadsWhenReviewerRefused(t *testing.T) {
	a, _ := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Refused reviewer", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 9, "aaa")
	a.stopWith("Shipped as #9.")
	a.tick(61 * time.Second)
	st := a.step()
	round := a.round(st.reviewID.Int64)
	ra, err := a.s.roundAuditOf(a.ctx, round.id)
	if err != nil || ra.id == 0 {
		t.Fatalf("roundAuditOf = %+v, %v", ra, err)
	}
	// Primary audit confirmed a Haiku panel lead before failing.
	later := a.s.now().Add(time.Hour)
	a.s.requeueAudit(a.ctx, &CodeAudit{ID: ra.id, Status: AuditRunning, HelperRuns: []AuditHelperRun{{
		Check: "claims", State: "done", From: "aaaaaaa", To: "bbbbbbb",
		Leads: []PanelLead{{
			ID: "claims.1", Title: "Daily cap rests 1h", Severity: "high",
			Path: "internal/catalog/breaker.go", Line: 368, Problem: "rests 1h not 00:00 UTC",
			Confirmed: true, ReadSeverity: "high", Evidence: "breaker.go:368 verified",
		}},
	}}}, 0, 1, &later)

	own := reviewPlan{prompt: "Review the change."}
	plan, err := a.s.planByReviewer(a.ctx, st, round, nil, nil, own, "no Claude review could be started", ra.at, a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.prompt, "Daily cap rests 1h") {
		t.Fatalf("planByReviewer with rv==nil dropped confirmed Haiku panel leads: prompt=%q", plan.prompt)
	}
}

// TestPanelHandoffGuardsAndEdgeCases covers the adversarial edge cases:
//   - AuditLimited on a standalone/handed-over audit preserves confirmed leads with model="claude/haiku" and keeps the limit reason in summary;
//   - council family siblings are never promoted on failure and never handed off to claude/sonnet;
//   - spent claude/sonnet quota skips synthesizer handoff;
//   - stale-range panel runs do not trigger synthesizer fallback;
//   - distinct nearby defects on the same file are not collapsed by dedupPanelLeads;
//   - a refuted reviewer finding does not suppress promoting a confirmed panel lead.
func TestPanelHandoffGuardsAndEdgeCases(t *testing.T) {
	t.Run("AuditLimited preserves confirmed leads with recognized model and limit summary", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "Limited", "kanban")
		aid := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'pr', 'feat', 'running', 'pr-audit:99:1', '', ?, 1, 'aaaaaaa', 'bbbbbbb')`, proj.ID, fx.admin.User.ID)
		a, _ := fx.s.auditRow(fx.ctx, aid)
		a.HelperRuns = []AuditHelperRun{{
			Check: "quality", State: "partial", From: "aaaaaaa", To: "bbbbbbb",
			Leads: []PanelLead{{
				ID: "quality.1", Title: "Nil pointer dereference", Severity: "critical",
				Path: "internal/core/x.go", Line: 12, Problem: "x.go:12 dereferences nil ptr",
				Confirmed: true, ReadSeverity: "critical", Evidence: "x.go:12 verified",
			}},
		}}
		fx.s.endAudit(fx.ctx, a, AuditLimited, "Every model hit a usage limit (cursor out of usage).", nil)
		got, _ := fx.s.auditRow(fx.ctx, aid)
		_ = fx.s.loadFindings(fx.ctx, got)
		if got.Status != AuditDone || got.Model != "claude/haiku" {
			t.Fatalf("got status=%q model=%q, want done / claude/haiku", got.Status, got.Model)
		}
		if !strings.Contains(got.Summary, "limited") || !strings.Contains(got.Summary, "usage limit") {
			t.Errorf("summary lost usage-limit reason: %q", got.Summary)
		}
		if len(got.Findings) != 1 || got.Findings[0].Severity != "critical" || got.Findings[0].Verdict != VerdictConfirmed {
			t.Fatalf("findings = %+v, want 1 critical confirmed finding", got.Findings)
		}
	})

	t.Run("council family sibling is refused by both synthesizer fallback and failure promotion", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "Council", "kanban")
		aid := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, target_family, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', 'review-round:70:family:gemini', ?, 'gemini', ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, AuditReview, fx.admin.User.ID)
		a, _ := fx.s.auditRow(fx.ctx, aid)
		a.chain = []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}}
		a.Attempts = []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}}
		a.HelperRuns = []AuditHelperRun{{
			Check: "claims", State: "done", From: "aaaaaaa", To: "bbbbbbb",
			Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
		}}
		if fx.s.tryPanelSynthesizerFallback(fx.ctx, a, nil) {
			t.Fatal("council family sibling must never fall back to claude/sonnet")
		}
		fx.s.endAudit(fx.ctx, a, AuditFailed, "gateway failed", nil)
		got, _ := fx.s.auditRow(fx.ctx, aid)
		if got.Status != AuditFailed {
			t.Fatalf("council family sibling status = %q, want failed (never fabricate family vote)", got.Status)
		}
	})

	t.Run("spent claude quota, non-round key, or stale head SHA skips synthesizer fallback", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		ae.runner(ae.admin, "box2", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		// Non-round (PR/standalone) audit has no priorPanel path; must not run
		// synthesizer fallback and strand attempt-1 leads (Audit #4582.1).
		prAudit := &CodeAudit{
			ID: 11, projectID: ae.p.ID, forgeID: ae.f.ID, Repo: "me/app", ownerID: ae.admin.User.ID,
			requestKey: "pr-audit:99:1", ToSHA: "oldhead",
			chain:    []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			Attempts: []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
			HelperRuns: []AuditHelperRun{{
				Check: "claims", State: "done", From: "aaaaaaa", To: "oldhead",
				Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
			}},
		}
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, prAudit, nil) {
			t.Fatal("non-round audit must not trigger synthesizer fallback without priorPanel support")
		}
		a := &CodeAudit{
			ID: 10, projectID: ae.p.ID, forgeID: ae.f.ID, Repo: "me/app", ownerID: ae.admin.User.ID,
			requestKey: "review-round:88", ToSHA: "newhead",
			chain:    []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			Attempts: []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
			HelperRuns: []AuditHelperRun{{
				Check: "claims", State: "done", From: "aaaaaaa", To: "oldhead",
				Leads: []PanelLead{{ID: "claims.1", Title: "Old", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
			}},
		}
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("stale-head panel runs must not trigger synthesizer fallback")
		}
		// Positive control: the same audit on the matching head hands off, so
		// the refusals above come from the guards under test and not from an
		// unrelated early return (runner, forge, sibling).
		match := *a
		match.ToSHA = "oldhead"
		match.chain = []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}}
		match.Attempts = []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}}
		match.Models = nil
		if !ae.s.tryPanelSynthesizerFallback(ae.ctx, &match, nil) {
			t.Fatal("matching-head round audit with confirmed leads must hand off to claude/sonnet")
		}
		// And the PR-audit key on the same matching head still refuses.
		prAudit.ToSHA = "oldhead"
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, prAudit, nil) {
			t.Fatal("non-round audit must stay refused on a matching head")
		}
		a.ToSHA = "oldhead"
		ae.s.auditSpent.note(ae.s.now(), ae.admin.User.ID, "claude", "sonnet")
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("spent claude/sonnet quota must skip synthesizer fallback")
		}
	})

	t.Run("pending round with non-empty audit_note and running :sonnet reviewer retains panel ownership", func(t *testing.T) {
		// Audit #4582.3: when primary fails while the round is still pending
		// with audit_note set and :sonnet is still running, endAudit must leave
		// the helper runs unanswered so promoteRoundPanelLeads or ownWithPanel
		// delivers them to the round rather than flipping answered=1 on primary.
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "PendingHandover", "kanban")
		issue := fx.issue(fx.admin, IssueInput{Project: proj.Key, Title: "Handover", Agent: "claude"})
		roundID := fx.exec(`INSERT INTO work_log(issue_id, project_id, kind, state, prompt, audit_note, created_at, updated_at)
			VALUES (?, ?, 'review', 'pending', 'review', 'Slow audit: started reviewer', 1, 1)`, issue.ID, proj.ID)
		primID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, fmt.Sprintf("review-round:%d", roundID), AuditReview, fx.admin.User.ID)
		fx.exec(`UPDATE work_log SET audit_id = ? WHERE id = ?`, primID, roundID)
		// :sonnet reviewer is still running!
		fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, ?, 2)`,
			proj.ID, fmt.Sprintf("review-round:%d:sonnet", roundID), AuditReview, fx.admin.User.ID)

		prim, _ := fx.s.auditRow(fx.ctx, primID)
		prim.HelperRuns = []AuditHelperRun{{
			Check: "claims", State: "done", From: "aaaaaaa", To: "bbbbbbb",
			Leads: []PanelLead{{ID: "claims.1", Title: "Real bug", Severity: "high", Path: "a.go", Line: 5, Problem: "p", Confirmed: true}},
		}}
		fx.s.endAudit(fx.ctx, prim, AuditFailed, "gateway failed", nil)
		got, _ := fx.s.auditRow(fx.ctx, primID)
		if got.Status != AuditFailed {
			t.Fatalf("primary status = %q, want failed while :sonnet is still running on pending round", got.Status)
		}
		if n, _ := fx.s.panelConfirmed(fx.ctx, roundID); n != 1 {
			t.Fatalf("panelConfirmed = %d, want 1 unanswered confirmed lead still available to the pending round", n)
		}
	})

	t.Run("dedupPanelLeads keeps distinct nearby defects separate and refuted finding does not suppress promotion", func(t *testing.T) {
		runs := []AuditHelperRun{
			{
				Check: "quality", State: "done",
				Leads: []PanelLead{{
					ID: "quality.1", Title: "Unchecked error on config parse", Severity: "high",
					Path: "internal/core/config.go", Line: 100, Problem: "config.go:100 drops json.Unmarshal error silently",
					Confirmed: true, ReadSeverity: "high",
				}},
			},
			{
				Check: "tests", State: "done",
				Leads: []PanelLead{{
					ID: "tests.1", Title: "Missing race test for reload mutex", Severity: "medium",
					Path: "internal/core/config.go", Line: 112, Problem: "config.go:112 concurrent Reload lacks mutex race test",
					Confirmed: true, ReadSeverity: "medium",
				}},
			},
		}
		items := dedupPanelLeads(runs)
		if len(items) != 2 {
			t.Fatalf("distinct nearby defects were collapsed: got %d (%+v), want 2", len(items), items)
		}
		// Refuted finding at the exact same location must NOT match/suppress promotion.
		if panelProblemMatchesFinding(items[0], items[0].title, items[0].path, items[0].line, items[0].problem, VerdictRefuted, "") {
			t.Fatal("refuted reviewer finding must not suppress confirmed panel lead promotion")
		}
	})
}

func TestPanelFailurePromotionRefusesBarAboveSonnet(t *testing.T) {
	fx := newHelperFixture(t)
	proj := fx.project(fx.admin, "OpusBar", "kanban")
	aid := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, weakest, owner_id, created_at, from_sha, to_sha)
		VALUES (?, 0, 'me/app', 'pr', 'feat', 'running', 'pr-audit:98:1', '', 'claude-opus-5-5', ?, 1, 'aaaaaaa', 'bbbbbbb')`, proj.ID, fx.admin.User.ID)
	a, _ := fx.s.auditRow(fx.ctx, aid)
	a.HelperRuns = []AuditHelperRun{{
		Check: "claims", State: "done", From: "aaaaaaa", To: "bbbbbbb",
		Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
	}}
	fx.s.endAudit(fx.ctx, a, AuditLimited, "usage limit", nil)
	got, _ := fx.s.auditRow(fx.ctx, aid)
	_ = fx.s.loadFindings(fx.ctx, got)
	if got.Status != AuditLimited || len(got.Findings) != 0 {
		t.Fatalf("opus-bar audit ended status=%q findings=%d, want limited with no Haiku findings", got.Status, len(got.Findings))
	}
}

func TestPanelProblemMatchesFindingLeadIDNeedsSamePath(t *testing.T) {
	p := panelProblem{leadIDs: []string{"claims.1"}, title: "Alpha", path: "internal/provider/sandbase.go", normPath: "internal/provider/sandbase.go", line: 10, problem: "alpha problem text", gist: strings.Fields("alpha problem")}
	if panelProblemMatchesFinding(p, "Beta", "internal/catalog/breaker.go", 300, "unrelated beta defect", "", "claims.1") {
		t.Error("same per-run lead ID on a different file must not suppress a distinct lead")
	}
	if !panelProblemMatchesFinding(p, "Beta", "internal/provider/sandbase.go", 300, "unrelated beta defect", "", "claims.1") {
		t.Error("same lead ID on the same file must match")
	}
}

func TestDedupPanelLeadsMergeRulesAndOrdering(t *testing.T) {
	lead := func(id, title, sev, path string, line int, problem string) PanelLead {
		return PanelLead{ID: id, Title: title, Severity: sev, Path: path, Line: line, Problem: problem, Confirmed: true, ReadSeverity: sev}
	}
	t.Run("path-less leads merge only on the same title", func(t *testing.T) {
		items := dedupPanelLeads([]AuditHelperRun{
			{Check: "claims", State: "done", Leads: []PanelLead{lead("claims.1", "Spec gap", "low", "", 0, "no path one")}},
			{Check: "complete", State: "done", Leads: []PanelLead{lead("complete.1", "spec gap", "medium", "", 0, "no path two")}},
			{Check: "design", State: "done", Leads: []PanelLead{lead("design.1", "Other gap", "low", "", 0, "no path three")}},
		})
		if len(items) != 2 {
			t.Fatalf("got %d items (%+v), want 2", len(items), items)
		}
		var merged *panelProblem
		for i := range items {
			if len(items[i].checks) == 2 {
				merged = &items[i]
			}
		}
		if merged == nil || len(merged.leadIDs) != 2 || merged.sev != "medium" {
			t.Fatalf("merged = %+v, want both lead IDs and the worse severity", merged)
		}
	})
	t.Run("close lines with similar problem text merge and worst severity sorts first", func(t *testing.T) {
		items := dedupPanelLeads([]AuditHelperRun{
			{Check: "quality", State: "done", Leads: []PanelLead{
				lead("quality.1", "Minor nit", "low", "z.go", 400, "unrelated cosmetic nit here"),
				lead("quality.2", "Cap rests wrongly", "critical", "a.go", 50, "the daily cap rests one hour instead of until midnight UTC"),
			}},
			{Check: "claims", State: "done", Leads: []PanelLead{
				lead("claims.1", "Breaker rest period", "high", "a.go", 53, "daily cap rests one hour instead of until midnight UTC reset"),
			}},
		})
		if len(items) != 2 {
			t.Fatalf("got %d items (%+v), want the near-duplicate pair merged", len(items), items)
		}
		if items[0].sev != "critical" || len(items[0].leadIDs) != 2 || items[1].sev != "low" {
			t.Fatalf("order/merge wrong: %+v", items)
		}
	})
}

func TestPanelRunHasConfirmedNegativeCases(t *testing.T) {
	unconfirmed := []PanelLead{{ID: "claims.1", Title: "Maybe", Severity: "low", Path: "a.go", Line: 1, Problem: "p"}}
	confirmed := []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}}
	for name, tc := range map[string]struct {
		run  AuditHelperRun
		want bool
	}{
		"done with only unconfirmed leads": {AuditHelperRun{Check: "claims", State: "done", Leads: unconfirmed}, false},
		"failed run with confirmed leads":  {AuditHelperRun{Check: "claims", State: "failed", Leads: confirmed}, false},
		"verify stage is never a panel":    {AuditHelperRun{Check: helperVerify, State: "done", Leads: confirmed}, false},
		"partial run with confirmed lead":  {AuditHelperRun{Check: "claims", State: "partial", Leads: confirmed}, true},
		"done run with confirmed lead":     {AuditHelperRun{Check: "claims", State: "done", Leads: confirmed}, true},
	} {
		if got := panelRunHasConfirmed(tc.run); got != tc.want {
			t.Errorf("%s: panelRunHasConfirmed = %v, want %v", name, got, tc.want)
		}
	}
}

func TestPanelSynthesizerFallbackGuardsRefuseWithConfirmedLeads(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	ae.runner(ae.admin, "box2", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	mk := func() *CodeAudit {
		return &CodeAudit{
			ID: 12, projectID: ae.p.ID, forgeID: ae.f.ID, Repo: "me/app", ownerID: ae.admin.User.ID,
			requestKey: "review-round:77", ToSHA: "oldhead",
			chain:    []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			Attempts: []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
			HelperRuns: []AuditHelperRun{{
				Check: "claims", State: "done", From: "aaaaaaa", To: "oldhead",
				Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
			}},
		}
	}
	if !ae.s.tryPanelSynthesizerFallback(ae.ctx, mk(), nil) {
		t.Fatal("control: baseline audit must hand off")
	}
	t.Run("claude/sonnet already in the chain", func(t *testing.T) {
		a := mk()
		a.chain = append(a.chain, claudeSonnetAuditModel)
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("must not append a second claude/sonnet")
		}
	})
	t.Run("chain already at the model cap", func(t *testing.T) {
		a := mk()
		for len(a.chain) < auditMaxModels {
			a.chain = append(a.chain, AgentModel{CLI: "codex", Model: fmt.Sprintf("m%d", len(a.chain))})
		}
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("must not grow a chain past auditMaxModels")
		}
	})
	t.Run("last attempt spent a claude model", func(t *testing.T) {
		a := mk()
		a.Attempts = []AuditAttempt{{Model: "claude/haiku", Outcome: "spent", Error: "usage limit"}}
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("a spent Claude quota must not be retried as the synthesizer")
		}
	})
	t.Run("bar above sonnet", func(t *testing.T) {
		a := mk()
		a.Weakest = "claude-opus-5-5"
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("sonnet must not synthesize for a bar demanding a stronger model")
		}
	})
}

// TestPlanByReviewerLowQuotaDeliversConfirmedPanelLeads proves a low Claude
// quota does not close the round clean over confirmed Haiku panel leads that
// were already paid for: they reach the session's own review prompt (WP-2391).
func TestPlanByReviewerLowQuotaDeliversConfirmedPanelLeads(t *testing.T) {
	a, _ := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Low quota with leads", Agent: "claude", Priority: "high"})
	a.finish(first.Key)
	a.grokPR(first.ID, 9, "aaa")
	fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 87.0, fiveReset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}
	a.stopWith("Shipped as #9.")
	a.tick(61 * time.Second)
	st := a.step()
	round := a.round(st.reviewID.Int64)
	ra, err := a.s.roundAuditOf(a.ctx, round.id)
	if err != nil || ra.id == 0 {
		t.Fatalf("roundAuditOf = %+v, %v", ra, err)
	}
	later := a.s.now().Add(time.Hour)
	a.s.requeueAudit(a.ctx, &CodeAudit{ID: ra.id, Status: AuditRunning, HelperRuns: []AuditHelperRun{{
		Check: "claims", State: "done", From: "aaaaaaa", To: "bbbbbbb",
		Leads: []PanelLead{{
			ID: "claims.1", Title: "Daily cap rests 1h", Severity: "high",
			Path: "internal/catalog/breaker.go", Line: 368, Problem: "rests 1h not 00:00 UTC",
			Confirmed: true, ReadSeverity: "high", Evidence: "breaker.go:368 verified",
		}},
	}}}, 0, 1, &later)

	plan, err := a.s.planByReviewer(a.ctx, st, round, nil, nil, reviewPlan{prompt: "Review the change."}, "no Claude review could be started", ra.at, a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.prompt, "Daily cap rests 1h") {
		t.Fatalf("low-quota round dropped confirmed panel leads: prompt=%q", plan.prompt)
	}
}

// TestPanelPromotionCarriesCutJoinedLeads proves a stored unanswered run whose
// only confirmed problem sits in Cut as joined to a reviewer finding (an
// answer not kept) reaches a finding through every promotion path, rather
// than being counted, marked answered and lost (WP-2391, 4581.19).
func TestPanelPromotionCarriesCutJoinedLeads(t *testing.T) {
	joinedCut := `[{"id":"claims.1","title":"Joined lead lost","severity":"high","path":"internal/quota/pools.go","line":12,"problem":"pools.go:12 drops outside usage","evidence":"pools.go:12 verified","why":"confirmed, the same defect as the reviewer's finding R1"}]`
	storeJoined := func(fx *helperFixture, auditID int64) int64 {
		return fx.exec(`INSERT INTO audit_helper_runs(audit_id, check_name, state, error, leads, cut, dropped, cost_usd, ms, answered, from_sha, to_sha, created_at)
			VALUES (?, 'claims', 'done', '', '[]', ?, 1, 0, 1, 0, 'aaaaaaa', 'bbbbbbb', 1)`, auditID, joinedCut)
	}
	answeredOf := func(fx *helperFixture, row int64) (ans bool) {
		_ = fx.s.db.R.QueryRowContext(fx.ctx, `SELECT answered FROM audit_helper_runs WHERE id = ?`, row).Scan(&ans)
		return ans
	}

	t.Run("promoteRoundPanelLeads promotes before marking answered", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "JoinedRound", "kanban")
		issue := fx.issue(fx.admin, IssueInput{Project: proj.Key, Title: "Fix", Agent: "claude"})
		roundID := fx.exec(`INSERT INTO work_log(issue_id, project_id, kind, state, prompt, created_at, updated_at) VALUES (?, ?, 'review', 'pending', 'review', 1, 1)`, issue.ID, proj.ID)
		primID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'failed', ?, ?, ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, fmt.Sprintf("review-round:%d", roundID), AuditReview, fx.admin.User.ID)
		sibID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at, from_sha, to_sha, summary)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'done', 'claude/sonnet', ?, ?, ?, 2, 'aaaaaaa', 'bbbbbbb', 'No findings.')`,
			proj.ID, fmt.Sprintf("review-round:%d:sonnet", roundID), AuditReview, fx.admin.User.ID)
		row := storeJoined(fx, primID)

		rr := &roundRow{id: roundID, issueID: issue.ID, projectID: proj.ID}
		if !fx.s.panelHasDeliverableLeads(fx.ctx, rr) {
			t.Fatal("panelHasDeliverableLeads = false, want the cut-joined lead counted")
		}
		sib, _ := fx.s.auditRow(fx.ctx, sibID)
		if err := fx.s.promoteRoundPanelLeads(fx.ctx, rr, sib); err != nil {
			t.Fatal(err)
		}
		if err := fx.s.loadFindings(fx.ctx, sib); err != nil {
			t.Fatal(err)
		}
		if len(sib.Findings) != 1 || sib.Findings[0].Title != "Joined lead lost" || sib.Findings[0].Lead != "claims.1" {
			t.Fatalf("findings = %+v, want the cut-joined lead promoted", sib.Findings)
		}
		if !answeredOf(fx, row) {
			t.Error("row not marked answered after its lead was promoted")
		}
	})

	t.Run("failure promotion carries stored cut-joined leads", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "JoinedFail", "kanban")
		aid := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, AuditReview, fx.admin.User.ID)
		row := storeJoined(fx, aid)
		a, err := fx.s.auditRow(fx.ctx, aid)
		if err != nil {
			t.Fatal(err)
		}
		fx.s.endAudit(fx.ctx, a, AuditFailed, "claude exited with status 1", nil)
		got, _ := fx.s.auditRow(fx.ctx, aid)
		if err := fx.s.loadFindings(fx.ctx, got); err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditDone || len(got.Findings) != 1 || got.Findings[0].Title != "Joined lead lost" {
			t.Fatalf("status=%s findings=%+v, want done with the cut-joined lead", got.Status, got.Findings)
		}
		if !answeredOf(fx, row) {
			t.Error("row not marked answered after its lead was promoted")
		}
	})

	t.Run("a loaded audit's runs mark their stored rows and skip answered ones", func(t *testing.T) {
		fx := newHelperFixture(t)
		proj := fx.project(fx.admin, "Loaded", "kanban")
		aid := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, purpose, owner_id, created_at, from_sha, to_sha)
			VALUES (?, 0, 'me/app', 'branch', 'feat', 'running', ?, ?, 1, 'aaaaaaa', 'bbbbbbb')`,
			proj.ID, AuditReview, fx.admin.User.ID)
		row := storeJoined(fx, aid)
		answered := fx.exec(`INSERT INTO audit_helper_runs(audit_id, check_name, state, error, leads, cut, dropped, cost_usd, ms, answered, from_sha, to_sha, created_at)
			VALUES (?, 'goals', 'done', '', ?, '[]', 0, 0, 1, 1, 'aaaaaaa', 'bbbbbbb', 1)`, aid,
			`[{"id":"goals.1","title":"Already answered","severity":"high","path":"a.go","line":1,"problem":"p","confirmed":true}]`)
		a, err := fx.s.auditRow(fx.ctx, aid)
		if err != nil {
			t.Fatal(err)
		}
		if a.HelperRuns, err = fx.s.helperRuns(fx.ctx, aid); err != nil {
			t.Fatal(err)
		}
		runs, rows := fx.s.collectAuditUnansweredPanelRunsQ(fx.ctx, fx.s.db.R, a)
		if len(runs) != 1 || runs[0].Check != "claims" {
			t.Fatalf("runs = %+v, want only the unanswered claims run (answered row %d skipped)", runs, answered)
		}
		if !slices.Equal(rows, []int64{row}) {
			t.Fatalf("rows to mark = %v, want [%d]", rows, row)
		}
	})
}
