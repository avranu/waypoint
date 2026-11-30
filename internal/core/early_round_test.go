package core

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// earlyEnv is a babysit on a head whose CI still runs, with one review
// comment on it when comment is set.
func earlyEnv(t *testing.T, comment bool, pol *MergePolicyInput, checks ...CommitCheck) *bsEnv {
	t.Helper()
	be := newBabysitEnv(t)
	be.runnerOnline()
	if comment {
		be.sg.threads = []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
			{ID: "501", Author: "alice", Body: "This loop never ends when rows is empty.", SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}}}
	}
	pr := be.open()
	if pol != nil {
		be.policy(*pol)
	}
	if len(checks) > 0 {
		be.sg.setChecks(bsPR.HeadSHA, checks...)
		be.poll()
	}
	be.start(pr)
	be.step()
	return be
}

// Review work on a head whose CI runs gets its round now, told which checks
// were still running and which had failed (WP-ADR163).
func TestEarlyRoundNamesRunningChecks(t *testing.T) {
	be := earlyEnv(t, true, nil,
		CommitCheck{Name: "ci / test", State: CheckPending},
		CommitCheck{Name: "ci / lint", State: CheckFailed},
		CommitCheck{Name: "ci / e2e", State: CheckFailed, Description: "Has been cancelled"},
		CommitCheck{Name: "ci / build", State: CheckSuccess})
	b := be.babysit()
	jobs := be.jobs()
	if len(jobs) != 1 || b.State != BabysitWorking {
		t.Fatalf("no round while CI runs: %d jobs, %s %q", len(jobs), b.State, b.Wait)
	}
	r := b.Rounds[0]
	if !r.Early || len(r.Running) != 1 || r.Running[0] != "ci / test" || len(r.Checks) != 1 || r.Checks[0] != "ci / lint" {
		t.Errorf("round = early %v running %v failed %v", r.Early, r.Running, r.Checks)
	}
	p := be.jobInput(jobs[0]).Prompt
	for _, want := range []string{"CI has not finished on this head: ci / test still running", "Run the tests of what you change",
		"## Failed checks", "### ci / lint"} {
		if !strings.Contains(p, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, p)
		}
	}
	if len(be.sg.merged()) != 0 {
		t.Error("merged before its checks passed")
	}
	if strings.Contains(b.Wait, "checks running") {
		t.Errorf("the state still says it waits for CI: %q", b.Wait)
	}
}

