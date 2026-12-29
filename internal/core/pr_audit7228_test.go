package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type hookLLM struct {
	inner  LLM
	onCall func(model, prompt string)
}

func (h *hookLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return h.inner.Models(ctx, p)
}

func (h *hookLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	if h.onCall != nil {
		h.onCall(model, prompt)
	}
	return h.inner.Complete(ctx, p, model, system, prompt, schema)
}

type faultyCloseForge struct {
	*closeForge
	getPRErr  error
	prDiffErr error
	closeWait chan struct{}
}

func (f *faultyCloseForge) GetPR(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
	if f.getPRErr != nil {
		return nil, f.getPRErr
	}
	return f.closeForge.GetPR(ctx, fg, repo, number)
}

func (f *faultyCloseForge) PRDiff(ctx context.Context, fg *Forge, repo string, pr *ForgePR) (string, error) {
	if f.prDiffErr != nil {
		return "", f.prDiffErr
	}
	return f.closeForge.PRDiff(ctx, fg, repo, pr)
}

func (f *faultyCloseForge) ClosePR(ctx context.Context, fg *Forge, repo string, number int) error {
	if f.closeWait != nil {
		<-f.closeWait
	}
	return f.closeForge.ClosePR(ctx, fg, repo, number)
}

type errDraftForge struct {
	*draftToggleForge
	toggleErr error
	editErr   error
}

func (f *errDraftForge) SetPRDraft(ctx context.Context, fg *Forge, repo string, number int, cleanTitle string, draft bool) error {
	if f.toggleErr != nil {
		return f.toggleErr
	}
	return f.draftToggleForge.SetPRDraft(ctx, fg, repo, number, cleanTitle, draft)
}

func (f *errDraftForge) EditPRTitle(ctx context.Context, fg *Forge, repo string, number int, title string) error {
	if f.editErr != nil {
		return f.editErr
	}
	return f.draftToggleForge.EditPRTitle(ctx, fg, repo, number, title)
}

