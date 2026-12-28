package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

type staleDiffRefForge struct {
	*shipForge
	mu       sync.Mutex
	diffHead string
}

func (f *staleDiffRefForge) PRDiffHead(_ context.Context, _ *Forge, _ string, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.diffHead, nil
}

// WP-2669 Wave 1 (Audit #5630.3, #5629.10): reviewPR must validate checkDiffRef
// BEFORE running verifyFindings (so stale diff refs don't waste fix_check calls
// on retries), while still running verifyFindings BEFORE PRDiff so oversized PR
// diffs (errDiffTooLarge) still resolve fixed open findings.
func TestReviewPRVerifyFindingsOrderingAroundDiffRefAndOversizedDiff(t *testing.T) {
	se := newShipEnv(t, "github")
	se.gate("P2")
	sf := &staleDiffRefForge{shipForge: se.sg, diffHead: "1111111aaaa"}
	se.s.Forges = sf
	se.sg.fileAt["1111111aaaa:app/login.go"] = "line1\nif user != nil {\nline3\n"
	se.sg.fileAt["2222222bbbb:app/login.go"] = "line1\nif user == nil {\nline3\n"

	// Push 1 (H1): raises an open finding.
	se.pullHook("opened", testPR)
	if got := se.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review on H1: %+v", got)
	}

	// Push 2 (H2): diff ref is still stale at H1 while PR head is H2.
	// reviewPR must fail checkDiffRef and retry WITHOUT spending any fix_check LLM call.
	prH2 := testPR
	prH2.HeadSHA = "2222222bbbb"
	se.fg.setPR(se.f, "me/app", prH2, sampleDiff)
	se.sg.diffErr = map[string]error{prH2.HeadSHA: errDiffTooLarge}
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"verdict":"fixed","reason":"The comparison is now ==."}`
	se.llm.answers["opencode/nemotron-3-ultra-free"] = `{"verdict":"fixed","reason":"The comparison is now ==."}`

	beforeStale := len(se.llm.calls)
	se.pullHook("synchronize", prH2)
	got := se.drain()
	if len(got) != 1 || got[0].Status == "done" {
		t.Fatalf("stale diff ref run = %+v, want retry/error", got)
	}
	if len(se.llm.calls) != beforeStale {
		t.Fatalf("stale diff ref made %d fix_check LLM calls (%v), want 0", len(se.llm.calls)-beforeStale, se.llm.calls[beforeStale:])
	}
	if fs := se.findings(prH2.Number); len(fs) != 1 || fs[0].State != FindingOpen {
		t.Fatalf("finding should remain open while diff ref is stale: %+v", fs)
	}

	// Now advance diff ref to H2 while PRDiff still returns errDiffTooLarge.
	// The review itself is skipped as too large, yet verifyFindings MUST still
	// run and mark the fixed finding closed so the merge gate unblocks.
	sf.mu.Lock()
	sf.diffHead = prH2.HeadSHA
	sf.mu.Unlock()
	se.setClock(se.clockNow().Add(time.Hour))
	got = se.drain()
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

// WP-2669 Wave 1 (Audit #5630.8, #5629.3, #5629.4, #5629.16): repeated
// transient /v1/systemone gateway outages trip a temporary cooldown after
// exactly jevFailThreshold consecutive outage failures across both normal and
// surplus priorities; auth/route/validation errors and successes reset the
// consecutive counter, and cancelled caller contexts are uncounted.
func TestJevCircuitBreakerParksAfterConsecutiveOutageErrors(t *testing.T) {
	// Verify transient outage error classification boundaries (5629.3).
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
		{"401", &llmError{status: http.StatusUnauthorized}, false},
		{"403", &llmError{status: http.StatusForbidden}, false},
		{"404", &llmError{status: http.StatusNotFound}, false},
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

	// Non-outage errors (422, generic 403) between outages must reset the consecutive counter.
	j.mu.Lock()
	j.errBody = `{"error":{"message":"forbidden","type":"auth_error"}}`
	j.mu.Unlock()
	for _, nonOutageStatus := range []int{http.StatusUnprocessableEntity, http.StatusForbidden} {
		j.mu.Lock()
		j.status = http.StatusServiceUnavailable
		j.mu.Unlock()
		for range jevFailThreshold - 1 {
			_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
			var wait *aiWaitError
			if err == nil || errors.As(err, &wait) {
				t.Fatalf("pre-reset outage err = %v, want non-wait error", err)
			}
		}
		j.mu.Lock()
		j.status = nonOutageStatus
		j.mu.Unlock()
		if _, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false); err == nil {
			t.Fatalf("expected HTTP %d error", nonOutageStatus)
		}
	}

	// Success between outages must also reset the consecutive counter.
	j.mu.Lock()
	j.status = http.StatusServiceUnavailable
	j.mu.Unlock()
	for range jevFailThreshold - 1 {
		_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
		var wait *aiWaitError
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("after non-outage reset, outage err = %v, want non-wait error (counter was not reset)", err)
		}
	}
	j.mu.Lock()
	j.status = 0
	j.mu.Unlock()
	if _, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false); err != nil {
		t.Fatalf("interleaved success failed: %v", err)
	}

	// Send jevFailThreshold-1 outages, 1 in-flight cancelled context (reaching
	// /v1/systemone so decideGateway exercises its ctx.Err() != nil guard),
	// then the threshold outage -> must trip at exactly +jevFailThreshold
	// non-cancelled asks (c11452).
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
	var cancelReached atomic.Bool
	unblock := make(chan struct{})
	handlerDone := make(chan struct{})
	j.mu.Lock()
	j.onDecide = func(_ *http.Request) {
		defer close(handlerDone)
		cancelReached.Store(true)
		cancel()
		<-unblock
	}
	j.mu.Unlock()
	_, _, cancelErr := e.s.decideGateway(cctx, "task_safety", "hello", qs, false)
	close(unblock)
	<-handlerDone
	j.mu.Lock()
	j.onDecide = nil
	j.mu.Unlock()
	if !cancelReached.Load() {
		t.Fatal("in-flight cancel test never reached /v1/systemone")
	}
	var cancelWait *aiWaitError
	if !errors.Is(cancelErr, context.Canceled) || errors.As(cancelErr, &cancelWait) {
		t.Fatalf("in-flight cancelled call err = %v, want context.Canceled (not *aiWaitError)", cancelErr)
	}

	_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
	var wait *aiWaitError
	if !errors.As(err, &wait) {
		t.Fatalf("threshold failure err = %v, want *aiWaitError (in-flight cancel must not reset streak)", err)
	}
	askedAtTrip := j.asked()
	// beforeStreak + (jevFailThreshold-1) + 1 cancelled + 1 threshold ask.
	if askedAtTrip-beforeStreak != jevFailThreshold+1 {
		t.Fatalf("streak asks = %d, want %d (including 1 in-flight cancelled request)", askedAtTrip-beforeStreak, jevFailThreshold+1)
	}

	// Calls during cooldown across tasks AND across both normal and surplus
	// priorities must NOT hit /v1/systemone (Audit #5629.4).
	for _, tc := range []struct {
		task string
		ctx  context.Context
	}{
		{"task_safety", e.ctx},
		{"nitpicks", e.ctx},
		{"task_safety", withGatewayRouting(e.ctx, &gatewayRouting{priority: prioritySurplus})},
	} {
		_, _, err = e.s.decideGateway(tc.ctx, tc.task, "hello", qs, false)
		if !errors.As(err, &wait) {
			t.Fatalf("during cooldown (%s) err = %v, want *aiWaitError", tc.task, err)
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

// WP-2669 (c11451): a single momentary /v1/systemone blip hitting jevFailThreshold
// concurrent in-flight requests (such as decideAgain's 3 parallel samples) counts
// as one outage burst rather than immediately tripping the 10-minute cooldown,
// and a stale in-flight failure completing after a later recovery does not taint
// the post-recovery streak.
func TestJevCircuitBreakerDebouncesConcurrentBurstFailures(t *testing.T) {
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

	// Hold all jevFailThreshold concurrent requests inside /v1/systemone until
	// every goroutine is simultaneously in-flight, then release them into 503s.
	var arrived sync.WaitGroup
	arrived.Add(jevFailThreshold)
	release := make(chan struct{})
	j.mu.Lock()
	j.onDecide = func(_ *http.Request) {
		arrived.Done()
		<-release
	}
	j.mu.Unlock()

	errs := make([]error, jevFailThreshold)
	var done sync.WaitGroup
	for i := range jevFailThreshold {
		done.Add(1)
		go func(idx int) {
			defer done.Done()
			_, _, errs[idx] = e.s.decideGateway(e.ctx, "review_again", "hello", qs, false)
		}(i)
	}
	arrived.Wait()
	close(release)
	done.Wait()

	j.mu.Lock()
	j.onDecide = nil
	j.mu.Unlock()

	for i, err := range errs {
		var wait *aiWaitError
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("concurrent burst call %d err = %v, want non-wait error (single burst must not trip breaker)", i, err)
		}
	}

	// The burst counted as 1 consecutive failure, so jevFailThreshold-2 more
	// sequential failures still do not trip, and the next one does.
	for i := range jevFailThreshold - 2 {
		_, _, err := e.s.decideGateway(e.ctx, "review_again", "hello", qs, false)
		var wait *aiWaitError
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("post-burst sequential failure %d err = %v, want non-wait error", i+2, err)
		}
	}
	_, _, err := e.s.decideGateway(e.ctx, "review_again", "hello", qs, false)
	var wait *aiWaitError
	if !errors.As(err, &wait) {
		t.Fatalf("final sequential failure err = %v, want *aiWaitError", err)
	}

	// After cooldown, a slow in-flight failure that started BEFORE a later
	// call succeeded must NOT increment the post-recovery failure count.
	e.setClock(e.clockNow().Add(jevFailCooldown + time.Minute))
	slowStarted := make(chan struct{}, 1)
	unblockSlow := make(chan struct{})
	var firstReq sync.Once
	j.mu.Lock()
	j.onDecide = func(_ *http.Request) {
		isSlow := false
		firstReq.Do(func() { isSlow = true })
		if !isSlow {
			return
		}
		slowStarted <- struct{}{}
		<-unblockSlow
		j.mu.Lock()
		j.status = http.StatusServiceUnavailable
		j.mu.Unlock()
	}
	j.mu.Unlock()

	var slowErr error
	var slowWG sync.WaitGroup
	slowWG.Add(1)
	go func() {
		defer slowWG.Done()
		_, _, slowErr = e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
	}()
	<-slowStarted
	j.mu.Lock()
	j.status = 0
	j.mu.Unlock()
	if _, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false); err != nil {
		t.Fatalf("recovery call failed: %v", err)
	}
	close(unblockSlow)
	slowWG.Wait()
	j.mu.Lock()
	j.onDecide = nil
	j.status = http.StatusServiceUnavailable
	j.mu.Unlock()
	if slowErr == nil || errors.As(slowErr, &wait) {
		t.Fatalf("stale slow call err = %v, want non-wait 503", slowErr)
	}
	for i := range jevFailThreshold - 1 {
		_, _, err := e.s.decideGateway(e.ctx, "task_safety", "hello", qs, false)
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("post-stale outage %d tripped early: %v", i+1, err)
		}
	}

	// Audit #5747.2: a parallel decideAgain wave whose first sample fails fast
	// BEFORE siblings even enter decideGateway / snapshot failEpoch must still
	// count as a single outage wave (never tripping on one wave).
	e.s.resetJevFailures(e.s.gatewayWith(e.ctx, GatewayDecide))
	waveCtx := withJevBurst(e.ctx)
	for i := range jevFailThreshold {
		_, _, err := e.s.decideGateway(waveCtx, "review_again", "hello", qs, false)
		if err == nil || errors.As(err, &wait) {
			t.Fatalf("fast-fail wave sample %d err = %v, want non-wait 503 (single wave must count once)", i+1, err)
		}
	}
	// Two more distinct waves bring total to jevFailThreshold and trip.
	_, _, err = e.s.decideGateway(withJevBurst(e.ctx), "review_again", "hello", qs, false)
	if err == nil || errors.As(err, &wait) {
		t.Fatalf("second distinct wave err = %v, want non-wait 503", err)
	}
	_, _, err = e.s.decideGateway(withJevBurst(e.ctx), "review_again", "hello", qs, false)
	if !errors.As(err, &wait) {
		t.Fatalf("third distinct wave err = %v, want *aiWaitError", err)
	}
}

// WP-2669 Wave 1 (Audit #5630.23, #5630.32, #5629.5, #5629.17, #5629.22): in
// model mode, writePRBody skips calling the LLM when deterministic
// publishability preconditions fail (merged PR, expired age, missing/duplicated
// Summary) and still calls the LLM and publishes on the forge for both open and
// draft PRs.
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
	open := func(head, msg, body string, ready bool) *OpenPRResult {
		t.Helper()
		res, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
			Project:        p.Key,
			Head:           head,
			Title:          "Fix " + head,
			Body:           body,
			Issue:          iss.Key,
			Ready:          ready,
			AllowDuplicate: true,
			BodyInputs:     &PRBodyInputs{Summary: msg, Message: msg, Commits: []string{msg}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Case 1: PR merged before writePRBodies runs.
	merged := open("merged-pr", "Merged already.", "## Summary\n\nMerged already.", true)
	if _, err := e.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged' WHERE id = ?`, merged.Pull.ID); err != nil {
		t.Fatal(err)
	}
	// Case 2: PR opened longer than prBodyPublishWithin ago.
	expired := open("expired-pr", "Too old.", "## Summary\n\nToo old.", true)
	oldAt := e.clockNow().Add(-prBodyPublishWithin - time.Minute).UnixMilli()
	if _, err := e.s.db.W.Exec(`UPDATE pr_bodies SET created_at = ? WHERE pr_id = ?`, oldAt, expired.Pull.ID); err != nil {
		t.Fatal(err)
	}
	// Case 3: Summary text appears twice in body (not unique).
	dupSum := open("dup-summary", "Repeated line.", "## Summary\n\nRepeated line.\n\nRepeated line.", true)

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

	// Case 4 & 5: Valid open PR and valid draft PR MUST still call LLM and publish on forge.
	validOpen := open("valid-open", "Stop the redirect loop.", "## Summary\n\nStop the redirect loop.", true)
	validDraft := open("valid-draft", "Stop the draft loop.", "## Summary\n\nStop the draft loop.", false)
	e.s.writePRBodies(e.ctx)
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"open", validOpen.Pull.ID},
		{"draft", validDraft.Pull.ID},
	} {
		var st string
		var used int
		if err := e.s.db.R.QueryRow(`SELECT state, used FROM pr_bodies WHERE pr_id = ?`, tc.id).Scan(&st, &used); err != nil {
			t.Fatal(err)
		}
		if st != "written" || used != 1 {
			t.Fatalf("valid %s PR body: state=%q used=%d, want written/1", tc.name, st, used)
		}
	}
	if len(g.bodyEdits) != 2 || !strings.Contains(g.bodyEdits[0], "Tightens the redirect check") || !strings.Contains(g.bodyEdits[1], "Tightens the redirect check") {
		t.Fatalf("forge bodyEdits = %q, want 2 published edits", g.bodyEdits)
	}
}

