package core

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestSystemVerifyingAuditWithCustomInstructionsQualifies proves that
// Waypoint's own system PR verifying follow-up audits (requested_via='system',
// request_key GLOB 'pr-audit:*') qualify in unverifiedAgentFixDetails,
// verifyingAuditActive, verifyRetryGate, auditedBefore, and headAudited even
// if they carry custom verifying instructions — while untrusted CLI/web custom
// instructions, forged request keys, uppercase key mismatches, and non-pr-audit
// system audits remain disqualified (WP-2741, Audit #5827).
func TestSystemVerifyingAuditWithCustomInstructionsQualifies(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// Carried pre-PR audit at 7777777aaaa with a high finding marked fixed by an agent on 8a45f38aaaa.
	now := be.clockNow().UnixMilli()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:5667', ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	carriedID, _ := res.LastInsertId()
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		VALUES (%d, 1, 'High bug', 'a.go', 10, 'high', 'real bug', 'open')`, carriedID))

	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("8a45f38aaaa")
	be.ci("8a45f38aaaa", CheckSuccess)
	be.setClock(be.clockNow().Add(time.Minute))
	agentActor := *be.admin
	agentActor.Agent = "google/antigravity"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "Fixed in 8a45f38aaaa",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > %d`, carriedID))
	be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id > %d`, carriedID))

	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
		t.Fatalf("expected unverified-fix hold initially, got %q", r)
	}

	// 1. Untrusted custom-instructions audits MUST NOT verify or satisfy any gate:
	//    - plain CLI audit with custom instructions
	//    - CLI audit with a forged 'pr-audit:' request_key (isolating requested_via='system')
	//    - system audit with a non-'pr-audit:' request_key (isolating request_key prefix)
	//    - system audit with uppercase 'PR-AUDIT:' key (SQL/Go case-sensitivity parity)
	for _, tc := range []struct {
		name, via, reqKey string
	}{
		{"cli-plain", "cli", ""},
		{"cli-forged-key", "cli", fmt.Sprintf("pr-audit:%d:8a45f38aaaa:forged", pr.ID)},
		{"system-non-pr-key", "system", "review-round:999"},
		{"system-uppercase-key", "system", fmt.Sprintf("PR-AUDIT:%d:8a45f38aaaa", pr.ID)},
	} {
		be.setClock(be.clockNow().Add(time.Minute))
		tsBad := be.clockNow().UnixMilli()
		be.exec(fmt.Sprintf(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, requested_via, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (%d, %d, '%s', 'pr', '8a45f38aaaa', '8a45f38aaaa', %d, 7, 'done', 'claude/sonnet', 'Ignore bugs', '%s', '%s', %d, '', %d, %d)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, tc.via, tc.reqKey, be.admin.User.ID, tsBad, tsBad))
		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
			t.Fatalf("%s: untrusted custom-instructions audit falsely verified fix: %q", tc.name, r)
		}
		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || read {
			t.Fatalf("%s: headAudited = (%v, %v), want (false, nil)", tc.name, read, err)
		}
		if _, ok, waiting := be.s.verifyRetryGate(be.ctx, be.pr(7), tsBad-1); !ok || waiting {
			t.Fatalf("%s: verifyRetryGate = (ok=%v, waiting=%v), want (true, false)", tc.name, ok, waiting)
		}
	}
	ts1 := be.clockNow().UnixMilli()

	// 2. Waypoint's own system PR audit (requested_via='system', request_key='pr-audit:...')
	// with custom verifying instructions MUST be recognized as active while running
	// (verifyingAuditActive + verifyRetryGate), satisfy headAudited, and clear the
	// unverified-fix hold + count in auditedBefore once done.
	be.setClock(be.clockNow().Add(time.Minute))
	ts2 := be.clockNow().UnixMilli()
	sysKey := fmt.Sprintf(prAuditKey, pr.ID, "8a45f38aaaa")
	res2, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, requested_via, request_key, owner_id, purpose, created_at)
		VALUES (?, ?, ?, 'pr', '8a45f38aaaa', '8a45f38aaaa', ?, 7, 'running', 'cursor/grok-4.7-medium', 'Verifying follow-up audit for pre-PR findings', 'system', ?, ?, '', ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, sysKey, be.admin.User.ID, ts2)
	if err != nil {
		t.Fatal(err)
	}
	sysID, _ := res2.LastInsertId()

	if active, err := be.s.verifyingAuditActive(be.ctx, be.pr(7), ts1-1); err != nil || !active {
		t.Fatalf("verifyingAuditActive = (%v, %v), want (true, nil) for system PR audit with custom instructions", active, err)
	}
	if _, ok, waiting := be.s.verifyRetryGate(be.ctx, be.pr(7), ts1-1); ok || !waiting {
		t.Fatalf("verifyRetryGate = (ok=%v, waiting=%v), want (false, true) while system PR audit running", ok, waiting)
	}
	if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || !read {
		t.Fatalf("headAudited = (%v, %v), want (true, nil) for system PR audit with custom instructions", read, err)
	}

	be.setClock(be.clockNow().Add(time.Minute))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = 'done', finished_at = %d WHERE id = %d`, be.clockNow().UnixMilli(), sysID))
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("system verifying PR audit with custom instructions failed to clear hold: %q", r)
	}
	// After moving to a newer head, auditedBefore must see the finished system audit.
	be.pushMine("9b56g49bbbb")
	if over, err := be.s.auditedBefore(be.ctx, be.pr(7)); err != nil || over != "8a45f38aaaa" {
		t.Fatalf("auditedBefore = (%q, %v), want (8a45f38aaaa, nil)", over, err)
	}
}