func setupAudit7228CloseEnv(t *testing.T, num int, sha string) (*shipEnv, *closeForge, *PullRequest) {
	t.Helper()
	se := newShipEnv(t, "github")
	cf := &closeForge{shipForge: se.sg}
	se.s.Forges = cf
	se.noWaits()
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forge_people SET person_only = 0 WHERE forge_id = ?`, se.f.ID); err != nil {
		t.Fatalf("mark forge_people shared: %v", err)
	}
	fp := ForgePR{
		Number:  num,
		Title:   "Audit 7228 PR",
		Body:    "Implements widget sync cache.",
		Author:  "robin",
		URL:     "https://github.com/me/app/pull/" + itoa(num),
		HeadRef: "feat-" + itoa(num),
		BaseRef: "main",
		HeadSHA: sha,
		State:   "open",
	}
	se.fg.setPR(se.f, "me/app", fp, sampleDiff)
	se.pullHook("opened", fp)
	se.s.Wait()
	p, err := se.s.CreateAIProvider(se.ctx, se.admin, AIProviderInput{
		Name: ptr("Assessors"), Kind: ptr("openai"), BaseURL: ptr("https://api.example.com/v1"), APIKey: ptr("sk-test"),
	})
	if err != nil {
		t.Fatalf("CreateAIProvider: %v", err)
	}
	if err := se.s.SetAITask(se.ctx, se.admin, "review", p.ID, "claude-sonnet-5-5", []ChainModel{
		{ProviderID: p.ID, Model: "gemini-4-neon"},
	}); err != nil {
		t.Fatalf("SetAITask: %v", err)
	}
	return se, cf, se.pr(num)
}

func TestAudit7228Regressions(t *testing.T) {
	t.Run("7228.1: close-review Request survives session prompt, SessionEnd, and ExpireRequests", func(t *testing.T) {
		se, _, pr := setupAudit7228CloseEnv(t, 401, "aaaa4010001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Needs human sign-off."}`

		now := se.s.nowMS()
		res, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, title, state, started_at, last_seen_at)
			 VALUES (?, 'box', 'sess-7228-1', 'antigravity', 'google/antigravity', 'gemini-4-neon', 'test', 'working', ?, ?)`,
			se.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		sessID, _ := res.LastInsertId()
		neon := agentActorFor(se.admin, "google/antigravity")
		neon.Session = sessID

		held, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #401 because its workaround appears obsolete.",
		})
		if err != nil || held.Closed || held.RequestCode == "" {
			t.Fatalf("ClosePullRequest = %+v, %v; want held with RequestCode", held, err)
		}

		// Simulate a later user prompt, SessionEnd, and the quiet sweep.
		if _, err := se.s.SessionHook(se.ctx, neon, []HookEvent{
			{Event: "UserPromptSubmit", SessionID: "sess-7228-1", Machine: "box", CLI: "antigravity", Prompt: "next prompt"},
			{Event: "SessionEnd", SessionID: "sess-7228-1", Machine: "box", CLI: "antigravity"},
		}); err != nil {
			t.Fatalf("SessionHook: %v", err)
		}
		if _, err := se.s.ExpireRequests(se.ctx); err != nil {
			t.Fatalf("ExpireRequests: %v", err)
		}

		req, err := se.s.GetRequest(se.ctx, se.admin, held.RequestCode, 0)
		if err != nil {
			t.Fatalf("GetRequest: %v", err)
		}
		if req.State != RequestOpen {
			t.Fatalf("close-review Request state after prompt/SessionEnd/sweep = %q, want %q", req.State, RequestOpen)
		}
		// Person can still decide the Request.
		if _, err := se.s.DecideRequest(se.ctx, se.admin, held.RequestCode, RequestDecision{
			Decision: "answer",
			Answers:  []Answer{{Choices: []string{prCloseChoiceKeepOpen}}},
		}); err != nil {
			t.Fatalf("DecideRequest after SessionEnd failed: %v", err)
		}
	})

	t.Run("7228.2: free-text answer containing Close pull request without selecting choice does not close PR", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 402, "aaaa4020001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Check with person."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		held, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #402 because it looks duplicated.",
		})
		if err != nil || held.Closed || held.RequestCode == "" {
			t.Fatalf("ClosePullRequest = %+v, %v", held, err)
		}

		if _, err := se.s.DecideRequest(se.ctx, se.admin, held.RequestCode, RequestDecision{
			Decision: "answer",
			Text:     "No, do not Close pull request yet — fix the comments first.",
		}); err != nil {
			t.Fatalf("DecideRequest free-text: %v", err)
		}
		se.s.Wait()

		if got := se.pr(402).State; got == "closed" {
			t.Fatalf("PR #402 was closed by free-text 'do not Close pull request' answer")
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge ClosePR called on free-text negative answer: %v", cf.closedNumbers())
		}
		var dec string
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT decision FROM pr_close_requests WHERE pr_id = ?`, pr.ID).Scan(&dec); err != nil {
			t.Fatal(err)
		}
		if dec != "keep_open" {
			t.Fatalf("pr_close_requests.decision = %q, want keep_open", dec)
		}
	})

	t.Run("7228.3: approving old close Request after new commits were pushed does not close new head", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 403, "aaaa4030001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Wait for review."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		held, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #403 at head A because build fails.",
		})
		if err != nil || held.Closed || held.RequestCode == "" {
			t.Fatalf("ClosePullRequest = %+v, %v", held, err)
		}

		// Request body should name the assessed head SHA.
		req, err := se.s.GetRequest(se.ctx, se.admin, held.RequestCode, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(req.Body, short("aaaa4030001")) {
			t.Fatalf("close Request body missing assessed head %s:\n%s", short("aaaa4030001"), req.Body)
		}

		// Push new commit head B before person approves the old Request.
		fpB := *se.sg.prs[mk(se.f, "me/app", 403)]
		fpB.HeadSHA = "bbbb4030002"
		se.fg.setPR(se.f, "me/app", fpB, sampleDiff)
		se.pullHook("synchronize", fpB)
		se.s.Wait()

		if _, err := se.s.DecideRequest(se.ctx, se.admin, held.RequestCode, RequestDecision{
			Decision: "answer",
			Answers:  []Answer{{Choices: []string{prCloseChoiceApprove}}},
		}); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()

		if got := se.pr(403).State; got == "closed" {
			t.Fatalf("PR #403 was closed on stale close Request after head moved to bbbb4030002")
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge ClosePR called on stale head: %v", cf.closedNumbers())
		}
		reqAfter, err := se.s.GetRequest(se.ctx, se.admin, held.RequestCode, 0)
		if err != nil {
			t.Fatal(err)
		}
		if reqAfter.Error == "" {
			t.Fatalf("expected Request.Error to report stale head refusal")
		}
	})

	t.Run("7228.4 and 7228.11: approved close failure and unresolvable decider record Request error and pr.close.failed audit", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 404, "aaaa4040001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Check person."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		held, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #404 because it is obsolete.",
		})
		if err != nil || held.Closed || held.RequestCode == "" {
			t.Fatalf("ClosePullRequest = %+v, %v", held, err)
		}

		// Forge fails when person approves close.
		cf.closeErr = errors.New("forge 503 unavailable")
		if _, err := se.s.DecideRequest(se.ctx, se.admin, held.RequestCode, RequestDecision{
			Decision: "answer",
			Answers:  []Answer{{Choices: []string{prCloseChoiceApprove}}},
		}); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()

		reqAfter, err := se.s.GetRequest(se.ctx, se.admin, held.RequestCode, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(reqAfter.Error, "forge 503") {
			t.Fatalf("Request.Error after failed approved close = %q, want forge 503 error", reqAfter.Error)
		}
		var dec string
		_ = se.s.db.R.QueryRowContext(se.ctx, `SELECT decision FROM pr_close_requests WHERE pr_id = ?`, pr.ID).Scan(&dec)
		if dec != "close_failed" {
			t.Fatalf("pr_close_requests.decision = %q, want close_failed", dec)
		}
		var failedAudits int
		_ = se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.close.failed' AND target_id = ?`, pr.ID).Scan(&failedAudits)
		if failedAudits != 1 {
			t.Fatalf("pr.close.failed audit rows = %d, want 1", failedAudits)
		}

		// 7228.11 / 7228.22: disabled decided_by user must record close_failed + Request.Error instead of silently dropping.
		cf.closeErr = nil
		fp2 := *se.sg.prs[mk(se.f, "me/app", 404)]
		fp2.Number = 405
		fp2.URL = "https://github.com/me/app/pull/405"
		fp2.HeadRef = "feat-405"
		fp2.HeadSHA = "aaaa4050001"
		se.fg.setPR(se.f, "me/app", fp2, sampleDiff)
		se.pullHook("opened", fp2)
		se.s.Wait()
		pr2 := se.pr(405)

		held2, err := se.s.ClosePullRequest(se.ctx, neon, pr2.ID, ClosePRInput{
			Reason: "Proposing to close PR #405 because superseded externally.",
		})
		if err != nil || held2.RequestCode == "" {
			t.Fatalf("ClosePullRequest #405 = %+v, %v", held2, err)
		}
		req2, err := se.s.GetRequest(se.ctx, se.admin, held2.RequestCode, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate an answer event with a disabled decided_by and non-person actor.
		disabledUser, err := se.s.CreateUser(se.ctx, SystemActor(), CreateUserInput{
			Username: "exeditor", Email: "ex@example.com", Password: "correct horse battery",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 1 WHERE id = ?`, disabledUser.ID); err != nil {
			t.Fatal(err)
		}
		payJSON, _ := json.Marshal(requestPayload{Answers: []Answer{{Choices: []string{prCloseChoiceApprove}}}})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE requests SET state = ?, payload = ?, decided_by = ? WHERE id = ?`,
			RequestAnswered, string(payJSON), disabledUser.ID, req2.ID); err != nil {
			t.Fatal(err)
		}
		se.s.onPRCloseRequestAnswered(se.ctx, neon, &Event{
			Kind: EvRequestUpdated,
			Data: map[string]any{"request": req2.ID, "state": RequestAnswered},
		})
		se.s.Wait()

		var dec2, reqErr2 string
		_ = se.s.db.R.QueryRowContext(se.ctx, `SELECT decision FROM pr_close_requests WHERE request_id = ?`, req2.ID).Scan(&dec2)
		_ = se.s.db.R.QueryRowContext(se.ctx, `SELECT error FROM requests WHERE id = ?`, req2.ID).Scan(&reqErr2)
		if dec2 != "close_failed" || reqErr2 == "" {
			t.Fatalf("disabled decider: decision=%q error=%q; want close_failed + non-empty error", dec2, reqErr2)
		}
	})

	t.Run("7228.5: head pushed during close assessment refuses close instead of closing new head", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 406, "aaaa4060001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Looks obsolete."}`

		var pushedOnce sync.Once
		se.s.LLM = &hookLLM{
			inner: se.s.LLM,
			onCall: func(_, _ string) {
				pushedOnce.Do(func() {
					fpNew := *se.sg.prs[mk(se.f, "me/app", 406)]
					fpNew.HeadSHA = "bbbb4060002"
					se.fg.setPR(se.f, "me/app", fpNew, sampleDiff)
					_, _ = se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET head_sha = ? WHERE id = ?`, "bbbb4060002", pr.ID)
				})
			},
		}

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		_, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Closing obsolete PR #406 before new fix commit arrived.",
		})
		if !IsInvalid(err) || !strings.Contains(err.Error(), "head moved") {
			t.Fatalf("ClosePullRequest when head moved mid-assessment err = %v, want invalid mentioning head moved", err)
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge ClosePR called despite head moving mid-assessment: %v", cf.closedNumbers())
		}
		if got := se.pr(406).State; got == "closed" {
			t.Fatalf("PR #406 marked closed despite head moving mid-assessment")
		}
	})

	t.Run("7228.6: agent withdrawing held close Request cannot retry close on same head", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 407, "aaaa4070001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Keep open for now."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		held, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "First attempt to close PR #407 while still debatable.",
		})
		if err != nil || held.Closed || held.RequestCode == "" {
			t.Fatalf("first ClosePullRequest = %+v, %v", held, err)
		}

		// Agent withdraws its own held close Request.
		if _, err := se.s.WithdrawRequest(se.ctx, neon, held.RequestCode, "withdrawing to rephrase"); err != nil {
			t.Fatalf("WithdrawRequest: %v", err)
		}

		// Even if assessor would now approve, retrying close on the same head must be refused.
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Rephrased sounds good."}`
		if _, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Rephrased second attempt to close PR #407 on the exact same head.",
		}); !IsInvalid(err) {
			t.Fatalf("retry after agent withdrew close Request err = %v, want invalid", err)
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge ClosePR called after withdraw-and-retry: %v", cf.closedNumbers())
		}
	})

	t.Run("7228.7 and 7228.17: Forgejo manual SetPRDraft disarms/clears wip_auto and ready writes one accurate audit", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()
		fp := ForgePR{
			Number:  408,
			Title:   "WIP: Forgejo draft-first PR",
			Author:  "robin",
			URL:     "https://git.example.com/me/app/pulls/408",
			HeadRef: "feat-408",
			BaseRef: "main",
			HeadSHA: "aaaa4080001",
			State:   "draft",
			wipAuto: true,
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(408)
		// Mark a failing check so draft checks are NOT green.
		se.sg.setChecks(fp.HeadSHA, CommitCheck{ID: 10, Name: "ci (pull_request)", State: CheckFailed})

		// 7228.17: manual SetPRDraft(false) writes ONE pr.ready audit under actor, NOT "draft checks green" under Waypoint.
		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if _, err := se.s.SetPRDraft(se.ctx, neon, pr.ID, false); err != nil {
			t.Fatalf("SetPRDraft(false): %v", err)
		}
		rows, err := se.s.db.R.QueryContext(se.ctx, `SELECT actor, detail FROM audit_log WHERE action = 'pr.ready' AND target_id = ?`, pr.ID)
		if err != nil {
			t.Fatal(err)
		}
		var readyAudits []string
		for rows.Next() {
			var a, d string
			_ = rows.Scan(&a, &d)
			readyAudits = append(readyAudits, a+": "+d)
		}
		rows.Close()
		if len(readyAudits) != 1 {
			t.Fatalf("manual Forgejo SetPRDraft(false) emitted %d pr.ready audit rows (%v), want 1", len(readyAudits), readyAudits)
		}
		if strings.Contains(readyAudits[0], "draft checks green") {
			t.Fatalf("manual Forgejo SetPRDraft(false) audit falsely claimed draft checks green: %q", readyAudits[0])
		}

		// 7228.7: arm and queue the wip_auto PR, then call SetPRDraft(true).
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET wip_auto = 1, armed_at = ?, queued_at = ? WHERE id = ?`, now, now, pr.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.SetPRDraft(se.ctx, neon, pr.ID, true); err != nil {
			t.Fatalf("SetPRDraft(true): %v", err)
		}
		after := se.pr(408)
		if after.State != "draft" || after.WipAuto || after.ArmedAt != nil || after.QueuedAt != nil {
			t.Fatalf("after manual SetPRDraft(true): state=%q wipAuto=%v armed=%v queued=%v; want draft, wipAuto=false, disarmed, unqueued",
				after.State, after.WipAuto, after.ArmedAt, after.QueuedAt)
		}
		// Merge line readyForUpdate must NOT promote a manually drafted PR back to open.
		if promoted := se.s.readyForUpdate(se.ctx, after); promoted {
			t.Fatalf("readyForUpdate promoted manually drafted PR back to open")
		}
		if got := se.pr(408).State; got != "draft" {
			t.Fatalf("PR #408 state after readyForUpdate = %q, want draft", got)
		}
	})

	t.Run("7228.8, 7228.9, 7228.33: recordPR reconciles closed, draft, and label state after forge-first write drift", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.start(pr)
		be.s.Wait()
		now := be.s.nowMS()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, queued_at = ? WHERE id = ?`, now, now, pr.ID); err != nil {
			t.Fatal(err)
		}

		// Simulate forge labels + draft change succeeded while local DB missed the write, then sync reconciles.
		fp := *be.sg.prs[mk(be.f, "me/app", pr.Number)]
		fp.State = "draft"
		fp.Labels = []string{"needs-design", "ci-urgent"}
		if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &fp, false); err != nil {
			t.Fatalf("recordPR draft+labels: %v", err)
		}
		mid := be.pr(pr.Number)
		if mid.State != "draft" || len(mid.Labels) != 2 {
			t.Fatalf("recordPR did not reconcile draft/labels: state=%q labels=%v", mid.State, mid.Labels)
		}

		// Simulate forge close succeeded while local DB still had armed/queued/babysat state, then sync reconciles.
		fp.State = "closed"
		if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &fp, false); err != nil {
			t.Fatalf("recordPR closed: %v", err)
		}
		be.s.Wait()
		closedPR := be.pr(pr.Number)
		if closedPR.State != "closed" || closedPR.ArmedAt != nil || closedPR.QueuedAt != nil {
			t.Fatalf("recordPR did not reconcile closed/armed/queued: state=%q armed=%v queued=%v",
				closedPR.State, closedPR.ArmedAt, closedPR.QueuedAt)
		}
		if b := be.babysit(); b != nil && b.Active {
			t.Fatalf("active babysit was not stopped after recordPR reconciled closed state: %+v", b)
		}
	})

	t.Run("7228.10 and 7228.13: StopBabysit enforces competence floor; restarting keeps comment hold", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.sg.setNotes(PRNote{ID: "701", Kind: "comment", Author: "carol", Body: "Fix bug.", At: time.Now()})
		pr := be.open()
		be.start(pr)
		be.s.Wait()

		// Sub-floor agent (haiku) must be refused StopBabysit and audited.
		haiku := agentActorFor(be.admin, "anthropic/claude-haiku-5-5")
		if _, err := be.s.StopBabysit(be.ctx, haiku, pr.ID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("haiku StopBabysit err = %v, want ErrForbidden", err)
		}
		if b := be.babysit(); b == nil || !b.Active {
			t.Fatalf("babysit stopped despite sub-floor refusal: %+v", b)
		}
		var refused int
		_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.competence.refused' AND target_id = ?`, pr.ID).Scan(&refused)
		if refused != 1 {
			t.Fatalf("pr.competence.refused audit rows for StopBabysit = %d, want 1", refused)
		}

		// Competent agent succeeds, holds review comments, and restarting preserves the hold.
		neon := agentActorFor(be.admin, "google/gemini-4-neon-high")
		if _, err := be.s.StopBabysit(be.ctx, neon, pr.ID); err != nil {
			t.Fatalf("competent StopBabysit: %v", err)
		}
		if !be.s.babysitBlocks(be.ctx, pr.ID) {
			t.Fatalf("babysitBlocks = false after competent agent StopBabysit")
		}
		// 7228.13 regression check: restarting an agent-stopped babysit keeps babysitBlocks true while active and after another agent stop.
		restarted, err := be.s.StartBabysit(be.ctx, neon, pr.ID, BabysitInput{Via: "cli"})
		if err != nil {
			t.Fatalf("restart babysit: %v", err)
		}
		if !be.s.babysitBlocks(be.ctx, pr.ID) {
			t.Fatalf("babysitBlocks = false while restarted babysit is active")
		}
		// Waypoint ending the restarted run itself waives nothing either.
		row, err := be.s.prByID(be.ctx, be.s.db.R, pr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.endBabysit(be.ctx, restarted, row, BabysitStopped, "closed without merging"); err != nil {
			t.Fatalf("endBabysit: %v", err)
		}
		if !be.s.babysitBlocks(be.ctx, pr.ID) {
			t.Fatalf("babysitBlocks = false after Waypoint ended the restarted babysit")
		}
		if _, err := be.s.StartBabysit(be.ctx, neon, pr.ID, BabysitInput{Via: "cli"}); err != nil {
			t.Fatalf("restart babysit again: %v", err)
		}
		if _, err := be.s.StopBabysit(be.ctx, neon, pr.ID); err != nil {
			t.Fatalf("second agent StopBabysit: %v", err)
		}
		if !be.s.babysitBlocks(be.ctx, pr.ID) {
			t.Fatalf("babysitBlocks = false after second agent StopBabysit")
		}
	})

	t.Run("7228.16: close assessor prompt flags unavailable PR description and diff when forge reads fail", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 409, "aaaa4090001")
		fcf := &faultyCloseForge{
			closeForge: cf,
			getPRErr:   errors.New("forge getpr 502"),
			prDiffErr:  errors.New("forge diff 502"),
		}
		se.s.Forges = fcf
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Cannot verify without PR body or diff."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if _, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #409 while forge GetPR is returning 502.",
		}); err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}

		se.llm.mu.Lock()
		var prompt string
		for _, p := range se.llm.prompts {
			if strings.Contains(p, "Proposed closure of pull request me/app#409") {
				prompt = p
				break
			}
		}
		se.llm.mu.Unlock()
		if !strings.Contains(strings.ToLower(prompt), "unavailable") {
			t.Fatalf("expected close assessor prompt to disclose unavailable PR description/diff, got:\n%s", prompt)
		}
	})

	t.Run("7228.20: SetPRDraft forge error leaves local state untouched and GitHub draft:true direction works", func(t *testing.T) {
		seGH := newShipEnv(t, "github")
		seGH.noWaits()
		fpGH := ForgePR{
			Number:  410,
			Title:   "GitHub Draft Direction PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/410",
			HeadRef: "feat-410",
			BaseRef: "main",
			HeadSHA: "aaaa4100001",
			State:   "draft",
		}
		seGH.fg.setPR(seGH.f, "me/app", fpGH, sampleDiff)
		seGH.pullHook("opened", fpGH)
		seGH.s.Wait()
		prGH := seGH.pr(410)

		dtf := &draftToggleForge{shipForge: seGH.sg}
		edf := &errDraftForge{draftToggleForge: dtf, toggleErr: errors.New("github graphql 502")}
		seGH.s.Forges = edf
		neon := agentActorFor(seGH.admin, "google/gemini-4-neon-high")

		// Forge error must return error and leave local state as draft.
		if _, err := seGH.s.SetPRDraft(seGH.ctx, neon, prGH.ID, false); err == nil {
			t.Fatalf("expected error on GitHub SetPRDraft failure")
		}
		if got := seGH.pr(410).State; got != "draft" {
			t.Fatalf("state changed to %q despite GitHub SetPRDraft error", got)
		}

		// Clear error: undraft (false) then draft (true) must both record exact toggle directions.
		edf.toggleErr = nil
		if d, err := seGH.s.SetPRDraft(seGH.ctx, neon, prGH.ID, false); err != nil || d.State != "open" {
			t.Fatalf("GitHub undraft = %+v, %v", d, err)
		}
		if d, err := seGH.s.SetPRDraft(seGH.ctx, neon, prGH.ID, true); err != nil || d.State != "draft" {
			t.Fatalf("GitHub draft = %+v, %v", d, err)
		}
		if len(dtf.toggles) != 2 || dtf.toggles[0] != false || dtf.toggles[1] != true {
			t.Fatalf("GitHub toggles = %v, want [false true]", dtf.toggles)
		}
	})

	t.Run("7228.21: ChangePullRequestLabels refuses closed PR, Outside PR, empty input, and churn/unarmed automerge guards", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()
		fp := ForgePR{
			Number:  411,
			Title:   "Label Guards PR",
			Author:  "robin",
			URL:     "https://git.example.com/me/app/pulls/411",
			HeadRef: "feat-411",
			BaseRef: "main",
			HeadSHA: "aaaa4110001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(411)
		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")

		// Empty add/remove refused.
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{}); !IsInvalid(err) {
			t.Fatalf("empty labels err = %v, want invalid", err)
		}

		// Outside PR refused.
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET outside = 1 WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Add: []string{"bug"}}); err == nil {
			t.Fatalf("expected error labeling Outside PR")
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET outside = 0 WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}

		// Closed PR refused.
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Add: []string{"bug"}}); !IsInvalid(err) {
			t.Fatalf("closed PR label err = %v, want invalid", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'open' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}

		// Pre-PR review unarmed block prevents adding automerge label as agent.
		now := se.s.nowMS()
		beforePR := `{"repo":"me/app","branch":"feat-411","unchecked_post_check":true}`
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO work_log(project_id, kind, state, before_pr, created_at, updated_at)
			 VALUES (?, 'review', 'done', ?, ?, ?)`,
			se.p.ID, beforePR, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Add: []string{automergeLabel}}); !IsInvalid(err) {
			t.Fatalf("automerge label with unarmed review block err = %v, want invalid", err)
		}

		// Active churn hold prevents adding automerge label as agent.
		be := newBabysitEnv(t)
		churnPR := be.open()
		seedJobHunt376Churn(t, be, churnPR, 10, be.clockNow().Add(-3*time.Hour))
		neonChurn := agentActorFor(be.admin, "google/gemini-4-neon-high")
		if _, err := be.s.ChangePullRequestLabels(be.ctx, neonChurn, churnPR.ID, ChangePRLabelsInput{Add: []string{automergeLabel}}); !IsInvalid(err) || !strings.Contains(err.Error(), "CHURN") {
			t.Fatalf("automerge label during churn hold err = %v, want invalid mentioning CHURN", err)
		}
	})

	t.Run("7228.24: concurrent ClosePullRequest calls execute forge close and audit only once", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 412, "aaaa4120001")
		gate := make(chan struct{})
		fcf := &faultyCloseForge{closeForge: cf, closeWait: gate}
		se.s.Forges = fcf

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, errs[idx] = se.s.ClosePullRequest(se.ctx, se.admin, pr.ID, ClosePRInput{Reason: "concurrent close"})
			}(i)
		}
		// Give both goroutines a moment to enter ClosePullRequest before releasing the forge call.
		time.Sleep(40 * time.Millisecond)
		close(gate)
		wg.Wait()

		okCount, invalidCount := 0, 0
		for _, err := range errs {
			if err == nil {
				okCount++
			} else if IsInvalid(err) {
				invalidCount++
			} else {
				t.Fatalf("unexpected error in concurrent ClosePullRequest: %v", err)
			}
		}
		if okCount != 1 || invalidCount != 1 {
			t.Fatalf("concurrent ClosePullRequest outcomes: ok=%d invalid=%d errs=%v; want 1 ok and 1 invalid", okCount, invalidCount, errs)
		}
		if got := len(cf.closedNumbers()); got != 1 {
			t.Fatalf("forge ClosePR called %d times, want 1", got)
		}
		var closeAudits int
		_ = se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.close' AND target_id = ?`, pr.ID).Scan(&closeAudits)
		if closeAudits != 1 {
			t.Fatalf("pr.close audit rows = %d, want 1", closeAudits)
		}
	})
}