// No round goes out before a first check has reported on the head; it goes
// once one has.
func TestEarlyRoundWaitsForFirstCheck(t *testing.T) {
	be := earlyEnv(t, true, nil)
	b := be.babysit()
	if len(be.jobs()) != 0 || !strings.Contains(b.Wait, "a first check to report") {
		t.Fatalf("round before any check reported: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
	}
	be.setCI(CommitCheck{Name: "ci / test", State: CheckPending})
	be.step()
	if len(be.jobs()) != 1 {
		b = be.babysit()
		t.Fatalf("no round once a check reported: %s %q", b.State, b.Wait)
	}
}

// A prompt with no check shown running still says a listed failure may not be
// the only one, and doesn't claim that none is listed.
func TestEarlyRoundNoteWithNothingRunning(t *testing.T) {
	var p strings.Builder
	writeEarlyCI(&p, &BabysitRound{Early: true, Checks: []string{"ci / lint"}})
	if got := p.String(); !strings.Contains(got, "CI has not finished on this head. Any failed check listed below") || strings.Contains(got, "still running") {
		t.Errorf("note = %q", got)
	}
}

// Audit findings beside a failed check, with no comment work, wait for the
// checks to finish: the runner-fault and flake gates look at the failure
// before any round does.
func TestEarlyRoundHoldsFindingsOnFailedCheck(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	be.runnerOnline()
	pr := be.openMine()
	be.sg.setChecks(bsPR.HeadSHA, CommitCheck{Name: "ci / test", State: CheckPending}, CommitCheck{Name: "ci / lint", State: CheckFailed})
	be.poll()
	be.start(pr)
	be.endAudit(box, "done", [2]string{"medium", "No limit on rows"})
	be.runnerOnline()
	be.step()
	b := be.babysit()
	if len(be.jobs()) != 0 || !strings.Contains(b.Wait, "flaky test") {
		t.Fatalf("round before the failure was looked at: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
	}
}

// An early round no runner can take yet is held and says so, and goes once
// one can.
func TestEarlyRoundWaitsForRunner(t *testing.T) {
	be := earlyEnv(t, true, nil)
	be.setClock(be.clockNow().Add(time.Hour))
	be.sg.setChecks(bsPR.HeadSHA, CommitCheck{Name: "ci / test", State: CheckPending})
	be.poll()
	be.step()
	b := be.babysit()
	if len(b.Rounds) != 0 || !strings.Contains(b.Wait, "checks running") || !strings.Contains(b.Wait, "waiting for a runner") {
		t.Fatalf("with no runner: %+v %s %q", b.Rounds, b.State, b.Wait)
	}
	verdicts := func() []string {
		var out []string
		for _, c := range be.comments() {
			out = append(out, c.Verdict)
		}
		return out
	}
	if v := verdicts(); len(v) == 0 || slices.ContainsFunc(v, func(x string) bool { return x != VerdictNew }) {
		t.Errorf("comments of a held round: %v, want all new", v)
	}
	be.runnerOnline()
	be.step()
	if len(be.jobs()) != 1 {
		b = be.babysit()
		t.Fatalf("no round once a runner could take it: %s %q", b.State, b.Wait)
	}
	if v := verdicts(); slices.Contains(v, VerdictNew) {
		t.Errorf("comments of the round sent: %v, want seen", v)
	}
}

// Comments no round would be given (here: copied from a bot, on files the
// pull request doesn't change) stay new while the checks run.
func TestEarlyRoundWithNoWorkLeavesCommentsNew(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id) VALUES (?, 'mirror', NULL)`, be.f.ID); err != nil {
		t.Fatal(err)
	}
	be.sg.setNotes(PRNote{ID: "702", Kind: "comment", Author: "mirror", Body: crReview, At: be.clockNow().Add(-time.Minute)})
	pr := be.open()
	be.changes(bsPR.HeadSHA, "app/other.go")
	be.sg.setChecks(bsPR.HeadSHA, CommitCheck{Name: "ci / test", State: CheckPending})
	be.poll()
	be.start(pr)
	be.step()
	cs := be.comments()
	if len(be.jobs()) != 0 || len(cs) == 0 {
		t.Fatalf("%d jobs, %d comments", len(be.jobs()), len(cs))
	}
	for _, c := range cs {
		if c.Verdict != VerdictNew {
			t.Errorf("comment %s is %s with no round sent", c.Ref, c.Verdict)
		}
	}
}

// An early round is told of a merge conflict the forge reports.
func TestEarlyRoundCarriesConflict(t *testing.T) {
	be := earlyEnv(t, true, nil)
	be.exec(`UPDATE pull_requests SET mergeable = 0`)
	be.setClock(be.clockNow().Add(mergeCheckingLimit))
	be.setCI(CommitCheck{Name: "ci / test", State: CheckPending})
	be.step()
	b := be.babysit()
	if len(b.Rounds) != 1 || !b.Rounds[0].Early || !b.Rounds[0].Conflict {
		t.Fatalf("rounds = %+v: %s %q", b.Rounds, b.State, b.Wait)
	}
}

// A reviewer still expected holds the round, and the state says what for
// rather than only that CI runs.
func TestEarlyRoundWaitsForMissingReviewer(t *testing.T) {
	be := earlyEnv(t, true, &MergePolicyInput{ExternalReviewers: &[]string{"llm-review"}, ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)},
		CommitCheck{Name: "ci / test", State: CheckPending})
	b := be.babysit()
	if len(be.jobs()) != 0 || !strings.Contains(b.Wait, "checks running") || !strings.Contains(b.Wait, "; a round for its review work is held: waiting for llm-review") {
		t.Fatalf("round before the reviewer: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
	}
}

// Failed checks alone, or nothing to do, wait for CI as before.
func TestEarlyRoundNeedsReviewWork(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []CommitCheck
	}{
		{"failed check only", []CommitCheck{{Name: "ci / test", State: CheckPending}, {Name: "ci / lint", State: CheckFailed}}},
		{"nothing to do", []CommitCheck{{Name: "ci / test", State: CheckPending}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := earlyEnv(t, false, nil, tc.checks...)
			b := be.babysit()
			if len(be.jobs()) != 0 || !strings.Contains(b.Wait, "checks running") {
				t.Fatalf("round without review work: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
			}
		})
	}
}

// The quiet period before a round is two minutes once every expected
// reviewer has reported, and the policy's own until then; the merge's is
// always the policy's.
func TestQuietPeriodShortensOnReports(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	be.policy(MergePolicyInput{ExternalReviewers: &[]string{"llm-review"}, ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(10)})
	pol, _, err := be.s.repoMergePolicy(be.ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		t.Fatal(err)
	}
	waits := func(forRound bool) bool {
		t.Helper()
		r, _, err := be.s.settleWaitsFor(be.ctx, be.pr(7), pol, nil, settleFor(forRound))
		if err != nil {
			t.Fatal(err)
		}
		return len(r) > 0
	}
	post := func(actor string) {
		t.Helper()
		postReview(be, pr, actor)
	}
	post("alice")
	be.setClock(be.clockNow().Add(3 * time.Minute))
	if !waits(true) {
		t.Error("the quiet period ended at 3 minutes with the expected reviewer missing")
	}
	post("llm-review")
	be.setClock(be.clockNow().Add(3 * time.Minute))
	if waits(true) {
		t.Error("a round still waits 3 minutes after the last post with every expected reviewer reported")
	}
	if !waits(false) {
		t.Error("the merge's quiet period was shortened")
	}
	post("llm-review")
	if !waits(true) {
		t.Error("a later post didn't start the quiet period before a round again")
	}
	be.setClock(be.clockNow().Add(3 * time.Minute))
	be.exec(`UPDATE automations SET enabled = 0`)
	pol.ExternalReviewers = nil
	if !waits(true) {
		t.Error("the quiet period was shortened with no reviewer expected")
	}
}

func postReview(be *bsEnv, pr *PullRequest, actor string) {
	be.t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, created_at) VALUES (?, 'reviewed', ?, 1, ?, ?)`,
		pr.ID, actor, bsPR.HeadSHA, be.s.nowMS()); err != nil {
		be.t.Fatal(err)
	}
}