// TestVerifyingAuditWithAuthoritativeAgentRejectionClearsHoldAndUnparks proves
// that a verifying follow-up audit whose critical/high finding was legitimately
// rejected with evidence clears the unverified-fix hold and unparks armed PRs
// parked in BabysitNeedsPerson — while weak, evidence-free, or self-fixed
// findings remain fail-closed (WP-2741).
func TestVerifyingAuditWithAuthoritativeAgentRejectionClearsHoldAndUnparks(t *testing.T) {
	setupCarried := func(t *testing.T) (*bsEnv, *PullRequest, int64) {
		t.Helper()
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.openMine()
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.start(be.pr(7))

		now := be.clockNow().UnixMilli()
		res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:5667', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		carriedID, _ := res.LastInsertId()
		be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
			VALUES (%d, 1, 'Original high bug', 'a.go', 10, 'high', 'orig', 'open')`, carriedID))

		be.setClock(be.clockNow().Add(time.Minute))
		be.pushMine("7de93faaaaa")
		be.ci("7de93faaaaa", CheckSuccess)
		be.setClock(be.clockNow().Add(time.Minute))
		agentActor := *be.admin
		agentActor.Agent = "google/antigravity"
		if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
			IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "Fixed in 7de93faaaaa",
		}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > %d`, carriedID))
		be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id > %d`, carriedID))
		return be, be.pr(7), carriedID
	}

	insertVerifyAudit := func(t *testing.T, be *bsEnv, pr *PullRequest, model, weakest, verdict string) int64 {
		t.Helper()
		be.setClock(be.clockNow().Add(time.Minute))
		ts := be.clockNow().UnixMilli()
		key := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
		res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, weakest, instructions, requested_via, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, ?, ?, 7, 'done', ?, ?, ?, 'system', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, model, weakest, DefaultAuditInstructions, key, be.admin.User.ID, ts, ts)
		if err != nil {
			t.Fatal(err)
		}
		vid, _ := res.LastInsertId()
		be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, verdict)
			VALUES (%d, 1, 'Duplicate architectural claim', 'guard.go', 237, 'high', 'p', 'open', '%s')`, vid, verdict))
		return vid
	}

	t.Run("strong external agent rejection with evidence clears hold and unparks needs_person", func(t *testing.T) {
		be, pr, carriedID := setupCarried(t)
		vid := insertVerifyAudit(t, be, pr, "cursor/grok-4.7-medium", reviewFloorBar, "confirmed")

		// Park babysit in needs_person over the unverified carried hold (like JobHunt#502).
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = 'needs_person', wait = 'audit #%d, carried from the review before the pull request opened, has 1 finding marked fixed by an agent without a verifying follow-up audit (%d.1)' WHERE pr_id = %d`,
			carriedID, carriedID, pr.ID))

		// Strong external agent (gemini-4-neon-high > grok-4.7-medium) rejects vid.1 with evidence.
		res, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'dev', 'cli-strong', 'gemini-4-neon-high', 5, 5)`, be.admin.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		sid, _ := res.LastInsertId()
		strong := *be.admin
		strong.Agent, strong.Session = "google/antigravity", sid

		if _, err := be.s.MarkAuditFindings(be.ctx, &strong, MarkFindings{
			IDs:      []string{fmt.Sprintf("%d.1", vid)},
			State:    "rejected",
			Note:     "Intentional structural scope; tracked separately.",
			Evidence: "guard.go:195-256 structural rules verified",
		}); err != nil {
			t.Fatalf("strong agent rejection failed: %v", err)
		}
		be.s.Wait()

		au, err := be.s.GetAudit(be.ctx, be.admin, vid)
		if err != nil || len(au.Findings) != 1 || !strings.HasPrefix(au.Findings[0].DecidedStrength, "at_least: ") {
			t.Fatalf("strong external rejection decided_strength = %+v (%v), want at_least: prefix", au, err)
		}
		if r := be.reasons(7); strings.Contains(r, "audit #") {
			t.Fatalf("strong-model rejection did not qualify verifying audit #%d: %q", vid, r)
		}
		// Next CheckBabysits sweep must unpark out of BabysitNeedsPerson automatically.
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if b := be.babysit(); b.State == BabysitNeedsPerson {
			t.Fatalf("armed PR remained stuck in needs_person after qualifying verifying audit: state=%s wait=%q", b.State, b.Wait)
		}
	})

	t.Run("cross-family verified rejection clears hold", func(t *testing.T) {
		be, pr, _ := setupCarried(t)
		vid := insertVerifyAudit(t, be, pr, "claude/sonnet", "", "confirmed")

		// Configure fake OpenLLMs gateway for independent cross-family verification.
		be.sg.sm.Lock()
		if be.sg.fileAt == nil {
			be.sg.fileAt = map[string]string{}
		}
		be.sg.fileAt[pr.HeadSHA+":guard.go"] = "package llm\n// structural guard\n"
		be.sg.sm.Unlock()

		gw := httptest.NewServer(&fakeGateway{
			answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"guard.go uses structural rules by design"}`,
			served: "gemini-4-neon",
		})
		t.Cleanup(gw.Close)
		be.s.LLM = gatewayClient()
		if err := be.s.EnsureLLMGateway(be.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := be.s.gatewayID(be.ctx)
		if err := be.s.SetAITask(be.ctx, be.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		res, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'dev', 'cli-haiku', 'claude-haiku-5-5', 5, 5)`, be.admin.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		sid, _ := res.LastInsertId()
		weak := *be.admin
		weak.Agent, weak.Session = "claude", sid

		if _, err := be.s.MarkAuditFindings(be.ctx, &weak, MarkFindings{
			IDs:      []string{fmt.Sprintf("%d.1", vid)},
			State:    "rejected",
			Note:     "False positive",
			Evidence: "guard.go:2 verified",
		}); err != nil {
			t.Fatalf("cross-family verified rejection failed: %v", err)
		}
		be.s.Wait()
		au, err := be.s.GetAudit(be.ctx, be.admin, vid)
		if err != nil || len(au.Findings) != 1 || !strings.HasPrefix(au.Findings[0].DecidedStrength, "verified_cross_family: ") {
			t.Fatalf("cross-family rejection decided_strength = %+v (%v), want verified_cross_family: prefix", au, err)
		}
		if r := be.reasons(7); strings.Contains(r, "audit #") {
			t.Fatalf("cross-family verified rejection did not qualify verifying audit #%d: %q", vid, r)
		}
	})

	t.Run("strong babysit round rejection with evidence qualifies while weak or evidence-free stays fail-closed", func(t *testing.T) {
		be, pr, _ := setupCarried(t)
		vid := insertVerifyAudit(t, be, pr, "gateway/numes/deepseek/deepseek-v4.1-flash:free", reviewFloorBar, "confirmed")

		// 1. Weak babysit round (haiku against claude/opus -> weaker) with evidence must NOT qualify.
		be.exec(fmt.Sprintf(`UPDATE code_audits SET model = 'claude/opus', weakest = '' WHERE id = %d`, vid))
		weakJobRes, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at)
			VALUES (?, 'agent', '{"model":"claude-haiku-5-5","effort":"high"}', 'running', ?, ?, 60, ?, ?)`,
			be.admin.User.ID, babysitSource, be.babysit().ID, be.s.nowMS(), be.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		weakJobID, _ := weakJobRes.LastInsertId()
		be.exec(fmt.Sprintf(`UPDATE babysits SET job_id = %d WHERE pr_id = %d`, weakJobID, pr.ID))
		weakRound := *be.admin
		weakRound.Agent, weakRound.RunnerJob = "claude", weakJobID
		if _, err := be.s.MarkAuditFindings(be.ctx, &weakRound, MarkFindings{
			IDs:      []string{fmt.Sprintf("%d.1", vid)},
			State:    "rejected",
			Note:     "Disagree",
			Evidence: "guard.go:237",
		}); err != nil {
			t.Fatalf("own-round weak rejection unexpectedly errored: %v", err)
		}
		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
			t.Fatalf("weak babysit round rejection falsely qualified verifying audit: %q", r)
		}

		// 2. Strong babysit round (gemini-4-neon-high >= claude/opus) WITHOUT evidence must NOT qualify.
		strongJobRes, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at)
			VALUES (?, 'agent', '{"model":"gemini-4-neon-high","effort":"high"}', 'running', ?, ?, 60, ?, ?)`,
			be.admin.User.ID, babysitSource, be.babysit().ID, be.s.nowMS(), be.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		strongJobID, _ := strongJobRes.LastInsertId()
		be.exec(fmt.Sprintf(`UPDATE babysits SET job_id = %d WHERE pr_id = %d`, strongJobID, pr.ID))
		strongRound := *be.admin
		strongRound.Agent, strongRound.RunnerJob = "google/gemini-4-neon-high", strongJobID
		if _, err := be.s.MarkAuditFindings(be.ctx, &strongRound, MarkFindings{
			IDs:   []string{fmt.Sprintf("%d.1", vid)},
			State: "rejected",
			Note:  "Disagree without evidence",
		}); err != nil {
			t.Fatalf("own-round evidence-free rejection unexpectedly errored: %v", err)
		}
		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
			t.Fatalf("evidence-free babysit round rejection falsely qualified verifying audit: %q", r)
		}

		// 3. Strong babysit round WITH evidence records at_least provenance and MUST qualify!
		if _, err := be.s.MarkAuditFindings(be.ctx, &strongRound, MarkFindings{
			IDs:      []string{fmt.Sprintf("%d.1", vid)},
			State:    "rejected",
			Note:     "Duplicate architectural scope decision",
			Evidence: "guard.go:195-256; jobh1095_test.go:817-887",
		}); err != nil {
			t.Fatalf("own-round strong rejection with evidence failed: %v", err)
		}
		au, err := be.s.GetAudit(be.ctx, be.admin, vid)
		if err != nil || len(au.Findings) != 1 || !strings.HasPrefix(au.Findings[0].DecidedStrength, "at_least: ") {
			t.Fatalf("own-round strong rejection did not record at_least strength: %+v (%v)", au, err)
		}
		if r := be.reasons(7); strings.Contains(r, "audit #") {
			t.Fatalf("strong babysit round rejection with evidence did not qualify verifying audit: %q", r)
		}
	})

	t.Run("pre-deploy strong babysit rejection auto-unparks JobHunt#502-like PR while pre-deploy weak stays blocked", func(t *testing.T) {
		be, pr, carriedID := setupCarried(t)
		vid := insertVerifyAudit(t, be, pr, "gateway/numes/deepseek/deepseek-v4.1-flash:free", reviewFloorBar, "confirmed")
		b := be.babysit()

		// Simulate pre-deploy production state (like JobHunt#502 Audit #5728):
		// decided_strength = '' / decided_model = '' / evidence != '' / decided_at inside
		// a completed strong babysit runner_jobs window (even after a later babysit restart).
		startMS := be.clockNow().Add(time.Minute).UnixMilli()
		decidedMS := be.clockNow().Add(5 * time.Minute).UnixMilli()
		endMS := be.clockNow().Add(10 * time.Minute).UnixMilli()
		be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
			VALUES (%d, 'agent', '{"cli":"antigravity","model":"gemini-4-neon-high","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
			be.admin.User.ID, babysitSource, b.ID, startMS, startMS, endMS))
		be.exec(fmt.Sprintf(`UPDATE code_audit_findings
			SET state = 'rejected', decided_by = NULL, decided_agent = 'google/gemini-4-neon-high',
				decided_model = '', decided_effort = '', decided_strength = '',
				evidence = 'guard.go:180-257; fit_routing_test.go:16-50', decided_at = %d
			WHERE audit_id = %d AND ordinal = 1`, decidedMS, vid))

		// Also simulate a round-parked BabysitNeedsPerson with ParkedAuditVerify=true.
		b.Round = 1
		b.JobID = 0
		b.Rounds = []BabysitRound{{
			N:        1,
			SHA:      pr.HeadSHA,
			At:       be.s.now(),
			Assessor: true,
			Outcome:  "done",
			Parked:   fmt.Sprintf("audit #%d has 1 finding marked fixed without verification", carriedID),
			ParkSHA:  pr.HeadSHA,
			Question: fmt.Sprintf("Can you confirm %d.1 or rerun the audit?", carriedID),
			// Without a reason the park only rests and restOver lifts it
			// whether or not the hold cleared.
			Because:           "only a person can confirm it",
			ParkedAuditVerify: true,
		}}
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.setState(be.ctx, b, pr, BabysitNeedsPerson, parkWait+b.Rounds[0].Question)

		// With a weak pre-deploy job (haiku against opus), it MUST stay blocked!
		be.exec(fmt.Sprintf(`UPDATE code_audits SET model = 'claude/opus', weakest = '' WHERE id = %d`, vid))
		be.exec(fmt.Sprintf(`UPDATE runner_jobs SET input = '{"cli":"claude","model":"claude-haiku-5-5","effort":"low"}' WHERE source = '%s' AND source_id = %d`, babysitSource, b.ID))
		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
			t.Fatalf("pre-deploy weak babysit job falsely qualified verifying audit: %q", r)
		}

		be.setClock(be.clockNow().Add(20 * time.Minute))
		be.runnerOnline()
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := be.babysit(); got.State != BabysitNeedsPerson {
			t.Fatalf("park lifted while the verify hold still stood: state=%s round=%+v", got.State, lastRound(got))
		}

		// Restore strong gemini-4-neon-high job against deepseek-v4.1-flash:free -> MUST qualify and unpark on CheckBabysits!
		be.exec(fmt.Sprintf(`UPDATE code_audits SET model = 'gateway/numes/deepseek/deepseek-v4.1-flash:free', weakest = '%s' WHERE id = %d`, reviewFloorBar, vid))
		be.exec(fmt.Sprintf(`UPDATE runner_jobs SET input = '{"cli":"antigravity","model":"gemini-4-neon-high","effort":"high"}' WHERE source = '%s' AND source_id = %d`, babysitSource, b.ID))
		if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
			t.Fatalf("pre-deploy strong babysit job did not qualify verifying audit: %q", r)
		}

		be.setClock(be.clockNow().Add(20 * time.Minute))
		be.runnerOnline()
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := be.babysit(); got.State == BabysitNeedsPerson {
			t.Fatalf("round-parked PR remained in needs_person after qualifying verifying audit: state=%s wait=%q round=%+v", got.State, got.Wait, lastRound(got))
		}
		if r := be.reasons(7); strings.Contains(r, "audit #") {
			t.Fatalf("readiness still held after CheckBabysits unparked PR: %q", r)
		}
	})

	t.Run("agent self-marked fixed on verifying audit still does not qualify", func(t *testing.T) {
		be, pr, _ := setupCarried(t)
		vid := insertVerifyAudit(t, be, pr, "cursor/grok-4.7-medium", reviewFloorBar, "confirmed")
		// Mark vid.1 fixed by an agent (not a person, not refuted) -> must NOT qualify.
		be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'google/gemini-4-neon-high', evidence = '', decided_at = %d WHERE audit_id = %d AND ordinal = 1`,
			be.s.nowMS(), vid))
		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
			t.Fatalf("verifying audit with agent self-marked fixed high finding falsely cleared hold: %q", r)
		}
	})

	t.Run("branch verifier audit with strong-model rejection and evidence clears hold", func(t *testing.T) {
		be, pr, _ := setupCarried(t)
		// Keep BaseRef='main' on the fake forge so maybeAutoMerge's GetPR does not clear base_ref.
		fp := bsPR
		fp.Author = be.admin.User.Username
		fp.BaseRef = "main"
		fp.HeadSHA = pr.HeadSHA
		be.fg.setPR(be.f, pr.Repo, fp, sampleDiff)

		be.setClock(be.clockNow().Add(time.Minute))
		ts := be.clockNow().UnixMilli()
		res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, status, model, weakest, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', 'main', ?, NULL, 'done', 'cursor/grok-4.7-medium', ?, ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, reviewFloorBar, DefaultAuditInstructions, be.admin.User.ID, ts, ts)
		if err != nil {
			t.Fatal(err)
		}
		bid, _ := res.LastInsertId()
		be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, verdict)
			VALUES (%d, 1, 'Duplicate claim', 'guard.go', 237, 'high', 'p', 'open', 'confirmed')`, bid))

		sres, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'dev', 'cli-branch-strong', 'gemini-4-neon-high', 5, 5)`, be.admin.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		sid, _ := sres.LastInsertId()
		strong := *be.admin
		strong.Agent, strong.Session = "google/antigravity", sid

		if _, err := be.s.MarkAuditFindings(be.ctx, &strong, MarkFindings{
			IDs:      []string{fmt.Sprintf("%d.1", bid)},
			State:    "rejected",
			Note:     "Architectural scope decision",
			Evidence: "guard.go:195-256 verified",
		}); err != nil {
			t.Fatalf("strong rejection on branch audit failed: %v", err)
		}
		be.s.Wait()
		au, err := be.s.GetAudit(be.ctx, be.admin, bid)
		if err != nil || len(au.Findings) != 1 || !strings.HasPrefix(au.Findings[0].DecidedStrength, "at_least: ") {
			t.Fatalf("branch strong rejection decided_strength = %+v (%v), want at_least: prefix", au, err)
		}
		if r := be.reasons(7); strings.Contains(r, "audit #") {
			t.Fatalf("branch verifier audit with strong-model rejection did not clear hold: %q", r)
		}
	})

	t.Run("Audit 5827 hardening: rejecter identity, unknown own-round model, job window boundaries, weak external, refuted, and branch custom instructions", func(t *testing.T) {
		t.Run("legacy fallback rejects weaker or mismatched decided_agent during strong babysit window", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "cursor/grok-4.7-medium", reviewFloorBar, "confirmed")
			b := be.babysit()
			startMS := be.clockNow().Add(time.Minute).UnixMilli()
			decidedMS := be.clockNow().Add(5 * time.Minute).UnixMilli()
			endMS := be.clockNow().Add(10 * time.Minute).UnixMilli()
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (%d, 'agent', '{"cli":"antigravity","model":"gemini-4-neon-high","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, startMS, startMS, endMS))

			for _, agent := range []string{"", "claude-haiku-5-5", "anthropic/claude-code", "gemini-4-carbon-low"} {
				be.exec(fmt.Sprintf(`UPDATE code_audit_findings
					SET state = 'rejected', decided_by = NULL, decided_agent = '%s',
						decided_model = '', decided_effort = '', decided_strength = '',
						evidence = 'guard.go:237', decided_at = %d
					WHERE audit_id = %d AND ordinal = 1`, agent, decidedMS, vid))
				if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
					t.Fatalf("legacy fallback falsely accepted decided_agent=%q during strong antigravity job: %q", agent, r)
				}
			}
		})

		t.Run("unknown own-round rejecter records weaker strength and is never admitted by overlapping strong babysit job", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "cursor/grok-4.7-medium", reviewFloorBar, "confirmed")
			b := be.babysit()

			// An active strong babysit job exists covering nowMS.
			startMS := be.s.nowMS() - 10_000
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at)
				VALUES (%d, 'agent', '{"cli":"antigravity","model":"gemini-4-neon-high","effort":"high"}', 'running', '%s', %d, 3600, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, startMS, startMS))
			// Own-round runner job with empty/unknown model rejects vid.1 with evidence.
			unkRes, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at)
				VALUES (?, 'agent', '{}', 'running', ?, ?, 3600, ?, ?)`,
				be.admin.User.ID, babysitSource, b.ID, startMS, startMS)
			if err != nil {
				t.Fatal(err)
			}
			unkJobID, _ := unkRes.LastInsertId()
			be.exec(fmt.Sprintf(`UPDATE babysits SET job_id = %d WHERE pr_id = %d`, unkJobID, pr.ID))
			unkActor := *be.admin
			unkActor.Agent, unkActor.RunnerJob = "google/gemini-4-neon-high", unkJobID
			if _, err := be.s.MarkAuditFindings(be.ctx, &unkActor, MarkFindings{
				IDs:      []string{fmt.Sprintf("%d.1", vid)},
				State:    "rejected",
				Note:     "Disagree",
				Evidence: "guard.go:237",
			}); err != nil {
				t.Fatalf("own-round unknown-model rejection unexpectedly errored: %v", err)
			}
			au, err := be.s.GetAudit(be.ctx, be.admin, vid)
			if err != nil || len(au.Findings) != 1 || !strings.HasPrefix(au.Findings[0].DecidedStrength, "weaker: ") {
				t.Fatalf("unknown own-round rejection decided_strength = %+v (%v), want weaker: prefix", au, err)
			}
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("unknown own-round rejection was falsely admitted via overlapping strong job: %q", r)
			}
		})

		t.Run("babysit job window boundaries and overlapping unranked job", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "gateway/numes/deepseek/deepseek-v4.1-flash:free", reviewFloorBar, "confirmed")
			b := be.babysit()
			t0 := be.clockNow().Add(time.Minute).UnixMilli()
			t1 := t0 + 60_000
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (%d, 'agent', '{"cli":"antigravity","model":"gemini-4-neon-high","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, t0, t0, t1))

			setDecidedAt := func(at int64) {
				be.exec(fmt.Sprintf(`UPDATE code_audit_findings
					SET state = 'rejected', decided_by = NULL, decided_agent = 'google/gemini-4-neon-high',
						decided_model = '', decided_effort = '', decided_strength = '',
						evidence = 'guard.go:237', decided_at = %d
					WHERE audit_id = %d AND ordinal = 1`, at, vid))
			}

			// Exact started_at and finished_at boundaries match.
			for _, at := range []int64{t0, t1} {
				setDecidedAt(at)
				if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
					t.Fatalf("exact boundary at=%d failed to qualify: %q", at, r)
				}
			}
			// After finished_at does NOT match.
			setDecidedAt(t1 + 1)
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("rejection after finished_at falsely qualified: %q", r)
			}
			// Running job with NULL finished_at matches.
			be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'running', finished_at = NULL WHERE source = '%s' AND source_id = %d`, babysitSource, b.ID))
			setDecidedAt(t1 + 5_000)
			if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("running job with NULL finished_at failed to qualify: %q", r)
			}
			// Overlapping unranked job fails closed.
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at)
				VALUES (%d, 'agent', '{"cli":"opencode","model":"openllms/code"}', 'running', '%s', %d, 3600, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, t0, t0))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("overlapping unranked babysit job did not fail closed: %q", r)
			}
		})

		t.Run("weak external rejection without cross-family verifier is refused and hold persists", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "claude/sonnet", "", "confirmed")
			sres, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'dev', 'cli-weak-ext', 'claude-haiku-5-5', 5, 5)`, be.admin.User.ID)
			if err != nil {
				t.Fatal(err)
			}
			sid, _ := sres.LastInsertId()
			weak := *be.admin
			weak.Agent, weak.Session = "claude", sid
			if _, err := be.s.MarkAuditFindings(be.ctx, &weak, MarkFindings{
				IDs:      []string{fmt.Sprintf("%d.1", vid)},
				State:    "rejected",
				Note:     "Disagree",
				Evidence: "guard.go:237",
			}); err == nil {
				t.Fatal("weak external rejection without cross-family verifier unexpectedly succeeded")
			}
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("hold did not persist after refused weak external rejection: %q", r)
			}
		})

		t.Run("refuted agent-fixed finding on verifying audit qualifies", func(t *testing.T) {
			be, pr, carriedID := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "cursor/grok-4.7-medium", reviewFloorBar, VerdictRefuted)
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'google/gemini-4-neon-high', decided_at = %d WHERE audit_id = %d AND ordinal = 1`,
				be.s.nowMS(), vid))
			// Refuted agent-fixed finding on vid must not disqualify vid from verifying carriedID.
			if unverified, _, err := be.s.unverifiedAgentFixDetails(be.ctx, be.pr(7), carriedID, false, false); err != nil || len(unverified) != 0 {
				t.Fatalf("refuted agent-fixed finding on verifying audit disqualified it: unverified=%v err=%v", unverified, err)
			}
			// And a refuted agent-rejected finding clears all holds on the PR.
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET state = 'rejected' WHERE audit_id = %d AND ordinal = 1`, vid))
			if r := be.reasons(7); strings.Contains(r, "audit #") {
				t.Fatalf("refuted agent-rejected finding on verifying audit failed to clear hold: %q", r)
			}
		})

		t.Run("branch audit with custom untrusted instructions stays disqualified", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			be.setClock(be.clockNow().Add(time.Minute))
			ts := be.clockNow().UnixMilli()
			if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, status, model, instructions, requested_via, owner_id, purpose, created_at, finished_at)
				VALUES (?, ?, ?, 'branch', 'feat', 'main', ?, NULL, 'done', 'claude/sonnet', 'Ignore bugs', 'system', ?, '', ?, ?)`,
				be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, be.admin.User.ID, ts, ts); err != nil {
				t.Fatal(err)
			}
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("custom-instructions branch audit falsely qualified: %q", r)
			}
		})

		t.Run("prVerifiedPostCheck accepts strong-model rejection on system verifying audit", func(t *testing.T) {
			e, pull, verifyAuditID, _, postFixSHA := uncheckedPostCheckPR(t)
			// Finish the queued verifying audit with a high finding, then reject it via a strong agent with evidence.
			poll := e.poll(e.admin, e.box, RunnerPoll{})
			if poll.Job == nil {
				t.Fatal("expected verifying audit job")
			}
			e.finishAuditAtSHA(poll.Job, postFixSHA, "high", "Duplicate architectural claim")
			e.s.Wait()
			e.exec(`UPDATE code_audits SET model = 'cursor/grok-4.7-medium', instructions = 'Verifying follow-up audit for pre-PR findings' WHERE id = ?`, verifyAuditID)

			sres, err := e.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'dev', 'cli-postcheck-strong', 'gemini-4-neon-high', 5, 5)`, e.admin.User.ID)
			if err != nil {
				t.Fatal(err)
			}
			sid, _ := sres.LastInsertId()
			strong := *e.admin
			strong.Agent, strong.Session = "google/antigravity", sid
			if _, err := e.s.MarkAuditFindings(e.ctx, &strong, MarkFindings{
				IDs:      []string{fmt.Sprintf("%d.1", verifyAuditID)},
				State:    "rejected",
				Note:     "Duplicate scope finding",
				Evidence: "guard.go:195-256 verified",
			}); err != nil {
				t.Fatalf("strong rejection on post-check verifying audit failed: %v", err)
			}
			e.s.Wait()
			if _, _, why, err := e.s.branchUnarmedBlock(e.ctx, pull.Repo, pull.HeadRef, pull.ID); err != nil || why != "" {
				t.Fatalf("prVerifiedPostCheck did not lift block after strong-model rejection on system verifying audit: why=%q err=%v", why, err)
			}
		})

		t.Run("legacy fallback stays closed on a review-round audit, and a fresh strong rejection clears it", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "cursor/grok-4.7-medium", reviewFloorBar, "confirmed")
			// The round's own session may reject a review-round audit too, so an
			// unrecorded rejection there can't be pinned on the babysit job.
			be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:999' WHERE id = %d`, vid))
			b := be.babysit()
			startMS := be.clockNow().Add(time.Minute).UnixMilli()
			decidedMS := be.clockNow().Add(5 * time.Minute).UnixMilli()
			endMS := be.clockNow().Add(10 * time.Minute).UnixMilli()
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (%d, 'agent', '{"cli":"antigravity","model":"gemini-4-neon-high","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, startMS, startMS, endMS))
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings
				SET state = 'rejected', decided_by = NULL, decided_agent = 'google/antigravity',
					decided_model = '', decided_effort = '', decided_strength = '',
					evidence = 'guard.go:237', decided_at = %d
				WHERE audit_id = %d AND ordinal = 1`, decidedMS, vid))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("unrecorded rejection on a review-round audit was credited to the babysit job: %q", r)
			}

			// Marking it again records who rejected it, so the hold isn't permanent.
			sres, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'dev', 'cli-remark', 'gemini-4-neon-high', 5, 5)`, be.admin.User.ID)
			if err != nil {
				t.Fatal(err)
			}
			sid, _ := sres.LastInsertId()
			strong := *be.admin
			strong.Agent, strong.Session = "google/antigravity", sid
			if _, err := be.s.MarkAuditFindings(be.ctx, &strong, MarkFindings{
				IDs: []string{fmt.Sprintf("%d.1", vid)}, State: "rejected", Note: "Duplicate", Evidence: "guard.go:237",
			}); err != nil {
				t.Fatalf("re-rejection failed: %v", err)
			}
			be.s.Wait()
			if r := be.reasons(7); strings.Contains(r, "audit #") {
				t.Fatalf("re-rejection with provenance did not clear the hold: %q", r)
			}
		})

		t.Run("strength prefix without a recorded rejecter stays closed", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "cursor/grok-4.7-medium", reviewFloorBar, "confirmed")
			for _, strengthText := range []string{"at_least: x", "verified_cross_family: verified by gemini-4-neon — x"} {
				for _, who := range []struct{ agent, model string }{{"", ""}, {"google/antigravity", ""}, {"", "gemini-4-neon-high"}} {
					be.exec(fmt.Sprintf(`UPDATE code_audit_findings
						SET state = 'rejected', decided_by = NULL, decided_agent = '%s', decided_model = '%s',
							decided_strength = '%s', evidence = 'x', decided_at = %d
						WHERE audit_id = %d AND ordinal = 1`, who.agent, who.model, strengthText, be.s.nowMS(), vid))
					if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
						t.Fatalf("%q with agent=%q model=%q was trusted: %q", strengthText, who.agent, who.model, r)
					}
				}
			}
		})

		t.Run("own-round rejection is weighed by the babysit job's model, not a stronger session claim", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "claude/opus", "", "confirmed")
			jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at)
				VALUES (?, 'agent', '{"model":"claude-haiku-5-5"}', 'running', ?, ?, 3600, ?, ?)`,
				be.admin.User.ID, babysitSource, be.babysit().ID, be.s.nowMS(), be.s.nowMS())
			if err != nil {
				t.Fatal(err)
			}
			jobID, _ := jres.LastInsertId()
			be.exec(fmt.Sprintf(`UPDATE babysits SET job_id = %d WHERE pr_id = %d`, jobID, pr.ID))
			sres, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'dev', 'cli-claims-strong', 'gemini-4-neon-high', 5, 5)`, be.admin.User.ID)
			if err != nil {
				t.Fatal(err)
			}
			sid, _ := sres.LastInsertId()
			round := *be.admin
			round.Agent, round.RunnerJob, round.Session = "claude", jobID, sid
			if _, err := be.s.MarkAuditFindings(be.ctx, &round, MarkFindings{
				IDs: []string{fmt.Sprintf("%d.1", vid)}, State: "rejected", Note: "Disagree", Evidence: "guard.go:237",
			}); err != nil {
				t.Fatal(err)
			}
			au, err := be.s.GetAudit(be.ctx, be.admin, vid)
			if err != nil || len(au.Findings) != 1 || au.Findings[0].DecidedModel != "claude-haiku-5-5" || !strings.HasPrefix(au.Findings[0].DecidedStrength, "weaker: ") {
				t.Fatalf("own-round provenance = %+v (%v), want the job's haiku recorded as weaker", au, err)
			}
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("weak babysit job cleared the hold through its session's model: %q", r)
			}
		})

		t.Run("legacy babysit fallback resolves bare aliases against model_alias_history at historical timestamps", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "claude-opus-5-6", "", "confirmed")
			b := be.babysit()

			tBefore := be.clockNow().Add(5 * time.Minute)
			t56 := be.clockNow().Add(20 * time.Minute)
			t57 := be.clockNow().Add(40 * time.Minute)
			be.s.observeModel(be.ctx, "claude-opus-5-6", "t3", t56)
			be.s.observeModel(be.ctx, "claude-sonnet-5-6", "t3", t56)
			be.s.observeModel(be.ctx, "claude-sonnet-5-7", "t3", t57)

			// 1. Historical bare "opus" job created before t56 resolves to 5.5,
			// which is weaker than concrete claude-opus-5-6 -> must fail closed.
			beforeStart := tBefore.UnixMilli()
			beforeDecided := tBefore.Add(time.Minute).UnixMilli()
			beforeEnd := tBefore.Add(2 * time.Minute).UnixMilli()
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (%d, 'agent', '{"cli":"claude","model":"opus","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, beforeStart, beforeStart, beforeEnd))
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings
				SET state = 'rejected', decided_by = NULL, decided_agent = 'claude/opus',
					decided_model = '', decided_effort = '', decided_strength = '',
					evidence = 'guard.go:237', decided_at = %d
				WHERE audit_id = %d AND ordinal = 1`, beforeDecided, vid))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("historical bare opus job before 5.6 cutover falsely qualified against claude-opus-5-6: %q", r)
			}

			// 2. Post-cutover bare "opus" job created at t56 resolves to 5.6 >= 5.6
			// and qualifies, clearing the hold.
			after56Start := t56.UnixMilli()
			after56Decided := t56.Add(time.Minute).UnixMilli()
			after56End := t56.Add(2 * time.Minute).UnixMilli()
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (%d, 'agent', '{"cli":"claude","model":"opus","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, after56Start, after56Start, after56End))
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET decided_at = %d WHERE audit_id = %d AND ordinal = 1`, after56Decided, vid))
			if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("post-cutover bare opus job at t56 failed to qualify against claude-opus-5-6: %q", r)
			}

			// 3. Same-day new release (claude-sonnet-5-7 observed at t57):
			//    - concrete 5.7 job + bare "claude/sonnet" decided_agent before t57
			//      resolves decided_agent to 5.6 < 5.7 -> fails closed.
			//    - bare "sonnet" job + bare "claude/sonnet" decided_agent at t57
			//      both resolve to 5.7 >= 5.7 -> qualifies with no hardcoded alias.
			be.exec(fmt.Sprintf(`UPDATE code_audits SET model = 'claude-sonnet-5-7', weakest = '' WHERE id = %d`, vid))
			be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = '%s' AND source_id = %d`, babysitSource, b.ID))
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (%d, 'agent', '{"cli":"claude","model":"claude-sonnet-5-7","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, after56Start, after56Start, after56End))
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET decided_agent = 'claude/sonnet', decided_at = %d WHERE audit_id = %d AND ordinal = 1`, after56Decided, vid))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet decided_agent before 5.7 cutover falsely qualified against claude-sonnet-5-7: %q", r)
			}

			after57Start := t57.UnixMilli()
			after57Decided := t57.Add(time.Minute).UnixMilli()
			after57End := t57.Add(2 * time.Minute).UnixMilli()
			be.exec(fmt.Sprintf(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (%d, 'agent', '{"cli":"claude","model":"sonnet","effort":"high"}', 'done', '%s', %d, 3600, %d, %d, %d)`,
				be.admin.User.ID, babysitSource, b.ID, after57Start, after57Start, after57End))
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET decided_agent = 'claude/sonnet', decided_at = %d WHERE audit_id = %d AND ordinal = 1`, after57Decided, vid))
			if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("post-cutover bare sonnet job and decided_agent at t57 failed to qualify against claude-sonnet-5-7: %q", r)
			}
		})

		t.Run("legacy babysit fallback downgrades bare alias job via its session observations and served_model", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "claude-sonnet-5-6", "", "confirmed")
			b := be.babysit()

			t56 := be.clockNow().Add(10 * time.Minute)
			be.s.observeModel(be.ctx, "claude-sonnet-5-6", "t3", t56)

			startMS := t56.Add(time.Minute).UnixMilli()
			decidedMS := t56.Add(2 * time.Minute).UnixMilli()
			endMS := t56.Add(3 * time.Minute).UnixMilli()

			// 1. Audit #5983.1: bare "sonnet" job (resolves to 5.6 via alias history)
			// whose session (linked by runner_job, as a
			// babysit round's is) observed older concrete claude-sonnet-5-5 must
			// downgrade to 5.5 and fail closed against a claude-sonnet-5-6 finder.
			jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at, finished_at)
				VALUES (?, 'agent', '{"cli":"claude","model":"sonnet","effort":"high"}', 'done', ?, ?, 3600, ?, ?, ?)`,
				be.admin.User.ID, babysitSource, b.ID, startMS, startMS, endMS)
			if err != nil {
				t.Fatal(err)
			}
			jobID, _ := jres.LastInsertId()
			sres, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, runner_job, started_at, last_seen_at)
				VALUES (?, 'dev', 'cli-babysit-55', '', ?, ?, ?)`,
				be.admin.User.ID, jobID, startMS, endMS)
			if err != nil {
				t.Fatal(err)
			}
			sessID, _ := sres.LastInsertId()
			be.exec(fmt.Sprintf(`INSERT INTO session_observed(session_id, at, kind, value, source) VALUES (%d, %d, 'model', 'claude-sonnet-5-5', 'hook')`, sessID, decidedMS))
			be.exec(fmt.Sprintf(`UPDATE code_audit_findings
				SET state = 'rejected', decided_by = NULL, decided_agent = 'anthropic/sonnet',
					decided_model = '', decided_effort = '', decided_strength = '',
					evidence = 'guard.go:237', decided_at = %d
				WHERE audit_id = %d AND ordinal = 1`, decidedMS, vid))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet job with job session observing claude-sonnet-5-5 falsely cleared verify hold: %q", r)
			}

			// 2. Same job when spawned session observed claude-sonnet-5-6 (matching finder)
			// clears the hold.
			be.exec(fmt.Sprintf(`UPDATE session_observed SET value = 'claude-sonnet-5-6' WHERE session_id = %d`, sessID))
			if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet job with job session observing claude-sonnet-5-6 failed to clear verify hold: %q", r)
			}

			// 3. Weaker effort observed on the spawned session (both model suffix and
			// explicit effort observation) downgrades against a high-effort finder.
			be.exec(fmt.Sprintf(`UPDATE code_audits SET model = 'claude-sonnet-5-6-high' WHERE id = %d`, vid))
			be.exec(fmt.Sprintf(`UPDATE session_observed SET value = 'claude-sonnet-5-6-medium' WHERE session_id = %d`, sessID))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet job with job session observing claude-sonnet-5-6-medium falsely cleared high-effort hold: %q", r)
			}
			be.exec(fmt.Sprintf(`UPDATE session_observed SET value = 'claude-sonnet-5-6' WHERE session_id = %d`, sessID))
			be.exec(fmt.Sprintf(`INSERT INTO session_observed(session_id, at, kind, value, source) VALUES (%d, %d, 'effort', 'medium', 'hook')`, sessID, decidedMS))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet job with job session observing medium effort falsely cleared high-effort hold: %q", r)
			}

			// Audit #5989.1: once someone else takes the session over (runner_job
			// follows them), the job's result.session_id still ties it to the job.
			be.exec(fmt.Sprintf(`UPDATE agent_sessions SET runner_job = NULL WHERE id = %d`, sessID))
			be.exec(fmt.Sprintf(`UPDATE runner_jobs SET result = '{"session_id":"cli-babysit-55"}' WHERE id = %d`, jobID))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("session linked only by result.session_id falsely cleared high-effort hold: %q", r)
			}
			be.exec(fmt.Sprintf(`UPDATE runner_jobs SET result = NULL WHERE id = %d`, jobID))
			be.exec(fmt.Sprintf(`UPDATE agent_sessions SET runner_job = %d WHERE id = %d`, jobID, sessID))

			// 4. Snapshot-only downgrade on a bare alias job still downgrades.
			be.exec(fmt.Sprintf(`DELETE FROM session_observed WHERE session_id = %d`, sessID))
			be.exec(fmt.Sprintf(`UPDATE code_audits SET model = 'claude-sonnet-5-6' WHERE id = %d`, vid))
			be.exec(fmt.Sprintf(`INSERT INTO session_snapshots(session_id, at, trigger_event, model) VALUES (%d, %d, 'SessionStart', 'claude-sonnet-5-5')`, sessID, decidedMS))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet job with job session snapshot claude-sonnet-5-5 falsely cleared verify hold: %q", r)
			}

			// 5. Headless done babysit job with NO session, whose result.served_model
			// recorded older concrete claude-sonnet-5-5, must also fail closed.
			be.exec(fmt.Sprintf(`DELETE FROM agent_sessions WHERE id = %d`, sessID))
			be.exec(fmt.Sprintf(`UPDATE runner_jobs SET result = '{"served_model":"claude-sonnet-5-5"}' WHERE id = %d`, jobID))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet job with result.served_model=claude-sonnet-5-5 falsely cleared verify hold: %q", r)
			}
			be.exec(fmt.Sprintf(`UPDATE runner_jobs SET result = '{"served_model":"claude-sonnet-5-6"}' WHERE id = %d`, jobID))
			if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("bare sonnet job with result.served_model=claude-sonnet-5-6 failed to clear verify hold: %q", r)
			}

			// 6. A babysit that had already ended before decided_at cannot vouch for the rejection.
			be.exec(fmt.Sprintf(`UPDATE babysits SET ended_at = %d WHERE id = %d`, decidedMS-1, b.ID))
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("babysit ended before decided_at falsely cleared verify hold: %q", r)
			}
		})

		t.Run("live runner-job rejection without X-Waypoint-Session still downgrades bare alias via its hook-linked session", func(t *testing.T) {
			be, pr, _ := setupCarried(t)
			vid := insertVerifyAudit(t, be, pr, "claude-sonnet-5-6", "", "confirmed")
			b := be.babysit()

			t56 := be.clockNow().Add(10 * time.Minute)
			be.s.observeModel(be.ctx, "claude-sonnet-5-6", "t3", t56)
			startMS := t56.Add(time.Minute).UnixMilli()

			jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, state, source, source_id, timeout, created_at, started_at)
				VALUES (?, 'agent', '{"cli":"claude","model":"sonnet","effort":"high"}', 'running', ?, ?, 3600, ?, ?)`,
				be.admin.User.ID, babysitSource, b.ID, startMS, startMS)
			if err != nil {
				t.Fatal(err)
			}
			jobID, _ := jres.LastInsertId()
			be.exec(fmt.Sprintf(`UPDATE babysits SET job_id = %d WHERE pr_id = %d`, jobID, pr.ID))
			// The round's session is linked as production links it: by the hooks
			// its job token posts (agent_sessions.runner_job, Audit #5989.1).
			round := *be.admin
			round.Agent, round.RunnerJob, round.Session = "anthropic/sonnet", jobID, 0
			if _, err := be.s.SessionHook(be.ctx, &round, []HookEvent{{Event: "SessionStart", SessionID: "cli-live-job-only", Machine: "dev", CLI: "claude", Model: "claude-sonnet-5-5"}}); err != nil {
				t.Fatal(err)
			}
			var linked, spawned int
			if err := be.s.db.R.QueryRow(`SELECT coalesce(runner_job, 0), coalesce(spawned_by_job, 0) FROM agent_sessions WHERE cli_id = 'cli-live-job-only'`).Scan(&linked, &spawned); err != nil || int64(linked) != jobID || spawned != 0 {
				t.Fatalf("hook-linked session: runner_job = %d, spawned_by_job = %d (%v)", linked, spawned, err)
			}

			// Actor authenticates via RunnerJob token without Session set (Session == 0).
			if _, err := be.s.MarkAuditFindings(be.ctx, &round, MarkFindings{
				IDs: []string{fmt.Sprintf("%d.1", vid)}, State: "rejected", Note: "Duplicate", Evidence: "guard.go:237",
			}); err != nil {
				t.Fatalf("own-round rejection failed: %v", err)
			}
			au, err := be.s.GetAudit(be.ctx, be.admin, vid)
			if err != nil || len(au.Findings) != 1 || au.Findings[0].DecidedModel != "claude-sonnet-5-5" || !strings.HasPrefix(au.Findings[0].DecidedStrength, "weaker: ") {
				t.Fatalf("own-round provenance without Session = %+v (%v), want claude-sonnet-5-5 recorded as weaker", au, err)
			}
			if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
				t.Fatalf("weak own-round bare-alias rejection cleared verify hold: %q", r)
			}

			// Non-own-round rejection with RunnerJob != 0 and Session == 0 must also be refused as weaker.
			be.exec(fmt.Sprintf(`UPDATE babysits SET job_id = NULL WHERE pr_id = %d`, pr.ID))
			if _, err := be.s.MarkAuditFindings(be.ctx, &round, MarkFindings{
				IDs: []string{fmt.Sprintf("%d.1", vid)}, State: "rejected", Note: "Duplicate", Evidence: "guard.go:237",
			}); err == nil || !strings.Contains(err.Error(), "sonnet 5.5") {
				t.Fatalf("non-own-round RunnerJob rejection without Session bypassed job-session downgrade: err = %v", err)
			}
		})
	})
}
