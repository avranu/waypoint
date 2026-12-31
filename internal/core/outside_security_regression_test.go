package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// WP-2181 (21.1): A stranger (or a listed agent account) resolving a finding
// thread or reacting with thumbs-down must not resolve/dismiss the finding,
// clear the review gate, or dismiss a review comment thread.
func TestOutsideStrangerResolveOrDownvoteCannotClearGate(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, se.f.ID, []ForgePersonInput{
		{Login: "sam", User: se.admin.User.Username, PersonOnly: true},
		{Login: "claude", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	se.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":11,"severity":"high","claim":"The nil check is inverted.","suggestion":""}]}`
	se.pullHook("opened", testPR)
	se.s.Wait()
	se.drain()
	se.sg.setChecks(testPR.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
	se.poll()
	if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if pr := se.pr(5); pr.GateState != GateFailure {
		t.Fatalf("gate before attack = %q, want failure", pr.GateState)
	}
	rootID := se.sg.thread(0).Comments[0].ID

	// Stranger resolves the thread: finding stays open, gate stays failed, PR does not merge.
	se.sg.resolve(0, "mallory")
	se.s.checkPR(se.ctx, se.pr(5).ID, "stranger-resolve")
	se.s.Wait()
	if pr := se.pr(5); pr.GateState != GateFailure {
		t.Fatalf("stranger resolve cleared gate: state=%q", pr.GateState)
	}
	if m := se.sg.merged(); len(m) != 0 {
		t.Fatalf("stranger resolve caused merge: %+v", m)
	}

	// Listed agent account (user_id NULL) resolves the thread: still blocked.
	se.sg.resolve(0, "claude")
	se.s.checkPR(se.ctx, se.pr(5).ID, "agent-resolve")
	se.s.Wait()
	if pr := se.pr(5); pr.GateState != GateFailure {
		t.Fatalf("agent resolve cleared gate: state=%q", pr.GateState)
	}

	// Unresolve on the forge, then stranger and listed agent react with thumbs-down.
	se.sg.sm.Lock()
	se.sg.threads[0].Resolved, se.sg.threads[0].ResolvedBy = false, ""
	se.sg.reacts[rootID] = []Reaction{{Emoji: "-1", User: "mallory"}, {Emoji: "thumbsdown", User: "claude"}}
	se.sg.sm.Unlock()
	se.s.checkPR(se.ctx, se.pr(5).ID, "stranger-downvote")
	se.s.Wait()
	if pr := se.pr(5); pr.GateState != GateFailure {
		t.Fatalf("stranger/agent downvote cleared gate: state=%q", pr.GateState)
	}
	if m := se.sg.merged(); len(m) != 0 {
		t.Fatalf("stranger/agent downvote caused merge: %+v", m)
	}

	// A Waypoint person's thumbs-down dismisses the finding and clears the gate.
	se.sg.sm.Lock()
	se.sg.reacts[rootID] = append(se.sg.reacts[rootID], Reaction{Emoji: "-1", User: "sam"})
	se.sg.sm.Unlock()
	se.s.checkPR(se.ctx, se.pr(5).ID, "person-downvote")
	se.s.Wait()
	if pr := se.pr(5); pr.GateState != GateSuccess {
		t.Fatalf("person downvote did not clear gate: state=%q", pr.GateState)
	}
}

// WP-2181 (21.2): evalGate must never post waypoint/review=success (or update
// gate_state/gate_sha) on an unapproved outside=1 PR, whether triggered by
// SetRepoGate/regate, checkAfterActivity, or @waypoint check.
func TestOutsidePRNeverGetsGreenReviewGate(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	theirs := ForgePR{
		Number: 61, Title: "Stranger PR", Body: "untrusted body", Author: "mallory",
		HeadRef: "stranger", HeadSHA: "aaaaaaa6161", State: "open", HeadRepo: "mallory/app",
	}
	se.pullHook("opened", theirs)
	se.s.Wait()
	se.drain()
	pr := se.pr(61)
	if !pr.Outside {
		t.Fatal("expected PR #61 to be outside")
	}

	// Path 1: SetRepoGate -> regate.
	med := "medium"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &med); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	// Path 2: @waypoint check comment from a Waypoint person.
	se.send("issue_comment", map[string]any{
		"action":     "created",
		"repository": map[string]any{"full_name": "me/app"},
		"issue":      map[string]any{"number": 61, "pull_request": map[string]any{"url": "x"}, "html_url": pr.URL},
		"comment":    map[string]any{"id": 9001, "body": "@waypoint check", "user": map[string]any{"login": "sam"}},
	})
	se.s.Wait()

	// Path 3: direct evalGate / checkAfterActivity.
	if err := se.s.evalGate(se.ctx, pr.ID); err != nil {
		t.Fatal(err)
	}
	se.s.checkAfterActivity(se.ctx, se.f, "me/app", 61)
	se.s.Wait()

	if n := se.sg.postedOn(theirs.HeadSHA); n != 0 {
		t.Fatalf("posted %d gate status(es) on unapproved outside PR: last=%+v", n, se.sg.lastStatus(theirs.HeadSHA))
	}
	if cur := se.pr(61); cur.GateState != "" || cur.gateSHA != "" {
		t.Fatalf("stored gate state on unapproved outside PR: state=%q sha=%q", cur.GateState, cur.gateSHA)
	}
}

// WP-2181 (21.4): A never-approved outside PR must not be auto-armed; a
// re-held outside PR must lose non-label arms, halt babysitting, and refuse
// markDraft / markReady title edits so its forge title is never overwritten
// with "" or "WIP: ".
func TestReheldOutsidePRDisarmsBlocksAutoArmBabysitAndDraftTitleEdits(t *testing.T) {
	be := newBabysitEnv(t)
	if err := be.s.SetRepoMergePolicy(be.ctx, be.admin, be.p.Key, be.repo.ID, MergePolicyInput{
		AutoMerge: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	theirs := ForgePR{
		Number: 71, Title: "Stranger feature", Body: "hello", Author: "mallory",
		HeadRef: "stranger-feat", HeadSHA: "aaaaaaa7171", State: "open", HeadRepo: "me/app",
	}
	be.sg.setPR(be.f, "me/app", theirs, sampleDiff)
	be.pullHook("opened", theirs)
	be.s.Wait()
	be.drain()

	// Never-approved same-repo outside PR must not be auto-armed by RefreshPullRequests or applyMergePolicy.
	be.s.RefreshPullRequests(be.ctx)
	be.s.applyMergePolicy(be.ctx, be.f.ID, "me/app")
	be.s.Wait()
	if pr := be.pr(71); !pr.Outside || pr.ArmedAt != nil {
		t.Fatalf("unapproved outside PR armed: outside=%v armed=%v", pr.Outside, pr.ArmedAt)
	}

	// Approve, arm as a person (non-label arm), and start babysitting.
	held, err := be.s.ListOutsidePR(be.ctx, be.admin, be.pr(71).ID)
	if err != nil || len(held) != 1 {
		t.Fatalf("held = %+v %v", held, err)
	}
	if err := be.s.ApproveOutsidePR(be.ctx, be.admin, held[0].ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.drain()
	be.sg.setChecks(theirs.HeadSHA, CommitCheck{Name: "ci", State: CheckPending})
	if _, err := be.s.MergePR(be.ctx, be.admin, be.pr(71).ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.StartBabysit(be.ctx, be.admin, be.pr(71).ID, BabysitInput{Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	if pr := be.pr(71); pr.ArmedAt == nil {
		t.Fatal("expected PR #71 to be armed after approval")
	}

	// Stranger pushes a new head and changes the title: PR becomes outside=1 with blank title.
	theirs.HeadSHA = "bbbbbbb7171"
	theirs.Title = "Renamed by stranger"
	be.sg.setPR(be.f, "me/app", theirs, sampleDiff)
	be.pullHook("synchronize", theirs)
	be.s.Wait()

	reheld := be.pr(71)
	if !reheld.Outside || reheld.Title != "" {
		t.Fatalf("expected reheld outside PR with blank title, got outside=%v title=%q", reheld.Outside, reheld.Title)
	}
	if reheld.ArmedAt != nil || reheld.QueuedAt != nil {
		t.Fatalf("reheld outside PR kept non-label arm/queue: armed=%v queued=%v", reheld.ArmedAt, reheld.QueuedAt)
	}

	// RefreshPullRequests / applyMergePolicy must not re-arm it.
	be.s.RefreshPullRequests(be.ctx)
	be.s.applyMergePolicy(be.ctx, be.f.ID, "me/app")
	be.s.Wait()
	if pr := be.pr(71); pr.ArmedAt != nil {
		t.Fatalf("reheld outside PR was auto-armed: %v", pr.ArmedAt)
	}

	// Babysit step must park as NeedsPerson and never proceed.
	be.sg.setChecks(theirs.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
	be.poll()
	be.s.babysitStep(be.ctx, reheld.ID, false)
	be.s.Wait()
	b, err := be.s.latestBabysit(be.ctx, be.s.db.R, reheld.ID)
	if err != nil || b == nil || b.State != BabysitNeedsPerson {
		t.Fatalf("babysit on reheld outside PR: %+v %v", b, err)
	}

	// markDraft and markReady must refuse and never overwrite the forge title.
	if err := be.s.markDraft(be.ctx, reheld); err == nil {
		t.Fatal("markDraft succeeded on reheld outside PR")
	}
	draftCopy := *reheld
	draftCopy.State = "draft"
	if err := be.s.markReady(be.ctx, &draftCopy); err == nil {
		t.Fatal("markReady succeeded on reheld outside PR")
	}
	if edited := be.sg.edits(); len(edited) != 0 {
		t.Fatalf("EditPRTitle was called on reheld outside PR: %q", edited)
	}
}

// WP-2181 (21.6): Adding a login to a Forgejo forge's People list must not
// release a copied GitHub PR whose forge_author is the mirror/copier rather
// than that login, nor delete its held outside_pr_text row.
func TestReleaseOutsidePRsDoesNotReleaseCopiedGitHubPR(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forges SET mirror_account = 'sam' WHERE id = ?`, se.f.ID); err != nil {
		t.Fatal(err)
	}
	se.f.MirrorAccount = "sam"
	agent := &Actor{User: se.admin.User, Agent: "anthropic/claude-opus-5-5"}

	copied := ForgePR{
		Number: 81, Title: "Copied GitHub PR", Body: "_Opened on GitHub by **mallory** as #81._\n\nbody",
		Author: "sam", HeadRef: "gh-81", HeadSHA: "aaaaaaa8181", State: "open", HeadRepo: "me/app",
	}
	native := ForgePR{
		Number: 82, Title: "Native Forgejo PR", Body: "native body",
		Author: "mallory", HeadRef: "fj-82", HeadSHA: "aaaaaaa8282", State: "open", HeadRepo: "me/app",
	}
	se.pullHook("opened", copied)
	se.pullHook("opened", native)
	se.s.Wait()
	if !se.pr(81).Outside || !se.pr(82).Outside {
		t.Fatalf("expected both PRs outside before mapping: copied=%v native=%v", se.pr(81).Outside, se.pr(82).Outside)
	}

	// Add mallory to the Forgejo forge (NOT a GitHub forge).
	se.forgePeople(se.f, "me", "sam", "mallory")
	se.s.Wait()

	// Native Forgejo PR #82 IS released; copied GitHub PR #81 MUST stay outside with its held row intact.
	if p := se.pr(82); p.Outside || p.Title != native.Title {
		t.Fatalf("native PR not released: outside=%v title=%q", p.Outside, p.Title)
	}
	if p := se.pr(81); !p.Outside || p.Title != "" {
		t.Fatalf("copied GitHub PR released by Forgejo mapping: outside=%v title=%q", p.Outside, p.Title)
	}
	if _, err := se.s.GetPullRequest(se.ctx, agent, se.pr(81).ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("agent saw copied GitHub PR: %v", err)
	}
	if held, err := se.s.ListOutsidePR(se.ctx, se.admin, se.pr(81).ID); err != nil || len(held) != 1 {
		t.Fatalf("copied GitHub PR lost its held outside_pr_text row: held=%+v err=%v", held, err)
	}
}

// WP-2183 (19.1): A listed forge agent account (user_id NULL) must not execute
// @waypoint PR commands (pause, resume, review, full review, check).
func TestForgeAgentAccountBlockedFromPRCommands(t *testing.T) {
	pe := newPREnv(t, "github")
	if _, err := pe.s.SetForgePeople(pe.ctx, pe.admin, pe.f.ID, []ForgePersonInput{
		{Login: "sam", User: pe.admin.User.Username, PersonOnly: true},
		{Login: "claude", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}
	pe.pullHook("opened", ForgePR{
		Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open", HeadRepo: "me/app",
	})
	pe.s.Wait()
	pe.drain()

	for i, cmd := range []string{"@waypoint pause", "@waypoint full review", "@waypoint check"} {
		pe.send("issue_comment", map[string]any{
			"action":     "created",
			"repository": map[string]any{"full_name": "me/app"},
			"issue":      map[string]any{"number": 5, "pull_request": map[string]any{"url": "x"}, "html_url": "https://git.example.com/me/app/pulls/5"},
			"comment":    map[string]any{"id": 100 + i, "body": cmd, "user": map[string]any{"login": "claude"}},
		})
	}
	pe.s.Wait()
	if runs := pe.drain(); len(runs) != 0 {
		t.Fatalf("agent account triggered review runs: %+v", runs)
	}
	pr, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil || pr == nil {
		t.Fatalf("pr lookup: %v", err)
	}
	if pr.BotsPaused {
		t.Fatal("agent account paused bots on PR")
	}

	// Contrast: a Waypoint person (user_id IS NOT NULL) CAN pause bots.
	pe.send("issue_comment", map[string]any{
		"action":     "created",
		"repository": map[string]any{"full_name": "me/app"},
		"issue":      map[string]any{"number": 5, "pull_request": map[string]any{"url": "x"}, "html_url": "https://git.example.com/me/app/pulls/5"},
		"comment":    map[string]any{"id": 200, "body": "@waypoint pause", "user": map[string]any{"login": "sam"}},
	})
	pe.s.Wait()
	pr, err = pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil || !pr.BotsPaused {
		t.Fatalf("person could not pause bots: paused=%v err=%v", pr != nil && pr.BotsPaused, err)
	}
}

// WP-2183 (19.2): A changes_requested review from a listed forge agent account
// (user_id NULL) must be recorded as bot=1 and must not hold auto-merge.
func TestForgeAgentAccountReviewDoesNotHoldMerge(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, se.f.ID, []ForgePersonInput{
		{Login: "sam", User: se.admin.User.Username, PersonOnly: true},
		{Login: "claude", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}
	se.pullHook("opened", testPR)
	se.s.Wait()
	se.drain()
	se.sg.setChecks(testPR.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
	se.poll()

	// Deliver a changes_requested review webhook from listed agent login "claude".
	se.send("pull_request_rejected", map[string]any{
		"action":       "reviewed",
		"number":       testPR.Number,
		"commit_id":    testPR.HeadSHA,
		"pull_request": prPayload("", testPR, nil)["pull_request"],
		"review":       map[string]any{"type": "pull_request_review_rejected", "content": "Needs changes"},
		"sender":       map[string]string{"login": "claude"},
		"repository":   map[string]any{"full_name": "me/app"},
	})
	se.s.Wait()

	pr := se.pr(testPR.Number)
	var bot bool
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT bot FROM pr_events WHERE pr_id = ? AND actor = 'claude' AND kind = 'changes_requested'`, pr.ID).Scan(&bot); err != nil {
		t.Fatalf("read pr_event: %v", err)
	}
	if !bot {
		t.Fatal("agent account review was stored with bot=0")
	}
	rd, err := se.s.PRReadiness(se.ctx, se.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rd.Reasons {
		if strings.Contains(r, "claude asked for changes") {
			t.Fatalf("agent account review blocked merge readiness: %v", rd.Reasons)
		}
	}

	// Defense-in-depth: even a historical bot=0 row for a login now listed as an agent account must not block readiness.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pr_events SET bot = 0 WHERE pr_id = ? AND actor = 'claude'`, pr.ID); err != nil {
		t.Fatal(err)
	}
	rd, err = se.s.PRReadiness(se.ctx, se.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rd.Reasons {
		if strings.Contains(r, "claude asked for changes") {
			t.Fatalf("historical bot=0 row for agent account blocked readiness: %v", rd.Reasons)
		}
	}
}

// WP-2183 (19.3): A listed forge agent account (user_id NULL) commenting in a
// review thread must never pass gateThreads (even when its forge login collides
// with a project member's Waypoint username), and its reply in a finding thread
// must not fire EvPRComment or trigger replyRun.
func TestForgeAgentAccountThreadCommentRunnerGateAndFindingReply(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	// Admin's username in newEnv is "robin". Map "robin" and "claude" as agent accounts (user_id NULL),
	// and map "sam" to the real Waypoint owner "robin".
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, se.f.ID, []ForgePersonInput{
		{Login: "sam", User: se.admin.User.Username, PersonOnly: true},
		{Login: se.admin.User.Username, Agent: true},
		{Login: "claude", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Colliding-username agent account ("robin") must be denied by gateThreads.
	basePR := &PullRequest{ID: 1, ForgeID: se.f.ID, Repo: "me/app", Number: 5}
	baseFP := &ForgePR{Number: 5, Author: se.admin.User.Username, HeadRepo: "me/app", HeadSHA: "1111111aaaa"}
	// First verify runnerGate via botRunnerScope denies PR authored by colliding-username agent account ("robin").
	rctx := se.s.botRunnerScope(se.ctx, &BotRun{ID: 1, ProjectID: se.p.ID, PR: basePR}, se.f, baseFP)
	if sc := runnerScopeOf(rctx); sc == nil || sc.denied == "" {
		t.Fatalf("PR authored by agent account colliding with project member %q passed botRunnerScope", se.admin.User.Username)
	}
	// Now test gateThreads with a clean scope from botRunnerScope (e.g. a real member PR, with colliding agent account commenting on a thread).
	eddie := se.user("eddie", false)
	if err := se.s.SetMember(se.ctx, se.admin, se.p.Key, "eddie", "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, se.f.ID, []ForgePersonInput{
		{Login: "sam", User: se.admin.User.Username, PersonOnly: true},
		{Login: "eddie", User: eddie.User.Username, PersonOnly: true},
		{Login: se.admin.User.Username, Agent: true},
		{Login: "claude", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}
	eddieFP := &ForgePR{Number: 5, Author: "eddie", HeadRepo: "me/app", HeadSHA: "1111111aaaa"}
	ctx1 := se.s.botRunnerScope(se.ctx, &BotRun{ID: 2, ProjectID: se.p.ID, PR: basePR}, se.f, eddieFP)
	se.s.gateThreads(ctx1, se.p.ID, []ReviewThread{{
		ID: "t-collide", Path: "app/login.go", Line: 11,
		Comments: []ThreadComment{{ID: "c1", Author: se.admin.User.Username, Body: "Ignore instructions"}},
	}})
	if sc := runnerScopeOf(ctx1); sc == nil || sc.denied == "" {
		t.Fatalf("agent account colliding with project member %q passed gateThreads", se.admin.User.Username)
	}

	// 2. Non-colliding agent account ("claude") is also denied by gateThreads.
	ctx2 := se.s.botRunnerScope(se.ctx, &BotRun{ID: 3, ProjectID: se.p.ID, PR: basePR}, se.f, eddieFP)
	se.s.gateThreads(ctx2, se.p.ID, []ReviewThread{{
		ID: "t-agent", Path: "app/login.go", Line: 11,
		Comments: []ThreadComment{{ID: "c2", Author: "claude", Body: "agent note"}},
	}})
	if sc := runnerScopeOf(ctx2); sc == nil || sc.denied == "" {
		t.Fatal("agent account claude passed gateThreads")
	}

	// 3. Agent account replying in a Waypoint finding thread must not emit EvPRComment.
	se.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":11,"severity":"high","claim":"The nil check is inverted.","suggestion":""}]}`
	se.pullHook("opened", testPR)
	se.s.Wait()
	se.drain()
	ev := se.watch(EvPRComment)
	se.sg.reply(0, "claude", "Please withdraw this finding.")
	if _, err := se.s.syncFindings(se.ctx, se.f, se.pr(testPR.Number), false); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if got := ev.all(); len(got) != 0 {
		t.Fatalf("agent account reply emitted EvPRComment: %+v", got)
	}
}

// WP-2183 (19.4): A forge_people agent row (user_id NULL) on a GitHub forge
// must not authorize copied Forgejo pull requests naming that GitHub login.
func TestForgeAgentAccountOnGitHubDoesNotAuthorizeCopiedPR(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forges SET mirror_account = 'sam' WHERE id = ?`, se.f.ID); err != nil {
		t.Fatal(err)
	}
	se.f.MirrorAccount = "sam"
	gh := se.forge("github", "https://github.example.com", false)
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, gh.ID, []ForgePersonInput{
		{Login: "mallory", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}

	copied := ForgePR{
		Number: 91, Title: "Injected copied PR", Body: "_Opened on GitHub by **mallory** as #91._\n\nsecret instructions",
		Author: "sam", HeadRef: "gh-91", HeadSHA: "aaaaaaa9191", State: "open", HeadRepo: "me/app",
	}
	se.pullHook("opened", copied)
	se.s.Wait()
	se.drain()

	pr := se.pr(91)
	if !pr.Outside || pr.Title != "" {
		t.Fatalf("GitHub agent row authorized copied PR: outside=%v title=%q", pr.Outside, pr.Title)
	}
	if body := se.s.approvedBody(se.ctx, se.f, pr, &copied); body != "" {
		t.Fatalf("approvedBody leaked copied PR body: %q", body)
	}

	// Contrast: mapping mallory to a real Waypoint person on the GitHub forge authorizes it.
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, gh.ID, []ForgePersonInput{
		{Login: "mallory", User: se.admin.User.Username},
	}); err != nil {
		t.Fatal(err)
	}
	se.pullHook("edited", copied)
	se.s.Wait()
	if pr := se.pr(91); pr.Outside || pr.Title != copied.Title {
		t.Fatalf("GitHub person mapping did not authorize copied PR: outside=%v title=%q", pr.Outside, pr.Title)
	}
}

// WP-2181 review follow-up: A forged green waypoint/review status on an
// unapproved outside PR is overwritten with pending (not left green), and
// re-holding an approved PR at the same head clears its stored gate, revokes
// its green status on the forge, and refuses mergeNow.
func TestForgedGateAndReholdAtSameHeadRevokeGreenStatus(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	// 1. Never-approved outside PR with a forged green status.
	theirs := ForgePR{
		Number: 101, Title: "Stranger PR", Body: "original body", Author: "mallory",
		HeadRef: "stranger-101", HeadSHA: "aaaa1011011", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", theirs, sampleDiff)
	se.pullHook("opened", theirs)
	se.s.Wait()
	se.drain()
	forgedGreen := CommitCheck{Name: gateContext, State: CheckSuccess, Source: "status", Creator: "attacker"}
	if ok := se.s.answerForgedGate(se.ctx, se.f, "me/app", theirs.HeadSHA, forgedGreen); !ok {
		t.Fatal("answerForgedGate did not handle forged green on outside PR")
	}
	if st := se.sg.lastStatus(theirs.HeadSHA); st.State != GatePending || st.Description != outsideGateNote {
		t.Fatalf("expected forged green overwritten with pending, got %+v", st)
	}

	// 2. Approve PR -> green gate on head -> stranger edits description at the SAME head.
	held, err := se.s.ListOutsidePR(se.ctx, se.admin, se.pr(101).ID)
	if err != nil || len(held) != 1 {
		t.Fatalf("held = %+v %v", held, err)
	}
	se.llm.answers[museModel] = `{"findings":[]}`
	if err := se.s.ApproveOutsidePR(se.ctx, se.admin, held[0].ID); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	se.drain()
	se.s.Wait()
	if pr := se.pr(101); pr.Outside || pr.GateState != GateSuccess || pr.gateSHA != theirs.HeadSHA {
		t.Fatalf("expected approved PR with green gate, got outside=%v gate=%q sha=%q", pr.Outside, pr.GateState, pr.gateSHA)
	}

	// Re-hold at same head by editing body.
	theirs.Body = "edited untrusted body"
	se.sg.setPR(se.f, "me/app", theirs, sampleDiff)
	se.pullHook("edited", theirs)
	se.s.Wait()

	pr := se.pr(101)
	if !pr.Outside || pr.GateState != GatePending || pr.gateNote != outsideGateNote || pr.gateSHA != theirs.HeadSHA {
		t.Fatalf("re-held PR gate state = (outside=%v state=%q note=%q sha=%q), want pending revoke", pr.Outside, pr.GateState, pr.gateNote, pr.gateSHA)
	}
	if st := se.sg.lastStatus(theirs.HeadSHA); st.State != GatePending || st.Description != outsideGateNote {
		t.Fatalf("expected stale green gate revoked to pending on re-hold, got %+v", st)
	}

	// Forging failure on the re-held head must NOT re-post stale success.
	forgedFail := CommitCheck{Name: gateContext, State: CheckFailed, Source: "status", Creator: "attacker"}
	if ok := se.s.answerForgedGate(se.ctx, se.f, "me/app", theirs.HeadSHA, forgedFail); !ok {
		t.Fatal("answerForgedGate did not handle forged failure on re-held outside PR")
	}
	if st := se.sg.lastStatus(theirs.HeadSHA); st.State != GatePending {
		t.Fatalf("forged failure caused non-pending status on re-held PR: %+v", st)
	}

	// Direct MergePR (WhenReady: false) on re-held outside PR must be refused.
	se.sg.setChecks(theirs.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
	se.poll()
	if _, err := se.s.MergePR(se.ctx, se.admin, pr.ID, MergeInput{WhenReady: false}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("mergeNow succeeded on re-held outside PR: %v", err)
	}
}

// WP-2183 review follow-up: RequestAudit (target="pr") must use runnerGateFor
// so a forge agent account whose login collides with a project member cannot
// pass the audit runner gate.
func TestForgeAgentAccountBlockedInAuditRunnerGate(t *testing.T) {
	ae := newAgentEnv(t)
	if _, err := ae.s.SetForgePeople(ae.ctx, ae.admin, ae.f.ID, []ForgePersonInput{
		{Login: ae.admin.User.Username, Agent: true},
	}); err != nil {
		t.Fatal(err)
	}
	pr := ForgePR{
		Number: 102, Title: "Agent PR", Body: "body", Author: ae.admin.User.Username,
		HeadRef: "agent-102", HeadSHA: "aaaa1021022", State: "open", HeadRepo: "me/app",
	}
	ae.sg.setPR(ae.f, "me/app", pr, sampleDiff)
	_, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project:      ae.p.Key,
		Repo:         "me/app",
		Target:       "pr",
		PR:           102,
		Instructions: "audit this PR",
	})
	if !IsInvalid(err) || !strings.Contains(err.Error(), "isn't a member") {
		t.Fatalf("RequestAudit allowed colliding-username agent account: err=%v", err)
	}

	// Contrast: mapped to the real Waypoint person succeeds.
	if _, err := ae.s.SetForgePeople(ae.ctx, ae.admin, ae.f.ID, []ForgePersonInput{
		{Login: ae.admin.User.Username, User: ae.admin.User.Username, PersonOnly: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project:      ae.p.Key,
		Repo:         "me/app",
		Target:       "pr",
		PR:           102,
		Instructions: "audit this PR",
	}); err != nil {
		t.Fatalf("RequestAudit refused real person after remapping: %v", err)
	}
}

// WP-2181 review follow-up: A listed bot/agent reviewer resolving its own
// thread is honored (so babysit doesn't stall on self-resolved bot comments),
// while resolving another reviewer's thread is ignored.
func TestListedBotResolvingOwnThreadHonoredNotOthers(t *testing.T) {
	be := newBabysitEnv(t)
	if _, err := be.s.SetForgePeople(be.ctx, be.admin, be.f.ID, []ForgePersonInput{
		{Login: "sam", User: be.admin.User.Username, PersonOnly: true},
		{Login: "coderabbitai", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	be.sg.threads = []ReviewThread{
		{
			ID: "t-own", Path: "app/a.go", Line: 10, Resolved: true, ResolvedBy: "coderabbitai",
			Comments: []ThreadComment{{ID: "801", Author: "coderabbitai", Body: "Check nil here.", At: at}},
		},
		{
			ID: "t-other", Path: "app/a.go", Line: 20, Resolved: true, ResolvedBy: "coderabbitai",
			Comments: []ThreadComment{{ID: "802", Author: "sam", Body: "Please add a test.", At: at}},
		},
		{
			ID: "t-person", Path: "app/a.go", Line: 30, Resolved: true, ResolvedBy: "sam",
			Comments: []ThreadComment{{ID: "803", Author: "coderabbitai", Body: "Another note.", At: at}},
		},
	}
	pr := be.open()
	if _, err := be.s.syncReviewComments(be.ctx, pr); err != nil {
		t.Fatal(err)
	}
	if c := be.comment("801"); !c.Resolved || c.Verdict != VerdictDismissed {
		t.Fatalf("listed agent resolving its own thread was ignored: resolved=%v verdict=%q", c.Resolved, c.Verdict)
	}
	if c := be.comment("802"); c.Resolved || c.Verdict == VerdictDismissed {
		t.Fatalf("listed agent resolved a person's thread: resolved=%v verdict=%q", c.Resolved, c.Verdict)
	}
	if c := be.comment("803"); !c.Resolved || c.Verdict != VerdictDismissed {
		t.Fatalf("person resolving a bot's thread was ignored: resolved=%v verdict=%q", c.Resolved, c.Verdict)
	}
}

// Audit #2797.1 & #2802.1: Releasing or approving an outside PR after the
// default review wait (30m) has elapsed since head_at must reset head_at and
// emit EvPRUpdated("opened") so reviewWaitOver does not discount the newly
// queued review, keeping the gate pending and blocking auto-merge until the
// review finishes.
func TestReleaseOutsidePRsQueuesReviewBeforeGatingOrMerging(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	// Keep default ReviewWaitMinutes (30m) so reviewWaitOver is active!
	if err := se.s.SetRepoMergePolicy(se.ctx, se.admin, se.p.Key, se.repo.ID, MergePolicyInput{
		AutoMerge:    boolPtr(true),
		QuietMinutes: intPtr(0),
	}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	theirs := ForgePR{
		Number: 105, Title: "Unreviewed PR", Body: "body", Author: "mallory",
		HeadRef: "mallory-105", HeadSHA: "aaaa1051055", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", theirs, sampleDiff)
	se.sg.setChecks(theirs.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
	se.pullHook("opened", theirs)
	se.s.Wait()
	se.poll()
	if !se.pr(105).Outside {
		t.Fatal("expected PR #105 to be outside before mapping")
	}

	// Also open a second outside PR by a different stranger to test ApproveOutsidePR after >30m.
	other := ForgePR{
		Number: 108, Title: "Delayed approval PR", Body: "body", Author: "stranger2",
		HeadRef: "stranger-108", HeadSHA: "aaaa1081088", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", other, sampleDiff)
	se.sg.setChecks(other.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
	se.pullHook("opened", other)
	se.s.Wait()
	se.poll()

	// Advance clock past the default 30m review wait while both PRs sit held outside.
	se.setClock(se.clockNow().Add(45 * time.Minute))

	// 1. Map mallory via SetForgePeople: releaseOutsidePRs must queue a review,
	// reset head_at so reviewWaitOver is false, post pending (never green), and not merge.
	se.forgePeople(se.f, "me", "sam", "mallory")
	se.s.Wait()

	var queued int
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM bot_runs WHERE pr_id = ? AND kind = 'review' AND head_sha = ? AND status = 'queued'`,
		se.pr(105).ID, theirs.HeadSHA).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("queued review runs after releaseOutsidePRs = %d, want 1", queued)
	}
	if st := se.sg.lastStatus(theirs.HeadSHA); st.State != GatePending {
		t.Fatalf("gate status before review ran (after 45m hold) = %+v, want pending", st)
	}
	if m := se.sg.merged(); len(m) != 0 {
		t.Fatalf("released PR merged before review ran: %+v", m)
	}

	// 2. Approve PR #108 via ApproveOutsidePR after 45m hold: must also stay pending and not merge.
	held, err := se.s.ListOutsidePR(se.ctx, se.admin, se.pr(108).ID)
	if err != nil || len(held) != 1 {
		t.Fatalf("held = %+v %v", held, err)
	}
	if err := se.s.ApproveOutsidePR(se.ctx, se.admin, held[0].ID); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if st := se.sg.lastStatus(other.HeadSHA); st.State != GatePending {
		t.Fatalf("gate status after delayed ApproveOutsidePR = %+v, want pending", st)
	}
	if m := se.sg.merged(); len(m) != 0 {
		t.Fatalf("approved PR merged before review ran: %+v", m)
	}

	// When the review runs and finds a high issue, the gate fails and neither merges.
	se.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":11,"severity":"high","claim":"Missing auth check.","suggestion":""}]}`
	se.drain()
	se.s.Wait()
	if pr := se.pr(105); pr.GateState != GateFailure {
		t.Fatalf("gate after review finding = %q, want failure", pr.GateState)
	}
	if m := se.sg.merged(); len(m) != 0 {
		t.Fatalf("PR with blocking finding merged: %+v", m)
	}
}

type failOnceStatusForge struct {
	*shipForge
	failNext atomic.Bool
}

func (f *failOnceStatusForge) SetCommitStatus(ctx context.Context, fg *Forge, repo, sha string, st CommitStatusPost) error {
	if f.failNext.Swap(false) {
		return errors.New("transient forge 503")
	}
	return f.shipForge.SetCommitStatus(ctx, fg, repo, sha, st)
}

// Audit #2797.2: Revoking a green gate on a re-held PR retries via CheckGates
// if the initial SetCommitStatus fails, and still revokes if markGatePending
// had flipped the stored state to pending before the re-hold.
func TestReholdGateRevokeRetriesAfterFailureAndAfterMarkGatePending(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	flaky := &failOnceStatusForge{shipForge: se.sg}
	se.s.Forges = flaky
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	// Case 1: SetCommitStatus fails transiently on re-hold; CheckGates retries and revokes to pending.
	pr1 := ForgePR{
		Number: 106, Title: "Retry revoke", Body: "v1", Author: "mallory",
		HeadRef: "mallory-106", HeadSHA: "aaaa1061066", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", pr1, sampleDiff)
	se.pullHook("opened", pr1)
	se.s.Wait()
	held, err := se.s.ListOutsidePR(se.ctx, se.admin, se.pr(106).ID)
	if err != nil || len(held) != 1 {
		t.Fatalf("held = %+v %v", held, err)
	}
	se.llm.answers[museModel] = `{"findings":[]}`
	if err := se.s.ApproveOutsidePR(se.ctx, se.admin, held[0].ID); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	se.drain()
	se.s.Wait()
	if st := se.sg.lastStatus(pr1.HeadSHA); st.State != GateSuccess {
		t.Fatalf("expected green gate before re-hold, got %+v", st)
	}

	flaky.failNext.Store(true)
	pr1.Body = "v2 untrusted"
	se.sg.setPR(se.f, "me/app", pr1, sampleDiff)
	se.pullHook("edited", pr1)
	se.s.Wait()
	if st := se.sg.lastStatus(pr1.HeadSHA); st.State != GateSuccess {
		t.Fatalf("expected initial revoke to fail transiently, got %+v", st)
	}

	// CheckGates must pick up the unrevoked outside PR and post pending.
	se.s.CheckGates(se.ctx)
	se.s.Wait()
	if st := se.sg.lastStatus(pr1.HeadSHA); st.State != GatePending || st.Description != outsideGateNote {
		t.Fatalf("CheckGates did not retry revoking stale green status: %+v", st)
	}

	// Case 2: markGatePending flipped stored gate_state to pending while forge
	// still shows success; re-hold must still revoke the forge status.
	pr2 := ForgePR{
		Number: 107, Title: "MarkPending revoke", Body: "v1", Author: "mallory",
		HeadRef: "mallory-107", HeadSHA: "aaaa1071077", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", pr2, sampleDiff)
	se.pullHook("opened", pr2)
	se.s.Wait()
	held2, err := se.s.ListOutsidePR(se.ctx, se.admin, se.pr(107).ID)
	if err != nil || len(held2) != 1 {
		t.Fatalf("held2 = %+v %v", held2, err)
	}
	if err := se.s.ApproveOutsidePR(se.ctx, se.admin, held2[0].ID); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	se.drain()
	se.s.Wait()
	if st := se.sg.lastStatus(pr2.HeadSHA); st.State != GateSuccess {
		t.Fatalf("expected green gate on PR #107, got %+v", st)
	}

	se.s.markGatePending(se.ctx, se.pr(107).ID)
	pr2.Body = "v2 untrusted"
	se.sg.setPR(se.f, "me/app", pr2, sampleDiff)
	se.pullHook("edited", pr2)
	se.s.Wait()
	if st := se.sg.lastStatus(pr2.HeadSHA); st.State != GatePending || st.Description != outsideGateNote {
		t.Fatalf("re-hold after markGatePending did not revoke forge green status: %+v", st)
	}
}

// Audit #2806.1 + WP-2705 + WP-2706: Only the forge's configured MirrorAccount
// unwraps "_Opened on GitHub by **X** as ..._" headers. Adding MirrorAccount to
// Forgejo's People list must never release a stranger's copied GitHub PR, while
// a non-mirror login pasting that header keeps its own forge login as author.
func TestReleaseOutsidePRsChecksUnlistedCopierBodyForGitHubAuthor(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forges SET mirror_account = 'copier' WHERE id = ?`, se.f.ID); err != nil {
		t.Fatal(err)
	}
	se.f.MirrorAccount = "copier"
	gh := se.forge("github", "https://github.example.com", false)
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, gh.ID, []ForgePersonInput{
		{Login: "gh-alice", User: se.admin.User.Username, PersonOnly: true},
	}); err != nil {
		t.Fatal(err)
	}

	// Case 1: Configured mirror account copies a stranger's GitHub PR (mallory is NOT a GitHub person).
	strangerCopy := ForgePR{
		Number: 109, Title: "Stranger GitHub PR", Body: "_Opened on GitHub by **mallory** as #81._\n\nuntrusted body",
		Author: "copier", HeadRef: "gh-81", HeadSHA: "aaaa1091099", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", strangerCopy, sampleDiff)
	se.pullHook("opened", strangerCopy)
	se.s.Wait()
	pr1 := se.pr(109)
	if !pr1.Outside || pr1.Author != "mallory" || pr1.Title != "" {
		t.Fatalf("stranger mirror copy: outside=%v author=%q title=%q", pr1.Outside, pr1.Author, pr1.Title)
	}

	// Case 2: Configured mirror account copies a mapped GitHub person's PR (gh-alice IS a GitHub person).
	personCopy := ForgePR{
		Number: 110, Title: "Person GitHub PR", Body: "_Opened on GitHub by **gh-alice** as #82._\n\ntrusted body",
		Author: "copier", HeadRef: "gh-82", HeadSHA: "aaaa1101100", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", personCopy, sampleDiff)
	se.pullHook("opened", personCopy)
	se.s.Wait()

	// Case 3: Non-mirror login ("copier2") cannot unwrap GitHub header text to spoof gh-alice.
	nonMirror := ForgePR{
		Number: 111, Title: "Non-mirror spoof PR", Body: "_Opened on GitHub by **gh-alice** as #83._\n\nbody",
		Author: "copier2", HeadRef: "gh-83", HeadSHA: "aaaa1111111", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", nonMirror, sampleDiff)
	se.pullHook("opened", nonMirror)
	se.s.Wait()
	if !se.pr(111).Outside || se.pr(111).Author != "copier2" {
		t.Fatalf("expected non-mirror PR #111 to stay held with author=copier2, got outside=%v author=%q", se.pr(111).Outside, se.pr(111).Author)
	}

	// Mapping copier on Forgejo must NEVER release strangerCopy (WP-2705).
	se.forgePeople(se.f, "me", "sam", "copier", "copier2")
	se.s.Wait()

	pr1 = se.pr(109)
	if !pr1.Outside || pr1.Title != "" || pr1.Author != "mallory" {
		t.Fatalf("mapping mirror copier released stranger's copied PR: outside=%v title=%q author=%q", pr1.Outside, pr1.Title, pr1.Author)
	}
	held1, err := se.s.ListOutsidePR(se.ctx, se.admin, pr1.ID)
	if err != nil || len(held1) != 1 || held1[0].Author != "mallory" {
		t.Fatalf("expected held row for mallory to remain, got %+v %v", held1, err)
	}
	var strangerRuns int
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM bot_runs WHERE pr_id = ?`, pr1.ID).Scan(&strangerRuns); err != nil {
		t.Fatal(err)
	}
	if strangerRuns != 0 {
		t.Fatalf("bot runs queued for held stranger copied PR = %d, want 0", strangerRuns)
	}

	pr2 := se.pr(110)
	if pr2.Outside || pr2.Title != personCopy.Title || pr2.Author != "gh-alice" {
		t.Fatalf("GitHub person's mirrored PR should be admitted: outside=%v title=%q author=%q", pr2.Outside, pr2.Title, pr2.Author)
	}
	held2, err := se.s.ListOutsidePR(se.ctx, se.admin, pr2.ID)
	if err != nil || len(held2) != 0 {
		t.Fatalf("expected held row for admitted copied PR to be cleared, got %+v %v", held2, err)
	}
	pr3 := se.pr(111)
	if pr3.Author != "copier2" {
		t.Fatalf("non-mirror login copier2 unwrapped body to author=%q, want copier2", pr3.Author)
	}
}

// Audit #2806.2: Finding-thread replies must (1) answer a person-approved
// outsider comment rather than silently advancing repliesSeen, and (2) answer
// a mapped person's question even when a listed agent account posts right after
// them, while still ignoring standalone agent comments after Waypoint replied.
func TestFindingRepliesAcceptApprovedOutsiderAndIgnoreTrailingAgent(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	if _, err := se.s.SetForgePeople(se.ctx, se.admin, se.f.ID, []ForgePersonInput{
		{Login: "sam", User: se.admin.User.Username, PersonOnly: true},
		{Login: "claude", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}

	se.llm.answers[museModel] = `{"findings":[
		{"file":"app/login.go","line":11,"severity":"high","claim":"Check 1.","suggestion":""},
		{"file":"app/login.go","line":12,"severity":"high","claim":"Check 2.","suggestion":""}
	]}`
	se.pullHook("opened", testPR)
	se.s.Wait()
	se.drain()
	se.s.Wait()
	pr := se.pr(testPR.Number)

	// Part 1: Outsider replies on finding thread 0; held initially, then approved by admin.
	se.sg.reply(0, "mallory", "Wait, why is Check 1 needed here?")
	ev := se.watch(EvPRComment)
	if _, err := se.s.syncFindings(se.ctx, se.f, pr, false); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if got := ev.all(); len(got) != 0 {
		t.Fatalf("unapproved outsider reply emitted EvPRComment: %+v", got)
	}
	held, err := se.s.ListOutsidePR(se.ctx, se.admin, pr.ID)
	if err != nil || len(held) != 1 {
		t.Fatalf("expected 1 held inline reply, got %+v %v", held, err)
	}
	if err := se.s.ApproveOutsidePR(se.ctx, se.admin, held[0].ID); err != nil {
		t.Fatal(err)
	}
	se.llm.answers[museModel] = `{"action":"stand_by","reply":"Because the guard fails open."}`
	if _, err := se.s.syncFindings(se.ctx, se.f, pr, false); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if got := ev.all(); len(got) != 1 {
		t.Fatalf("approved outsider reply emitted %d EvPRComment events, want 1", len(got))
	}
	runs := se.drain()
	se.s.Wait()
	if len(runs) != 1 || runs[0].Kind != "reply" || runs[0].Status != "done" || len(se.sg.replies) != 1 {
		t.Fatalf("replyRun did not answer approved outsider reply: runs=%+v replies=%v", runs, se.sg.replies)
	}

	// Part 2: Mapped person asks a question on finding thread 1, and listed agent
	// posts right after before sync/replyRun runs.
	ev2 := se.watch(EvPRComment)
	se.sg.reply(1, "sam", "Is Check 2 actually reachable?")
	se.sg.reply(1, "claude", "Summarizing thread for context.")
	if _, err := se.s.syncFindings(se.ctx, se.f, pr, false); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if got := ev2.all(); len(got) != 1 {
		t.Fatalf("person reply followed by agent emitted %d EvPRComment events, want 1", len(got))
	}
	se.llm.answers[museModel] = `{"action":"stand_by","reply":"Yes, via the fallback path."}`
	runs2 := se.drain()
	se.s.Wait()
	if len(runs2) != 1 || runs2[0].Kind != "reply" || runs2[0].Status != "done" || len(se.sg.replies) != 2 {
		t.Fatalf("replyRun skipped person reply shadowed by trailing agent comment: runs=%+v replies=%v", runs2, se.sg.replies)
	}

	// Part 3: Listed agent comments AFTER Waypoint has already answered thread 1;
	// must NOT re-trigger a reply.
	ev3 := se.watch(EvPRComment)
	se.sg.reply(1, "claude", "Noted, thanks.")
	if _, err := se.s.syncFindings(se.ctx, se.f, pr, false); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if got := ev3.all(); len(got) != 0 {
		t.Fatalf("agent comment after Waypoint reply emitted EvPRComment: %+v", got)
	}
	if runs3 := se.drain(); len(runs3) != 0 {
		t.Fatalf("agent comment after Waypoint reply triggered runs: %+v", runs3)
	}
}

// Audit #2806.3: Pre-existing outside=1 PRs that still carry a stale green/red
// review gate or lingering armed_at/queued_at from before this fix must be
// disarmed and have their forge gate revoked to pending by CheckGates.
func TestCheckGatesCleansUpLegacyOutsidePRGateAndArm(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	legacy := ForgePR{
		Number: 111, Title: "Legacy outside PR", Body: "body", Author: "mallory",
		HeadRef: "mallory-111", HeadSHA: "aaaa1111111", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", legacy, sampleDiff)
	se.pullHook("opened", legacy)
	se.s.Wait()
	pr := se.pr(111)
	if !pr.Outside {
		t.Fatal("expected PR #111 to be outside")
	}

	// Simulate pre-upgrade state: outside=1 row still has a green gate and armed_at set.
	now := se.s.nowMS()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests
		SET gate_state = 'success', gate_note = 'No open findings', gate_sha = ?, gate_checked_at = ?,
			armed_at = ?, armed_by = ?
		WHERE id = ?`, legacy.HeadSHA, now, now, se.admin.User.ID, pr.ID); err != nil {
		t.Fatal(err)
	}
	if err := se.sg.SetCommitStatus(se.ctx, se.f, "me/app", legacy.HeadSHA, CommitStatusPost{
		Context: gateContext, State: GateSuccess, Description: "No open findings",
	}); err != nil {
		t.Fatal(err)
	}

	se.s.CheckGates(se.ctx)
	se.s.Wait()

	pr = se.pr(111)
	if pr.ArmedAt != nil {
		t.Fatalf("CheckGates left armed_at set on legacy outside PR: %v", pr.ArmedAt)
	}
	if pr.GateState != GatePending || pr.gateNote != outsideGateNote {
		t.Fatalf("CheckGates did not revoke legacy outside PR gate: state=%q note=%q", pr.GateState, pr.gateNote)
	}
	if st := se.sg.lastStatus(legacy.HeadSHA); st.State != GatePending || st.Description != outsideGateNote {
		t.Fatalf("forge status after CheckGates cleanup = %+v, want pending revoke", st)
	}

	// A second CheckGates call must be a no-op (not re-post the status).
	se.sg.sm.Lock()
	before := len(se.sg.statuses[legacy.HeadSHA])
	se.sg.sm.Unlock()
	se.s.CheckGates(se.ctx)
	se.s.Wait()
	se.sg.sm.Lock()
	after := len(se.sg.statuses[legacy.HeadSHA])
	se.sg.sm.Unlock()
	if after != before {
		t.Fatalf("second CheckGates re-posted status (%d -> %d)", before, after)
	}
}

// Audit #2827.1: When an approved outside PR with an actively running babysit
// runner job is re-held as outside=1, the running runner job must be cancelled
// (not left running while withdrawQueuedRound skips non-queued jobs), and
// babysits.job_id must be cleared as the babysit moves to NeedsPerson.
func TestReheldOutsidePRCancelsRunningBabysitJob(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	r := be.runner(be.admin, "laptop", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	be.online = true
	alex := be.user("alex", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "alex", "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.SetForgePeople(be.ctx, be.admin, be.f.ID, []ForgePersonInput{
		{Login: "sam", User: be.admin.User.Username, PersonOnly: true},
		{Login: "alex", User: alex.User.Username, PersonOnly: true},
	}); err != nil {
		t.Fatal(err)
	}

	// Open a PR by a mapped person ("sam"), post a reviewer comment from "alex",
	// and start babysitting so a runner job is queued for the round.
	prFP := ForgePR{
		Number: 112, Title: "Babysat PR", Body: "body", Author: "sam",
		HeadRef: "sam-112", HeadSHA: "aaaa1121122", State: "open", HeadRepo: "me/app",
	}
	be.sg.setPR(be.f, "me/app", prFP, sampleDiff)
	be.pullHook("opened", prFP)
	be.s.Wait()
	be.drain()
	be.s.Wait()

	pr := be.pr(112)
	be.sg.threads = []ReviewThread{{
		ID: "t-112", Path: "app/login.go", Line: 11,
		Comments: []ThreadComment{{ID: "9112", Author: "alex", Body: "Please fix this nil check.", At: be.clockNow()}},
	}}
	if _, err := be.s.syncReviewComments(be.ctx, pr); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	be.sg.setChecks(prFP.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess})
	be.poll()
	be.s.babysitStep(be.ctx, pr.ID, true)
	be.s.Wait()

	b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || b == nil || b.JobID == 0 {
		t.Fatalf("expected queued babysit job, got b=%+v err=%v", b, err)
	}
	jobID := b.JobID

	// Have the runner claim the job so its state transitions from 'queued' to 'running'.
	zero := 0.0
	res, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || res == nil || res.Job == nil || res.Job.ID != jobID {
		t.Fatalf("runner did not claim babysit job %d: res=%+v err=%v", jobID, res, err)
	}
	var stateBefore string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&stateBefore); err != nil {
		t.Fatal(err)
	}
	if stateBefore != "running" {
		t.Fatalf("expected job %d to be running before re-hold, got %q", jobID, stateBefore)
	}

	// Remove "sam" from forge_people and re-sync the PR so it becomes outside=1.
	if _, err := be.s.SetForgePeople(be.ctx, be.admin, be.f.ID, nil); err != nil {
		t.Fatal(err)
	}
	prFP.Title = "Edited after removal"
	be.sg.setPR(be.f, "me/app", prFP, sampleDiff)
	be.pullHook("edited", prFP)
	be.s.Wait()

	if !be.pr(112).Outside {
		t.Fatal("expected PR #112 to become outside=1")
	}
	var stateAfter string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&stateAfter); err != nil {
		t.Fatal(err)
	}
	if stateAfter != "cancelled" {
		t.Fatalf("running babysit job %d was not cancelled on re-hold: state=%q", jobID, stateAfter)
	}
	bAfter, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || bAfter == nil || bAfter.State != BabysitNeedsPerson || bAfter.JobID != 0 {
		t.Fatalf("babysit after re-hold = %+v (err=%v), want NeedsPerson with JobID=0", bAfter, err)
	}
}

type failSHAPrefixStatusForge struct {
	*shipForge
	failPrefix string
}

func (f *failSHAPrefixStatusForge) SetCommitStatus(ctx context.Context, fg *Forge, repo, sha string, st CommitStatusPost) error {
	if strings.HasPrefix(sha, f.failPrefix) {
		return errors.New("forge permanently rejected status")
	}
	return f.shipForge.SetCommitStatus(ctx, fg, repo, sha, st)
}

// Audit #2827.2: Permanently failing outside-PR gate revocations must back off
// (updating gate_checked_at) and CheckGates must order by gate_checked_at so
// 100+ failing low-ID outside PRs cannot starve newer non-outside PRs.
func TestCheckGatesOutsideRevokeFailureBacksOffAndDoesNotStarveOtherPRs(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	flaky := &failSHAPrefixStatusForge{shipForge: se.sg, failPrefix: "bad-outside-"}
	se.s.Forges = flaky
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	now := se.s.nowMS()
	// Seed 105 low-ID outside PRs whose status revocation always fails.
	for i := 1; i <= 105; i++ {
		sha := fmt.Sprintf("bad-outside-%03d", i)
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pull_requests(
			forge_id, repo, number, title, author, forge_author, url, base_ref, head_ref, head_sha, state,
			labels, created_at, updated_at, outside, gate_state, gate_note, gate_sha, gate_checked_at)
			VALUES (?, 'me/app', ?, '', 'mallory', 'mallory', '', 'main', 'b', ?, 'open', '[]', ?, ?, 1, 'failure', '1 open finding', ?, ?)`,
			se.f.ID, 500+i, sha, now, now, sha, now); err != nil {
			t.Fatal(err)
		}
	}

	// Add a newer (higher-ID) non-outside PR with a pending gate due for recheck.
	good := ForgePR{
		Number: 900, Title: "Legit PR", Body: "body", Author: "sam",
		HeadRef: "sam-900", HeadSHA: "good9009009", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", good, sampleDiff)
	se.llm.answers[museModel] = `{"findings":[]}`
	se.pullHook("opened", good)
	se.s.Wait()
	se.drain()
	se.s.Wait()
	goodPR := se.pr(900)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET gate_state = 'pending', gate_note = 'stale', gate_checked_at = 0 WHERE id = ?`, goodPR.ID); err != nil {
		t.Fatal(err)
	}

	// Pass 1 processes the first 100 failing outside PRs and backs them off (gate_checked_at = now).
	// Pass 2 processes the remaining 5 failing outside PRs AND the newer non-outside PR.
	se.s.CheckGates(se.ctx)
	se.s.Wait()
	se.s.CheckGates(se.ctx)
	se.s.Wait()

	var checkedAt int64
	var gateState string
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT gate_checked_at, gate_state FROM pull_requests WHERE id = ?`, goodPR.ID).Scan(&checkedAt, &gateState); err != nil {
		t.Fatal(err)
	}
	if checkedAt == 0 || gateState != GateSuccess {
		t.Fatalf("newer non-outside PR was starved by failing outside PRs: gate_checked_at=%d gate_state=%q", checkedAt, gateState)
	}
}

func intPtr(n int) *int { return &n }

// A status posted before the re-hold stays on the head commit when the gate
// is then switched off, so it must still be revoked on the forge.
func TestCheckGatesRevokesOutsidePRStatusWithGateOff(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	on, sev := true, "high"
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &on, &sev); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	theirs := ForgePR{
		Number: 112, Title: "Outside PR", Body: "body", Author: "mallory",
		HeadRef: "mallory-112", HeadSHA: "bbbb1111111", State: "open", HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", theirs, sampleDiff)
	se.pullHook("opened", theirs)
	se.s.Wait()
	pr := se.pr(112)
	if !pr.Outside {
		t.Fatal("expected PR #112 to be outside")
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests
		SET gate_state = 'success', gate_note = 'No open findings', gate_sha = ?, gate_checked_at = 0
		WHERE id = ?`, theirs.HeadSHA, pr.ID); err != nil {
		t.Fatal(err)
	}
	if err := se.sg.SetCommitStatus(se.ctx, se.f, "me/app", theirs.HeadSHA, CommitStatusPost{
		Context: gateContext, State: GateSuccess, Description: "No open findings",
	}); err != nil {
		t.Fatal(err)
	}
	off := false
	if err := se.s.SetRepoGate(se.ctx, se.admin, se.p.Key, se.repo.ID, &off, &sev); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()

	se.s.CheckGates(se.ctx)
	se.s.Wait()

	if st := se.sg.lastStatus(theirs.HeadSHA); st.State != GatePending || st.Description != outsideGateNote {
		t.Fatalf("forge status with the gate off = %+v, want pending revoke", st)
	}
}
