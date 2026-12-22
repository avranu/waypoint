package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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
	if outH3.checked != 0 {
		t.Fatalf("H3 verifyFindings.checked = %d, want 0", outH3.checked)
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

// WP-2669 Wave 1: reviewPR must validate the PR diff ref and size BEFORE
// running verifyFindings so errDiffTooLarge skips never burn fix_check calls.
func TestReviewPRSkipsVerifyFindingsOnOversizedDiff(t *testing.T) {
	se := newShipEnv(t, "github")
	se.gate("P2")
	se.sg.fileAt["1111111aaaa:app/login.go"] = "line1\nif user != nil {\nline3\n"
	se.sg.fileAt["2222222bbbb:app/login.go"] = "line1\nif user == nil {\nline3\n"

	// Push 1 (H1): raises an open finding.
	se.pullHook("opened", testPR)
	if got := se.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review on H1: %+v", got)
	}

	// Push 2 (H2): PRDiff returns errDiffTooLarge.
	prH2 := testPR
	prH2.HeadSHA = "2222222bbbb"
	se.fg.setPR(se.f, "me/app", prH2, sampleDiff)
	se.sg.diffErr = map[string]error{prH2.HeadSHA: errDiffTooLarge}

	beforeCalls := len(se.llm.calls)
	se.pullHook("synchronize", prH2)
	got := se.drain()
	if len(got) != 1 || got[0].Status != "skipped" || !strings.Contains(got[0].Summary, "too large") {
		t.Fatalf("oversized H2 review: %+v", got)
	}
	if len(se.llm.calls) != beforeCalls {
		t.Fatalf("oversized diff skip made %d LLM calls (%v), want 0", len(se.llm.calls)-beforeCalls, se.llm.calls[beforeCalls:])
	}
}

// WP-2669 Wave 1: repeated /v1/systemone gateway outages (HTTP 5xx, 403, 404,
// timeout) must trip a temporary cooldown after jevFailThreshold consecutive
// failures so subsequent decisions do not hammer a broken endpoint.
func TestJevCircuitBreakerParksAfterConsecutiveOutageErrors(t *testing.T) {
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

	// First 2 outage failures return the underlying error (transient hiccups retry).
	for i := range jevFailThreshold - 1 {
		if _, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false); err == nil {
			t.Fatalf("attempt %d: expected error", i+1)
		}
	}
	if j.asked() != jevFailThreshold-1 {
		t.Fatalf("asked = %d, want %d", j.asked(), jevFailThreshold-1)
	}

	// Cancelled caller context must NOT count toward the outage breaker.
	cctx, cancel := context.WithCancel(e.ctx)
	cancel()
	_, _, _ = e.s.decideGateway(cctx, "task_safety", "hello", qs, false)

	// 3rd consecutive outage failure trips the breaker and parks jev-latest.
	_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
	var wait *aiWaitError
	if !isAs(err, &wait) {
		t.Fatalf("threshold failure err = %v, want *aiWaitError", err)
	}
	askedAtTrip := j.asked()

	// 4th call during cooldown must NOT hit /v1/systemone at all.
	_, _, err = e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
	if !isAs(err, &wait) {
		t.Fatalf("during cooldown err = %v, want *aiWaitError", err)
	}
	if j.asked() != askedAtTrip {
		t.Fatalf("cooldown bypassed: asked %d -> %d", askedAtTrip, j.asked())
	}

	// After cooldown elapses and /v1/systemone recovers, calls succeed and reset the counter.
	j.mu.Lock()
	j.status = 0
	j.mu.Unlock()
	e.setClock(e.clockNow().Add(jevFailCooldown + time.Minute))
	ans, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
	if err != nil || len(ans) != 1 {
		t.Fatalf("after cooldown recovery: ans=%+v err=%v", ans, err)
	}
}

func isAs[T any](err error, target *T) bool {
	if err == nil {
		return false
	}
	// Avoid importing errors twice in helpers; use standard errors.As.
	type aser interface{ As(any) bool }
	if e, ok := err.(T); ok {
		*target = e
		return true
	}
	if a, ok := err.(aser); ok {
		return a.As(target)
	}
	return false
}