func (be *bsEnv) setCI(cs ...CommitCheck) {
	be.t.Helper()
	be.sg.setChecks(bsPR.HeadSHA, cs...)
	from := be.clockNow().UnixMilli()
	be.runnerOnline()
	be.poll()
	be.s.Wait()
	for _, c := range cs {
		if c.State == CheckFailed && be.flakeRerunSince(bsPR.HeadSHA, from) {
			be.rerunFails()
			break
		}
	}
}

// An early round that pushed nothing, then CI failing a check it wasn't
// given, is an ordinary round carrying that check: new work, not a stuck
// head, so the same model (WP-ADR163).
func TestEarlyRoundThenNewFailureIsOrdinaryRound(t *testing.T) {
	be := earlyEnv(t, true, nil, CommitCheck{Name: "ci / test", State: CheckPending}, CommitCheck{Name: "ci / lint", State: CheckPending})
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("no early round: %d jobs", len(jobs))
	}
	be.finish(jobs[0], false)
	be.setCI(CommitCheck{Name: "ci / test", State: CheckPending}, CommitCheck{Name: "ci / lint", State: CheckFailed})
	be.setCI(CommitCheck{Name: "ci / test", State: CheckSuccess}, CommitCheck{Name: "ci / lint", State: CheckFailed})
	be.step()
	b := be.babysit()
	if len(b.Rounds) != 2 {
		t.Fatalf("rounds = %d: %s %q", len(b.Rounds), b.State, b.Wait)
	}
	r := b.Rounds[1]
	if r.Early || strings.Contains(be.jobInput(be.jobs()[1]).Prompt, "CI has not finished") {
		t.Error("the round after CI ended is told it hadn't")
	}
	if !slices.Contains(r.Checks, "ci / lint") || r.Model == escalateModel || r.Assessor {
		t.Errorf("round 2 = checks %v model %q assessor %v, want the ordinary model carrying ci / lint", r.Checks, r.Model, r.Assessor)
	}
}

