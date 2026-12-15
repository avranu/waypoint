package core

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/db"
)

// Slow write transactions executed through Service.write -> Kernel.WriteSkip ->
// Kernel.write must attribute the slow caller to the actual business caller,
// not internal/core/kernel/kernel.go (WP-2349).
func TestSlowWriteTransactionAttributesRealCaller(t *testing.T) {
	t.Setenv("WAYPOINT_SLOW_STATEMENT", "20ms")
	e := newEnv(t)
	var mu sync.Mutex
	var got []db.SlowStatement
	e.s.db.SetSlowHandler(func(s db.SlowStatement) {
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
	})
	err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		time.Sleep(40 * time.Millisecond)
		_, err := t.ExecContext(e.ctx, `SELECT 1`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var txSlow []db.SlowStatement
	for _, s := range got {
		if s.Tx && s.Pool == "write" {
			txSlow = append(txSlow, s)
		}
	}
	if len(txSlow) == 0 {
		t.Fatalf("expected slow write transaction record, got %+v", got)
	}
	caller := txSlow[0].Caller
	if strings.Contains(caller, "kernel.go:") || strings.Contains(caller, "(*Kernel).write") {
		t.Fatalf("slow write attributed to kernel wrapper %q instead of real caller", caller)
	}
	if !strings.Contains(caller, "TestSlowWriteTransactionAttributesRealCaller") {
		t.Fatalf("slow write caller = %q, want TestSlowWriteTransactionAttributesRealCaller", caller)
	}
}

// A PR parked in BabysitNeedsPerson solely over unverified agent-marked audit
// findings must automatically unpark and withdraw its obsolete park request
// once a verifying follow-up audit clears the hold, and then handle new work
// such as a failing CI check on the same head (WP-2349).
func TestBabysitUnparksWhenAuditVerifyHoldClears(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)

	// Earlier done PR audit on head 7777777aaaa with a high finding.
	now := be.s.nowMS()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '7777777aaaa', '7777777aaaa', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now-10_000, now-9_000)
	if err != nil {
		t.Fatal(err)
	}
	oldAuditID, _ := res.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, title, problem, path, line, state)
		VALUES (?, 1, 'high', 'Bug', 'Real bug', 'a.go', 10, 'open')`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_style = 'merge' WHERE id = ?`,
		be.s.nowMS(), be.admin.User.ID, pr.ID); err != nil {
		t.Fatal(err)
	}
	// Move PR to a new head and mark the finding fixed by an agent.
	be.push("8888888bbbb")
	be.ci("8888888bbbb", CheckSuccess)
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(oldAuditID) + ".1"}, State: "fixed", Note: "Fixed in 8888888bbbb",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	// Remove any auto-queued verifying audit so the PR holds on unverified fixes.
	if _, err := be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > ?`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM code_audits WHERE id > ?`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(7)
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
		t.Fatalf("expected unverified-fix hold before park, got %q", r)
	}

	// Record a parked assessor round over the unverified-fix audit hold (asking a person).
	if _, err := be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`); err != nil {
		t.Fatal(err)
	}
	b := be.babysit()
	b.Round = 1
	b.JobID = 0
	b.Rounds = []BabysitRound{{
		N:        1,
		SHA:      pr.HeadSHA,
		At:       be.s.now(),
		Assessor: true,
		Outcome:  "done",
		Question: fmt.Sprintf("Can you confirm finding %d.1 is fixed or start a follow-up audit?", oldAuditID),
		Because:  "my token isn't allowed to start audits",
	}}
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.parkBabysit(be.ctx, b, pr, "my token isn't allowed to start audits", b.Rounds[0].Question, nil, false, nil, nil)
	b = be.babysit()
	if b.State != BabysitNeedsPerson || b.JobID != 0 {
		t.Fatalf("after park: state = %q job_id = %d, want %q / 0", b.State, b.JobID, BabysitNeedsPerson)
	}
	if r := lastRound(b); r == nil || !r.ParkedAuditVerify {
		t.Fatalf("after park: expected ParkedAuditVerify=true, got %+v", r)
	}
	req := be.parkRequest(1)
	if req.State != RequestOpen {
		t.Fatalf("park request state = %q, want open", req.State)
	}

	// While the unverified hold is still active, CheckBabysits keeps the park
	// and does not withdraw the request (audit 4305.18).
	be.s.CheckBabysits(be.ctx)
	if b = be.babysit(); b.State != BabysitNeedsPerson || b.Rounds[0].Reply != "" {
		t.Fatalf("PR unparked while audit hold was still active: state=%q reply=%q", b.State, b.Rounds[0].Reply)
	}
	if got := be.request(req.ID); got.State != RequestOpen {
		t.Fatalf("park request withdrawn while still held: state=%q", got.State)
	}

	// Simulate a pre-deploy park (ParkedAuditVerify omitted/false in stored JSON)
	// and verify the sweep self-backfills ParkedAuditVerify while held (audit 4305.1).
	b.Rounds[0].ParkedAuditVerify = false
	rawPreDeploy, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(rawPreDeploy)}); err != nil {
		t.Fatal(err)
	}
	be.s.CheckBabysits(be.ctx)
	if b = be.babysit(); !b.Rounds[0].ParkedAuditVerify || b.State != BabysitNeedsPerson {
		t.Fatalf("pre-deploy audit-verify park was not backfilled while still held: state=%q round=%+v", b.State, b.Rounds[0])
	}

	// Verifying follow-up audit completes cleanly on the current head (created after decided_at).
	after := be.s.nowMS() + 5_000
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '8888888bbbb', '8888888bbbb', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, after, after+1_000); err != nil {
		t.Fatal(err)
	}

	// Now CI fails on the same head (like openllms#468 after its audit cleared).
	// Advance past the review/quiet wait so CheckBabysits immediately acts once unparked.
	be.sg.setChecks("8888888bbbb", CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET ci_sha = '8888888bbbb', ci_state = 'failed' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.pass(time.Duration(defaultReviewWait+defaultQuiet+1) * time.Minute)
	be.runnerOnline()
	be.s.CheckBabysits(be.ctx)
	b = be.babysit()
	if b.State == BabysitNeedsPerson {
		t.Fatalf("PR stayed parked in NeedsPerson after verifying audit cleared the hold: wait=%q round=%+v", b.Wait, lastRound(b))
	}
	if got := be.request(req.ID); got.State != RequestWithdrawn {
		t.Errorf("obsolete park request state = %q, want withdrawn", got.State)
	}
	wantReply := "The unverified agent-marked audit hold it was parked over has cleared."
	if b.Rounds[0].Reply != wantReply {
		t.Fatalf("park round reply = %q, want %q", b.Rounds[0].Reply, wantReply)
	}
	if b.JobID == 0 {
		if fr := parseFlakeRerun(b.flakeRerun); sameSHA(fr.SHA, be.pr(7).HeadSHA) {
			be.rerunFails()
			b = be.babysit()
		} else {
			t.Fatalf("after unpark with failed CI: job_id=0 and no flake rerun; state=%q wait=%q pr.State=%q pr.CIState=%q pr.HeadSHA=%q rounds=%+v",
				b.State, b.Wait, be.pr(7).State, be.pr(7).CIState, be.pr(7).HeadSHA, b.Rounds)
		}
	}
	if len(b.Rounds) < 2 || b.JobID == 0 {
		t.Fatalf("expected babysit to dispatch a round for confirmed CI failure after unparking, got state=%q wait=%q rounds=%+v", b.State, b.Wait, b.Rounds)
	}
}

// A park asking a person an unrelated design/scope question must NOT be tagged
// ParkedAuditVerify or auto-unparked (withdrawing the person's question) when
// an incidental unverified-fix audit hold clears (audit 4298.1, WP-2349).
func TestBabysitDoesNotUnparkUnrelatedQuestionWhenAuditVerifyHoldClears(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)

	now := be.s.nowMS()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '7777777aaaa', '7777777aaaa', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now-10_000, now-9_000)
	if err != nil {
		t.Fatal(err)
	}
	oldAuditID, _ := res.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, title, problem, path, line, state)
		VALUES (?, 1, 'high', 'Bug', 'Real bug', 'a.go', 10, 'open')`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_style = 'merge' WHERE id = ?`,
		be.s.nowMS(), be.admin.User.ID, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.push("8888888bbbb")
	be.ci("8888888bbbb", CheckSuccess)
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(oldAuditID) + ".1"}, State: "fixed", Note: "Fixed in 8888888bbbb",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if _, err := be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > ?`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM code_audits WHERE id > ?`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(7)

	// Park with a design question completely unrelated to the audit hold.
	b := be.babysit()
	b.Round = 1
	b.JobID = 0
	b.Rounds = []BabysitRound{{
		N:        1,
		SHA:      pr.HeadSHA,
		At:       be.s.now(),
		Assessor: true,
		Outcome:  "done",
		Question: "Should exports include archived rows?",
		Because:  "it changes what the product requirement asks for",
	}}
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.parkBabysit(be.ctx, b, pr, "it changes what the product requirement asks for", b.Rounds[0].Question, nil, false, nil, nil)
	b = be.babysit()
	if r := lastRound(b); r == nil || r.ParkedAuditVerify {
		t.Fatalf("unrelated design question must not be tagged ParkedAuditVerify: %+v", r)
	}
	req := be.parkRequest(1)

	// Complete a clean verifying follow-up audit and sweep.
	after := be.s.nowMS() + 5_000
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '8888888bbbb', '8888888bbbb', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, after, after+1_000); err != nil {
		t.Fatal(err)
	}
	be.s.CheckBabysits(be.ctx)

	b = be.babysit()
	if b.State != BabysitNeedsPerson {
		t.Fatalf("unrelated question park must stay in NeedsPerson, got state=%q wait=%q", b.State, b.Wait)
	}
	if got := be.request(req.ID); got.State != RequestOpen {
		t.Fatalf("unrelated park request was %q, want open", got.State)
	}
}

// Unarmed draft PRs must not request expensive pre-merge footprint audits and
// consume gateway audit slots; once marked open (or armed), the footprint
// check is requested normally (WP-2349).
func TestFootprintAuditSkippedForUnarmedDraft(t *testing.T) {
	be, _, pr := footprintEnv(t)
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', armed_at = NULL WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.ci("8888888bbbb", CheckSuccess)
	be.step()

	var count int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE pr_id = ? AND purpose = ?`, pr.ID, AuditFootprint).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("unarmed draft requested %d footprint audit(s), want 0", count)
	}

	// Marking the PR armed (while still a draft) allows the footprint check to proceed (audit 4305.16).
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET armed_at = ? WHERE id = ?`, be.s.nowMS(), pr.ID); err != nil {
		t.Fatal(err)
	}
	be.step()
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE pr_id = ? AND purpose = ?`, pr.ID, AuditFootprint).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("armed draft PR requested %d footprint audit(s), want 1", count)
	}
}

