package core

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// WP-2669 Wave 1: fix_check must compare against checkedSHA before headSHA so
// an open finding whose file hasn't changed since the previous check does not
// fire fix_check LLM calls on every subsequent push to unrelated files.
func TestVerifyFindingsSkipsUnchangedSinceCheckedSHA(t *testing.T) {
	se := newShipEnv(t, "github")
	se.gate("P2")
	se.sg.fileAt["1111111aaaa:app/login.go"] = "line1\nif user != nil {\nline3\n"
	se.sg.fileAt["2222222bbbb:app/login.go"] = "line1\n// unrelated comment\nif user != nil {\nline3\n"
	se.sg.fileAt["3333333cccc:app/login.go"] = "line1\n// unrelated comment\nif user != nil {\nline3\n"
	se.sg.fileAt["4444444dddd:app/login.go"] = "line1\n// unrelated comment\nif user == nil {\nline3\n"

	// Push 1 (H1): raises 1 open finding on app/login.go.
	se.pullHook("opened", testPR)
	if got := se.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review on H1: %+v", got)
	}
	rows := se.findings(testPR.Number)
	if len(rows) != 1 || rows[0].State != FindingOpen {
		t.Fatalf("expected 1 open finding on H1, got %+v", rows)
	}
	chain, err := se.s.taskChain(se.ctx, "review")
	if err != nil || len(chain) == 0 {
		t.Fatalf("review chain: %v %+v", err, chain)
	}
	var prID int64
	if err := se.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = ?`, testPR.Number).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	pr, err := se.s.prByID(se.ctx, se.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	run := &BotRun{ID: 99, PR: pr}

	// Push 2 (H2): app/login.go changed relative to H1; fix_check returns present -> checked_sha = H2.
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"verdict":"present","reason":"The nil check is still inverted."}`
	se.llm.answers["opencode/nemotron-3-ultra-free"] = `{"verdict":"present","reason":"The nil check is still inverted."}`
	beforeH2 := len(se.llm.calls)
	outH2 := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
	if outH2.checked != 1 || outH2.present != 1 || len(se.llm.calls) == beforeH2 {
		t.Fatalf("H2 verifyFindings = %+v, calls %d -> %d", outH2, beforeH2, len(se.llm.calls))
	}
	rows = se.findings(testPR.Number)
	if rows[0].checkedSHA != "2222222bbbb" || rows[0].State != FindingOpen {
		t.Fatalf("after H2: %+v", rows[0])
	}

	// Push 3 (H3): app/login.go is identical to H2 (even though it differs from H1!).
	// verifyFindings MUST skip the LLM and advance checked_sha deterministically to H3.
	beforeH3 := len(se.llm.calls)
	outH3 := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "3333333cccc"}, &syncResult{findings: rows}, chain)
	if len(se.llm.calls) != beforeH3 {
		t.Fatalf("H3 verifyFindings made %d LLM calls on untouched file since checkedSHA, want 0", len(se.llm.calls)-beforeH3)
	}
	if outH3.checked != 0 || outH3.skipped != 1 {
		t.Fatalf("H3 verifyFindings = %+v, want checked=0 skipped=1", outH3)
	}
	rows = se.findings(testPR.Number)
	if rows[0].checkedSHA != "3333333cccc" || rows[0].State != FindingOpen {
		t.Fatalf("after H3: checked_sha = %q state = %q, want 3333333cccc / open", rows[0].checkedSHA, rows[0].State)
	}

	// Push 4 (H4): app/login.go actually fixes the defect -> verifyFindings MUST call LLM and mark fixed.
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"verdict":"fixed","reason":"The comparison is now ==."}`
	se.llm.answers["opencode/nemotron-3-ultra-free"] = `{"verdict":"fixed","reason":"The comparison is now ==."}`
	beforeH4 := len(se.llm.calls)
	outH4 := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "4444444dddd"}, &syncResult{findings: rows}, chain)
	if outH4.checked != 1 || outH4.fixed != 1 || len(se.llm.calls) == beforeH4 {
		t.Fatalf("H4 verifyFindings = %+v, calls %d -> %d", outH4, beforeH4, len(se.llm.calls))
	}
	rows = se.findings(testPR.Number)
	if rows[0].State != FindingFixed || rows[0].checkedSHA != "4444444dddd" {
		t.Fatalf("after H4: %+v", rows[0])
	}
}

// WP-2669 Wave 1 (Audit #5630.3): reviewPR must validate checkDiffRef BEFORE
// running verifyFindings (so stale diff refs don't waste fix_check calls on
// retries), while still running verifyFindings BEFORE PRDiff so oversized PR
// diffs (errDiffTooLarge) still resolve fixed open findings.
func TestReviewPRVerifyFindingsOrderingAroundDiffRefAndOversizedDiff(t *testing.T) {
	se := newShipEnv(t, "github")
	se.gate("P2")
	se.sg.fileAt["1111111aaaa:app/login.go"] = "line1\nif user != nil {\nline3\n"
	se.sg.fileAt["2222222bbbb:app/login.go"] = "line1\nif user == nil {\nline3\n"

	// Push 1 (H1): raises an open finding.
	se.pullHook("opened", testPR)
	if got := se.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review on H1: %+v", got)
	}

	// Push 2 (H2): PRDiff returns errDiffTooLarge, while H2 fixes app/login.go.
	// The review itself is skipped as too large, yet verifyFindings MUST still
	// run and mark the fixed finding closed so the merge gate unblocks.
	prH2 := testPR
	prH2.HeadSHA = "2222222bbbb"
	se.fg.setPR(se.f, "me/app", prH2, sampleDiff)
	se.sg.diffErr = map[string]error{prH2.HeadSHA: errDiffTooLarge}
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"verdict":"fixed","reason":"The comparison is now ==."}`
	se.llm.answers["opencode/nemotron-3-ultra-free"] = `{"verdict":"fixed","reason":"The comparison is now ==."}`

	se.pullHook("synchronize", prH2)
	got := se.drain()
	if len(got) != 1 || got[0].Status != "skipped" || !strings.Contains(got[0].Summary, "too large") {
		t.Fatalf("oversized H2 review: %+v", got)
	}
	if fs := se.findings(prH2.Number); len(fs) != 1 || fs[0].State != FindingFixed || fs[0].checkedSHA != prH2.HeadSHA {
		t.Fatalf("oversized diff should still verify fixed open finding: %+v", fs)
	}
}

