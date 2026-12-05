package core

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Creating more than 200 open requests for one user succeeds with no cap (WP-2209).
func TestCreateRequestHasNo200Cap(t *testing.T) {
	r := newReqEnv(t)
	const want = 205
	for i := range want {
		title := fmt.Sprintf("Decision item %d", i)
		req, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:      RequestQuestion,
			Title:     title,
			Questions: []Question{{Question: title}},
		})
		if err != nil {
			t.Fatalf("create request %d: %v", i, err)
		}
		if !created || req.State != RequestOpen {
			t.Fatalf("request %d: created=%v state=%s", i, created, req.State)
		}
	}
	page, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: RequestOpen, Mine: true, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != want {
		t.Fatalf("open total = %d, want %d", page.Total, want)
	}
	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatal(err)
	}
	if w.Total < want {
		t.Fatalf("waiting total = %d, want >= %d", w.Total, want)
	}
}

// Babysit held protected-file approval requests auto-close on PR merge, PR
// close, newer head commit, babysit stop, and superseding request, without
// firing onHeldAnswered (WP-2209).
func TestStaleBabysitHeldRequestsAutoClose(t *testing.T) {
	openHeld := func(t *testing.T) (*bsEnv, *PullRequest, *Request) {
		t.Helper()
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"weakens": true, "reason": "It skips tests."}`
		be.finishHeld(job, protHeldCI, false)
		h := be.heldOf()
		if h == nil || h.State != heldAsked || h.Request == 0 {
			t.Fatalf("held %+v", h)
		}
		req := be.request(h.Request)
		if req.State != RequestOpen {
			t.Fatalf("initial state = %s, want open", req.State)
		}
		return be, pr, req
	}

	t.Run("pr_merged", func(t *testing.T) {
		be, pr, req := openHeld(t)
		p := bsPR
		p.State = "merged"
		be.pullHook("closed", p)
		be.s.Wait()
		got := be.request(req.ID)
		if got.State != RequestDismissed || got.Decision != closedByWatch || got.DeliveredAt == nil || !strings.Contains(got.Note, "merged") {
			t.Fatalf("after merge: state=%s decision=%q delivered=%v note=%q", got.State, got.Decision, got.DeliveredAt, got.Note)
		}
		if len(be.heldJobs()) != 0 {
			t.Fatalf("auto-closing triggered held jobs: %v", be.heldJobs())
		}
		_ = pr
	})

	t.Run("pr_closed", func(t *testing.T) {
		be, _, req := openHeld(t)
		p := bsPR
		p.State = "closed"
		be.pullHook("closed", p)
		be.s.Wait()
		got := be.request(req.ID)
		if got.State != RequestDismissed || got.Decision != closedByWatch || got.DeliveredAt == nil || !strings.Contains(got.Note, "closed") {
			t.Fatalf("after close: state=%s decision=%q delivered=%v note=%q", got.State, got.Decision, got.DeliveredAt, got.Note)
		}
		if len(be.heldJobs()) != 0 {
			t.Fatalf("auto-closing triggered held jobs: %v", be.heldJobs())
		}
	})

	t.Run("own_push_stays_open_newer_head_closes", func(t *testing.T) {
		be, _, req := openHeld(t)
		// Round 1's own non-protected commit ("abc1234") arriving keeps the held
		// request open so the person can still approve the protected-file patch.
		p := bsPR
		p.HeadSHA = "abc1234"
		be.pullHook("synchronize", p)
		be.s.Wait()
		if got := be.request(req.ID); got.State != RequestOpen {
			t.Fatalf("own push closed held request: state=%s note=%q", got.State, got.Note)
		}
		// A brand-new commit pushed to the branch supersedes the held patch.
		p.HeadSHA = "9999999dddd"
		be.pullHook("synchronize", p)
		be.s.Wait()
		got := be.request(req.ID)
		if got.State != RequestDismissed || got.Decision != closedByWatch || !strings.Contains(got.Note, "newer commit") {
			t.Fatalf("after newer head: state=%s decision=%q note=%q", got.State, got.Decision, got.Note)
		}
	})

	t.Run("babysit_stopped", func(t *testing.T) {
		be, pr, req := openHeld(t)
		if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got := be.request(req.ID)
		if got.State != RequestDismissed || got.Decision != closedByWatch || !strings.Contains(got.Note, "ended") {
			t.Fatalf("after stop babysit: state=%s decision=%q note=%q", got.State, got.Decision, got.Note)
		}
	})

	t.Run("superseded_by_newer_held_request", func(t *testing.T) {
		be, pr, req1 := openHeld(t)
		b := be.babysit()
		// A second held request on the same PR supersedes the first immediately.
		req2, _, err := be.s.CreateRequest(be.ctx, &Actor{User: be.admin.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestQuestion,
			Title:     fmt.Sprintf("%s#%d: push a round's change to %s?", pr.Repo, pr.Number, protHeldCI),
			Questions: []Question{{Question: "Push?", Choices: []Choice{{Label: heldPush}, {Label: heldLeave}}}},
			ToolUseID: heldRequestKey + strconv.FormatInt(b.ID, 10) + ":2",
			Followup:  "never",
			Project:   be.p.Key,
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got1 := be.request(req1.ID); got1.State != RequestDismissed || !strings.Contains(got1.Note, "superseded") {
			t.Fatalf("older held request: state=%s note=%q", got1.State, got1.Note)
		}
		if got2 := be.request(req2.ID); got2.State != RequestOpen {
			t.Fatalf("newer held request should stay open: state=%s note=%q", got2.State, got2.Note)
		}
	})
}

// Parked assessor questions (auto:babysit-park:) and person review-comment
// requests (auto:babysit-person:) stay open while active and auto-close when
// the PR merges, closes, moves to a new head, or its comments settle (WP-2209).
func TestStaleBabysitParkAndPersonRequestsAutoClose(t *testing.T) {
	t.Run("park_closes_on_new_head", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		b := be.start(pr)
		b.Rounds = []BabysitRound{{N: 1, SHA: pr.HeadSHA, ParkSHA: pr.HeadSHA, Parked: "Should we drop v1?", Because: "design choice"}}
		be.s.saveRounds(be.ctx, b)
		be.s.askAboutPark(be.ctx, b, be.pr(pr.Number), &b.Rounds[0], "Should we drop v1?")
		be.s.Wait()

		var reqID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id = ?`, parkRequestKey+strconv.FormatInt(b.ID, 10)+":1").Scan(&reqID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(reqID); got.State != RequestOpen {
			t.Fatalf("parked question closed while still parked on same head: state=%s note=%q", got.State, got.Note)
		}

		// Pushing a new commit to the PR supersedes the parked question immediately.
		be.push("deadbeef1234")
		if got := be.request(reqID); got.State != RequestDismissed || !strings.Contains(got.Note, "newer commit") {
			t.Fatalf("parked question after push: state=%s note=%q", got.State, got.Note)
		}
	})

	t.Run("person_comments_close_when_settled", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		b := be.start(pr)
		if _, err := be.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, body, verdict, resolved, created_at, updated_at, seen_at) VALUES (?, 'inline', 'c1', 'Check this', ?, 0, ?, ?, ?)`,
			pr.ID, VerdictNeedsPerson, be.s.nowMS(), be.s.nowMS(), be.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		req, _, err := be.s.CreateRequest(be.ctx, &Actor{User: be.admin.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestAction,
			Title:     fmt.Sprintf("%s#%d needs your call on a review comment", pr.Repo, pr.Number),
			ToolUseID: personRequestKey + strconv.FormatInt(b.ID, 10) + ":c1",
			Followup:  "never",
			Project:   be.p.Key,
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(req.ID); got.State != RequestOpen {
			t.Fatalf("person comment request closed while comment still open: state=%s note=%q", got.State, got.Note)
		}
		// Resolving the comment closes the request on sweep.
		if _, err := be.s.db.W.Exec(`UPDATE review_comments SET resolved = 1 WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(req.ID); got.State != RequestDismissed || !strings.Contains(got.Note, "no review comments") {
			t.Fatalf("person comment request after settle: state=%s note=%q", got.State, got.Note)
		}
	})
}