// Audits of armed open/draft pull requests must be claimed ahead of older
// audits of unarmed pull requests (such as duplicate Robin drafts), and
// jobsAhead / auditProgress must agree with the claim order (WP-2349).
func TestClaimPrioritizesArmedPRAuditsOverUnarmedDrafts(t *testing.T) {
	e := newEnv(t)
	yes := true
	r := e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		reg.Features = []string{FeatureAudit}
	})
	p := e.project(e.admin, "App", "")
	f := e.forge("forgejo", "https://git.example.com", false)

	unarmedDraft := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'draft', armed_at = NULL WHERE id = ?`, unarmedDraft.pr); err != nil {
		t.Fatal(err)
	}
	unarmedOpen := e.armedPR(f.ID, "acme/app", 2, 2, "[]")
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'open', armed_at = NULL WHERE id = ?`, unarmedOpen.pr); err != nil {
		t.Fatal(err)
	}
	armedDraft := e.armedPR(f.ID, "acme/app", 3, 3, "[]")
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'draft' WHERE id = ?`, armedDraft.pr); err != nil {
		t.Fatal(err)
	}
	armedOpen := e.armedPR(f.ID, "acme/app", 4, 4, "[]")

	// Queue unarmed drafts/open PRs and repo audit BEFORE armed PRs.
	_, repoAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{}, "", "", "claude")
	unarmedDraftAuditID, unarmedDraftJob := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: unarmedDraft.pr, Valid: true}, "", "", "claude")
	_, unarmedOpenJob := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: unarmedOpen.pr, Valid: true}, "", "", "claude")
	armedDraftAuditID, armedDraftJob := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: armedDraft.pr, Valid: true}, "", "", "claude")
	_, armedOpenJob := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: armedOpen.pr, Valid: true}, "", "", "claude")

	runners, err := e.s.ownerRunners(e.ctx, e.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	for label, tc := range map[string]struct {
		id   int64
		want int
	}{
		"armedDraft":   {armedDraftJob.ID, 0},
		"armedOpen":    {armedOpenJob.ID, 1},
		"unarmedDraft": {unarmedDraftJob.ID, 2},
		"unarmedOpen":  {unarmedOpenJob.ID, 3},
		"repoAudit":    {repoAudit.ID, 4},
	} {
		if got, err := e.s.jobsAhead(e.ctx, e.jobInfo(tc.id), runners); err != nil || got != tc.want {
			t.Errorf("%s: jobsAhead = %d (%v), want %d", label, got, err, tc.want)
		}
	}

	// auditProgress must also see 0 ahead for armedDraftAudit and 2 ahead for unarmedDraftAudit.
	armedLines, _ := e.s.auditProgress(e.ctx, armedDraftAuditID, "", e.s.nowMS())
	if joined := strings.Join(armedLines, "\n"); !strings.Contains(joined, "0 audits queued ahead of it") {
		t.Errorf("armedDraft auditProgress = %q, want 0 audits queued ahead", joined)
	}
	unarmedLines, _ := e.s.auditProgress(e.ctx, unarmedDraftAuditID, "", e.s.nowMS())
	if joined := strings.Join(unarmedLines, "\n"); !strings.Contains(joined, "2 audits queued ahead of it") {
		t.Errorf("unarmedDraft auditProgress = %q, want 2 audits queued ahead", joined)
	}

	want := []int64{armedDraftJob.ID, armedOpenJob.ID, unarmedDraftJob.ID, unarmedOpenJob.ID, repoAudit.ID}
	var got []int64
	for range want {
		c, err := e.s.claimRunnerJob(e.ctx, e.admin, r, nil)
		if err != nil || c == nil {
			t.Fatalf("claim failed after %v: claim=%v err=%v", got, c, err)
		}
		got = append(got, c.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("claim order = %v, want %v", got, want)
	}
}

// CheckBabysits must sweep urgent PRs before armed PRs, armed PRs before
// unarmed open PRs, and unarmed open PRs before unarmed drafts; idle unarmed
// drafts and non-comment parks must use the hourly resync cadence while
// comment-waiting parks stay on the 5m cadence (WP-2349, audits 4305.22/23).
func TestCheckBabysitsOrdersUrgentAndArmedFirstAndThrottlesUnarmedDraftSync(t *testing.T) {
	be, two, _ := twoBabysits(t)
	pr7 := two[0]
	pr8 := two[1]
	pr9 := be.alsoBabysit(9, "9999999cccc")
	pr10 := be.alsoBabysit(10, "aaaaaaadddd")
	// Order updated_at oldest-first: #7 (unarmed draft), #10 (unarmed open), #8 (armed open), #9 (urgent open).
	inOrder(t, be, pr7, pr10, pr8, pr9)
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', armed_at = NULL WHERE id = ?`, pr7.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'open', armed_at = NULL WHERE id = ?`, pr10.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'open', armed_at = ? WHERE id = ?`, be.s.nowMS(), pr8.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'open', labels = ? WHERE id = ?`, `["`+CIUrgentLabel+`"]`, pr9.ID); err != nil {
		t.Fatal(err)
	}

	// Pass 6 minutes (> babysitResyncEvery, < babysitRestResyncEvery).
	be.pass(babysitResyncEvery + time.Minute)
	var mu sync.Mutex
	var synced []int
	be.sg.notesHold = func(n int) {
		mu.Lock()
		synced = append(synced, n)
		mu.Unlock()
	}

	within(t, "prioritized sweep", func() { be.s.CheckBabysits(be.ctx) })

	mu.Lock()
	got := slices.Clone(synced)
	mu.Unlock()
	// #9 (urgent) -> #8 (armed) -> #10 (unarmed open); idle unarmed draft #7 is throttled at 6m.
	want := []int{9, 8, 10}
	if !slices.Equal(got, want) {
		t.Fatalf("synced order at 6m = %v, want %v (urgent -> armed -> unarmed open; idle unarmed draft throttled)", got, want)
	}

	// After babysitRestResyncEvery, the idle unarmed draft does resync (still last in priority order).
	be.pass(babysitRestResyncEvery + time.Minute)
	mu.Lock()
	synced = nil
	mu.Unlock()
	within(t, "hourly sweep", func() { be.s.CheckBabysits(be.ctx) })
	mu.Lock()
	got = slices.Clone(synced)
	mu.Unlock()
	wantHourly := []int{9, 8, 10, 7}
	if !slices.Equal(got, wantHourly) {
		t.Fatalf("synced order at 1h = %v, want %v", got, wantHourly)
	}

	// Verify slowPeriodicResync cadence for comment-waiting vs non-comment parks
	// and head mismatches (audit 4305.22), plus namesUnverifiedAudit edge cases
	// (audits 4305.5, 4305.17).
	now := be.s.now()
	openPR := &PullRequest{State: "open", HeadSHA: "aaa1111"}
	commentPark := &Babysit{State: BabysitNeedsPerson, HeadSHA: "aaa1111", Rounds: []BabysitRound{{Parked: "q", ParkSHA: "aaa1111", ParkedOn: []string{"c1"}}}}
	if slowPeriodicResync(commentPark, openPR, now) {
		t.Errorf("comment-waiting park should stay on fast resync")
	}
	nonCommentPark := &Babysit{State: BabysitNeedsPerson, HeadSHA: "aaa1111", Rounds: []BabysitRound{{Parked: "q", ParkSHA: "aaa1111"}}}
	if !slowPeriodicResync(nonCommentPark, openPR, now) {
		t.Errorf("non-comment park should use slow resync")
	}
	headMismatch := &Babysit{State: BabysitNeedsPerson, HeadSHA: "bbb2222", Rounds: []BabysitRound{{Parked: "q", ParkSHA: "bbb2222"}}}
	if slowPeriodicResync(headMismatch, openPR, now) {
		t.Errorf("head mismatch should stay on fast resync")
	}

	for _, tc := range []struct {
		text string
		want bool
	}{
		{"confirm 3498.1 is fixed", true},
		{"please run wp audit rerun 3498", true},
		{"question about audit 3498 design", false},
		{"changed 3498 lines in 1 file", false},
	} {
		if got := namesUnverifiedAudit(tc.text, []string{"3498.1"}, []int64{3498}); got != tc.want {
			t.Errorf("namesUnverifiedAudit(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

// When the newest finished audit failed, the merge hold names nothing from the
// earlier done audits; unverifiedCandidateAudits still reaches back to them to
// ask for a follow-up audit. The park helper must read the hold's own set, not
// that wider one: otherwise a park is tagged ParkedAuditVerify over a finding
// the hold doesn't name, and it never lifts (audit 4330.1, WP-2349).
func TestUnverifiedAuditHoldFindingsMatchesMergeHold(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)

	now := be.s.nowMS()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '7777777aaaa', '7777777aaaa', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now-10_000, now-9_000)
	if err != nil {
		t.Fatal(err)
	}
	oldAuditID, _ := res.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, title, problem, path, line, state)
		VALUES (?, 1, 'high', 'Bug', 'Real bug', 'a.go', 10, 'open')`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	be.push("8888888bbbb")
	be.ci("8888888bbbb", CheckSuccess)
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(oldAuditID) + ".1"}, State: "fixed", Note: "Fixed in 8888888bbbb",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if _, err := be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > ?`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM code_audits WHERE id > ?`, oldAuditID); err != nil {
		t.Fatal(err)
	}
	// The newest finished audit, on the current head, failed (created before
	// the fix was marked, so it verifies nothing).
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '8888888bbbb', '8888888bbbb', ?, 'failed', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now-8_000, be.s.nowMS()+1_000); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(7)

	if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("precondition: the merge hold should not name the earlier audit's fix, got %q", r)
	}
	if needed, _, err := be.s.unverifiedFollowUpInfo(be.ctx, pr); err != nil || !needed {
		t.Fatalf("precondition: the follow-up trigger should still reach the earlier audit: needed=%v err=%v", needed, err)
	}
	fs, as, err := be.s.unverifiedAuditHoldFindings(be.ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 0 || len(as) != 0 {
		t.Fatalf("unverifiedAuditHoldFindings = %v / %v, want none: the merge hold names none", fs, as)
	}

	// A rest parked now is not tagged over the fallback-only finding.
	b := be.babysit()
	b.Round = 1
	b.JobID = 0
	b.Rounds = []BabysitRound{{N: 1, SHA: pr.HeadSHA, At: be.s.now(), Assessor: true, Outcome: "done"}}
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	why := fmt.Sprintf("waiting on the follow-up audit for %d.1", oldAuditID)
	be.s.parkBabysit(be.ctx, b, pr, why, "", nil, false, nil, nil)
	b = be.babysit()
	if r := lastRound(b); r == nil || r.ParkedAuditVerify {
		t.Fatalf("park tagged ParkedAuditVerify over a finding the merge hold doesn't name: %+v", r)
	}

	// A park already tagged (as before this fix) lifts: nothing in the hold is
	// unverified.
	r := lastRound(b)
	r.ParkedAuditVerify = true
	if got, want := be.s.parkAuditVerifyCleared(be.ctx, b, pr, r), "The unverified agent-marked audit hold it was parked over has cleared."; got != want {
		t.Fatalf("parkAuditVerifyCleared = %q, want %q", got, want)
	}
}