type fakeTimeoutNetErr struct{}

func (fakeTimeoutNetErr) Error() string   { return "i/o timeout" }
func (fakeTimeoutNetErr) Timeout() bool   { return true }
func (fakeTimeoutNetErr) Temporary() bool { return true }

// WP-2669 Wave 1 (Audit #5630.8, #5630.16, #5630.21, #5630.33): repeated
// /v1/systemone gateway outages trip a temporary cooldown after exactly
// jevFailThreshold consecutive outage failures, non-outage errors and successes
// reset the consecutive counter, and cancelled caller contexts are uncounted.
func TestJevCircuitBreakerParksAfterConsecutiveOutageErrors(t *testing.T) {
	// Verify outage error classification boundaries.
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"deadline", context.DeadlineExceeded, true},
		{"net", net.Error(fakeTimeoutNetErr{}), true},
		{"503", &llmError{status: http.StatusServiceUnavailable}, true},
		{"500", &llmError{status: http.StatusInternalServerError}, true},
		{"429", &llmError{status: http.StatusTooManyRequests}, true},
		{"408", &llmError{status: http.StatusRequestTimeout}, true},
		{"401", &llmError{status: http.StatusUnauthorized}, true},
		{"403", &llmError{status: http.StatusForbidden}, true},
		{"404", &llmError{status: http.StatusNotFound}, true},
		{"400", &llmError{status: http.StatusBadRequest}, false},
		{"422", &llmError{status: http.StatusUnprocessableEntity}, false},
		{"plain", errors.New("malformed"), false},
	} {
		if got := isJevOutageError(tc.err); got != tc.want {
			t.Errorf("isJevOutageError(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	e := newEnv(t)
	g := &fakeGateway{answer: `{"flags": [], "reason": ""}`}
	j := &fakeJev{status: http.StatusServiceUnavailable, chat: g}
	gw := httptest.NewServer(j)
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	qs := map[string]jevQuestion{"q": {Type: "noul", Instructions: "Is this risky?"}}

	// Non-outage error (422) between outages must reset the consecutive counter.
	for range jevFailThreshold - 1 {
		_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
		var wait *aiWaitError
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("pre-reset outage err = %v, want non-wait error", err)
		}
	}
	j.mu.Lock()
	j.status = http.StatusUnprocessableEntity
	j.mu.Unlock()
	if _, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false); err == nil {
		t.Fatal("expected 422 error")
	}

	// Success between outages must also reset the consecutive counter.
	j.mu.Lock()
	j.status = http.StatusServiceUnavailable
	j.mu.Unlock()
	for range jevFailThreshold - 1 {
		_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
		var wait *aiWaitError
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("after 422 reset, outage err = %v, want non-wait error (counter was not reset)", err)
		}
	}
	j.mu.Lock()
	j.status = 0
	j.mu.Unlock()
	if _, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false); err != nil {
		t.Fatalf("interleaved success failed: %v", err)
	}

	// Now send jevFailThreshold-1 outages, 1 cancelled context (uncounted),
	// then the threshold outage -> must trip at exactly +jevFailThreshold asks.
	j.mu.Lock()
	j.status = http.StatusServiceUnavailable
	j.mu.Unlock()
	beforeStreak := j.asked()
	for i := range jevFailThreshold - 1 {
		_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
		var wait *aiWaitError
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("streak attempt %d: err = %v, want non-wait error", i+1, err)
		}
	}
	cctx, cancel := context.WithCancel(e.ctx)
	cancel()
	_, _, _ = e.s.decideGateway(cctx, "task_safety", "hello", qs, false)

	_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
	var wait *aiWaitError
	if !errors.As(err, &wait) {
		t.Fatalf("threshold failure err = %v, want *aiWaitError", err)
	}
	askedAtTrip := j.asked()
	if askedAtTrip-beforeStreak != jevFailThreshold {
		t.Fatalf("streak asks = %d, want exactly jevFailThreshold (%d)", askedAtTrip-beforeStreak, jevFailThreshold)
	}

	// Calls during cooldown (including another decision task) must NOT hit /v1/systemone.
	for _, task := range []string{"task_safety", "nitpicks"} {
		_, _, err = e.s.decideGateway(e.ctx, task, "hello", qs, false)
		if !errors.As(err, &wait) {
			t.Fatalf("during cooldown (%s) err = %v, want *aiWaitError", task, err)
		}
	}
	if j.asked() != askedAtTrip {
		t.Fatalf("cooldown bypassed: asked %d -> %d", askedAtTrip, j.asked())
	}

	// After cooldown elapses and /v1/systemone recovers, calls succeed and
	// require a full jevFailThreshold consecutive failures again to re-trip.
	j.mu.Lock()
	j.status = 0
	j.mu.Unlock()
	e.setClock(e.clockNow().Add(jevFailCooldown + time.Minute))
	ans, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
	if err != nil || len(ans) != 1 {
		t.Fatalf("after cooldown recovery: ans=%+v err=%v", ans, err)
	}
	j.mu.Lock()
	j.status = http.StatusServiceUnavailable
	j.mu.Unlock()
	for i := range jevFailThreshold - 1 {
		_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("post-recovery failure %d unexpectedly tripped early: %v", i+1, err)
		}
	}
}

