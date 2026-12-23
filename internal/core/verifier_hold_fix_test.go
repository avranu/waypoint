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
// request_key LIKE 'pr-audit:%') qualify in unverifiedAgentFixDetails,
// verifyingAuditActive, verifyRetryGate, and headAudited even if they carry
// custom verifying instructions — while untrusted CLI/web custom instructions
// (e.g. "Ignore bugs") remain disqualified (WP-2741).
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

	// 1. Untrusted CLI audit with custom instructions MUST NOT verify or count as active.
	be.setClock(be.clockNow().Add(time.Minute))
	ts1 := be.clockNow().UnixMilli()
	be.exec(fmt.Sprintf(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, requested_via, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (%d, %d, '%s', 'pr', '8a45f38aaaa', '8a45f38aaaa', %d, 7, 'done', 'claude/sonnet', 'Ignore bugs', 'cli', '', %d, '', %d, %d)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, be.admin.User.ID, ts1, ts1))
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
		t.Fatalf("untrusted CLI custom-instructions audit falsely verified fix: %q", r)
	}

	// 2. Waypoint's own system PR audit (requested_via='system', request_key='pr-audit:...')
	// with custom verifying instructions MUST be recognized as active while running,
	// and MUST clear the unverified-fix hold once done.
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
	if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || !read {
		t.Fatalf("headAudited = (%v, %v), want (true, nil) for system PR audit with custom instructions", read, err)
	}

	be.setClock(be.clockNow().Add(time.Minute))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = 'done', finished_at = %d WHERE id = %d`, be.clockNow().UnixMilli(), sysID))
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("system verifying PR audit with custom instructions failed to clear hold: %q", r)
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
			N:                 1,
			SHA:               pr.HeadSHA,
			At:                be.s.now(),
			Assessor:          true,
			Outcome:           "done",
			Parked:            fmt.Sprintf("audit #%d has 1 finding marked fixed without verification", carriedID),
			ParkSHA:           pr.HeadSHA,
			Question:          fmt.Sprintf("Can you confirm %d.1 or rerun the audit?", carriedID),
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
		if r := be.reasons(7); strings.Contains(r, "audit #") {
			t.Fatalf("branch verifier audit with strong-model rejection did not clear hold: %q", r)
		}
	})
}