// WP-2669 Wave 1: verifyNewIn must partition findings by reviewer model so a
// mixed-reviewer PR does not combine unrelated exclude lists in one gateway call.
func TestVerifyNewInPartitionsBatchesByReviewerModel(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var excludes [][]string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body capturedGatewayCall
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		excludes = append(excludes, slices.Clone(body.Exclude))
		mu.Unlock()
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", map[string]any{
			"verdicts": []map[string]any{
				{"n": 1, "verdict": "keep", "reason": "real bug", "line": 2, "severity": "high", "claim": "a() misses error check"},
				{"n": 2, "verdict": "keep", "reason": "real bug", "line": 3, "severity": "high", "claim": "b() misses nil check"},
			},
		})
	}))
	defer ts.Close()

	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: ts.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	chain := []ChainModel{{ProviderID: pid, Model: gatewayReviewRoute}}

	fg := newShipForge()
	f := &Forge{ID: 1, Kind: "github"}
	fg.fileAt["aaaa1111:a.go"] = "package p\nfunc a() {}\nfunc b() {}\n"
	files := []fileDiff{{path: "a.go", text: "@@ -1,2 +1,3 @@\n+func b() {}\n"}}
	found := []Finding{
		{File: "a.go", Line: 2, Severity: "high", Claim: "a() misses error check", Model: "claude-sonnet-5-5"},
		{File: "a.go", Line: 3, Severity: "high", Claim: "b() misses nil check", Model: "gemini-4-neon"},
	}

	res := e.s.verifyNew(e.ctx, chain, f, fg, "acme/app", "aaaa1111", found, files)
	if len(res.kept) != 2 {
		t.Fatalf("kept = %d, want 2", len(res.kept))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(excludes) != 2 {
		t.Fatalf("gateway verify calls = %d, want 2 (one per reviewer model); excludes=%v", len(excludes), excludes)
	}
	if !slices.Contains(excludes[0], "claude-sonnet-5-5") || slices.Contains(excludes[0], "gemini-4-neon") {
		t.Errorf("batch 0 exclude = %v, want only claude-sonnet-5-5 excluded", excludes[0])
	}
	if !slices.Contains(excludes[1], "gemini-4-neon") || slices.Contains(excludes[1], "claude-sonnet-5-5") {
		t.Errorf("batch 1 exclude = %v, want only gemini-4-neon excluded", excludes[1])
	}
}

// WP-2669 Wave 1: re-marking an already-rejected audit finding must not spend
// another cross-family LLM verification call.
func TestAuditRejectionSkipsLLMForAlreadyRejectedFinding(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")

	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"a.go:4 acquires mu.Lock()"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	haiku := re.session("claude-haiku-5-5", "high")
	if err := re.reject(haiku, 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("first rejection failed: %v", err)
	}
	g.mu.Lock()
	callsAfterFirst := len(g.bodies)
	g.mu.Unlock()
	if callsAfterFirst != 1 {
		t.Fatalf("first rejection calls = %d, want 1", callsAfterFirst)
	}

	// Second idempotent rejection call on the already-rejected finding must make 0 LLM calls.
	if err := re.reject(haiku, 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("second rejection failed: %v", err)
	}
	g.mu.Lock()
	callsAfterSecond := len(g.bodies)
	g.mu.Unlock()
	if callsAfterSecond != callsAfterFirst {
		t.Fatalf("already-rejected finding made %d extra verifier LLM calls, want 0", callsAfterSecond-callsAfterFirst)
	}
}

