package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func humanThread() []ReviewThread {
	return []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
		{ID: "501", Author: "alice", Body: "Handle empty rows.", SHA: "7777777aaaa", At: time.Now()}}}}
}

func TestResolveAPersonsCommentAfterReplying(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.noResolv = true
	be.sg.threads = humanThread()
	pr := be.open()
	list, err := be.s.ListReviewComments(be.ctx, be.agent, pr.ID)
	if err != nil || len(list) != 1 || list[0].Dealt {
		t.Fatalf("list = %+v, %v", list, err)
	}
	ref := list[0].Ref
	if _, err := be.s.ResolveReviewComments(be.ctx, be.agent, ResolveInput{IDs: []string{ref}}); !IsInvalid(err) || !strings.Contains(err.Error(), "say what you did") {
		t.Fatalf("resolve without a reply: %v", err)
	}
	if _, err := be.s.ReplyToReviewComment(be.ctx, be.agent, ref, "Handled in 3f2a9c1."); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(be.sg.replies, "\n"), "Handled in 3f2a9c1.") {
		t.Errorf("replies = %v", be.sg.replies)
	}
	if got, err := be.s.ResolveReviewComments(be.ctx, be.agent, ResolveInput{IDs: []string{ref}}); err != nil || got[0].Verdict != VerdictResolved {
		t.Fatalf("resolve after replying: %+v, %v", got, err)
	}
	c := be.comment("501")
	if !c.Dealt || c.Resolved || !c.Replied {
		t.Errorf("comment = %+v (dealt, not resolved on the forge, replied)", c)
	}
	list, _ = be.s.ListReviewComments(be.ctx, be.agent, pr.ID)
	if !strings.Contains(list[0].ResolvedBy, "(agent)") || !list[0].Dealt {
		t.Errorf("resolved by %q, dealt %v", list[0].ResolvedBy, list[0].Dealt)
	}
	if _, err := be.s.syncReviewComments(be.ctx, pr); err != nil {
		t.Fatal(err)
	}
	if c := be.comment("501"); c.Verdict != VerdictResolved || !c.Dealt {
		t.Errorf("after a read: %+v", c)
	}
	if _, err := be.s.UnresolveReviewComments(be.ctx, be.agent, []string{ref}); err != nil {
		t.Fatal(err)
	}
	if c := be.comment("501"); c.Dealt || c.Verdict != VerdictNew {
		t.Errorf("after unresolve: %+v", c)
	}
}

func TestResolveWithANoteReachesTheForge(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	pr := be.open()
	list, _ := be.s.ListReviewComments(be.ctx, be.agent, pr.ID)
	if _, err := be.s.ResolveReviewComments(be.ctx, be.agent, ResolveInput{IDs: []string{list[0].Ref}, Note: "Not needed: rows is never empty here."}); err != nil {
		t.Fatal(err)
	}
	if len(be.sg.resolved) != 1 || !strings.Contains(strings.Join(be.sg.replies, "\n"), "never empty") {
		t.Errorf("resolved %v replies %v", be.sg.resolved, be.sg.replies)
	}
	if c := be.comment("501"); !c.Resolved || c.Verdict != VerdictResolved {
		t.Errorf("comment = %+v", c)
	}
	if _, err := be.s.UnresolveReviewComments(be.ctx, be.agent, []string{list[0].Ref}); err != nil {
		t.Fatal(err)
	}
	if be.sg.threads[0].Resolved {
		t.Error("thread still resolved on the forge")
	}
}

func TestAgentCantResolveAPersonsOwnCall(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.noResolv = true
	be.sg.threads = humanThread()
	pr := be.open()
	list, _ := be.s.ListReviewComments(be.ctx, be.agent, pr.ID)
	ref := list[0].Ref
	if _, err := be.s.ResolveReviewComments(be.ctx, be.admin, ResolveInput{IDs: []string{ref}}); err != nil {
		t.Fatalf("a person resolves with no reply: %v", err)
	}
	if _, err := be.s.UnresolveReviewComments(be.ctx, be.agent, []string{ref}); !IsInvalid(err) || !strings.Contains(err.Error(), "waits for a person") {
		t.Errorf("an agent reopening a person's resolution: %v", err)
	}
	if _, err := be.s.ReactToReviewComment(be.ctx, be.agent, ref, "sparkles"); !IsInvalid(err) {
		t.Errorf("odd emoji: %v", err)
	}
	if _, err := be.s.ReactToReviewComment(be.ctx, be.agent, ref, "👀"); err != nil {
		t.Fatal(err)
	}
	if got := be.sg.reacted(); len(got) != 1 || got[0] != "inline:501:eyes" {
		t.Errorf("reacted = %v", got)
	}
}