// The twin: the early round was given the failed check, pushed nothing, and
// CI ends with only that check failed. That is a head a round already had
// the failure of, so it is stuck and the ladder climbs: the stronger model.
func TestEarlyRoundThenSameFailureClimbsTheLadder(t *testing.T) {
	be := earlyEnv(t, true, nil, CommitCheck{Name: "ci / test", State: CheckFailed}, CommitCheck{Name: "ci / lint", State: CheckPending})
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("no early round: %d jobs", len(jobs))
	}
	if r := be.babysit().Rounds[0]; len(r.Checks) != 1 || r.Checks[0] != "ci / test" || !r.Early {
		t.Fatalf("round 1 = %+v", r)
	}
	be.finish(jobs[0], false)
	be.setCI(CommitCheck{Name: "ci / test", State: CheckFailed}, CommitCheck{Name: "ci / lint", State: CheckSuccess})
	be.step()
	b := be.babysit()
	if len(b.Rounds) != 2 || b.Rounds[1].Model != escalateModel {
		t.Fatalf("rounds = %+v: %s %q", b.Rounds, b.State, b.Wait)
	}
}

// Audit findings alone are early-round work.
func TestEarlyRoundForAuditFindings(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	be.runnerOnline()
	pr := be.openMine()
	be.sg.setChecks(bsPR.HeadSHA, CommitCheck{Name: "ci / test", State: CheckPending})
	be.poll()
	be.start(pr)
	be.endAudit(box, "done", [2]string{"medium", "No limit on rows"})
	be.runnerOnline()
	be.step()
	b := be.babysit()
	jobs := be.jobs()
	if len(jobs) != 1 || len(b.Rounds) != 1 || len(b.Rounds[0].Findings) != 1 || !b.Rounds[0].Early {
		t.Fatalf("no early round for a finding: %d jobs, %+v, %s %q", len(jobs), b.Rounds, b.State, b.Wait)
	}
	if p := be.jobInput(jobs[0]).Prompt; !strings.Contains(p, "No limit on rows") || !strings.Contains(p, "CI has not finished") {
		t.Errorf("the prompt:\n%s", p)
	}
}

// A bot's claim that the build breaks waits for the build while no check has
// failed, and gets its round once one has.
func TestEarlyRoundHoldsCompileClaim(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	claim := "**P0** critical · Duplicate definition of `Export` causes a compile error, breaking the build."
	be.sg.threads = []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
		{ID: "501", Author: "llm-review", Body: claim, SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}}}
	pr := be.open()
	be.sg.setChecks(bsPR.HeadSHA, CommitCheck{Name: "ci / test", State: CheckPending}, CommitCheck{Name: "ci / lint", State: CheckPending})
	be.poll()
	be.start(pr)
	be.step()
	b := be.babysit()
	if len(be.jobs()) != 0 || !strings.Contains(b.Wait, "checks running") || !strings.Contains(b.Wait, "compile") {
		t.Fatalf("round on an unchecked compile claim: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
	}
	be.setCI(CommitCheck{Name: "ci / test", State: CheckFailed}, CommitCheck{Name: "ci / lint", State: CheckPending})
	be.step()
	if len(be.jobs()) != 1 {
		b = be.babysit()
		t.Fatalf("no round once a check failed: %s %q", b.State, b.Wait)
	}
}