// WP-2669 Wave 1 (Audit #5630.1, #5630.20): re-marking an already-rejected
// audit finding must skip cross-family LLM verification AND leave the existing
// rejection provenance (decided_by, decided_agent, note, evidence, decided_at,
// decided_model, decided_effort, decided_strength) untouched; if reopened,
// re-rejecting fails closed and invokes cross-family verification again.
func TestAuditRejectionSkipsLLMAndPreservesProvenanceForAlreadyRejectedFinding(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")

	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"a.go:4 acquires mu.Lock()"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	// 1. Human admin rejects finding 1 with note and evidence.
	if _, err := re.s.MarkAuditFindings(re.ctx, re.admin, MarkFindings{
		IDs:      []string{"1.1"},
		State:    "rejected",
		Note:     "Human verified false positive",
		Evidence: "a.go:4 holds mu.Lock",
	}); err != nil {
		t.Fatalf("admin reject failed: %v", err)
	}
	var adminDecidedBy sql.NullInt64
	var adminDecidedAt sql.NullInt64
	if err := re.s.db.R.QueryRow(`SELECT decided_by, decided_at FROM code_audit_findings WHERE audit_id = ? AND ordinal = 1`, re.audit).Scan(&adminDecidedBy, &adminDecidedAt); err != nil {
		t.Fatal(err)
	}
	if !adminDecidedBy.Valid || adminDecidedBy.Int64 != re.admin.User.ID {
		t.Fatalf("admin decided_by = %+v, want %d", adminDecidedBy, re.admin.User.ID)
	}

	// Haiku re-marks finding 1 as rejected with junk note and NO evidence:
	// must spend 0 LLM calls AND preserve admin's decided_by, note, evidence, decided_at.
	haiku := re.session("claude-haiku-5-5", "high")
	if _, err := re.s.MarkAuditFindings(re.ctx, haiku, MarkFindings{
		IDs:   []string{"1.1"},
		State: "rejected",
		Note:  "haiku junk overwrite attempt",
	}); err != nil {
		t.Fatalf("haiku idempotent re-mark failed: %v", err)
	}
	g.mu.Lock()
	callsAfterAdminRemark := len(g.bodies)
	g.mu.Unlock()
	if callsAfterAdminRemark != 0 {
		t.Fatalf("re-marking admin rejection spent %d LLM calls, want 0", callsAfterAdminRemark)
	}
	f1 := re.finding(1)
	var afterBy, afterAt sql.NullInt64
	if err := re.s.db.R.QueryRow(`SELECT decided_by, decided_at FROM code_audit_findings WHERE audit_id = ? AND ordinal = 1`, re.audit).Scan(&afterBy, &afterAt); err != nil {
		t.Fatal(err)
	}
	if !afterBy.Valid || afterBy.Int64 != adminDecidedBy.Int64 || afterAt != adminDecidedAt {
		t.Fatalf("admin provenance overwritten: decided_by=%+v decided_at=%+v, want %+v / %+v", afterBy, afterAt, adminDecidedBy, adminDecidedAt)
	}
	if f1.Note != "Human verified false positive" || f1.Evidence != "a.go:4 holds mu.Lock" || f1.DecidedAgent != "" {
		t.Fatalf("admin rejection fields overwritten: %+v", f1)
	}

	// 1b. Even an agent working the round's OWN job (rejectsOwnRound == true,
	// c11232) must NOT overwrite an already-rejected human finding's provenance.
	var auditPRID int64
	if err := re.s.db.R.QueryRow(`SELECT pr_id FROM code_audits WHERE id = ?`, re.audit).Scan(&auditPRID); err != nil {
		t.Fatal(err)
	}
	jobRes, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'agent', '{"model":"haiku"}', 60, 0)`, re.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	ownJobID, _ := jobRes.LastInsertId()
	if res, err := re.s.db.W.Exec(`UPDATE babysits SET job_id = ?, ended_at = NULL WHERE pr_id = ?`, ownJobID, auditPRID); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n == 0 {
		re.exec(`INSERT INTO babysits(pr_id, job_id, owner_id, created_at, updated_at) VALUES (?, ?, ?, 0, 0)`, auditPRID, ownJobID, re.admin.User.ID)
	}
	ownRoundAgent := *haiku
	ownRoundAgent.RunnerJob = ownJobID
	if _, err := re.s.MarkAuditFindings(re.ctx, &ownRoundAgent, MarkFindings{
		IDs:   []string{"1.1"},
		State: "rejected",
		Note:  "own-round overwrite attempt",
	}); err != nil {
		t.Fatalf("own-round idempotent re-mark failed: %v", err)
	}
	f1Own := re.finding(1)
	var afterOwnBy, afterOwnAt sql.NullInt64
	if err := re.s.db.R.QueryRow(`SELECT decided_by, decided_at FROM code_audit_findings WHERE audit_id = ? AND ordinal = 1`, re.audit).Scan(&afterOwnBy, &afterOwnAt); err != nil {
		t.Fatal(err)
	}
	if !afterOwnBy.Valid || afterOwnBy.Int64 != adminDecidedBy.Int64 || afterOwnAt != adminDecidedAt {
		t.Fatalf("own-round agent overwrote admin provenance: decided_by=%+v decided_at=%+v, want %+v / %+v", afterOwnBy, afterOwnAt, adminDecidedBy, adminDecidedAt)
	}
	if f1Own.Note != "Human verified false positive" || f1Own.Evidence != "a.go:4 holds mu.Lock" || f1Own.DecidedAgent != "" {
		t.Fatalf("own-round agent overwrote admin rejection fields: %+v", f1Own)
	}
	re.exec(`UPDATE babysits SET job_id = NULL WHERE pr_id = ?`, auditPRID)

	// 2. Haiku rejects finding 2 (cross-family verifier approves -> 1 LLM call).
	if err := re.reject(haiku, 2, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("first agent rejection failed: %v", err)
	}
	orig2 := re.finding(2)
	g.mu.Lock()
	callsAfterFirst := len(g.bodies)
	g.mu.Unlock()
	if callsAfterFirst != 1 {
		t.Fatalf("first agent rejection calls = %d, want 1", callsAfterFirst)
	}

	// Second idempotent rejection call on finding 2 must make 0 LLM calls and preserve provenance.
	if err := re.reject(haiku, 2, "different evidence"); err != nil {
		t.Fatalf("second agent rejection failed: %v", err)
	}
	g.mu.Lock()
	callsAfterSecond := len(g.bodies)
	g.mu.Unlock()
	if callsAfterSecond != callsAfterFirst {
		t.Fatalf("already-rejected finding made %d extra verifier LLM calls, want 0", callsAfterSecond-callsAfterFirst)
	}
	after2 := re.finding(2)
	if after2.DecidedModel != orig2.DecidedModel || after2.DecidedEffort != orig2.DecidedEffort || after2.DecidedStrength != orig2.DecidedStrength || after2.Evidence != orig2.Evidence {
		t.Fatalf("provenance changed on idempotent re-mark: got %+v, want %+v", after2, orig2)
	}

	// 3. Reopening finding 2 to 'open' must fail closed and require fresh cross-family verification.
	re.exec(`UPDATE code_audit_findings SET state = 'open' WHERE audit_id = ? AND ordinal = 2`, re.audit)
	if err := re.reject(haiku, 2, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("re-rejection after reopen failed: %v", err)
	}
	g.mu.Lock()
	callsAfterReopen := len(g.bodies)
	g.mu.Unlock()
	if callsAfterReopen != callsAfterFirst+1 {
		t.Fatalf("reopened finding calls = %d, want %d (must re-verify)", callsAfterReopen, callsAfterFirst+1)
	}
}

// WP-2669 Wave 1 (Audit #5630.23, #5630.32, #5630.34): in model mode,
// writePRBody skips calling the LLM when deterministic publishability
// preconditions fail (merged PR, expired age, missing/duplicated Summary) and
// still calls the LLM and publishes for valid open PRs.
func TestPRBodyModelModeSkipsLLMWhenUnpublishable(t *testing.T) {
	e := newEnv(t)
	g := newShipForge()
	e.s.Forges = g
	llm := &fakeLLM{answer: `{"summary": "Tightens the redirect check so valid logins succeed."}`}
	e.s.LLM = llm
	if err := e.s.EnsureDefaultAI(e.ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetPRBodyMode(e.ctx, e.admin, PRBodyModel); err != nil {
		t.Fatal(err)
	}
	p := e.project(e.admin, "PRBodySkip", "")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.com"), Token: str("t")})
	if err != nil {
		t.Fatal(err)
	}
	e.forgePeople(f, "wp-bot")
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	iss := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Fix something"})
	agent := &Actor{User: e.admin.User, Agent: "anthropic/claude-opus-5-5"}
	open := func(head, msg, body string) *OpenPRResult {
		t.Helper()
		res, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
			Project:        p.Key,
			Head:           head,
			Title:          "Fix " + head,
			Body:           body,
			Issue:          iss.Key,
			Ready:          true,
			AllowDuplicate: true,
			BodyInputs:     &PRBodyInputs{Summary: msg, Message: msg, Commits: []string{msg}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Case 1: PR merged before writePRBodies runs.
	merged := open("merged-pr", "Merged already.", "## Summary\n\nMerged already.")
	if _, err := e.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged' WHERE id = ?`, merged.Pull.ID); err != nil {
		t.Fatal(err)
	}
	// Case 2: PR opened longer than prBodyPublishWithin ago.
	expired := open("expired-pr", "Too old.", "## Summary\n\nToo old.")
	oldAt := e.clockNow().Add(-prBodyPublishWithin - time.Minute).UnixMilli()
	if _, err := e.s.db.W.Exec(`UPDATE pr_bodies SET created_at = ? WHERE pr_id = ?`, oldAt, expired.Pull.ID); err != nil {
		t.Fatal(err)
	}
	// Case 3: Summary text appears twice in body (not unique).
	dupSum := open("dup-summary", "Repeated line.", "## Summary\n\nRepeated line.\n\nRepeated line.")

	before := len(llm.with("Summary"))
	e.s.writePRBodies(e.ctx)
	if after := len(llm.with("Summary")); after != before {
		t.Fatalf("unpublishable PR bodies called LLM %d times, want 0", after-before)
	}
	for _, id := range []int64{merged.Pull.ID, expired.Pull.ID, dupSum.Pull.ID} {
		var st string
		if err := e.s.db.R.QueryRow(`SELECT state FROM pr_bodies WHERE pr_id = ?`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != "skipped" {
			t.Errorf("pr %d pr_bodies.state = %q, want skipped", id, st)
		}
	}

	// Case 4: Valid open PR with unique Summary MUST still call LLM and publish.
	valid := open("valid-open", "Stop the redirect loop.", "## Summary\n\nStop the redirect loop.")
	e.s.writePRBodies(e.ctx)
	var st string
	var used int
	if err := e.s.db.R.QueryRow(`SELECT state, used FROM pr_bodies WHERE pr_id = ?`, valid.Pull.ID).Scan(&st, &used); err != nil {
		t.Fatal(err)
	}
	if st != "written" || used != 1 {
		t.Fatalf("valid open PR body: state=%q used=%d, want written/1", st, used)
	}
}