// WP-2669 Wave 1 (c11234, Audit #5629.18): fallback chains record ai_calls
// telemetry under their feature task ("work_log", "goals") while human-facing
// reports (MeaningState.LLM) accurately name the configured source task.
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
	var readBy string
	if err := e.s.db.R.QueryRow(`SELECT read_by FROM work_log WHERE id = ?`, wlID).Scan(&readBy); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readBy, "big-pickle") {
		t.Fatalf("work_log.read_by = %q, want model name", readBy)
	}

	// Direct automation fallback: meaningChainNow attributes ai_calls to "goals"
	// (ch.task) while MeaningState.LLM accurately names "the automation task's models".
	ch := e.s.meaningChainNow(e.ctx)
	if ch == nil || ch.gateway || ch.task != goalSuggestTask || ch.sourceTask != "automation" {
		t.Fatalf("meaningChainNow (direct) = %+v, want gateway=false task=%q sourceTask=%q", ch, goalSuggestTask, "automation")
	}
	rep, err := e.s.MeaningState(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("MeaningState: %v", err)
	}
	if rep.LLM != "the automation task's models" {
		t.Fatalf("MeaningState.LLM = %q, want %q", rep.LLM, "the automation task's models")
	}

	// Gateway branch: meaningChainNow sets gateway=true and keeps task="goals".
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: "http://gateway.test", APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	gwCh := e.s.meaningChainNow(e.ctx)
	if gwCh == nil || !gwCh.gateway || gwCh.task != goalSuggestTask || gwCh.sourceTask != goalSuggestTask {
		t.Fatalf("meaningChainNow (gateway) = %+v, want gateway=true task=%q sourceTask=%q", gwCh, goalSuggestTask, goalSuggestTask)
	}
}