// Only an open bot's claim holds the early round: the same words from a
// person, or a bot's claim already rejected, don't wait for the build.
func TestEarlyRoundCompileClaimOnlyFromOpenBot(t *testing.T) {
	claim := "**P0** critical · Duplicate definition of `Export` causes a compile error, breaking the build."
	for _, tc := range []struct {
		name, author string
		dealt        bool
	}{{"person", "alice", false}, {"dealt", "llm-review", true}} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			be.sg.threads = []ReviewThread{
				{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
					{ID: "501", Author: tc.author, Body: claim, SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}},
				{ID: "T2", Path: "app/export.go", Line: 9, Comments: []ThreadComment{
					{ID: "502", Author: "alice", Body: "This loop never ends when rows is empty.", SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}},
			}
			be.start(be.open())
			if tc.dealt {
				if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{be.comment("501").Ref}, Verdict: VerdictRejected, Note: "It builds."}); err != nil {
					t.Fatal(err)
				}
			}
			be.setCI(CommitCheck{Name: "ci / test", State: CheckPending})
			be.step()
			if b := be.babysit(); len(be.jobs()) != 1 {
				t.Fatalf("held for the build: %s %q", b.State, b.Wait)
			}
		})
	}
}

// A review still running holds the early round, and the state says so;
// the round goes once it ends.
func TestEarlyRoundWaitsForRunningReview(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.sg.threads = []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
		{ID: "501", Author: "alice", Body: "This loop never ends when rows is empty.", SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}}}
	pr := be.open()
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, created_at) VALUES (?, ?, 'review', ?, 'running', ?)`,
		be.p.ID, pr.ID, bsPR.HeadSHA, be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	be.sg.setChecks(bsPR.HeadSHA, CommitCheck{Name: "ci / test", State: CheckPending})
	be.poll()
	be.start(pr)
	be.step()
	b := be.babysit()
	if len(be.jobs()) != 0 || !strings.Contains(b.Wait, "a review is running") {
		t.Fatalf("round while a review runs: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
	}
	id, _ := res.LastInsertId()
	be.exec(`UPDATE bot_runs SET status = 'done', finished_at = created_at WHERE id = ` + itoa64(id))
	be.step()
	if len(be.jobs()) != 1 {
		b = be.babysit()
		t.Fatalf("no round once the review ended: %s %q", b.State, b.Wait)
	}
}

// A live session working on the branch holds the early round, as it holds
// the round after CI (WP-1420); the round goes once the session ends.
func TestEarlyRoundWaitsForLiveSession(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.sg.threads = []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
		{ID: "501", Author: "alice", Body: "This loop never ends when rows is empty.", SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}}}
	pr := be.open()
	now := be.s.nowMS()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, state, started_at, last_seen_at)
		VALUES (?, 'devbox', 'live-1', 'claude', 'anthropic/claude-code', 'Fixing PR 7', ?, ?, 'working', ?, ?)`,
		be.admin.User.ID, pr.Repo, pr.HeadRef, now, now); err != nil {
		t.Fatal(err)
	}
	be.start(pr)
	be.setCI(CommitCheck{Name: "ci / test", State: CheckPending})
	be.step()
	if b := be.babysit(); len(be.jobs()) != 0 || !strings.Contains(b.Wait, liveSessionWaitPrefix) {
		t.Fatalf("round beside a live session: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
	}
	for _, c := range be.comments() {
		if c.Verdict != VerdictNew {
			t.Errorf("comment %s marked %s while early round deferred to live session", c.Ref, c.Verdict)
		}
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET ended_at = ? WHERE cli_id = 'live-1'`, now); err != nil {
		t.Fatal(err)
	}
	be.step()
	if b := be.babysit(); len(be.jobs()) != 1 {
		t.Fatalf("no round once the session ended: %s %q", b.State, b.Wait)
	}
}

// Early-round live-session deferral respects liveSessionDeferMax on the same
// head and preserves WaitSince across repeat deferrals (WP-2021).
func TestEarlyRoundLiveSessionDeferBound(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.sg.threads = []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
		{ID: "501", Author: "alice", Body: "This loop never ends when rows is empty.", SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}}}
	pr := be.open()
	now := be.s.nowMS()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, state, started_at, last_seen_at)
		VALUES (?, 'devbox', 'live-bound', 'claude', 'anthropic/claude-code', 'Fixing PR 7', ?, ?, 'working', ?, ?)`,
		be.admin.User.ID, pr.Repo, pr.HeadRef, now, now); err != nil {
		t.Fatal(err)
	}
	be.start(pr)
	be.setCI(CommitCheck{Name: "ci / test", State: CheckPending})
	be.step()
	b := be.babysit()
	if len(be.jobs()) != 0 || !strings.Contains(b.Wait, liveSessionWaitPrefix) {
		t.Fatalf("expected early round to defer: %d jobs, %s %q", len(be.jobs()), b.State, b.Wait)
	}
	mid := be.s.now().Add(12 * time.Minute)
	be.setClock(mid)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET title = 'Still fixing PR 7', last_seen_at = ? WHERE cli_id = 'live-bound'`, mid.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.runnerOnline()
	be.step()
	bMid := be.babysit()
	if len(be.jobs()) != 0 || !bMid.WaitSince.Equal(b.WaitSince) {
		t.Fatalf("mid-window defer: %d jobs, wait=%q waitSince=%v want %v", len(be.jobs()), bMid.Wait, bMid.WaitSince, b.WaitSince)
	}
	later := b.WaitSince.Add(liveSessionDeferMax + time.Minute)
	be.setClock(later)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET last_seen_at = ? WHERE cli_id = 'live-bound'`, later.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.runnerOnline()
	be.step()
	if len(be.jobs()) != 1 {
		bLater := be.babysit()
		t.Fatalf("expected early round after defer bound: %d jobs, %s %q", len(be.jobs()), bLater.State, bLater.Wait)
	}
}