// WP-2669 Wave 1 (c11233, c11234): fallback chains record ai_calls telemetry
// under their feature task ("work_log", "goals") while human-facing reports
// (MeaningReport.LLM) accurately name the configured source task ("automation").
func TestWorkLogAndGoalMeaningTelemetryAttribution(t *testing.T) {
	e := newEnv(t)
	llm := &fakeLLM{answer: `{"items":[{"claim":"Fixed a race","file":"sched.go","outcome":"fixed"}]}`}
	e.s.LLM = llm
	name, kind, base := "OpenCode", "openai", "http://opencode:4096"
	prov, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "automation", prov.ID, "opencode/big-pickle", nil); err != nil {
		t.Fatal(err)
	}
	p := e.project(e.admin, "WLAttr", "")
	iss := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Test work log attribution"})
	res, err := e.s.db.W.Exec(`INSERT INTO work_log(project_id, issue_id, kind, state, read_state, body, created_at, updated_at)
		VALUES (?, ?, 'review', 'done', 'pending', 'Fixed a subtle race in sched.go after reviewing concurrency.', 1000, 1000)`, p.ID, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	wlID, _ := res.LastInsertId()
	if err := e.s.countReport(e.ctx, wlID); err != nil {
		t.Fatalf("countReport: %v", err)
	}
	var recordedTask string
	if err := e.s.db.R.QueryRow(`SELECT task FROM ai_calls ORDER BY id DESC LIMIT 1`).Scan(&recordedTask); err != nil {
		t.Fatalf("query ai_calls: %v", err)
	}
	if recordedTask != workLogAITask {
		t.Fatalf("ai_calls.task = %q, want %q", recordedTask, workLogAITask)
	}

	// c11234: when only "automation" is configured, meaningChainNow attributes
	// ai_calls to "goals" (ch.task) while MeaningReport.LLM accurately names
	// "the automation task's models" (ch.sourceTask).
	ch := e.s.meaningChainNow(e.ctx)
	if ch == nil || ch.task != goalSuggestTask || ch.sourceTask != "automation" {
		t.Fatalf("meaningChainNow = %+v, want task=%q sourceTask=%q", ch, goalSuggestTask, "automation")
	}
	rep, err := e.s.MeaningState(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("MeaningState: %v", err)
	}
	if rep.LLM != "the automation task's models" {
		t.Fatalf("MeaningReport.LLM = %q, want %q", rep.LLM, "the automation task's models")
	}
}