func TestResolvedFindingStopsBlockingTheGateOnForgejo(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.sg.noResolv = true
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	agent := *se.admin
	agent.Agent = "anthropic/claude-opus-5-5"
	list, err := se.s.ListReviewComments(se.ctx, &agent, pr.ID)
	if err != nil || len(list) != 1 || list[0].FindingID == 0 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if _, err := se.s.ResolveReviewComments(se.ctx, &agent, ResolveInput{IDs: []string{list[0].Ref}}); !IsInvalid(err) {
		t.Fatalf("a finding needs a note: %v", err)
	}
	if _, err := se.s.ResolveReviewComments(se.ctx, &agent, ResolveInput{IDs: []string{list[0].Ref}, Note: "The caller checks."}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if fs := se.findings(5); fs[0].State != FindingResolved {
		t.Fatalf("finding = %+v", fs[0])
	}
	se.s.checkPR(se.ctx, pr.ID, "test")
	if fs := se.findings(5); fs[0].State != FindingResolved {
		t.Fatalf("finding reopened by a read: %+v", fs[0])
	}
	if _, err := se.s.UnresolveReviewComments(se.ctx, &agent, []string{list[0].Ref}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if fs := se.findings(5); fs[0].State != FindingOpen {
		t.Fatalf("finding after unresolve = %+v", fs[0])
	}
}

func TestDismissFindingResolvesAndReopenUnresolvesThread(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	if se.sg.threads[0].Resolved {
		t.Fatalf("expected thread initially unresolved")
	}

	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if got, err := se.s.DismissFinding(se.ctx, agent, fs[0].ID, "false positive"); err != nil || got.State != FindingDismissed {
		t.Fatalf("DismissFinding = %+v %v", got, err)
	}
	se.s.Wait()
	if !se.sg.threads[0].Resolved {
		t.Fatalf("expected DismissFinding to resolve thread on forge")
	}
	if fs = se.findings(5); fs[0].State != FindingDismissed {
		t.Fatalf("finding after dismissal's check = %+v, want dismissed", fs[0])
	}

	if got, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); err != nil || got.State != FindingOpen {
		t.Fatalf("ReopenFinding = %+v %v", got, err)
	}
	if se.sg.threads[0].Resolved {
		t.Fatalf("expected ReopenFinding to unresolve thread on forge")
	}
	// A subsequent PR check must keep the finding open instead of seeing a stale
	// resolved thread on the forge and flipping it back to resolved.
	se.s.checkPR(se.ctx, se.pr(5).ID, "test")
	if fs = se.findings(5); fs[0].State != FindingOpen {
		t.Fatalf("finding after checkPR = %+v, want open", fs[0])
	}
}

// A forge that refuses to reopen a thread that is still resolved stops the
// reopen, with nothing written: otherwise the next check reads the resolved
// thread and closes the finding again. Once the forge takes it, the reopen
// goes through.
func TestReopenFindingRefusedWhileThreadStaysResolved(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	if _, err := se.s.DismissFinding(se.ctx, se.admin, fs[0].ID, "false positive"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	se.sg.sm.Lock()
	se.sg.unresolveErr = errors.New("403 forbidden")
	se.sg.sm.Unlock()
	if _, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); !IsInvalid(err) || !strings.Contains(err.Error(), "resolved on the forge") {
		t.Fatalf("ReopenFinding = %v, want refused while the thread stays resolved", err)
	}
	se.s.Wait()
	if got := se.findings(5); got[0].State != FindingDismissed {
		t.Fatalf("finding after a refused reopen = %s, want dismissed", got[0].State)
	}
	se.sg.sm.Lock()
	se.sg.unresolveErr = nil
	se.sg.sm.Unlock()
	if got, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); err != nil || got.State != FindingOpen {
		t.Fatalf("ReopenFinding = %+v %v", got, err)
	}
	se.s.Wait()
	se.s.checkPR(se.ctx, se.pr(5).ID, "test")
	if got := se.findings(5); got[0].State != FindingOpen {
		t.Fatalf("finding after the reopen's check = %s, want open", got[0].State)
	}
}