// Nitpicks waived while the checks run, before every failure is known, are
// not lost: when a check then fails, its round carries them.
func TestEarlyNitpickWaiverRidesALaterFailure(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	j := withScoring(t, be.s, be.llm, "cosmetic")
	be.sg.threads = []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 3, Comments: []ThreadComment{
		{ID: "701", Author: "coderabbitai[bot]", Body: "_🔵 Trivial_\n\nConsider naming this `rowCount`.", SHA: bsPR.HeadSHA, At: be.clockNow()}}}}
	pr := be.open()
	if nitpickHoldout(pr.ID) {
		t.Fatalf("pull request %d falls in the holdout, so this test checks nothing past it", pr.ID)
	}
	be.start(pr)
	be.setCI(CommitCheck{Name: "ci / test", State: CheckPending})
	be.step()
	if len(j.asked()) != 1 || len(be.jobs()) != 0 {
		t.Fatalf("while the checks ran: asked %d times, %d jobs", len(j.asked()), len(be.jobs()))
	}
	var arm string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT arm FROM nitpick_decisions WHERE pr_id = ?`, pr.ID).Scan(&arm); err != nil || arm != NitpickWaived {
		t.Fatalf("decision %q, %v", arm, err)
	}
	be.setCI(CommitCheck{Name: "ci / test", State: CheckFailed})
	be.step()
	jobs := be.jobs()
	if len(jobs) != 1 {
		b := be.babysit()
		t.Fatalf("no round for the failure: %s %q", b.State, b.Wait)
	}
	if p := be.jobInput(jobs[0]).Prompt; !strings.Contains(p, "rowCount") {
		t.Errorf("the failure's round lacks the waived nitpick:\n%s", p)
	}
}