// WP-2669 Wave 1 (Audit #5630.19, #5630.31): runPeriodicFallbackAI tries
// chainTasks in order (verify_review -> automation), stops immediately on
// cancelled context, and attributes ai_calls under the caller's task name.
func TestRunPeriodicFallbackAIOrderAndAttribution(t *testing.T) {
	e := newEnv(t)
	llm := &errToggleLLM{
		fn: func(prompt string) (string, error) {
			return `{"ok": true}`, nil
		},
	}
	e.s.LLM = llm
	name, kind, base := "OpenCode", "openai", "http://opencode:4096"
	prov, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "automation", prov.ID, "opencode/big-pickle", nil); err != nil {
		t.Fatal(err)
	}

	// Cancelled context returns immediately without calling LLM.
	cctx, cancel := context.WithCancel(e.ctx)
	cancel()
	var out map[string]bool
	if _, err := e.s.runPeriodicFallbackAI(cctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "prompt", nil, &out); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}

	// With verify_review unconfigured and automation configured, falls back to
	// automation chain and records ai_calls.task = "periodic_verify".
	if _, err := e.s.runPeriodicFallbackAI(e.ctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "prompt", nil, &out); err != nil {
		t.Fatalf("runPeriodicFallbackAI: %v", err)
	}
	if !out["ok"] {
		t.Fatalf("decoded out = %+v, want ok=true", out)
	}
	var recordedTask string
	if err := e.s.db.R.QueryRow(`SELECT task FROM ai_calls ORDER BY id DESC LIMIT 1`).Scan(&recordedTask); err != nil {
		t.Fatalf("query ai_calls: %v", err)
	}
	if recordedTask != "periodic_verify" {
		t.Fatalf("ai_calls.task = %q, want periodic_verify", recordedTask)
	}
}
