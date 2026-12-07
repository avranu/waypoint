package core

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
// close, newer head commit, babysit stop, held already-decided, and an
// authoritative superseding held request, while staying open when the round's
// own push arrives or a later babysit round starts on that same head (WP-2209).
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
		be, _, req := openHeld(t)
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

	t.Run("own_push_and_later_round_stay_open_newer_head_closes", func(t *testing.T) {
		be, _, req := openHeld(t)
		// Restore a valid PR-review response so the review on abc1234 finishes.
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings": []}`
		// Round 1's own non-protected commit ("abc1234") arriving keeps the held
		// request open so the person can still approve the protected-file patch.
		be.push("abc1234")
		if got := be.request(req.ID); got.State != RequestOpen {
			t.Fatalf("own push closed held request: state=%s note=%q", got.State, got.Note)
		}
		// Audit 2916.2 / 2917.1: CI failing on abc1234 must NOT dismiss round 1's
		// still-valid protected-file approval. The babysit waits on that
		// approval rather than starting round 2 on its own push (WP-2213,
		// audit 2932.1), and the request stays open for the person.
		be.ci("abc1234", CheckFailed)
		be.s.Wait()
		be.s.CheckRequestWatches(be.ctx)
		if b := be.babysit(); len(b.Rounds) != 1 || b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "waits for your approval") {
			t.Fatalf("CI failing on round 1's own push: %d rounds, state=%s wait=%q; want round 1 waiting for approval", len(b.Rounds), b.State, b.Wait)
		}
		if got := be.request(req.ID); got.State != RequestOpen {
			t.Fatalf("CI failure on the held push closed round 1's valid held approval: state=%s note=%q", got.State, got.Note)
		}
		// A brand-new commit pushed to the branch supersedes the held patch.
		p := bsPR
		p.HeadSHA = "9999999dddd"
		be.pullHook("synchronize", p)
		be.s.Wait()
		got := be.request(req.ID)
		if got.State != RequestDismissed || got.Decision != closedByWatch || !strings.Contains(got.Note, "newer commit") {
			t.Fatalf("after newer head: state=%s decision=%q note=%q", got.State, got.Decision, got.Note)
		}
		// Audit 2939.1: closing a held request as stale must also move the
		// round's Held.State out of heldAsked so the babysit is never left
		// pointing at a dead request, without queuing any held apply job.
		be.s.Wait()
		if h := be.heldOf(); h == nil || h.State != heldDeclined {
			t.Fatalf("held state after stale head-move dismissal = %+v, want %q", h, heldDeclined)
		}
		if len(be.heldJobs()) != 0 {
			t.Fatalf("stale head-move dismissal queued held jobs: %v", be.heldJobs())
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

	t.Run("babysit_ended_by_restart_stays_open", func(t *testing.T) {
		// WP-2213: a held approval on a babysit Waypoint ended on a restart is
		// still honored, so the stale sweep must not close its request.
		be, pr, req := openHeld(t)
		if err := be.s.endBabysit(be.ctx, be.babysit(), be.pr(pr.Number), BabysitStopped, resumeEnded); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.CheckRequestWatches(be.ctx)
		be.s.Wait()
		if got := be.request(req.ID); got.State != RequestOpen {
			t.Fatalf("after restart end: state=%s note=%q, want open", got.State, got.Note)
		}
	})

	t.Run("superseded_by_authoritative_newer_held_request", func(t *testing.T) {
		be, pr, req1 := openHeld(t)
		b := be.babysit()
		// A real round 2 held change filed via askHeld supersedes round 1's.
		b.Rounds = append(b.Rounds, BabysitRound{
			N:    2,
			SHA:  pr.HeadSHA,
			Held: &HeldEdit{Files: []string{protHeldCI}, Patch: "diff --git a/x b/x\n", State: heldUnasked, Why: "weakens"},
		})
		if err := be.s.askHeld(be.ctx, b, be.pr(pr.Number), &b.Rounds[len(b.Rounds)-1]); err != nil {
			t.Fatal(err)
		}
		req2ID := b.Rounds[len(b.Rounds)-1].Held.Request
		be.s.Wait()
		if got1 := be.request(req1.ID); got1.State != RequestDismissed || !strings.Contains(got1.Note, "superseded") {
			t.Fatalf("older held request: state=%s note=%q", got1.State, got1.Note)
		}
		if got2 := be.request(req2ID); got2.State != RequestOpen {
			t.Fatalf("newer held request should stay open: state=%s note=%q", got2.State, got2.Note)
		}
	})

	t.Run("held_already_applied_closes_request", func(t *testing.T) {
		be, _, req := openHeld(t)
		b := be.babysit()
		b.Rounds[len(b.Rounds)-1].Held.State = heldApplied
		be.s.saveRounds(be.ctx, b)
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(req.ID); got.State != RequestDismissed || !strings.Contains(got.Note, heldApplied) {
			t.Fatalf("already-applied held request: state=%s note=%q", got.State, got.Note)
		}
	})

	t.Run("watch_dismissal_still_marks_held_declined", func(t *testing.T) {
		// Audit 2916.9 / 2916.13: a human-added watch closing a held request
		// must still run onHeldAnswered so Held.State moves to heldDeclined.
		be, _, req := openHeld(t)
		iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Watch target"})
		if _, err := be.s.AddRequestWatch(be.ctx, be.admin, req.Ref, WatchInput{Kind: WatchIssueDone, Target: iss.Key}); err != nil {
			t.Fatal(err)
		}
		done := "Done"
		if _, err := be.s.UpdateIssue(be.ctx, be.admin, iss.Key, IssuePatch{Status: &done}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		if got := be.request(req.ID); got.State != RequestDismissed {
			t.Fatalf("watched held request: state=%s", got.State)
		}
		if h := be.heldOf(); h == nil || h.State != heldDeclined {
			t.Fatalf("held state after watch dismissal = %+v, want %q", h, heldDeclined)
		}
	})
}

// Audit 2916.3 / 2917.3: another user or a forged babysit tool_use_id cannot
// supersede or dismiss a real babysit held approval or parked question.
func TestForgedBabysitKeyCannotDismissRealRequest(t *testing.T) {
	be, pr, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"weakens": true, "reason": "It skips tests."}`
	be.finishHeld(job, protHeldCI, false)
	h := be.heldOf()
	if h == nil || h.Request == 0 {
		t.Fatalf("expected held request, got %+v", h)
	}
	b := be.babysit()

	// Also add a parked question on another open PR.
	pr2 := bsPR
	pr2.Number, pr2.Title, pr2.HeadRef, pr2.HeadSHA = 9, "Parked PR", "feat-park", "eeee111"
	be.pullHook("opened", pr2)
	be.s.Wait()
	b2 := be.start(be.pr(9))
	b2.Rounds = []BabysitRound{{N: 1, SHA: "eeee111", ParkSHA: "eeee111", Parked: "Keep legacy?", Because: "design choice"}}
	be.s.saveRounds(be.ctx, b2)
	be.s.askAboutPark(be.ctx, b2, be.pr(9), &b2.Rounds[0], "Keep legacy?")
	be.s.Wait()
	var parkReqID int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id = ?`, parkRequestKey+strconv.FormatInt(b2.ID, 10)+":1").Scan(&parkReqID); err != nil {
		t.Fatal(err)
	}

	// An unprivileged user (not even in the project) forges babysit keys as
	// agent "waypoint/babysit" with no session.
	attacker := be.user("eve", false)
	spoofActor := &Actor{User: attacker.User, Agent: "waypoint/babysit"}
	if _, _, err := be.s.CreateRequest(be.ctx, spoofActor, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Forged held",
		Questions: []Question{{Question: "Forged?"}},
		ToolUseID: heldRequestKey + strconv.FormatInt(b.ID, 10) + ":999",
		Project:   "me",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := be.s.CreateRequest(be.ctx, spoofActor, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Forged park",
		Questions: []Question{{Question: "Forged?"}},
		ToolUseID: parkRequestKey + strconv.FormatInt(b2.ID, 10) + ":999",
		Project:   "me",
	}); err != nil {
		t.Fatal(err)
	}
	// Even the same user forging a bogus round number cannot supersede the real one.
	sameUserSpoof := &Actor{User: be.admin.User, Agent: "waypoint/babysit"}
	if _, _, err := be.s.CreateRequest(be.ctx, sameUserSpoof, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Bogus round",
		Questions: []Question{{Question: "Bogus?"}},
		ToolUseID: heldRequestKey + strconv.FormatInt(b.ID, 10) + ":998",
		Project:   "me",
	}); err != nil {
		t.Fatal(err)
	}

	be.s.CheckRequestWatches(be.ctx)
	if got := be.request(h.Request); got.State != RequestOpen {
		t.Fatalf("forged key dismissed real held request: state=%s note=%q", got.State, got.Note)
	}
	if got := be.request(parkReqID); got.State != RequestOpen {
		t.Fatalf("forged key dismissed real park request: state=%s note=%q", got.State, got.Note)
	}

	// Audit 2935.1: an attacker sending an AskUserQuestion PreToolUse hook with
	// a reserved auto:babysit-park: tool_use_id must be rejected, and even if a
	// non-authoritative row exists with that key, askAboutPark and
	// askAboutPersonComments still file the owner's authoritative request.
	pr3 := bsPR
	pr3.Number, pr3.Title, pr3.HeadRef, pr3.HeadSHA = 10, "Parked PR 3", "feat-park-3", "ffff222"
	be.pullHook("opened", pr3)
	be.s.Wait()
	b3 := be.start(be.pr(10))
	b3.Rounds = []BabysitRound{{N: 1, SHA: "ffff222", ParkSHA: "ffff222", Parked: "Ship v2?", Because: "product call"}}
	be.s.saveRounds(be.ctx, b3)
	parkKey3 := parkRequestKey + strconv.FormatInt(b3.ID, 10) + ":1"
	if _, err := be.s.SessionHook(be.ctx, attacker, []HookEvent{{
		Event:     "PreToolUse",
		SessionID: "eve-sess-1",
		Machine:   "eve-box",
		Tool:      "AskUserQuestion",
		ToolUseID: parkKey3,
		ToolInput: json.RawMessage(`{"questions":[{"question":"Forged hook?"}]}`),
	}}); err != nil {
		t.Fatalf("SessionHook with reserved auto: tool_use_id %q must be skipped, not fail: %v", parkKey3, err)
	}
	var forged int
	if err := be.s.db.R.QueryRow(`SELECT COUNT(*) FROM requests WHERE tool_use_id = ?`, parkKey3).Scan(&forged); err != nil || forged != 0 {
		t.Fatalf("reserved-key hook filed %d requests (err %v)", forged, err)
	}
	// Defense in depth: even a pre-existing foreign row with the same key cannot block askAboutPark.
	if _, _, err := be.s.CreateRequest(be.ctx, spoofActor, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Pre-existing foreign park key",
		Questions: []Question{{Question: "Foreign?"}},
		ToolUseID: parkKey3,
		Project:   "me",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.askAboutPark(be.ctx, b3, be.pr(10), &b3.Rounds[0], "Ship v2?")
	be.s.Wait()
	var ownerParkID int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id = ? AND user_id = ? AND agent = 'waypoint/babysit' AND session_id IS NULL`, parkKey3, b3.ownerID).Scan(&ownerParkID); err != nil {
		t.Fatalf("owner's real park request was blocked by foreign key: %v", err)
	}
	_ = pr
}

// Parked assessor questions (auto:babysit-park:) and person review-comment
// requests (auto:babysit-person:) stay open while active and auto-close when
// stale; person-comment requests refile if the comment is later reopened (WP-2209).
func TestStaleBabysitParkAndPersonRequestsAutoClose(t *testing.T) {
	t.Run("park_closes_on_new_head_reply_round_and_stop", func(t *testing.T) {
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

		// Round reply and round advance also close a parked question.
		b = be.babysit()
		b.Rounds = append(b.Rounds, BabysitRound{N: 2, SHA: "deadbeef1234", ParkSHA: "deadbeef1234", Parked: "Keep v2?", Because: "design choice"})
		be.s.saveRounds(be.ctx, b)
		be.s.askAboutPark(be.ctx, b, be.pr(pr.Number), &b.Rounds[len(b.Rounds)-1], "Keep v2?")
		be.s.Wait()
		var req2ID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id = ?`, parkRequestKey+strconv.FormatInt(b.ID, 10)+":2").Scan(&req2ID); err != nil {
			t.Fatal(err)
		}
		b.Rounds[len(b.Rounds)-1].Reply = "Keep it."
		be.s.saveRounds(be.ctx, b)
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(req2ID); got.State != RequestDismissed || !strings.Contains(got.Note, "already moved on") {
			t.Fatalf("parked question after reply: state=%s note=%q", got.State, got.Note)
		}

		// Moving to round 4 closes round 3's parked question; stopping babysit closes round 4's.
		b.Rounds = append(b.Rounds, BabysitRound{N: 3, SHA: "deadbeef1234", ParkSHA: "deadbeef1234", Parked: "Keep v3?", Because: "design choice"})
		be.s.saveRounds(be.ctx, b)
		be.s.askAboutPark(be.ctx, b, be.pr(pr.Number), &b.Rounds[len(b.Rounds)-1], "Keep v3?")
		be.s.Wait()
		var req3ID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id = ?`, parkRequestKey+strconv.FormatInt(b.ID, 10)+":3").Scan(&req3ID); err != nil {
			t.Fatal(err)
		}
		b.Rounds = append(b.Rounds, BabysitRound{N: 4, SHA: "deadbeef1234", ParkSHA: "deadbeef1234", Parked: "Keep v4?", Because: "design choice"})
		be.s.saveRounds(be.ctx, b)
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(req3ID); got.State != RequestDismissed || !strings.Contains(got.Note, "round 4") {
			t.Fatalf("parked question after round advance: state=%s note=%q", got.State, got.Note)
		}
		be.s.askAboutPark(be.ctx, b, be.pr(pr.Number), &b.Rounds[len(b.Rounds)-1], "Keep v4?")
		be.s.Wait()
		var req4ID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id = ?`, parkRequestKey+strconv.FormatInt(b.ID, 10)+":4").Scan(&req4ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(req4ID); got.State != RequestDismissed || !strings.Contains(got.Note, "ended") {
			t.Fatalf("parked question after babysit stop: state=%s note=%q", got.State, got.Note)
		}
	})

	t.Run("person_comments_close_when_settled_and_refile_when_reopened", func(t *testing.T) {
		// Audit 2917.5: settling a needs_person comment closes the request, and
		// reopening the same comment allows askAboutPersonComments to refile it.
		be := newBabysitEnv(t)
		pr := be.open()
		b := be.start(pr)
		if _, err := be.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, body, verdict, resolved, created_at, updated_at, seen_at) VALUES (?, 'inline', 'c1', 'Check this', ?, 0, ?, ?, ?)`,
			pr.ID, VerdictNeedsPerson, be.s.nowMS(), be.s.nowMS(), be.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		be.s.askAboutPersonComments(be.ctx, b, be.pr(pr.Number))
		be.s.Wait()
		var firstID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ? AND state = 'open'`, personRequestKey+"%").Scan(&firstID); err != nil {
			t.Fatalf("expected person-comment request: %v", err)
		}
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(firstID); got.State != RequestOpen {
			t.Fatalf("person comment request closed while comment still open: state=%s note=%q", got.State, got.Note)
		}
		// Resolving the comment closes the request on sweep.
		if _, err := be.s.db.W.Exec(`UPDATE review_comments SET resolved = 1 WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(firstID); got.State != RequestDismissed || !strings.Contains(got.Note, "no review comments") {
			t.Fatalf("person comment request after settle: state=%s note=%q", got.State, got.Note)
		}
		// Reopening the comment allows askAboutPersonComments to file a fresh request.
		if _, err := be.s.db.W.Exec(`UPDATE review_comments SET resolved = 0 WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.askAboutPersonComments(be.ctx, b, be.pr(pr.Number))
		be.s.Wait()
		var secondID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ? AND state = 'open' AND id > ?`, personRequestKey+"%", firstID).Scan(&secondID); err != nil {
			t.Fatalf("expected refiled person-comment request after reopen: %v", err)
		}
	})
}

// "Nothing is merging" requests expire immediately with accurate reasons when
// the line has no armed PRs left (disarm) or when a PR merges into that base (WP-2209).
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
		// Disarming the last armed PR expires it with lineNoArmedPRs (Audit 2916.21).
		if err := be.s.DisarmMerge(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got := be.request(reqID)
		if got.State != RequestExpired || got.Result.Reason != lineNoArmedPRs {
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
// or re-prompting agents; when the last open request on a held session closes
// as stale, the session finishes cleanly instead of staying stuck in
// pending='requests' (Audit 2916.1 / 2917.2 / 2916.26, WP-2209).
func TestStaleIssueRequestsCloseWithoutWakingAndReleaseHeldSession(t *testing.T) {
	t.Run("mixed_requests_keep_unrelated_open_without_waking", func(t *testing.T) {
		f := newFUEnv(t)
		p := f.project(f.admin, "Acme", "kanban")
		f.queue(step("notify", map[string]any{"message": "done"}))
		asker := *f.ag
		asker.Session = f.sid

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

		issCancel := f.issue(f.admin, IssueInput{Project: p.Key, Title: "Abandoned feature B"})
		actCancel, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
			Kind:  RequestAction,
			Issue: issCancel.Key,
			Title: "Provision secret for abandoned feature B",
		})
		if err != nil {
			t.Fatal(err)
		}

		standalone, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
			Kind:      RequestQuestion,
			Title:     "Should we enable feature flags globally?",
			Questions: []Question{{Question: "Enable globally?"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		f.stop("waiting on answers", nothingPending())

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

		// Still has open requests (actDone, standalone, afterDone), so session stays held and agent is not woken.
		if x := f.session(); x.Pending != "requests" || x.FinishedAt != nil {
			t.Fatalf("session with open requests remaining: pending=%q finished=%v", x.Pending, x.FinishedAt)
		}
		if n := f.s.AnsweredRequests(f.ctx, &asker); n != 0 {
			t.Fatalf("AnsweredRequests = %d, want 0", n)
		}
		if res := f.stop("checking again", nothingPending()); len(res.Deliver) != 0 || res.Text != "" {
			t.Fatalf("agent was woken at Stop: deliver=%d text=%q", len(res.Deliver), res.Text)
		}
		if res := f.hook("UserPromptSubmit", func(h *HookEvent) { h.Prompt = "next task" }); res.Text != "" {
			t.Fatalf("stale closure re-prompted agent at UserPromptSubmit: %q", res.Text)
		}
	})

	t.Run("closing_last_open_request_releases_held_session", func(t *testing.T) {
		f := newFUEnv(t)
		p := f.project(f.admin, "Acme", "kanban")
		f.queue(step("notify", map[string]any{"message": "done"}))
		asker := *f.ag
		asker.Session = f.sid

		iss := f.issue(f.admin, IssueInput{Project: p.Key, Title: "Only issue"})
		if _, _, err := f.s.CreateRequest(f.ctx, &asker, RequestInput{
			Kind:      RequestQuestion,
			Issue:     iss.Key,
			Title:     "Only open question?",
			Questions: []Question{{Question: "Proceed?"}},
		}); err != nil {
			t.Fatal(err)
		}
		f.stop("waiting on answer", nothingPending())
		if x := f.session(); x.Pending != "requests" || x.FinishedAt != nil {
			t.Fatalf("before close: pending=%q finished=%v", x.Pending, x.FinishedAt)
		}

		f.setClock(f.clockNow().Add(time.Second))
		doneSt := "Done"
		if _, err := f.s.UpdateIssue(f.ctx, f.admin, iss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		f.work()

		if x := f.session(); x.Pending != "" || x.FinishedAt == nil {
			t.Fatalf("held session stuck after last stale request closed: pending=%q finished=%v", x.Pending, x.FinishedAt)
		}
		if n := f.s.AnsweredRequests(f.ctx, &asker); n != 0 {
			t.Fatalf("AnsweredRequests = %d, want 0", n)
		}
	})
}

// Audit 2916.6: request_decided automations do NOT fire on silent stale
// auto-dismissals, while human decisions still fire them.
func TestRequestDecidedTriggerIgnoresStaleClose(t *testing.T) {
	r := newReqEnv(t)
	name := "On request decided"
	auto, err := r.s.CreateAutomation(r.ctx, r.admin, r.p.Key, AutomationInput{
		Name: &name,
		Rule: &Rule{
			Trigger: Trigger{Event: "request_decided"},
			Actions: []Action{{Type: "notify", Extra: map[string]any{"user": "ana", "message": "decided"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	iss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Trigger test"})
	r.ask(RequestInput{Kind: RequestQuestion, Issue: iss.Key, Title: "Stale Q?", Questions: choiceQ()})
	r.setClock(r.clockNow().Add(time.Second))
	doneSt := "Done"
	if _, err := r.s.UpdateIssue(r.ctx, r.admin, iss.Key, IssuePatch{Status: &doneSt}); err != nil {
		t.Fatal(err)
	}
	r.s.Wait()
	var runs int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM automation_runs WHERE automation_id = ?`, auto.ID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatalf("request_decided fired %d times on stale close, want 0", runs)
	}

	// A real human decision still fires request_decided.
	q2 := r.ask(RequestInput{Kind: RequestQuestion, Title: "Real Q?", Questions: choiceQ()})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q2.Ref, RequestDecision{Decision: "answer", Text: "sqlite"}); err != nil {
		t.Fatal(err)
	}
	r.s.Wait()
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM automation_runs WHERE automation_id = ?`, auto.ID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("request_decided fired %d times on human answer, want 1", runs)
	}
}

// Closing the sole PR for a session's feature branch closes open
// question/permission/change requests on that branch, while keeping actions
// open and ignoring fork/outside PRs with the same branch name (Audit 2916.4 /
// 2917.4, WP-2209).
func TestStaleBranchRequestClosesOnClosedPRAndIgnoresForks(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	if _, err := be.s.db.W.Exec(`UPDATE agent_sessions SET branch = ?, repo = ? WHERE id = ?`, pr.HeadRef, pr.Repo, be.agent.Session); err != nil {
		t.Fatal(err)
	}
	q := be.ask(RequestInput{Kind: RequestQuestion, Project: be.p.Key, Title: "Keep legacy path?", Questions: choiceQ()})
	act := be.ask(RequestInput{Kind: RequestAction, Project: be.p.Key, Title: "Clean up staging bucket"})
	// Also verify a personal (projectless) request stays safely open when two
	// forges host the same owner/name repo.
	ambiguousQ := be.ask(RequestInput{Kind: RequestQuestion, Title: "Unscoped question across forges?", Questions: choiceQ()})

	// A fork PR with the same branch name closing must NEVER close the session's question.
	be.setClock(be.clockNow().Add(time.Minute))
	if _, err := be.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_repo, head_sha, state, outside, created_at, updated_at, closed_at)
		VALUES (?, ?, 99, 'Fork PR', 'stranger', 'https://git.example.com/me/app/pulls/99', 'main', ?, 'stranger/app', 'ff111', 'closed', 1, ?, ?, ?)`,
		pr.ForgeID, pr.Repo, pr.HeadRef, be.s.nowMS(), be.s.nowMS(), be.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	// Close PR #7 only after verifying fork PR #99 alone does not close q when PR #7 isn't open.
	if _, err := be.s.db.W.Exec(`DELETE FROM pull_requests WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.s.CheckRequestWatches(be.ctx)
	if got := be.request(q.ID); got.State != RequestOpen {
		t.Fatalf("fork PR closed session question: state=%s note=%q", got.State, got.Note)
	}

	// Audit 2931.1: a closed OR merged non-fork PR on another forge with the
	// same repo and branch name must NEVER close a session's question.
	otherForge, err := be.s.CreateForge(be.ctx, be.admin, ForgeInput{
		Kind:    ptr("github"),
		Name:    ptr("Other Forge"),
		BaseURL: ptr("https://other.example.com"),
		Token:   ptr("tok"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_repo, head_sha, state, outside, created_at, updated_at, closed_at)
		VALUES (?, ?, 101, 'Other forge closed PR', 'dev', 'https://other.example.com/me/app/pull/101', 'main', ?, '', 'ff222', 'closed', 0, ?, ?, ?)`,
		otherForge.ID, pr.Repo, pr.HeadRef, be.s.nowMS(), be.s.nowMS(), be.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_repo, head_sha, state, outside, created_at, updated_at, merged_at)
		VALUES (?, ?, 102, 'Other forge merged PR', 'dev', 'https://other.example.com/me/app/pull/102', 'main', ?, '', 'ff333', 'merged', 0, ?, ?, ?)`,
		otherForge.ID, pr.Repo, pr.HeadRef, be.s.nowMS(), be.s.nowMS(), be.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	be.s.CheckRequestWatches(be.ctx)
	if got := be.request(q.ID); got.State != RequestOpen {
		t.Fatalf("other-forge PR closed session question: state=%s note=%q", got.State, got.Note)
	}

	// Re-open in-repo PR #7 and a second replacement PR #8 on the same branch.
	be.open()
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
	if got := be.request(ambiguousQ.ID); got.State != RequestOpen {
		t.Fatalf("unscoped request closed despite ambiguous multi-forge repo: state=%s note=%q", got.State, got.Note)
	}
	if res := be.hookAs("Stop"); res.Text != "" {
		t.Fatalf("agent woken on closed PR: %q", res.Text)
	}
	if res := be.hookAs("UserPromptSubmit"); res.Text != "" {
		t.Fatalf("agent re-prompted on closed PR: %q", res.Text)
	}
}

// Audit 2917.6: with the 200-request cap removed, >500 unsatisfied watches do
// not starve watch #501+ from being evaluated in CheckRequestWatches.
func TestCheckRequestWatchesPast500DoesNotStarve(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.s.nowMS()
	// Insert 505 open requests with unsatisfied pr-merged watches in a single tx for speed.
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error {
		for i := 1; i <= 505; i++ {
			res, err := t.ExecContext(be.ctx, `INSERT INTO requests(project_id, number, user_id, kind, title, state, payload, created_at, updated_at) VALUES (?,?,?,?,?,'open','{}',?,?)`,
				be.p.ID, 1000+i, be.admin.User.ID, RequestAction, fmt.Sprintf("Old watch %d", i), now, now)
			if err != nil {
				return err
			}
			rid, _ := res.LastInsertId()
			if _, err := t.ExecContext(be.ctx, `INSERT INTO request_watches(request_id, kind, target, ref_id, every_sec, next_at, created_at) VALUES (?,?,?,?,0,?,?)`,
				rid, WatchPRMerged, fmt.Sprintf("me/app#%d", 9000+i), 0, now, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Watched late issue"})
	late := be.ask(RequestInput{Kind: RequestAction, Title: "Late watch #506", ClosesWhen: []WatchInput{{Kind: WatchIssueDone, Target: iss.Key}}})
	if _, err := be.s.db.W.Exec(`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = 'done' LIMIT 1), resolved_at = ? WHERE id = ?`,
		be.p.ID, be.s.nowMS()+1000, iss.ID); err != nil {
		t.Fatal(err)
	}
	be.s.CheckRequestWatches(be.ctx)
	if got := be.request(late.ID); got.State != RequestDone {
		t.Fatalf("watch #506 starved behind 505 unsatisfied watches: state=%s", got.State)
	}
}

// Periodic sweep (CheckRequestWatches) catches >200 historical stale requests
// in one pass (verifying batch continuation, idempotency, and already-answered
// safety) while leaving genuinely open requests untouched (WP-2209).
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
	bMerged.Rounds = []BabysitRound{{N: 1, SHA: prMerged.HeadSHA, Held: &HeldEdit{Files: []string{"ci.yml"}, State: heldAsked}}}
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
	bMerged.Rounds[0].Held.Request = staleHeld.ID
	be.s.saveRounds(be.ctx, bMerged)
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, be.s.nowMS()+1000, prMerged.ID); err != nil {
		t.Fatal(err)
	}

	// Still-relevant open held request on open PR #9 (on current head).
	bOpen.Rounds = []BabysitRound{{N: 1, SHA: prOpen.HeadSHA, Held: &HeldEdit{Files: []string{"ci.yml"}, State: heldAsked}}}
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
	bOpen.Rounds[0].Held.Request = liveHeld.ID
	be.s.saveRounds(be.ctx, bOpen)

	// 205 historical done-issue questions to verify >200 batch draining (Audit 2916.16)
	// plus one already-answered request to verify state='open' guard (Audit 2916.17).
	iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Historical done task"})
	now := be.s.nowMS()
	var staleIDs []int64
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error {
		for i := 1; i <= 205; i++ {
			res, err := t.ExecContext(be.ctx, `INSERT INTO requests(project_id, number, user_id, issue_id, kind, title, state, payload, created_at, updated_at) VALUES (?,?,?,?,?,?,'open','{}',?,?)`,
				be.p.ID, 2000+i, be.admin.User.ID, iss.ID, RequestQuestion, fmt.Sprintf("Historical Q %d", i), now, now)
			if err != nil {
				return err
			}
			id, _ := res.LastInsertId()
			staleIDs = append(staleIDs, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	answeredQ := be.ask(RequestInput{Kind: RequestQuestion, Issue: iss.Key, Title: "Already answered?", Questions: choiceQ()})
	if _, err := be.s.DecideRequest(be.ctx, be.admin, answeredQ.Ref, RequestDecision{Decision: "answer", Text: "sqlite"}); err != nil {
		t.Fatal(err)
	}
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
	for _, id := range staleIDs {
		if got := be.request(id); got.State != RequestDismissed || !strings.Contains(got.Note, iss.Key) {
			t.Fatalf("historical done issue question %d: state=%s note=%q", id, got.State, got.Note)
		}
	}
	if got := be.request(answeredQ.ID); got.State != RequestAnswered || got.Answer != "sqlite" {
		t.Fatalf("already-answered request overwritten: state=%s answer=%q", got.State, got.Answer)
	}
	if got := be.request(liveHeld.ID); got.State != RequestOpen {
		t.Fatalf("live held request closed unexpectedly: state=%s note=%q", got.State, got.Note)
	}
	if got := be.request(relevantQ.ID); got.State != RequestOpen {
		t.Fatalf("relevant standalone request closed unexpectedly: state=%s note=%q", got.State, got.Note)
	}

	// A repeated sweep is a no-op (closes 0).
	if n := be.s.closeStaleRequests(be.ctx); n != 0 {
		t.Fatalf("repeated sweep closed %d requests, want 0", n)
	}
}

// Audit 2939.2: a burst of sweep nudges never runs overlapping scans and
// collapses concurrent triggers into at most one follow-up pass.
func TestStaleSweepNudgeCoalescesBurst(t *testing.T) {
	var c bgCoalescer
	var wg sync.WaitGroup
	spawn := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var running, maxRunning, runs atomic.Int32
	fn := func() {
		cur := running.Add(1)
		for {
			prev := maxRunning.Load()
			if cur <= prev || maxRunning.CompareAndSwap(prev, cur) {
				break
			}
		}
		if runs.Add(1) == 1 {
			close(entered)
			<-release
		}
		running.Add(-1)
	}

	c.trigger(spawn, fn)
	<-entered
	for range 25 {
		c.trigger(spawn, fn)
	}
	close(release)
	wg.Wait()

	if got := maxRunning.Load(); got != 1 {
		t.Fatalf("max concurrent sweeps = %d, want 1", got)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("total sweep runs after 25 queued nudges = %d, want 2 (initial + 1 coalesced follow-up)", got)
	}
}