// WP-2669 Wave 1 (Audit #5630.19, #5630.31, #5629.9, #5629.11):
// runPeriodicFallbackAI tries chainTasks in order, falls through from failing
// verify_review to automation, skips automation when verify_review succeeds,
// honors cancelled contexts, attributes ai_calls to the caller's task name, and
// names real configurable tasks when no chain is configured.
func TestRunPeriodicFallbackAIOrderAndAttribution(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var calls []string
	var failVerify bool
	llm := &errToggleLLM{}
	llm.fn = func(prompt string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, prompt)
		if failVerify && len(calls) == 1 {
			return "", errors.New("verify_review model down")
		}
		return `{"ok": true}`, nil
	}
	e.s.LLM = llm

	// 1. Unconfigured chains return an error naming real configurable tasks (5629.9).
	var out map[string]bool
	_, err := e.s.runPeriodicFallbackAI(e.ctx, "periodic_review", []string{"automation"}, "sys", "p0", nil, &out)
	if err == nil || !strings.Contains(err.Error(), "Automations") || strings.Contains(err.Error(), "periodic_review") {
		t.Fatalf("unconfigured periodic_review err = %v, want mention of Automations", err)
	}

	// Configure both verify_review and automation chains.
	name, kind, base := "OpenCode", "openai", "http://opencode:4096"
	prov, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "verify_review", prov.ID, "opencode/verify-model", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "automation", prov.ID, "opencode/auto-model", nil); err != nil {
		t.Fatal(err)
	}

	// 2. Cancelled context returns immediately without calling LLM, and an
	// in-flight cancellation during the first chain stops fallback to the second.
	mu.Lock()
	calls = nil
	mu.Unlock()
	cctx, cancel := context.WithCancel(e.ctx)
	cancel()
	if _, err := e.s.runPeriodicFallbackAI(cctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "cancel", nil, &out); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}
	mu.Lock()
	preCancelCalls := len(calls)
	mu.Unlock()
	if preCancelCalls != 0 {
		t.Fatalf("pre-cancelled ctx made %d LLM calls, want 0", preCancelCalls)
	}

	cctx2, cancel2 := context.WithCancel(e.ctx)
	origFn := llm.fn
	llm.fn = func(prompt string) (string, error) {
		mu.Lock()
		calls = append(calls, prompt)
		mu.Unlock()
		cancel2()
		return "", errors.New("verify_review aborted mid-flight")
	}
	_, err = e.s.runPeriodicFallbackAI(cctx2, "periodic_verify", []string{"verify_review", "automation"}, "sys", "cancel-mid", nil, &out)
	llm.fn = origFn
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight cancel err = %v, want context.Canceled", err)
	}
	mu.Lock()
	midCancelCalls := len(calls)
	calls = nil
	mu.Unlock()
	if midCancelCalls != 1 {
		t.Fatalf("in-flight cancel made %d LLM calls, want 1 (must not fall back to automation)", midCancelCalls)
	}

	// 3. When verify_review succeeds, automation is never called and ai_calls records periodic_verify.
	model, err := e.s.runPeriodicFallbackAI(e.ctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "verify-ok", nil, &out)
	if err != nil || !strings.Contains(model, "verify-model") {
		t.Fatalf("verify_review success: model=%q err=%v", model, err)
	}
	mu.Lock()
	okCalls := len(calls)
	mu.Unlock()
	if okCalls != 1 {
		t.Fatalf("verify_review success made %d LLM calls, want 1", okCalls)
	}
	var recordedTask string
	if err := e.s.db.R.QueryRow(`SELECT task FROM ai_calls ORDER BY id DESC LIMIT 1`).Scan(&recordedTask); err != nil {
		t.Fatal(err)
	}
	if recordedTask != "periodic_verify" {
		t.Fatalf("ai_calls.task = %q, want periodic_verify", recordedTask)
	}

	// 4. When verify_review fails, falls through to automation and still records periodic_verify.
	mu.Lock()
	calls = nil
	failVerify = true
	mu.Unlock()
	model, err = e.s.runPeriodicFallbackAI(e.ctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "verify-fallback", nil, &out)
	if err != nil || !strings.Contains(model, "auto-model") {
		t.Fatalf("verify_review fallback: model=%q err=%v", model, err)
	}
	if err := e.s.db.R.QueryRow(`SELECT task FROM ai_calls ORDER BY id DESC LIMIT 1`).Scan(&recordedTask); err != nil {
		t.Fatal(err)
	}
	if recordedTask != "periodic_verify" {
		t.Fatalf("fallback ai_calls.task = %q, want periodic_verify", recordedTask)
	}

	// 5. Single-chain ["automation"] for periodic_review works and records periodic_review.
	mu.Lock()
	calls = nil
	failVerify = false
	mu.Unlock()
	model, err = e.s.runPeriodicFallbackAI(e.ctx, "periodic_review", []string{"automation"}, "sys", "periodic-single", nil, &out)
	if err != nil || !strings.Contains(model, "auto-model") {
		t.Fatalf("single-chain periodic_review: model=%q err=%v", model, err)
	}
	if err := e.s.db.R.QueryRow(`SELECT task FROM ai_calls ORDER BY id DESC LIMIT 1`).Scan(&recordedTask); err != nil {
		t.Fatal(err)
	}
	if recordedTask != "periodic_review" {
		t.Fatalf("periodic_review ai_calls.task = %q, want periodic_review", recordedTask)
	}
}