// A finding whose forge comment is gone (the unresolve's 404) reopens: no
// thread is left to close it again.
func TestReopenFindingWhoseThreadIsGone(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if _, err := se.s.DismissFinding(se.ctx, se.admin, fs[0].ID, "false positive"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	se.sg.sm.Lock()
	se.sg.threads = nil
	se.sg.unresolveErr = errors.New(`404 {"message":"comment not found"}`)
	se.sg.sm.Unlock()
	if got, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); err != nil || got.State != FindingOpen {
		t.Fatalf("ReopenFinding = %+v %v, want open: the thread is gone", got, err)
	}
	se.s.Wait()
	se.s.checkPR(se.ctx, se.pr(5).ID, "test")
	if got := se.findings(5); got[0].State != FindingOpen {
		t.Fatalf("finding after the reopen's check = %s, want open", got[0].State)
	}
}

// On a forge with no unresolve route (Forgejo before 18), a finding a person
// resolved on the forge can't be reopened in Waypoint while the thread stays
// resolved (the next check would close it again without a word); once the
// person reopens the conversation there, the finding follows.
func TestReopenFindingResolvedOnForgeWithoutUnresolve(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	se.sg.sm.Lock()
	se.sg.noResolv = true
	se.sg.threads[0].Resolved, se.sg.threads[0].ResolvedBy = true, "sam"
	se.sg.sm.Unlock()
	se.s.checkPR(se.ctx, pr.ID, "test")
	fs := se.findings(5)
	if len(fs) != 1 || fs[0].State != FindingResolved {
		t.Fatalf("findings after a person resolved the thread = %+v, want resolved", fs)
	}
	if _, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); !IsInvalid(err) || !strings.Contains(err.Error(), "reopen the conversation there") {
		t.Fatalf("ReopenFinding = %v, want refused while the thread stays resolved", err)
	}
	se.sg.sm.Lock()
	se.sg.threads[0].Resolved, se.sg.threads[0].ResolvedBy = false, ""
	se.sg.sm.Unlock()
	se.s.checkPR(se.ctx, pr.ID, "test")
	if got := se.findings(5); got[0].State != FindingOpen {
		t.Fatalf("finding after the conversation was reopened on the forge = %s, want open", got[0].State)
	}
}

// A resolved thread whose resolver can't be looked up just now refuses the
// reopen too: the check that can look them up would close the finding again.
func TestReopenFindingRefusedWhileResolverUnchecked(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if _, err := se.s.DismissFinding(se.ctx, se.admin, fs[0].ID, "false positive"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	se.sg.resolve(0, "sam")
	se.sg.sm.Lock()
	se.sg.unresolveErr = errors.New("403 forbidden")
	se.sg.sm.Unlock()
	if _, err := se.s.db.W.Exec(`ALTER TABLE forge_people RENAME TO forge_people_away`); err != nil {
		t.Fatal(err)
	}
	_, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID)
	se.s.Wait()
	if _, rerr := se.s.db.W.Exec(`ALTER TABLE forge_people_away RENAME TO forge_people`); rerr != nil {
		t.Fatal(rerr)
	}
	if !IsInvalid(err) || !strings.Contains(err.Error(), "who resolved it couldn't be checked") {
		t.Fatalf("ReopenFinding = %v, want refused while the resolver can't be checked", err)
	}
	if got := se.findings(5); got[0].State != FindingDismissed {
		t.Fatalf("finding after a refused reopen = %s, want dismissed", got[0].State)
	}
}

// A forge that hangs on one pull request's thread holds up only that pull
// request's threads, not every other's.
func TestThreadLockIsPerPullRequest(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	defer se.s.lockThreads(1)()
	done := make(chan struct{})
	go func() {
		se.s.lockThreads(2)()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("another pull request's thread lock waited for this one's")
	}
}

