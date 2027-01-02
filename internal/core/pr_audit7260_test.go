package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAudit7260Regressions(t *testing.T) {
	t.Run("7260.1: pr_close_assess sets safetyFloor and perRequestExclude so no_model_at_bar does not park shared review route", func(t *testing.T) {
		var mu sync.Mutex
		var gotRouting map[string]any
		var gotExclude any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.HasPrefix(r.Header.Get("X-Request-ID"), "wp-pr-close-") {
				mu.Lock()
				if rt, ok := body["routing"].(map[string]any); ok {
					gotRouting = rt
				}
				gotExclude = body["exclude"]
				mu.Unlock()
			}
			w.Header().Set("Retry-After", "600")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no model at bar under exclude"}}`))
		}))
		t.Cleanup(srv.Close)

		se := newShipEnv(t, "github")
		cf := &closeForge{shipForge: se.sg}
		se.s.Forges = cf
		se.s.LLM = gatewayClient()
		se.noWaits()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forge_people SET person_only = 0 WHERE forge_id = ?`, se.f.ID); err != nil {
			t.Fatal(err)
		}
		if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
			BaseURL:    srv.URL,
			APIKey:     "olm_test",
			Extensions: GatewayExtensions,
		}); err != nil {
			t.Fatal(err)
		}
		gwID := se.s.gatewayID(se.ctx)
		if err := se.s.SetAITask(se.ctx, se.admin, "review", gwID, "review", []ChainModel{{ProviderID: gwID, Model: "free"}}); err != nil {
			t.Fatal(err)
		}
		// Keep task_safety pointed at our local httptest gateway so request safety screening doesn't dial opencode.
		if err := se.s.SetAITask(se.ctx, se.admin, "task_safety", gwID, "free", nil); err != nil {
			t.Fatal(err)
		}

		fp := ForgePR{
			Number:  501,
			Title:   "Gateway park check PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/501",
			HeadRef: "feat-501",
			BaseRef: "main",
			HeadSHA: "aaaa5010001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(501)

		// Weak agent triggers flagship bar + anthropic exclude against shared review,free gateway chain.
		haiku := agentActorFor(se.admin, "anthropic/claude-haiku-5-5")
		res, err := se.s.ClosePullRequest(se.ctx, haiku, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #501 while gateway returns no_model_at_bar.",
		})
		if err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}
		if res.Closed {
			t.Fatalf("expected PR to stay open when assessor unavailable")
		}
		mu.Lock()
		rt, ex := gotRouting, gotExclude
		mu.Unlock()
		if rt == nil || ex == nil {
			t.Fatalf("expected pr_close_assess gateway routing + exclude headers, got routing=%v exclude=%v", rt, ex)
		}
		if w := se.s.aiWait(se.ctx, gwID, "review,free"); w != nil {
			t.Fatalf("shared review,free gateway route was parked by pr_close_assess no_model_at_bar: %+v", w)
		}
		if se.s.normalWaits(gwID) {
			t.Fatalf("normalWaits(gwID) flipped true after pr_close_assess no_model_at_bar")
		}
	})

	t.Run("7260.2: WAYPOINT_AGENT=none (AgentEnv=true, Agent='') cannot bypass MergePR agent guards", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		se.policy(MergePolicyInput{AutoMerge: ptr(false)})

		fp := ForgePR{
			Number:  502,
			Title:   "Merge-by-hand bypass check PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/502",
			HeadRef: "feat-502",
			BaseRef: "main",
			HeadSHA: "aaaa5020001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(502)
		se.sg.setChecks(fp.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
		se.s.refreshPRChecks(se.ctx, pr.ID)
		se.s.Wait()

		now := se.s.nowMS()
		row, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, title, state, started_at, last_seen_at)
			 VALUES (?, 'box', 'sess-7260-2', 'claude', 'anthropic/claude-code', 'claude-opus-5-5', 'test', 'working', ?, ?)`,
			se.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		sessID, _ := row.LastInsertId()

		// Simulate WAYPOINT_AGENT=none inside a coding-agent shell with a competent session.
		stealthAgent := &Actor{
			User:     se.admin.User,
			Agent:    "",
			AgentEnv: "anthropic/claude-code",
			Session:  sessID,
		}
		if _, err := se.s.MergePR(se.ctx, stealthAgent, pr.ID, MergeInput{}); !IsInvalid(err) || !strings.Contains(err.Error(), "by hand") {
			t.Fatalf("MergePR with Agent='' AgentEnv=true err = %v, want invalid mentioning 'by hand'", err)
		}
		if res, err := se.s.MergePR(se.ctx, stealthAgent, pr.ID, MergeInput{WhenReady: true}); err != nil || !res.ByHand {
			t.Fatalf("MergePR WhenReady with Agent='' AgentEnv=true = %+v, %v; want ByHand=true", res, err)
		}
	})

	t.Run("7260.3 and 7260.20: assessAgentPRClose hides draft/private issues and filePRCloseRequest still files Request", func(t *testing.T) {
		se, _, pr := setupAudit7228CloseEnv(t, 503, "aaaa5030001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Hold for review."}`

		// Non-admin project editor who can edit se.p, but CANNOT view privateProj or drafts.
		editorUser, err := se.s.CreateUser(se.ctx, SystemActor(), CreateUserInput{
			Username: "editor7260", Email: "ed7260@example.com", Password: "correct horse battery",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := se.s.SetMember(se.ctx, se.admin, se.p.Key, editorUser.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		privProj, err := se.s.CreateProject(se.ctx, se.admin, ProjectInput{Name: ptr("SecretProj")})
		if err != nil {
			t.Fatal(err)
		}

		// Create a draft issue in se.p AND a private-project issue in privProj, linked to PR #503.
		draftIss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "SECRET_DRAFT_TITLE_7260", Draft: true})
		if err != nil {
			t.Fatal(err)
		}
		privIss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: privProj.Key, Title: "SECRET_PRIVATE_TITLE_7260"})
		if err != nil {
			t.Fatal(err)
		}
		now := se.s.nowMS()
		for _, iss := range []*IssueDetail{draftIss, privIss} {
			if _, err := se.s.db.W.ExecContext(se.ctx,
				`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
				 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
				iss.ID, pr.URL, pr.Repo, pr.Number, pr.Title, now); err != nil {
				t.Fatal(err)
			}
		}

		editorAgent := &Actor{
			User:  editorUser,
			Agent: "google/gemini-4-neon-high",
		}
		res, err := se.s.ClosePullRequest(se.ctx, editorAgent, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #503 after checking linked state.",
		})
		if err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}
		if res.Closed {
			t.Fatalf("expected PR #503 held")
		}
		if res.RequestCode == "" || res.Warning != "" {
			t.Fatalf("expected close Request filed cleanly even when linked issue is draft/private, got code=%q warn=%q", res.RequestCode, res.Warning)
		}

		se.llm.mu.Lock()
		var prompt string
		for _, p := range se.llm.prompts {
			if strings.Contains(p, "Proposed closure of pull request me/app#503") {
				prompt = p
				break
			}
		}
		se.llm.mu.Unlock()
		if strings.Contains(prompt, "SECRET_DRAFT_TITLE_7260") || strings.Contains(prompt, "SECRET_PRIVATE_TITLE_7260") {
			t.Fatalf("assessor prompt leaked draft or private-project issue:\n%s", prompt)
		}
	})

	t.Run("7260.4: SetPRDraft(true) suppresses armByLabel on automerge-labeled PR and clears wip_auto on already-draft PR", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()
		fp := ForgePR{
			Number:  504,
			Title:   "Automerge labeled open PR",
			Author:  "robin",
			URL:     "https://git.example.com/me/app/pulls/504",
			HeadRef: "feat-504",
			BaseRef: "main",
			HeadSHA: "aaaa5040001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(504)
		// Arm via MergePR (armed_label=0) and give it the automerge label.
		if _, err := se.s.MergePR(se.ctx, se.admin, pr.ID, MergeInput{WhenReady: true}); err != nil {
			t.Fatal(err)
		}
		fp.Labels = []string{automergeLabel}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		if _, err := se.s.recordPR(se.ctx, se.f, "me/app", &fp, false); err != nil {
			t.Fatal(err)
		}

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if _, err := se.s.SetPRDraft(se.ctx, neon, pr.ID, true); err != nil {
			t.Fatalf("SetPRDraft(true): %v", err)
		}
		// Feed resulting draft webhook (still carrying automerge label) into recordPR.
		fp.State = "draft"
		fp.Title = "WIP: Automerge labeled open PR"
		if _, err := se.s.recordPR(se.ctx, se.f, "me/app", &fp, true); err != nil {
			t.Fatal(err)
		}
		if got := se.pr(504); got.ArmedAt != nil {
			t.Fatalf("drafted PR with automerge label was re-armed by recordPR/armByLabel")
		}

		// Case 2: already-draft Forgejo wip_auto=1 armed PR must clear wip_auto and disarm on SetPRDraft(true).
		fp2 := ForgePR{
			Number:  505,
			Title:   "WIP: Already draft wip_auto PR",
			Author:  "robin",
			URL:     "https://git.example.com/me/app/pulls/505",
			HeadRef: "feat-505",
			BaseRef: "main",
			HeadSHA: "aaaa5050001",
			State:   "draft",
			wipAuto: true,
		}
		se.fg.setPR(se.f, "me/app", fp2, sampleDiff)
		se.pullHook("opened", fp2)
		se.s.Wait()
		pr2 := se.pr(505)
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET wip_auto = 1, armed_at = ?, queued_at = ? WHERE id = ?`, now, now, pr2.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.SetPRDraft(se.ctx, neon, pr2.ID, true); err != nil {
			t.Fatalf("SetPRDraft(true) on already-draft wip_auto PR: %v", err)
		}
		after2 := se.pr(505)
		if after2.WipAuto || after2.ArmedAt != nil || after2.QueuedAt != nil {
			t.Fatalf("already-draft wip_auto PR stayed wipAuto=%v armed=%v queued=%v after SetPRDraft(true)", after2.WipAuto, after2.ArmedAt, after2.QueuedAt)
		}
	})

	t.Run("7260.5: ClosePullRequest fails closed if pre-close forge GetPR fails", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 506, "aaaa5060001")
		fcf := &faultyCloseForge{
			closeForge: cf,
			getPRErr:   context.DeadlineExceeded,
		}
		se.s.Forges = fcf

		if _, err := se.s.ClosePullRequest(se.ctx, se.admin, pr.ID, ClosePRInput{
			Reason:          "Approved close for head aaaa5060001",
			ExpectedHeadSHA: "aaaa5060001",
		}); err == nil {
			t.Fatalf("ClosePullRequest succeeded despite GetPR failing during head verification")
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge ClosePR called despite GetPR head-check error: %v", cf.closedNumbers())
		}
	})

	t.Run("7260.6: concurrent keep_open decision blocks in-flight approval and concurrent declines file one Request", func(t *testing.T) {
		// Part A: keep_open recorded while assessment is in flight blocks approval.
		se, cf, pr := setupAudit7228CloseEnv(t, 507, "aaaa5070001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Looks obsolete."}`

		var insertOnce sync.Once
		se.s.LLM = &hookLLM{
			inner: se.s.LLM,
			onCall: func(_, _ string) {
				insertOnce.Do(func() {
					// File and record a keep_open decision while assessment is in flight.
					req, _, err := se.s.CreateRequest(se.ctx, se.admin, RequestInput{
						Kind: "question", Project: se.p.Key, Title: "Prior close",
						Questions: []Question{{Question: "Close?", Choices: []Choice{{Label: prCloseChoiceApprove}, {Label: prCloseChoiceKeepOpen}}}},
						Followup:  "never", Force: true,
					})
					if err == nil {
						_, _ = se.s.db.W.ExecContext(se.ctx, `INSERT INTO pr_close_requests(request_id, pr_id, head_sha, reason, decision, decided_at) VALUES (?, ?, ?, 'prior', 'keep_open', ?)`,
							req.ID, pr.ID, pr.HeadSHA, se.s.nowMS())
					}
				})
			},
		}
		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if _, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Proposing to close PR #507 while person decides keep_open concurrently.",
		}); !IsInvalid(err) {
			t.Fatalf("expected invalid refusal when keep_open arrived mid-assessment, got err=%v", err)
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge ClosePR called despite concurrent keep_open: %v", cf.closedNumbers())
		}

		// Part B: two concurrent declining agent closes file only ONE Request.
		se2, _, pr2 := setupAudit7228CloseEnv(t, 508, "aaaa5080001")
		se2.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Hold for person."}`
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		se2.s.LLM = &hookLLM{
			inner: se2.s.LLM,
			onCall: func(_, _ string) {
				started <- struct{}{}
				<-release
			},
		}
		var wg sync.WaitGroup
		results := make([]*ClosePRResult, 2)
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = se2.s.ClosePullRequest(se2.ctx, neon, pr2.ID, ClosePRInput{
					Reason: "Concurrent declining agent close attempt on PR #508.",
				})
			}(i)
		}
		<-started
		<-started
		close(release)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent decline[%d] err = %v", i, err)
			}
		}
		var reqCount int
		_ = se2.s.db.R.QueryRowContext(se2.ctx, `SELECT count(*) FROM pr_close_requests WHERE pr_id = ?`, pr2.ID).Scan(&reqCount)
		if reqCount != 1 {
			t.Fatalf("concurrent declining agent closes created %d pr_close_requests rows, want 1", reqCount)
		}
		if results[0].RequestCode == "" || results[0].RequestCode != results[1].RequestCode {
			t.Fatalf("concurrent declining closes returned different RequestCodes: %q vs %q", results[0].RequestCode, results[1].RequestCode)
		}
	})

	t.Run("7260.7: ChangePullRequestLabels applies add before remove locally matching forge order", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()
		fp := ForgePR{
			Number:  509,
			Title:   "Overlap labels PR",
			Author:  "robin",
			URL:     "https://git.example.com/me/app/pulls/509",
			HeadRef: "feat-509",
			BaseRef: "main",
			HeadSHA: "aaaa5090001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(509)

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{
			Add:    []string{"backend", "priority"},
			Remove: []string{"priority"},
		}); err != nil {
			t.Fatalf("ChangePullRequestLabels: %v", err)
		}
		gotLabels := se.pr(509).Labels
		for _, l := range gotLabels {
			if strings.EqualFold(l, "priority") {
				t.Fatalf("overlapping label 'priority' remained in pull_requests.labels %v; expected removed to match forge order", gotLabels)
			}
		}
	})

	t.Run("7260.8: crossFamilyPRCloseAssessChain skips concrete weak gateway models and falls through to flagship", func(t *testing.T) {
		se := newShipEnv(t, "github")
		cf := &closeForge{shipForge: se.sg}
		se.s.Forges = cf
		se.noWaits()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forge_people SET person_only = 0 WHERE forge_id = ?`, se.f.ID); err != nil {
			t.Fatal(err)
		}
		if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
			BaseURL:    "https://gateway.example.test",
			APIKey:     "olm_test",
			Extensions: GatewayExtensions,
		}); err != nil {
			t.Fatal(err)
		}
		gwID := se.s.gatewayID(se.ctx)
		if err := se.s.SetAITask(se.ctx, se.admin, "review", gwID, "claude-sonnet-5-5", []ChainModel{
			{ProviderID: gwID, Model: "claude-opus-5-5"},
		}); err != nil {
			t.Fatal(err)
		}
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Sonnet approved."}`
		se.llm.answers["claude-opus-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Opus flagship approved."}`

		fp := ForgePR{
			Number:  510,
			Title:   "Gateway concrete fallback PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/510",
			HeadRef: "feat-510",
			BaseRef: "main",
			HeadSHA: "aaaa5100001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(510)

		// Weak Gemini agent triggers requireFlagship=true: must skip concrete claude-sonnet-5-5 on gateway and fall through to claude-opus-5-5.
		flash := agentActorFor(se.admin, "google/gemini-3-flash")
		res, err := se.s.ClosePullRequest(se.ctx, flash, pr.ID, ClosePRInput{
			Reason: "Obsolete PR #510 already fixed on main; needs flagship cross-family review.",
		})
		if err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}
		if !res.Closed || res.AssessorModel != "claude-opus-5-5" {
			t.Fatalf("expected fallthrough to claude-opus-5-5 and closure, got closed=%v assessor=%q assessment=%q", res.Closed, res.AssessorModel, res.Assessment)
		}
	})

	t.Run("7260.9: closing PR without merging dismisses open pr_close_requests automatically", func(t *testing.T) {
		se, _, pr := setupAudit7228CloseEnv(t, 511, "aaaa5110001")
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Check person."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		held, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Sessionless agent proposing close on PR #511.",
		})
		if err != nil || held.RequestCode == "" {
			t.Fatalf("held close = %+v, %v", held, err)
		}

		// Person closes PR #511 directly without answering the Request.
		if res, err := se.s.ClosePullRequest(se.ctx, se.admin, pr.ID, ClosePRInput{Reason: "closing manually"}); err != nil || !res.Closed {
			t.Fatalf("person close = %+v, %v", res, err)
		}
		se.s.Wait()
		se.s.CheckRequestWatches(se.ctx)

		req, err := se.s.GetRequest(se.ctx, se.admin, held.RequestCode, 0)
		if err != nil {
			t.Fatal(err)
		}
		if req.State == RequestOpen {
			t.Fatalf("held close-review Request %s stayed open after PR #511 was closed without merging", held.RequestCode)
		}
	})

	t.Run("7260.10: person clearing agent-stopped babysit hold emits EvBabysit and wakes auto-merge", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.sg.setNotes(PRNote{ID: "801", Kind: "comment", Author: "carol", Body: "Nitpick.", At: time.Now()})
		pr := be.open()
		be.start(pr)
		be.s.Wait()

		// Arm PR and make checks green so the ONLY remaining blocker is the review comment.
		if _, err := be.s.MergePR(be.ctx, be.admin, pr.ID, MergeInput{WhenReady: true}); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
		be.s.refreshPRChecks(be.ctx, pr.ID)
		be.s.Wait()

		// Competent agent stops babysit -> hold remains active.
		neon := agentActorFor(be.admin, "google/gemini-4-neon-high")
		if _, err := be.s.StopBabysit(be.ctx, neon, pr.ID); err != nil {
			t.Fatalf("agent StopBabysit: %v", err)
		}

		sub := be.s.Hub.Subscribe(be.admin.User.ID)
		defer be.s.Hub.Unsubscribe(sub)

		// Person clears agent-stopped hold -> must emit EvBabysit and wake maybeAutoMerge.
		if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatalf("person clear StopBabysit: %v", err)
		}
		if !hubHas(sub, EvBabysit) {
			t.Fatalf("person clearing agent-stopped babysit hold did not publish EvBabysit to Hub")
		}
		be.s.Wait()
		if got := be.pr(pr.Number).State; got != "merged" {
			t.Fatalf("armed ready PR state after person cleared agent-stopped hold = %q, want merged", got)
		}
	})
}