func TestRunPeriodicFallbackAIUsesNeverPaidGatewayRouting(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var seen []map[string]any
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model   string         `json:"model"`
			Routing map[string]any `json:"routing"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, body.Routing)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"free-model","choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
	}))
	defer gw.Close()

	e.s.LLM = &httpLLM{http: EgressPolicy{AllowLoopback: true}.Client(10 * time.Second)}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}

	var out map[string]bool
	if _, err := e.s.runPeriodicFallbackAI(e.ctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "verify", map[string]any{"type": "object"}, &out); err != nil {
		t.Fatalf("periodic_verify: %v", err)
	}
	if _, err := e.s.runPeriodicFallbackAI(e.ctx, "periodic_review", []string{"automation"}, "sys", "review", map[string]any{"type": "object"}, &out); err != nil {
		t.Fatalf("periodic_review: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("gateway calls = %d, want 2", len(seen))
	}
	for i, rt := range seen {
		if rt["paid"] != "never" {
			t.Errorf("call[%d] routing = %+v, want paid=never", i, rt)
		}
	}

	// Runner-side periodic jobs configured with opencode/openllms/* must set
	// GatewayPaid="never" so openLLMsRoutingProxy enforces free-only routing,
	// while purpose routes (review-verify, review, code) also enforce
	// GatewayWeakest=reviewFloorBar and bare opencode leaves both empty.
	marshalCases := []struct {
		name        string
		choice      periodicreview.ModelChoice
		wantWeakest string
		wantPaid    string
	}{
		{
			name:        "opencode_openllms_review_verify",
			choice:      periodicreview.ModelChoice{CLI: "opencode", Model: "openllms/review-verify"},
			wantWeakest: reviewFloorBar,
			wantPaid:    "never",
		},
		{
			name:        "opencode_openllms_free",
			choice:      periodicreview.ModelChoice{CLI: "opencode", Model: "openllms/free"},
			wantWeakest: "",
			wantPaid:    "never",
		},
		{
			name:        "opencode_bare",
			choice:      periodicreview.ModelChoice{CLI: "opencode", Model: ""},
			wantWeakest: "",
			wantPaid:    "",
		},
	}
	for _, tc := range marshalCases {
		t.Run(tc.name, func(t *testing.T) {
			rawJob, err := marshalPeriodicAgentJob(
				tc.choice,
				"verify", "https://git.example.com/me/app.git", "", AgentRead, false, false,
			)
			if err != nil {
				t.Fatalf("marshalPeriodicAgentJob(%+v): %v", tc.choice, err)
			}
			var job AgentJob
			if err := json.Unmarshal(rawJob, &job); err != nil {
				t.Fatalf("unmarshal periodic job: %v", err)
			}
			if job.GatewayWeakest != tc.wantWeakest {
				t.Errorf("marshalPeriodicAgentJob(%+v) GatewayWeakest = %q, want %q", tc.choice, job.GatewayWeakest, tc.wantWeakest)
			}
			if job.GatewayPaid != tc.wantPaid {
				t.Errorf("marshalPeriodicAgentJob(%+v) GatewayPaid = %q, want %q", tc.choice, job.GatewayPaid, tc.wantPaid)
			}
		})
	}
}

func TestPeriodicFallbackAIFreeOnlyNoModelAtBarIsolatesParkAndAdvancesChain(t *testing.T) {
	e := newEnv(t)
	var verifyHits, autoHits atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == gatewayVerifyRoute {
			verifyHits.Add(1)
			w.Header().Set("Retry-After", "600")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no free verify model"}}`))
			return
		}
		autoHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"free-fast","choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
	}))
	defer gw.Close()

	e.s.LLM = &httpLLM{http: EgressPolicy{AllowLoopback: true}.Client(10 * time.Second)}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)

	var out map[string]bool
	if _, err := e.s.runPeriodicFallbackAI(e.ctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "verify-1", map[string]any{"type": "object"}, &out); err != nil {
		t.Fatalf("first periodic_verify: %v", err)
	}
	if verifyHits.Load() != 1 || autoHits.Load() != 1 {
		t.Fatalf("first run hits = (verify=%d, auto=%d), want (1, 1)", verifyHits.Load(), autoHits.Load())
	}
	// Shared review-verify,free askPark and normalWaits must remain completely unpoisoned.
	if w := e.s.askParkedTask(pid, gatewayVerifyRoute+","+gatewayFreeRoute, "", "verify_review"); w != nil {
		t.Fatalf("periodic_verify free-only no_model_at_bar poisoned shared verify_review askPark: %+v", w)
	}
	if e.s.normalWaits(pid) {
		t.Fatal("periodic_verify free-only no_model_at_bar flipped normalWaits(pid) to true")
	}
	// Second periodic_verify during Retry-After must back off verify_review without hammering upstream,
	// while still falling through to automation cleanly.
	if _, err := e.s.runPeriodicFallbackAI(e.ctx, "periodic_verify", []string{"verify_review", "automation"}, "sys", "verify-2", map[string]any{"type": "object"}, &out); err != nil {
		t.Fatalf("second periodic_verify: %v", err)
	}
	if verifyHits.Load() != 1 || autoHits.Load() != 2 {
		t.Fatalf("second run hits = (verify=%d, auto=%d), want (1, 2)", verifyHits.Load(), autoHits.Load())
	}
}