// A verdict given on a comment loaded before its finding changed state
// doesn't overwrite the newer state: a finding settled since keeps how it was
// settled, and one reopened since stays open with its thread unresolved.
func TestVerdictOnStaleCommentKeepsNewerFindingState(t *testing.T) {
	load := func(se *shipEnv) *PRReviewComment {
		t.Helper()
		list, err := se.s.ListReviewComments(se.ctx, se.admin, se.pr(5).ID)
		if err != nil || len(list) != 1 || list[0].Kind != "inline" || list[0].FindingID == 0 {
			t.Fatalf("list = %+v %v", list, err)
		}
		return list[0]
	}
	start := func() *shipEnv {
		se := newShipEnv(t, "forgejo")
		se.gate("P2")
		se.pullHook("opened", testPR)
		se.drain()
		return se
	}
	by := rcBy{kind: "person", name: "ada"}

	t.Run("settled since", func(t *testing.T) {
		se := start()
		stale := load(se)
		if _, err := se.s.DismissFinding(se.ctx, se.admin, stale.FindingID, "false positive"); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()
		if err := se.s.markComment(se.ctx, se.pr(5), stale, VerdictResolved, "done", "", by, 0); err != nil {
			t.Fatal(err)
		}
		if got := se.findings(5); got[0].State != FindingDismissed {
			t.Fatalf("finding = %s, want the dismissal kept", got[0].State)
		}
	})

	// said counts Waypoint's replies on the forge.
	said := func(se *shipEnv) int {
		se.sg.sm.Lock()
		defer se.sg.sm.Unlock()
		return len(se.sg.replies)
	}
	for _, to := range settlingVerdicts {
		t.Run("reopened since, "+to, func(t *testing.T) {
			se := start()
			id := load(se).FindingID
			if _, err := se.s.DismissFinding(se.ctx, se.admin, id, "false positive"); err != nil {
				t.Fatal(err)
			}
			se.s.Wait()
			stale := load(se)
			if !stale.Dealt {
				t.Fatalf("comment of a dismissed finding = %+v, want dealt with", stale)
			}
			if _, err := se.s.ReopenFinding(se.ctx, se.admin, id); err != nil {
				t.Fatal(err)
			}
			se.s.Wait()
			before := said(se)
			var re *findingReopenedError
			if err := se.s.markComment(se.ctx, se.pr(5), stale, to, "done", "", by, 0); !errors.As(err, &re) || !IsInvalid(err) {
				t.Fatalf("markComment = %v, want it refused: the finding was reopened", err)
			}
			if n := said(se); n != before {
				t.Errorf("%d replies posted for a refused verdict", n-before)
			}
			if se.sg.threads[0].Resolved {
				t.Error("the reopened finding's thread was resolved by a verdict on its older state")
			}
			se.s.checkPR(se.ctx, se.pr(5).ID, "test")
			if got := se.findings(5); got[0].State != FindingOpen {
				t.Errorf("finding = %s, want it still open", got[0].State)
			}
			// Nothing settled is left on the comment: it is owed again, and
			// a verdict on it as it is now is taken.
			now := load(se)
			if now.Verdict != VerdictNew || now.Dealt {
				t.Fatalf("comment = verdict %s, dealt %v; want it owed again", now.Verdict, now.Dealt)
			}
			if err := se.s.markComment(se.ctx, se.pr(5), now, VerdictResolved, "done", "", by, 0); err != nil {
				t.Fatalf("a verdict on the reopened finding = %v", err)
			}
			if got := load(se); got.Verdict != VerdictResolved || !got.Dealt {
				t.Errorf("comment = verdict %s, dealt %v; want resolved", got.Verdict, got.Dealt)
			}
		})
	}
}

// A finding reopened by reopening its conversation on the forge has its
// comment owed again too, not left with the verdict it was settled with.
func TestReopenOnForgeReopensTheComment(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	check := func(state, verdict string, dealt bool) {
		t.Helper()
		se.s.checkPR(se.ctx, pr.ID, "test")
		list, err := se.s.ListReviewComments(se.ctx, se.admin, pr.ID)
		if err != nil || len(list) != 1 {
			t.Fatalf("list = %+v %v", list, err)
		}
		if got := se.findings(5); got[0].State != state || list[0].Verdict != verdict || list[0].Dealt != dealt {
			t.Fatalf("finding %s, comment %s, dealt %v; want %s, %s, %v", got[0].State, list[0].Verdict, list[0].Dealt, state, verdict, dealt)
		}
	}
	se.sg.sm.Lock()
	se.sg.threads[0].Resolved, se.sg.threads[0].ResolvedBy = true, "sam"
	se.sg.sm.Unlock()
	check(FindingResolved, VerdictDismissed, true)
	se.sg.sm.Lock()
	se.sg.threads[0].Resolved, se.sg.threads[0].ResolvedBy = false, ""
	se.sg.sm.Unlock()
	check(FindingOpen, VerdictNew, false)
}