// "Nothing is merging" requests expire immediately when the line has no armed
// PRs left (e.g. PR disarmed/closed) or when a PR merges into that base branch (WP-2209).
func TestStaleLineStalledRequestExpiresOnDisarmAndMerge(t *testing.T) {
	t.Run("disarm_clears_line", func(t *testing.T) {
		be, pr := armedBabysit(t)
		be.setBabysitState(BabysitNeedsPerson, "waiting on a person", false)
		be.setClock(be.clockNow().Add(lineStalledAfter + time.Minute))
		be.s.watchLines(be.ctx)

		var reqID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ? AND state = 'open'`, lineStalledKey+"%").Scan(&reqID); err != nil {
			t.Fatalf("expected stalled line request: %v", err)
		}
		// Still armed & stuck: sweep keeps it open.
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(reqID); got.State != RequestOpen {
			t.Fatalf("closed while still stalled: state=%s", got.State)
		}
		// Disarming the last armed PR expires it via event-driven dispatch.
		if err := be.s.DisarmMerge(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got := be.request(reqID)
		if got.State != RequestExpired || got.Result.Reason != lineMovingAgain {
			t.Fatalf("after disarm: state=%s reason=%q", got.State, got.Result.Reason)
		}
	})

	t.Run("merge_moves_line", func(t *testing.T) {
		be, _ := armedBabysit(t)
		be.setBabysitState(BabysitNeedsPerson, "waiting on a person", false)
		be.setClock(be.clockNow().Add(lineStalledAfter + time.Minute))
		be.s.watchLines(be.ctx)

		var reqID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ? AND state = 'open'`, lineStalledKey+"%").Scan(&reqID); err != nil {
			t.Fatalf("expected stalled line request: %v", err)
		}
		be.setClock(be.clockNow().Add(time.Minute))
		p := bsPR
		p.State = "merged"
		be.pullHook("closed", p)
		be.s.Wait()
		got := be.request(reqID)
		if got.State != RequestExpired || got.Result.Reason != lineMovingAgain {
			t.Fatalf("after merge: state=%s reason=%q", got.State, got.Result.Reason)
		}
	})
}