// WP-2669 Wave 1: in model mode, writePRBody must skip calling the LLM when
// deterministic publishability preconditions (age window, PR open state, or
// unique Summary anchor) already fail.
func TestPRBodyModelModeSkipsLLMWhenUnpublishable(t *testing.T) {
	e := newEnv(t)
	g := newShipForge()
	e.s.Forges = g
	llm := &fakeLLM{answer: `{"summary": "Should never be requested."}`}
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
	open := func(head, msg string) *OpenPRResult {
		t.Helper()
		res, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
			Project:        p.Key,
			Head:           head,
			Title:          "Fix " + head,
			Body:           "## Summary\n\n" + msg,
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
	merged := open("merged-pr", "Merged already.")
	if _, err := e.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged' WHERE id = ?`, merged.Pull.ID); err != nil {
		t.Fatal(err)
	}
	// Case 2: PR opened longer than prBodyPublishWithin ago.
	expired := open("expired-pr", "Too old.")
	oldAt := e.clockNow().Add(-prBodyPublishWithin - time.Minute).UnixMilli()
	if _, err := e.s.db.W.Exec(`UPDATE pr_bodies SET created_at = ? WHERE pr_id = ?`, oldAt, expired.Pull.ID); err != nil {
		t.Fatal(err)
	}

	before := len(llm.with("Summary"))
	e.s.writePRBodies(e.ctx)
	if after := len(llm.with("Summary")); after != before {
		t.Fatalf("unpublishable PR bodies called LLM %d times, want 0", after-before)
	}
	for _, id := range []int64{merged.Pull.ID, expired.Pull.ID} {
		var st string
		if err := e.s.db.R.QueryRow(`SELECT state FROM pr_bodies WHERE pr_id = ?`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != "skipped" {
			t.Errorf("pr %d pr_bodies.state = %q, want skipped", id, st)
		}
	}
}

// WP-2669 Wave 1: an objective with both --check and --judge must block on
// BlockedTouched BEFORE dispatching an LLM judge audit when a round modified
// the check's own files, and dispatch the judge only after a person accepts.
func TestObjectiveCheckThenJudgeBlocksOnTouchedBeforeAskingJudge(t *testing.T) {
	o := newObjEnv(t)
	task := o.task("Export with check and judge")
	o.set(task.Key, ObjectiveInput{
		Check:    ptrOf("./scripts/test.sh"),
		Until:    ptrOf("pass"),
		Judge:    ptrOf("The export handles every column type."),
		JudgeBar: ptrOf("high"),
	})
	o.read(ObjectiveJobResult{Head: shaA, Reading: passed(false)})
	o.work()
	o.worked(task.Key)

	// Round 1 passes the check, but touched scripts/test.sh -> must block on
	// BlockedTouched with ZERO judge audit dispatched.
	o.read(ObjectiveJobResult{Head: shaB, Base: shaA, Reading: passed(true), Touched: []string{"scripts/test.sh"}})
	ob := o.obj(task.Key)
	if ob.Phase != PhaseBlocked || ob.PhaseWhy != BlockedTouched {
		t.Fatalf("after touched check: phase=%q why=%q, want blocked/touched", ob.Phase, ob.PhaseWhy)
	}
	if ob.verifyAudit != nil {
		t.Fatalf("judge audit was dispatched despite BlockedTouched: %v", *ob.verifyAudit)
	}
	o.noJob()

	// Once a person accepts the touched check reading, the judge audit runs.
	if _, err := o.s.ObjectiveGo(o.ctx, o.admin, task.Key, ObjectiveAccept); err != nil {
		t.Fatalf("ObjectiveAccept: %v", err)
	}
	o.judged("Every column type is handled.")
	ob = o.obj(task.Key)
	if ob.State != ObjectiveMet {
		t.Fatalf("after accept + judge pass: state=%q phase=%q, want met", ob.State, ob.Phase)
	}
}

// WP-2669 Wave 1: pure question requests without attached files must not attach
// multi-turn repository browsing tools.
func TestRequestReviewToolsSkippedForPureQuestions(t *testing.T) {
	r := newReqEnv(t)
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'git', 'https://git.example.com', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"main": "aaaa111122223333"},
		files:         map[string]map[string]string{"aaaa111122223333": {"README.md": "hi\n"}},
	}

	qReq := r.ask(RequestInput{
		Project:   r.p.Key,
		Kind:      RequestQuestion,
		Title:     "Should we use SQLite or Postgres for the audit cache?",
		Body:      "We need to choose between embedded SQLite and an external Postgres instance for caching.",
		Questions: []Question{{Question: "Which storage backend should we prefer for local installs?"}},
	})
	loadedQ, err := r.s.loadRequestForReview(r.ctx, qReq.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tc := r.s.requestReviewTools(r.ctx, loadedQ); tc != nil {
		t.Fatalf("expected nil repo tools for pure question request, got %+v", tc)
	}
}

// WP-2669 Wave 1: structured own-review markdown reports are parsed
// deterministically by countByRules without calling an LLM, while unstructured
// prose reports still fall back to the LLM and record ai_calls under "work_log".
func TestWorkLogStructuredReportAndTelemetryAttribution(t *testing.T) {
	report := strings.Join([]string{
		"## Adversarial Review",
		"",
		"### Fixed",
		"- `internal/core/verify.go:143`: compare against checkedSHA before headSHA",
		"- `internal/core/pulls.go:1686`: run verifyFindings after diff validation",
		"",
		"### Rejected",
		"- `internal/core/pulls.go:1788`: high-severity non-defect filter kept intentionally",
		"",
		"### Open",
		"- None",
	}, "\n")

	items, ok := countByRules(report)
	if !ok {
		t.Fatalf("expected structured report to parse deterministically")
	}
	if len(items) != 3 {
		t.Fatalf("items = %+v, want 3", items)
	}
	if items[0].Outcome != "fixed" || items[0].File != "internal/core/verify.go" {
		t.Errorf("item[0] = %+v", items[0])
	}
	if items[1].Outcome != "fixed" || items[1].File != "internal/core/pulls.go" {
		t.Errorf("item[1] = %+v", items[1])
	}
	if items[2].Outcome != "rejected" || items[2].File != "internal/core/pulls.go" {
		t.Errorf("item[2] = %+v", items[2])
	}

	// Unstructured / ambiguous prose or fenced code must still fall back to LLM.
	for _, ambiguous := range []string{
		"## Fixed\n- something\n\nAlso noticed another issue in foo.go.",
		"## Fixed\n```go\n// - fake bullet\n```\n- real item",
		"Found two issues:\n- a nil map\n- an off-by-one",
	} {
		if got, ok := countByRules(ambiguous); ok {
			t.Errorf("ambiguous report unexpectedly matched rules: %q -> %+v", ambiguous, got)
		}
	}

	// Telemetry attribution: when only "automation" is configured, countReport's
	// LLM fallback must record ai_calls.task = "work_log" (not "automation").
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
}