// A reopen right after a dismissal must win over the dismissal's background
// resolve, whichever reaches the forge first.
func TestReopenFindingRacesDismissalResolve(t *testing.T) {
	for i := 0; i < 20; i++ {
		se := newShipEnv(t, "forgejo")
		se.gate("P2")
		se.pullHook("opened", testPR)
		se.drain()
		fs := se.findings(5)
		if _, err := se.s.DismissFinding(se.ctx, se.admin, fs[0].ID, "false positive"); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()
		se.s.checkPR(se.ctx, se.pr(5).ID, "test")
		if got := se.findings(5); got[0].State != FindingOpen || se.sg.threads[0].Resolved {
			t.Fatalf("round %d: finding %s, thread resolved=%v; want open and unresolved", i, got[0].State, se.sg.threads[0].Resolved)
		}
	}
}

// After a reopen in Waypoint, a resolve that comes later counts, whoever
// makes it: an agent marking the finding's comment fixed resolves the thread
// with Waypoint's account, and the next check resolves the finding.
func TestReopenedFindingFollowsALaterResolve(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	if _, err := se.s.DismissFinding(se.ctx, se.admin, fs[0].ID, "false positive"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if _, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	pr := se.pr(5)
	se.s.checkPR(se.ctx, pr.ID, "test")
	if got := se.findings(5); got[0].State != FindingOpen {
		t.Fatalf("finding after the reopen's check = %s, want open", got[0].State)
	}
	list, err := se.s.ListReviewComments(se.ctx, se.admin, pr.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if _, err := se.s.FixedReviewComments(se.ctx, agent, FixedInput{IDs: []string{list[0].Ref}, SHA: pr.HeadSHA}); err != nil {
		t.Fatal(err)
	}
	if !se.sg.threads[0].Resolved {
		t.Fatalf("marking the comment fixed should resolve its thread")
	}
	se.s.Wait()
	se.s.checkPR(se.ctx, pr.ID, "test")
	if got := se.findings(5); got[0].State == FindingOpen {
		t.Fatalf("finding after its thread was resolved for a fix = %s, want it closed", got[0].State)
	}
}

// A close scheduled for a finding that is open again by the time it runs (a
// dismissal reopened before its background close) neither replies nor
// resolves: the thread must not say "Dismissed" over an open finding.
func TestCloseFindingThreadSkipsReopenedFinding(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if len(fs) != 1 || fs[0].State != FindingOpen || fs[0].threadID == "" {
		t.Fatalf("findings = %+v", fs)
	}
	se.sg.sm.Lock()
	replies := len(se.sg.replies)
	se.sg.sm.Unlock()
	dismissed := *fs[0]
	dismissed.State = FindingDismissed // what the close was scheduled for
	se.s.closeFindingThread(se.ctx, se.pr(5), &dismissed, "Dismissed in Waypoint by Ada.", true)
	se.sg.sm.Lock()
	defer se.sg.sm.Unlock()
	if len(se.sg.replies) != replies {
		t.Errorf("replies = %v, want none added for an open finding", se.sg.replies[replies:])
	}
	if se.sg.threads[0].Resolved {
		t.Errorf("an open finding's thread was resolved")
	}
}

// Dismissing a person's own inline comment (no finding behind it) leaves
// their conversation open on the forge; only a finding's thread is resolved.
func TestDismissPersonsInlineCommentLeavesThreadOpen(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	se.sg.sm.Lock()
	se.sg.threads = append(se.sg.threads, ReviewThread{ID: "TX", Path: "app/login.go", Line: 12,
		Comments: []ThreadComment{{ID: "9", Author: "alice", Body: "Consider logging the user id here.", At: se.s.now()}}})
	se.sg.sm.Unlock()
	pr := se.pr(5)
	if _, err := se.s.syncReviewComments(se.ctx, pr); err != nil {
		t.Fatal(err)
	}
	// alice's comment is held as outside text until a person lets it through.
	if _, err := se.s.db.W.Exec(`UPDATE outside_pr_text SET state = 'approved' WHERE pr_id = ? AND external_id = '9'`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.syncReviewComments(se.ctx, pr); err != nil {
		t.Fatal(err)
	}
	list, err := se.s.ListReviewComments(se.ctx, se.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	for _, rc := range list {
		if rc.Kind == "inline" && rc.FindingID == 0 && rc.Author == "alice" {
			ref = rc.Ref
		}
	}
	if ref == "" {
		t.Fatalf("no inline comment from alice in %d comments", len(list))
	}
	rc, err := se.s.DismissReviewComment(se.ctx, se.admin, ref, "not applicable")
	if err != nil || rc.Verdict != VerdictDismissed {
		t.Fatalf("DismissReviewComment = %+v %v", rc, err)
	}
	se.sg.sm.Lock()
	defer se.sg.sm.Unlock()
	for _, th := range se.sg.threads {
		if th.ID == "TX" && th.Resolved {
			t.Fatalf("a person's dismissed inline comment had its thread resolved")
		}
	}
}

// A forge without an unresolve route (Forgejo before 18) still lets a
// dismissed finding reopen in Waypoint: Waypoint couldn't resolve its thread
// either, so nothing closes it again.
func TestReopenFindingOnForgeWithoutUnresolve(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	se.sg.sm.Lock()
	se.sg.noResolv = true
	se.sg.sm.Unlock()
	fs := se.findings(5)
	if _, err := se.s.DismissFinding(se.ctx, se.admin, fs[0].ID, "false positive"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if got, err := se.s.ReopenFinding(se.ctx, se.admin, fs[0].ID); err != nil || got.State != FindingOpen {
		t.Fatalf("ReopenFinding = %+v %v", got, err)
	}
	se.s.Wait()
	se.s.checkPR(se.ctx, se.pr(5).ID, "test")
	if got := se.findings(5); got[0].State != FindingOpen {
		t.Fatalf("finding after the reopen's check = %s, want open", got[0].State)
	}
}

// Taking back a dismissed finding's comment reopens the finding's thread on
// the forge even when Waypoint hasn't yet recorded the comment as resolved
// there (the dismissal's background resolve ran after the last sync), so the
// next check doesn't close the finding again.
func TestUnresolveCommentReopensFindingThread(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	list, err := se.s.ListReviewComments(se.ctx, se.admin, pr.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}
	if _, err := se.s.DismissReviewComment(se.ctx, se.admin, list[0].Ref, "not applicable"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if !se.sg.threads[0].Resolved {
		t.Fatalf("dismissing the finding's comment should resolve its thread")
	}
	if _, err := se.s.db.W.Exec(`UPDATE review_comments SET resolved = 0 WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.UnresolveReviewComments(se.ctx, se.admin, []string{list[0].Ref}); err != nil {
		t.Fatalf("UnresolveReviewComments: %v", err)
	}
	if se.sg.threads[0].Resolved {
		t.Fatalf("the finding's thread is still resolved on the forge")
	}
	se.s.checkPR(se.ctx, pr.ID, "test")
	if got := se.findings(5); got[0].State != FindingOpen {
		t.Fatalf("finding after the comment was taken back = %s, want open", got[0].State)
	}
}

func TestDismissReviewCommentResolvesInlineThread(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	list, err := se.s.ListReviewComments(se.ctx, se.admin, pr.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}
	rc, err := se.s.DismissReviewComment(se.ctx, se.admin, list[0].Ref, "not applicable")
	if err != nil {
		t.Fatalf("DismissReviewComment: %v", err)
	}
	if !rc.Resolved || !se.sg.threads[0].Resolved {
		t.Fatalf("expected DismissReviewComment to resolve inline thread: rc.Resolved=%v forge.Resolved=%v", rc.Resolved, se.sg.threads[0].Resolved)
	}
	if _, err := se.s.UnresolveReviewComments(se.ctx, se.admin, []string{rc.Ref}); err != nil {
		t.Fatalf("UnresolveReviewComments: %v", err)
	}
	if se.sg.threads[0].Resolved {
		t.Fatalf("expected UnresolveReviewComments to unresolve thread on forge")
	}
}

// A packet drops the review note Waypoint signs its own comments with,
// however an admin worded it, and keeps everyone else's text whole.
func TestPacketBody(t *testing.T) {
	cases := map[string]string{
		"Off by one.\n\n<sub>**Automated review** by haiku · not checked by a person; verify before acting on it.</sub>\n<!-- waypoint-finding -->": "Off by one.",
		"Off by one.\n\n<sub>Bot notes, read with care</sub>\n<!-- waypoint-finding run=3 n=1 -->":                                                  "Off by one.",
		"Fixed in abc.\n\n<sub>**Automated review** by sonnet</sub>\n<!-- waypoint-reply -->":                                                       "Fixed in abc.",
		"Looks wrong.\n\n<sub>my footnote</sub>":   "Looks wrong.\n\n<sub>my footnote</sub>",
		"<!-- waypoint-finding -->\nNo note here.": "No note here.",
	}
	for in, want := range cases {
		if got := packetBody(in); got != want {
			t.Errorf("packetBody(%q) = %q, want %q", in, got, want)
		}
	}
}

// Any project editor (including an agent of another family) can post a
// top-level conversation comment on a pull request.
func TestCommentOnPullRequest(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	pr := ForgePR{Number: 9, Title: "By Codex", Author: "robin", HeadRef: "c", HeadSHA: "9999999aaaa", State: "open", Body: "Generated by Codex"}
	se.fg.setPR(se.f, "me/app", pr, sampleDiff)
	se.pullHook("opened", pr)
	se.s.Wait()
	id := se.pr(9).ID

	claude := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	c, err := se.s.CommentOnPullRequest(se.ctx, claude, id, "Reordered behind #613 while CI settles.")
	if err != nil || c == nil || c.Body != "Reordered behind #613 while CI settles." {
		t.Fatalf("another agent commenting on PR: %+v %v", c, err)
	}
	if _, err := se.s.CommentOnPullRequest(se.ctx, claude, id, "   "); !IsInvalid(err) {
		t.Errorf("blank comment: %v, want invalid", err)
	}
	noPerm := &Actor{User: se.admin.User, Agent: claude.Agent, Permissions: PermissionSet{PermPullsRead: true}}
	if _, err := se.s.CommentOnPullRequest(se.ctx, noPerm, id, "hi"); !errors.Is(err, ErrForbidden) {
		t.Errorf("without pulls.write: %v, want forbidden", err)
	}
	viewer := se.user("vic", false)
	if err := se.s.SetMember(se.ctx, se.admin, se.p.Key, viewer.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CommentOnPullRequest(se.ctx, viewer, id, "hi"); !errors.Is(err, ErrForbidden) {
		t.Errorf("viewer: %v, want forbidden", err)
	}
	if n := se.auditCount("pr.comment", "Reordered behind #613"); n != 1 {
		t.Errorf("audit count = %d, want 1", n)
	}
}

// cancelingForge ends the caller's context as soon as it takes a comment.
type cancelingForge struct {
	*prForge
	cancel context.CancelFunc
}

func (c cancelingForge) PostPRComment(ctx context.Context, f *Forge, repo string, n int, body string) (*ForgeComment, error) {
	defer c.cancel()
	return c.prForge.PostPRComment(ctx, f, repo, n, body)
}

// A comment the forge took is audited though the caller has gone away.
func TestCommentOnPullRequestAuditsAfterCancel(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	pr := ForgePR{Number: 9, Title: "By Codex", Author: "robin", HeadRef: "c", HeadSHA: "9999999aaaa", State: "open"}
	se.fg.setPR(se.f, "me/app", pr, sampleDiff)
	se.pullHook("opened", pr)
	se.s.Wait()
	id := se.pr(9).ID

	ctx, cancel := context.WithCancel(se.ctx)
	defer cancel()
	se.s.Forges = cancelingForge{prForge: se.fg, cancel: cancel}
	if _, err := se.s.CommentOnPullRequest(ctx, se.admin, id, "Posted as the caller left."); err != nil {
		t.Fatal(err)
	}
	if n := se.auditCount("pr.comment", "Posted as the caller left."); n != 1 {
		t.Errorf("audit count = %d, want 1", n)
	}
}