// Issue-bound requests close on Done (questions/permissions/changes, keeping
// post-done actions/commands open) and on Cancelled (all kinds), without waking
// or re-prompting agents or firing session follow-ups (WP-2209).
func TestStaleIssueRequestsCloseWithoutWakingOrFollowup(t *testing.T) {
	f := newFUEnv(t)
	p := f.project(f.admin, "Acme", "kanban")
	f.queue(step("notify", map[string]any{"message": "done"}))
	asker := *f.ag
	asker.Session = f.sid

	// Issue 1 -> will move to Done.
	issDone := f.issue(f.admin, IssueInput{Project: p.Key, Title: "Ship feature A"})
	qDone, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
		Kind:      RequestQuestion,
		Issue:     issDone.Key,
		Title:     "Which config format for A?",
		Questions: []Question{{Question: "YAML or TOML?"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	permDone, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
		Kind:      RequestPermission,
		Issue:     issDone.Key,
		Title:     "Allow Bash: make build?",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"make build"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	actDone, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
		Kind:  RequestAction,
		Issue: issDone.Key,
		Title: "Rotate prod token after feature A deploys",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Issue 2 -> will move to Cancelled.
	issCancel := f.issue(f.admin, IssueInput{Project: p.Key, Title: "Abandoned feature B"})
	actCancel, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
		Kind:  RequestAction,
		Issue: issCancel.Key,
		Title: "Provision secret for abandoned feature B",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Standalone request with no issue/PR binding -> must stay open.
	standalone, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Should we enable feature flags globally?",
		Questions: []Question{{Question: "Enable globally?"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stop the session so it is held waiting on requests.
	f.stop("waiting on answers", nothingPending())

	// Transition Issue 1 -> Done and Issue 2 -> Cancelled.
	f.setClock(f.clockNow().Add(time.Second))
	doneSt := "Done"
	if _, err := f.s.UpdateIssue(f.ctx, f.admin, issDone.Key, IssuePatch{Status: &doneSt}); err != nil {
		t.Fatal(err)
	}
	cancelSt := "Won't Do"
	var cancelName string
	if err := f.s.db.R.QueryRow(`SELECT name FROM statuses WHERE project_id = ? AND category = 'canceled' LIMIT 1`, p.ID).Scan(&cancelName); err == nil && cancelName != "" {
		cancelSt = cancelName
	}
	if _, err := f.s.UpdateIssue(f.ctx, f.admin, issCancel.Key, IssuePatch{Status: &cancelSt}); err != nil {
		t.Fatal(err)
	}
	f.s.Wait()

	read := func(id int64) *Request {
		t.Helper()
		list, err := f.s.loadRequests(f.ctx, f.admin, true, `r.id = ?`, id)
		if err != nil || len(list) != 1 {
			t.Fatalf("load request %d: %v", id, err)
		}
		return list[0]
	}
	if got := read(qDone.ID); got.State != RequestDismissed || got.Decision != closedByWatch || got.DeliveredAt == nil || !strings.Contains(got.Note, issDone.Key) {
		t.Fatalf("done question: state=%s decision=%q delivered=%v note=%q", got.State, got.Decision, got.DeliveredAt, got.Note)
	}
	if got := read(permDone.ID); got.State != RequestDismissed || got.Decision != closedByWatch || got.DeliveredAt == nil {
		t.Fatalf("done permission (must be dismissed, not approved): state=%s decision=%q delivered=%v", got.State, got.Decision, got.DeliveredAt)
	}
	if got := read(actDone.ID); got.State != RequestOpen {
		t.Fatalf("post-done action should stay open: state=%s note=%q", got.State, got.Note)
	}
	if got := read(actCancel.ID); got.State != RequestDismissed || got.Decision != closedByWatch || !strings.Contains(got.Note, issCancel.Key) {
		t.Fatalf("cancelled action should close: state=%s decision=%q note=%q", got.State, got.Decision, got.Note)
	}
	if got := read(standalone.ID); got.State != RequestOpen {
		t.Fatalf("standalone request should stay open: state=%s note=%q", got.State, got.Note)
	}

	// Filing a new question about an already-Done issue must stay open.
	f.setClock(f.clockNow().Add(time.Minute))
	afterDone, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
		Kind:      RequestQuestion,
		Issue:     issDone.Key,
		Title:     "Post-release question about feature A?",
		Questions: []Question{{Question: "Should we backport?"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.s.CheckRequestWatches(f.ctx)
	if got := read(afterDone.ID); got.State != RequestOpen {
		t.Fatalf("request filed after issue was already done closed: state=%s note=%q", got.State, got.Note)
	}

	// Agent must NOT be woken, re-prompted, or have its follow-up triggered.
	if n := f.s.AnsweredRequests(f.ctx, &asker); n != 0 {
		t.Fatalf("AnsweredRequests = %d, want 0", n)
	}
	if res := f.stop("checking again", nothingPending()); len(res.Deliver) != 0 || res.Text != "" {
		t.Fatalf("agent was woken at Stop: deliver=%d text=%q", len(res.Deliver), res.Text)
	}
	if res := f.hook("UserPromptSubmit", func(h *HookEvent) { h.Prompt = "next task" }); res.Text != "" {
		t.Fatalf("stale closure re-prompted agent at UserPromptSubmit: %q", res.Text)
	}
	if fu := f.followUp(); fu.State != "armed" {
		t.Fatalf("session follow-up fired on stale close: state=%s", fu.State)
	}
}

// Closing the sole PR for a session's feature branch closes open
// question/permission/change requests on that branch, while keeping actions
// open and never touching sessions on branches with another open PR (WP-2209).
func TestStaleBranchRequestClosesOnClosedPR(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	if _, err := be.s.db.W.Exec(`UPDATE agent_sessions SET branch = ?, repo = ? WHERE id = ?`, pr.HeadRef, pr.Repo, be.agent.Session); err != nil {
		t.Fatal(err)
	}
	q := be.ask(RequestInput{Kind: RequestQuestion, Title: "Keep legacy path?", Questions: choiceQ()})
	act := be.ask(RequestInput{Kind: RequestAction, Title: "Clean up staging bucket"})

	// A second PR on the same branch while still open prevents closing.
	be.setClock(be.clockNow().Add(time.Minute))
	pr2 := bsPR
	pr2.Number, pr2.Title, pr2.HeadSHA, pr2.State = 8, "Replacement PR", "bbbb111", "open"
	be.pullHook("opened", pr2)
	be.s.Wait()
	p1 := bsPR
	p1.State = "closed"
	be.pullHook("closed", p1)
	be.s.Wait()
	if got := be.request(q.ID); got.State != RequestOpen {
		t.Fatalf("closed while replacement PR on same branch is open: state=%s note=%q", got.State, got.Note)
	}

	// Once the replacement PR also closes, the question auto-closes without waking the agent.
	be.setClock(be.clockNow().Add(time.Minute))
	pr2.State = "closed"
	be.pullHook("closed", pr2)
	be.s.Wait()
	if got := be.request(q.ID); got.State != RequestDismissed || got.DeliveredAt == nil || !strings.Contains(got.Note, "closed without merging") {
		t.Fatalf("after branch PR closed: state=%s delivered=%v note=%q", got.State, got.DeliveredAt, got.Note)
	}
	if got := be.request(act.ID); got.State != RequestOpen {
		t.Fatalf("action closed when branch PR closed: state=%s note=%q", got.State, got.Note)
	}
	if res := be.hookAs("Stop"); res.Text != "" {
		t.Fatalf("agent woken on closed PR: %q", res.Text)
	}
	if res := be.hookAs("UserPromptSubmit"); res.Text != "" {
		t.Fatalf("agent re-prompted on closed PR: %q", res.Text)
	}
}

// Periodic sweep (CheckRequestWatches) catches already-stale historical open
// requests across merged/closed PRs, done issues, and duplicate babysit asks
// while leaving genuinely open requests untouched (WP-2209).
func TestPeriodicSweepClosesHistoricalStaleRequests(t *testing.T) {
	be := newBabysitEnv(t)
	prMerged := be.open()
	bMerged := be.start(prMerged)
	pr2 := bsPR
	pr2.Number, pr2.Title, pr2.HeadRef, pr2.HeadSHA, pr2.State = 9, "Open PR", "feat-open", "cccc222", "open"
	be.pullHook("opened", pr2)
	be.s.Wait()
	prOpen := be.pr(9)
	bOpen := be.start(prOpen)

	// Historical stale held request on a PR that is already merged in DB (bypassing events).
	staleHeld, _, err := be.s.CreateRequest(be.ctx, &Actor{User: be.admin.User, Agent: "waypoint/babysit"}, RequestInput{
		Kind:      RequestQuestion,
		Title:     "me/app#7: push a round's change to ci.yml?",
		Questions: []Question{{Question: "Push?", Choices: []Choice{{Label: heldPush}, {Label: heldLeave}}}},
		ToolUseID: heldRequestKey + strconv.FormatInt(bMerged.ID, 10) + ":1",
		Followup:  "never",
		Project:   be.p.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, be.s.nowMS()+1000, prMerged.ID); err != nil {
		t.Fatal(err)
	}

	// Still-relevant open held request on open PR #9 (on current head).
	bOpen.Rounds = []BabysitRound{{N: 1, SHA: prOpen.HeadSHA, Held: &HeldEdit{Files: []string{"ci.yml"}, State: heldAsked}}}
	be.s.saveRounds(be.ctx, bOpen)
	liveHeld, _, err := be.s.CreateRequest(be.ctx, &Actor{User: be.admin.User, Agent: "waypoint/babysit"}, RequestInput{
		Kind:      RequestQuestion,
		Title:     "me/app#9: push a round's change to ci.yml?",
		Questions: []Question{{Question: "Push?", Choices: []Choice{{Label: heldPush}, {Label: heldLeave}}}},
		ToolUseID: heldRequestKey + strconv.FormatInt(bOpen.ID, 10) + ":1",
		Followup:  "never",
		Project:   be.p.Key,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Historical done issue question (updated directly in DB bypassing events).
	iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Historical done task"})
	staleIssQ := be.ask(RequestInput{Kind: RequestQuestion, Issue: iss.Key, Title: "Historical question?", Questions: choiceQ()})
	if _, err := be.s.db.W.Exec(`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = 'done' LIMIT 1), resolved_at = ? WHERE id = ?`,
		be.p.ID, be.s.nowMS()+1000, iss.ID); err != nil {
		t.Fatal(err)
	}

	// Ambiguous/relevant human question with no PR or issue binding.
	relevantQ := be.ask(RequestInput{Kind: RequestQuestion, Title: "Should we keep dark mode default?", Questions: choiceQ()})

	be.s.CheckRequestWatches(be.ctx)

	if got := be.request(staleHeld.ID); got.State != RequestDismissed || !strings.Contains(got.Note, "merged") {
		t.Fatalf("historical merged PR held request: state=%s note=%q", got.State, got.Note)
	}
	if got := be.request(staleIssQ.ID); got.State != RequestDismissed || !strings.Contains(got.Note, iss.Key) {
		t.Fatalf("historical done issue question: state=%s note=%q", got.State, got.Note)
	}
	if got := be.request(liveHeld.ID); got.State != RequestOpen {
		t.Fatalf("live held request closed unexpectedly: state=%s note=%q", got.State, got.Note)
	}
	if got := be.request(relevantQ.ID); got.State != RequestOpen {
		t.Fatalf("relevant standalone request closed unexpectedly: state=%s note=%q", got.State, got.Note)
	}
}
