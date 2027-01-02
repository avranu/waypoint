package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// lineEnv is stackEnv with the line driven the way production does: a
// coalescing lineChanged per base (never lineStep directly), then the
// babysits' steps.
func (se *stackEnv) line() {
	se.t.Helper()
	se.s.lineChanged(se.ctx, lineRef{forge: se.pr(7).ForgeID, repo: se.pr(7).Repo, base: "main"})
	se.s.Wait()
}

// madeHeads lists the heads of each candidate branch made, as "7,8".
func (se *stackEnv) madeHeads() []string {
	var out []string
	for _, in := range se.made {
		var ns []string
		for _, l := range strings.Split(in.Files[0].Content, "\n") {
			if n, _, ok := strings.Cut(l, " "); ok && n != "" && !strings.HasPrefix(l, "#") {
				ns = append(ns, n)
			}
		}
		out = append(out, strings.Join(ns, ","))
	}
	return out
}

// Settled armed pull requests join a batch-first merge train capped at
// maxSpeculativeTrains (primary + 1 lookahead) instead of fanning out 3
// overlapping runs for every arrival (WP-ADR179). None is brought up to date.
func TestLineStartsCandidatesTogether(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.draftGreen(head9s, 9)
	se.step()
	se.line()
	if got := strings.Join(se.madeHeads(), " "); got != "7 7,8" {
		t.Fatalf("candidates made: %q (%+v)", got, se.made)
	}
	if u := se.sg.updatedPRs(); len(u) != 0 {
		t.Errorf("branches updated %v", u)
	}
	if w := se.babysitOf(8).Wait; !strings.Contains(w, "tested on a candidate (main + #7 + #8): its run is going") {
		t.Errorf("#8 waits %q", w)
	}
	se.line()
	if len(se.made) != 2 {
		t.Errorf("candidates made again: %d", len(se.made))
	}
}

// Passed candidates merge all three PRs in order with at most 2 concurrent
// trains (primary + lookahead): once #7 merges, #8/#9 ride the next batch.
func TestLineMergesThreeOnTheirCandidates(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.draftGreen(head9s, 9)
	se.step()
	se.line()
	if len(se.made) != 2 {
		t.Fatalf("candidates made: %v", se.madeHeads())
	}
	h7, h8, h9 := "7 "+head7s, "8 "+head8s, "9 "+head9s
	se.stackRun(0, CheckSuccess, treeA, h7)
	se.stackRun(1, CheckSuccess, treeB, h7, h8)
	se.sg.trees = map[string]string{"3e7000000": treeA, "3e8000000": treeB, "3e9000000": strings.Repeat("c", 40)}
	se.line()
	if pr := se.pr(7); pr.State != "open" || pr.ReadyAt == nil {
		t.Fatalf("#7 not marked ready on its candidate: %+v (%q)", pr, se.babysitOf(7).Wait)
	}
	se.editSkipped(head7s, 30)
	se.step()
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != head7s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(7).Wait)
	}
	se.line()
	se.editSkipped(head8s, 40)
	se.step()
	if m := se.sg.merged(); len(m) != 2 || m[1].HeadSHA != head8s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(8).Wait)
	}
	se.line()
	// After #7 and #8 merge, #9 gets its candidate and merges too.
	se.stackRun(len(se.made)-1, CheckSuccess, strings.Repeat("c", 40), h9)
	se.line()
	se.editSkipped(head9s, 50)
	se.step()
	if m := se.sg.merged(); len(m) != 3 || m[2].HeadSHA != head9s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(9).Wait)
	}
	if u := se.sg.updatedPRs(); len(u) != 0 {
		t.Errorf("branches updated %v", u)
	}
	for _, st := range se.stacks() {
		if st.EndReason != endMerged {
			t.Errorf("candidate %s ended %q", st.name(), st.EndReason)
		}
	}
}

// The front's candidate fails, runs its failed jobs once more and fails
// again: #7 is ejected with a round for the failed check of its candidate's
// run, and the two behind it get a single batch candidate without it.
func TestLineFrontFailsTwiceIsEjected(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.draftGreen(head9s, 9)
	se.step()
	se.line()
	h7 := "7 " + head7s
	se.stackRun(0, CheckFailed, treeA, h7)
	se.line()
	if sts := se.stacks(); sts[0].RerunAt == 0 || sts[0].Ended {
		t.Fatalf("not run again once: %+v", sts[0])
	}
	se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
	se.stackRun(0, CheckFailed, treeA, h7)
	se.line()
	se.step()
	sts := se.stacks()
	if sts[0].State != stackFailed || sts[0].EndReason != endFailed {
		t.Fatalf("#7's candidate: %s %q", sts[0].State, sts[0].EndReason)
	}
	if st := se.sg.lastStatus(head7s); st.State != "failure" || !strings.Contains(st.Context, "backend") {
		t.Errorf("#7's head status: %+v", st)
	}
	if b := se.babysitOf(7); b.JobID == 0 && !strings.Contains(b.Wait, "re-ran") {
		t.Errorf("#7 got no round or rerun: %q", b.Wait)
	}
	if todo, err := se.s.PRWorkPacket(se.ctx, SystemActor(), se.pr(7).ID); err != nil ||
		!strings.Contains(todo.Text, "merged onto main at tip-1") || !strings.Contains(todo.Text, "Merge main into the branch first") {
		t.Errorf("packet of #7: %v %+v", err, todo)
	}
	if got := strings.Join(se.madeHeads(), " "); got != "7 7,8 8 8,9" {
		t.Errorf("candidates made: %q", got)
	}
	if !sts[1].Ended || sts[1].EndReason != endHeadLeftLine {
		t.Errorf("%s ended %q (note %q), want %q", sts[1].name(), sts[1].EndReason, sts[1].Note, endHeadLeftLine)
	}
}

// A PR whose checks haven't passed isn't an entry; it joins once settled and
// rides the next available train slot.
func TestLineUnsettledJoinsWhenSettled(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if got := strings.Join(se.madeHeads(), " "); got != "7 7,8" {
		t.Fatalf("candidates made: %q", got)
	}
	if pr := se.pr(9); pr.QueuedAt != nil {
		t.Errorf("#9 holds a place before its checks passed: %v", pr.QueuedAt)
	}
	se.draftGreen(head9s, 9)
	se.step()
	se.line()
	if pr := se.pr(9); pr.QueuedAt == nil {
		t.Errorf("#9 did not join the line after its checks passed")
	}
	// With 2 trains already running (7 and 7,8), #9 does not spawn a 3rd
	// overlapping candidate until a train finishes.
	if got := strings.Join(se.madeHeads(), " "); got != "7 7,8" {
		t.Errorf("candidates made: %q", got)
	}
}

// A failed check on a PR far back starts a round for it, and leaves the line
// alone.
func TestLineRoundForAFailedCheckFarBack(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.draftChecks(head9s, CommitCheck{State: CheckFailed, ID: 9, Description: "Failing after 3m"}, CommitCheck{State: CheckSuccess, ID: 10, Description: "Has been skipped"})
	se.step()
	se.line()
	if b := se.babysitOf(9); b.JobID == 0 && !strings.Contains(b.Wait, "re-ran") {
		t.Errorf("#9 got no round or rerun: %q", b.Wait)
	}
	if b := se.babysitOf(7); b.JobID != 0 {
		t.Errorf("#7 got a round: %q", b.Wait)
	}
	if got := strings.Join(se.madeHeads(), " "); got != "7 7,8" {
		t.Errorf("candidates made: %q", got)
	}
}

// With line_candidates off the line builds none: the front's branch is
// brought up to date and its own run is its test.
func TestLineCandidatesOffUpdatesTheFront(t *testing.T) {
	se := newStackEnv(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
		t.Fatal(err)
	}
	se.sg.behind = map[string]bool{head7s: true, head8s: true, head9s: true}
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.draftGreen(head9s, 9)
	se.step()
	se.line()
	if len(se.made) != 0 {
		t.Errorf("candidates made: %v", se.madeHeads())
	}
	if u := se.sg.updatedPRs(); len(u) != 1 || u[0] != 7 {
		t.Errorf("branches updated %v: want only #7", u)
	}
}

func TestLineCandidatesOnAccessor(t *testing.T) {
	se := newStackEnv(t)
	ref := lineRef{forge: se.pr(7).ForgeID, repo: se.pr(7).Repo, base: "main"}
	if !se.s.lineCandidatesOn(se.ctx, ref) {
		t.Fatal("off by default")
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
		t.Fatal(err)
	}
	if se.s.lineCandidatesOn(se.ctx, ref) {
		t.Error("on though the column says off")
	}
	if !se.s.lineCandidatesOn(se.ctx, lineRef{forge: 99, repo: "x/y", base: "main"}) {
		t.Error("an unknown repo is not on")
	}
}

// F8: a repo attached to several projects is off when any of its rows says
// off, and a read that fails is off (own-branch testing is the safe mode).
func TestLineCandidatesOnWithSeveralProjects(t *testing.T) {
	se := newStackEnv(t)
	pr := se.pr(7)
	ref := lineRef{forge: pr.ForgeID, repo: pr.Repo, base: "main"}
	name := "Second"
	p2, err := se.s.CreateProject(se.ctx, se.admin, ProjectInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := se.s.AddProjectRepo(se.ctx, se.admin, p2.Key, pr.ForgeID, pr.Repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if !se.s.lineCandidatesOn(se.ctx, ref) {
		t.Fatal("off with both on")
	}
	off := false
	if err := se.s.SetRepoMergePolicy(se.ctx, se.admin, p2.Key, r2.ID, MergePolicyInput{LineCandidates: &off}); err != nil {
		t.Fatal(err)
	}
	if se.s.lineCandidatesOn(se.ctx, ref) {
		t.Error("on though the second project's row says off")
	}
	defer se.breakTable("project_repos")()
	if se.s.lineCandidatesOn(se.ctx, ref) {
		t.Error("on though the read failed")
	}
}

// inLine has the line look at armed pull request id as production does once
// its babysit calls it settled: it joins, and the line acts (here, with no
// candidates possible: it updates the front's branch).
func (se *shipEnv) inLine(id int64) {
	se.t.Helper()
	pr, err := se.s.prByID(se.ctx, se.s.db.R, id)
	if err != nil {
		se.t.Fatal(err)
	}
	if b, _ := se.s.activeBabysit(se.ctx, se.s.db.R, id); b == nil {
		if _, err := se.s.StartBabysit(se.ctx, se.admin, id, BabysitInput{Via: "ship"}); err != nil {
			se.t.Fatal(err)
		}
		se.s.Wait()
	}
	se.s.joinLine(se.ctx, pr)
	se.s.lineChanged(se.ctx, lineOf(pr))
	se.s.Wait()
}

// An armed pull request that no babysit watches, behind its base, joins the
// line and is brought up to date there; then it merges as any other.
func TestLineArmedWithoutBabysitJoins(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.noWaits()
	const head = "1111111aaaa"
	se.sg.behind = map[string]bool{head: true}
	se.pullHook("opened", testPR)
	se.drain()
	se.sg.setChecks(head, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	se.poll()
	id := se.pr(5).ID
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE babysits SET ended_at = ?, state = ? WHERE pr_id = ? AND ended_at IS NULL`, se.s.nowMS(), BabysitStopped, id); err != nil {
		t.Fatal(err)
	}
	if b, _ := se.s.activeBabysit(se.ctx, se.s.db.R, id); b != nil {
		t.Fatalf("a babysit is still active: %+v", b)
	}
	se.s.maybeAutoMerge(se.ctx, id)
	se.s.Wait()
	if pr := se.pr(5); pr.QueuedAt == nil {
		t.Fatalf("it didn't join the line: %+v", pr)
	}
	if se.sg.updated() != 1 || len(se.sg.merged()) != 0 {
		t.Fatalf("updates %d, merges %+v", se.sg.updated(), se.sg.merged())
	}
	se.sg.behind = nil
	se.s.maybeAutoMerge(se.ctx, id)
	se.s.Wait()
	if len(se.sg.merged()) != 1 {
		t.Fatalf("merges %+v", se.sg.merged())
	}
}

// A babysit that needs a person keeps its pull request out of the line.
func TestLineNeedsPersonStaysOut(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.noWaits()
	const head = "1111111aaaa"
	se.sg.behind = map[string]bool{head: true}
	se.pullHook("opened", testPR)
	se.drain()
	se.sg.setChecks(head, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	se.poll()
	id := se.pr(5).ID
	se.s.Wait()
	if b, _ := se.s.activeBabysit(se.ctx, se.s.db.R, id); b == nil {
		if _, err := se.s.StartBabysit(se.ctx, se.admin, id, BabysitInput{Via: "ship"}); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()
	}
	pr, err := se.s.prByID(se.ctx, se.s.db.R, id)
	if err != nil {
		t.Fatal(err)
	}
	if members, err := se.s.lineMembers(se.ctx, lineOf(pr)); err != nil || len(members) != 1 || members[0].ID != id {
		t.Fatalf("members before it needs a person: %v, %v", members, err)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE babysits SET state = ? WHERE pr_id = ? AND ended_at IS NULL`, BabysitNeedsPerson, id); err != nil {
		t.Fatal(err)
	}
	if b, _ := se.s.activeBabysit(se.ctx, se.s.db.R, id); b == nil || b.State != BabysitNeedsPerson {
		t.Fatalf("babysit %+v", b)
	}
	members, err := se.s.lineMembers(se.ctx, lineOf(pr))
	if err != nil || len(members) != 0 {
		t.Fatalf("members %v, %v", members, err)
	}
}

// A candidate whose branch gets no CI run is ended as no_run after the start
// wait, and the line builds the places again.
func TestLineCandidateWithNoRunIsEnded(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if got := strings.Join(se.madeHeads(), " "); got != "7 7,8" {
		t.Fatalf("candidates made: %q", got)
	}
	se.setClock(se.clockNow().Add(stackStartWait + time.Minute))
	se.line()
	sts := se.stacks()
	if sts[0].EndReason != endNoRun || sts[1].EndReason != endNoRun {
		t.Fatalf("ended %q and %q, want no_run", sts[0].EndReason, sts[1].EndReason)
	}
	if len(sts) != 2 || len(se.made) != 2 {
		t.Errorf("candidates: %d stacks, %d made", len(sts), len(se.made))
	}
}

// The fallback after a candidate ended: the front is tested on its own
// branch, no candidate is built for lineFallbackFor, and then they are.
func TestLineFallbackAfterNoRun(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	se.setClock(se.clockNow().Add(stackStartWait + time.Minute))
	se.line()
	se.line()
	if len(se.made) != 2 {
		t.Fatalf("a candidate was built in the fallback: %v", se.madeHeads())
	}
	se.sg.behind = map[string]bool{head7s: true}
	se.line()
	if se.sg.updated() < 1 {
		t.Errorf("the front wasn't brought up to date on its own branch (updates %d)", se.sg.updated())
	}
	if len(se.made) != 2 {
		t.Errorf("candidates made in the fallback: %v", se.madeHeads())
	}
	se.setClock(se.clockNow().Add(lineFallbackFor + time.Minute))
	se.sg.behind = nil
	se.line()
	if len(se.made) <= 2 {
		t.Errorf("no candidate built once the fallback was over: %v", se.madeHeads())
	}
}

// The no_merge and refused ends turn the fallback on too, and a merge the
// forge refused ends its candidate as refused.
func TestLineFallbackAfterNoMergeAndRefused(t *testing.T) {
	for _, reason := range []string{endNoMerge, endRefused} {
		t.Run(reason, func(t *testing.T) {
			se := newStackEnv(t)
			pr := se.pr(7)
			now := se.clockNow().UnixMilli()
			if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, branch, commit_sha, state, end_reason, created_at, ended_at)
				VALUES (?,?,?,?,'b','wp-queue/main/1','c','cancelled',?,?,?)`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, reason, now, now); err != nil {
				t.Fatal(err)
			}
			se.draftGreen(head7s, 5)
			se.draftGreen(head8s, 7)
			se.step()
			se.line()
			if len(se.made) != 0 {
				t.Fatalf("a candidate in the fallback: %v", se.madeHeads())
			}
		})
	}
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	st := se.stacks()[0]
	se.s.candRefused(se.ctx, se.pr(7), st, "protected branch")
	se.s.Wait()
	if got := se.stacks()[0]; got.EndReason != endRefused || !got.Ended {
		t.Errorf("refused candidate: %+v", got)
	}
}

// redBase gives main's tip a failed check for each name, as its push run
// recorded them.
func (se *stackEnv) redBase(names ...string) {
	se.t.Helper()
	pr := se.pr(7)
	tip := cmp(se.sg.baseTip, "tip-1")
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO branch_activity(forge_id, repo, branch, head_sha, pushed_at) VALUES (?, ?, 'main', ?, ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha`, pr.ForgeID, pr.Repo, tip, se.clockNow().UnixMilli()); err != nil {
		se.t.Fatal(err)
	}
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, ?, 'failed', ?)`, pr.ForgeID, pr.Repo, tip, se.clockNow().UnixMilli())
	if err != nil {
		se.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	for _, n := range names {
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_checks(head_id, name, state, updated_at) VALUES (?, ?, 'failed', ?)`, id, n, se.clockNow().UnixMilli()); err != nil {
			se.t.Fatal(err)
		}
	}
}

// A job that runs only on main fails on its tip: no head can pass it, so the
// line tests the front alone and merges it on a pass. (Not advisories: its
// failure doesn't make the base red at all, WP-1660.)
func TestLineBaseRedTestsTheFrontAlone(t *testing.T) {
	se := newStackEnv(t)
	se.redBase("ci / nightly (push)")
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if got := strings.Join(se.madeHeads(), " "); got != "7" {
		t.Fatalf("candidates made: %q, want the front alone", got)
	}
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	se.sg.trees = map[string]string{"3e7000000": treeA}
	se.line()
	se.editSkipped(head7s, 30)
	se.step()
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != head7s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(7).Wait)
	}
}

// A candidate that fails only the jobs that fail on main ends base_red: no
// one is ejected, no round starts, the same heads aren't started again on
// that tip, and the wait names the job.
func TestLineBaseRedFailureOfTheBaseOnly(t *testing.T) {
	se := newStackEnv(t)
	se.redBase("ci / lint (push)")
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if got := strings.Join(se.madeHeads(), " "); got != "7" {
		t.Fatalf("candidates made: %q", got)
	}
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	var checks []CommitCheck
	for j, name := range []string{"ci / backend (push)", "ci / lint (push)", "ci / e2e (push)"} {
		st := CheckSuccess
		if j == 1 {
			st = CheckFailed
		}
		checks = append(checks, CommitCheck{Name: name, State: st, ID: int64(700 + j), Description: "x"})
	}
	se.sg.setChecks(se.shas[0], checks...)
	se.line()
	se.step()
	sts := se.stacks()
	if sts[0].EndReason != endBaseRed || !sts[0].Ended {
		t.Fatalf("#7's candidate: ended=%v %q", sts[0].Ended, sts[0].EndReason)
	}
	if b := se.babysitOf(7); b.JobID != 0 {
		t.Errorf("#7 got a round: %q", b.Wait)
	}
	se.line()
	if got := strings.Join(se.madeHeads(), " "); got != "7" {
		t.Errorf("started again: %q", got)
	}
	if w := se.babysitOf(7).Wait; !strings.Contains(w, "is failing") || !strings.Contains(w, "lint") {
		t.Errorf("#7 waits %q", w)
	}
}

// F1: callers that hold the base's queue lock (readyCatchUp, the shared
// timeout) reach nudgeLine; it mustn't step the line in their goroutine, as
// lineStep takes the same lock.
func TestNudgeLineWhileHoldingTheQueueLock(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	_, unlock := se.s.queueLockCtx(se.ctx, pr)
	done := make(chan struct{})
	go func() {
		se.s.nudgeLine(se.ctx, pr)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		unlock()
		<-done
		t.Fatal("nudgeLine waited on the queue lock its caller holds")
	}
	unlock()
	se.s.Wait()
}

// runsErrForge can't list a commit's runs.
type runsErrForge struct{ *runsAtForge }

func (runsErrForge) ActionRunsAt(context.Context, *Forge, string, string) ([]ActionRun, error) {
	return nil, errors.New("forge down")
}

// F6: green checks without a read of the commit's runs don't pass the
// candidate (a run may be unfinished); it is lost at the run limit.
func TestLineCandidateWithUnreadableRunsDoesNotPass(t *testing.T) {
	se := newStackEnv(t)
	se.s.Forges = runsErrForge{newRunsAtForge(se.sg)}
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	if len(se.made) == 0 {
		t.Fatal("no candidate")
	}
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	se.sg.trees = map[string]string{"3e7000000": treeA}
	se.line()
	if st := se.stacks()[0]; st.State != stackRunning || st.Ended {
		t.Fatalf("candidate %s ended %v", st.State, st.Ended)
	}
	se.setClock(se.clockNow().Add(stackRunMax + time.Minute))
	se.line()
	if st := se.stacks()[0]; !st.Ended || st.EndReason != endLost {
		t.Errorf("after the run limit: %s %q", st.State, st.EndReason)
	}
}

// WP-2218: a run Forgejo still calls running whose upstream job failed and
// whose rest is stuck "blocked" never ends: it fails the candidate even when
// every check is green (the failed job's runner died before posting one),
// unless a newer run of its workflow replaced it or the line just re-ran it.
// One with a job still waiting holds the candidate.
func TestLineCandidateFailsOnAStuckBlockedRun(t *testing.T) {
	for _, c := range []struct {
		name     string
		jobs     []string
		newer    bool
		rerun    bool
		want     string
		wantNote string
	}{
		{name: "failed and blocked", jobs: []string{"failure", "blocked"}, want: candFailed, wantNote: "validate failed in run #1"},
		{name: "failed and waiting", jobs: []string{"failure", "waiting"}, want: candRunning},
		{name: "just re-run", jobs: []string{"failure", "blocked"}, rerun: true, want: candRunning},
		{name: "replaced by a newer run", jobs: []string{"failure", "blocked"}, newer: true, want: candPassed},
	} {
		t.Run(c.name, func(t *testing.T) {
			se := newStackEnv(t)
			fg := newRunsAtForge(se.sg)
			se.s.Forges = fg
			se.draftGreen(head7s, 5)
			se.step()
			se.line()
			if len(se.made) == 0 {
				t.Fatal("no candidate")
			}
			se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
			se.sg.trees = map[string]string{"3e7000000": treeA}
			st := se.stacks()[0]
			if c.rerun {
				st.RerunAt = se.s.nowMS()
			}
			fg.mu.Lock()
			fg.runs = []ActionRun{{ID: 90, Index: 1, Status: "running", CommitSHA: st.CommitSHA, WorkflowID: "other.yml"}}
			if c.newer {
				fg.runs = append(fg.runs, ActionRun{ID: 91, Index: 2, Status: "success", CommitSHA: st.CommitSHA, WorkflowID: "other.yml"})
			}
			for i, s := range c.jobs {
				name := "gate"
				if i == 0 {
					name = "validate"
				}
				fg.jobs[90] = append(fg.jobs[90], ActionJob{ID: int64(900 + i), Name: name, Status: s})
			}
			fg.mu.Unlock()
			got := se.s.pollCand(se.ctx, se.f, st)
			if got.state != c.want || !strings.Contains(got.note, c.wantNote) {
				t.Errorf("poll %+v, want state %s with note %q", got, c.want, c.wantNote)
			}
		})
	}
}

// F7: a policy that can't be read leaves the candidate running, and lost at
// the run limit.
func TestLineCandidateWithUnreadablePolicyIsLostAtTheLimit(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	se.sg.trees = map[string]string{"3e7000000": treeA}
	defer se.breakTable("project_repos")()
	st := se.stacks()[0]
	if got := se.s.pollCand(se.ctx, se.f, st); got.state != candRunning {
		t.Fatalf("poll %+v", got)
	}
	se.setClock(se.clockNow().Add(stackRunMax + time.Minute))
	if got := se.s.pollCand(se.ctx, se.f, st); got.state != candLost || got.reason != endLost {
		t.Errorf("after the run limit: %+v", got)
	}
}

// F11: the line reads one tip of its base, the forge's, for the fixer and the
// red test as for the candidates; Waypoint's stored tip may be older.
func TestLineGatherReadsTheForgesTip(t *testing.T) {
	gather := func(se *stackEnv) *lineState {
		t.Helper()
		pr := se.pr(7)
		ls, err := se.s.lineGather(se.ctx, lineRef{forge: pr.ForgeID, repo: pr.Repo, base: "main"})
		if err != nil {
			t.Fatal(err)
		}
		return ls
	}
	t.Run("stored tip red, forge tip green", func(t *testing.T) {
		se := newStackEnv(t)
		se.redBase("ci / lint (push)")
		se.draftGreen(head7s, 5)
		se.sg.baseTip = "tip-2"
		if ls := gather(se); ls.snap.BaseRed || len(ls.failing) != 0 {
			t.Errorf("red on the old tip: %+v %v", ls.snap.BaseRed, ls.failing)
		}
	})
	t.Run("stored tip green, forge tip red", func(t *testing.T) {
		se := newStackEnv(t)
		se.sg.baseTip = "tip-2"
		se.redBase("ci / lint (push)")
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE branch_activity SET head_sha = 'tip-1'`); err != nil {
			t.Fatal(err)
		}
		se.draftGreen(head7s, 5)
		if ls := gather(se); !ls.snap.BaseRed || !ls.failing["ci / lint (push)"] && len(ls.failing) == 0 {
			t.Errorf("green on the old tip: %+v %v", ls.snap.BaseRed, ls.failing)
		}
	})
}

// The base moves between the read for the first pull request and the read
// for the one that fixes it, now the front: the failing jobs are the new
// tip's, the one the candidates are built on (audit 1507.1).
func TestLineGatherFailingIsOfTheTipItBuildsOn(t *testing.T) {
	se := newStackEnv(t)
	se.redBase("ci / lint (push)")
	se.draftGreen(head7s, 5)
	se.sg.setChecks(head8s,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 7, Description: "Successful in 4m"},
		CommitCheck{Name: "ci / e2e (pull_request)", State: CheckSuccess, ID: 8, Description: "Has been skipped"},
		CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess, ID: 9, Description: "Successful in 1m"})
	se.poll()
	se.s.Wait()
	pr := se.pr(7)
	ref := lineRef{forge: pr.ForgeID, repo: pr.Repo, base: "main"}
	ls, err := se.s.lineGather(se.ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls.order) == 0 || ls.order[0].Number != 8 || !ls.snap.FrontFixes || !ls.snap.BaseRed {
		t.Fatalf("#8 fixes the red base and goes first: %+v %+v", ls.order, ls.snap)
	}
	se.sg.sm.Lock()
	se.sg.tipReads, se.sg.tipThen = 0, "tip-2"
	se.sg.sm.Unlock()
	ls, err = se.s.lineGather(se.ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if ls.tip != "tip-2" || ls.snap.BaseRed || len(ls.failing) != 0 || ls.snap.FrontFixes {
		t.Errorf("tip %q with tip-1's failures: red %v, failing %v, front fixes %v", ls.tip, ls.snap.BaseRed, ls.failing, ls.snap.FrontFixes)
	}
}

// F15: a line whose babysits can't be read acts on nothing: a live candidate
// isn't ended, nothing merges and no pull request is dropped.
func TestLineStepActsOnNothingWithUnreadableBabysits(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	se.sg.trees = map[string]string{"3e7000000": treeA}
	states, waits := map[int]string{}, map[int]string{}
	for _, n := range []int{7, 8} {
		b := se.babysitOf(n)
		states[n], waits[n] = b.State, b.Wait
	}
	before := len(se.stacks())
	madeBefore := len(se.made)
	restore := se.breakTable("babysits")
	se.line()
	se.s.sweepLines(se.ctx)
	se.s.Wait()
	restore()
	sts := se.stacks()
	if len(sts) != before || len(se.made) != madeBefore {
		t.Errorf("candidates changed: %d -> %d rows, %d -> %d made", before, len(sts), madeBefore, len(se.made))
	}
	for _, st := range sts {
		if st.Ended {
			t.Errorf("candidate %d ended (%q)", st.ID, st.EndReason)
		}
	}
	if m := se.sg.merged(); len(m) != 0 {
		t.Errorf("merged %+v", m)
	}
	for _, n := range []int{7, 8} {
		if b := se.babysitOf(n); b == nil || b.State != states[n] || b.Wait != waits[n] {
			t.Errorf("#%d changed: %+v (was %q %q)", n, b, states[n], waits[n])
		}
	}
}

// F31: a commit's live candidate names its line, and a forge's webhook for
// that commit steps the line (it doesn't read the checks as a branch's).
func TestCandLineByCommit(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	st := se.stacks()[0]
	pr := se.pr(7)
	if ref, ok := se.s.candLineByCommit(se.ctx, pr.ForgeID, strings.ToUpper(pr.Repo), strings.ToUpper(st.CommitSHA)); !ok || ref.repo != pr.Repo || ref.base != "main" || ref.forge != pr.ForgeID {
		t.Errorf("a live candidate's commit: %+v %v", ref, ok)
	}
	if _, ok := se.s.candLineByCommit(se.ctx, pr.ForgeID+1, pr.Repo, st.CommitSHA); ok {
		t.Error("another forge's")
	}
	if _, ok := se.s.candLineByCommit(se.ctx, pr.ForgeID, "other/repo", st.CommitSHA); ok {
		t.Error("another repo's")
	}
	if _, ok := se.s.candLineByCommit(se.ctx, pr.ForgeID, pr.Repo, ""); ok {
		t.Error("no commit")
	}
	if _, ok := se.s.candLineByCommit(se.ctx, pr.ForgeID, pr.Repo, head7s); ok {
		t.Error("a pull request's head isn't a candidate")
	}
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	se.sg.trees = map[string]string{"3e7000000": treeA}
	se.s.onForgeCI(se.ctx, se.f, pr.Repo, st.CommitSHA)
	se.s.Wait()
	if got := se.stacks()[0]; got.State == stackRunning {
		t.Errorf("the line didn't step on its candidate's webhook: %+v", got)
	}
	se.s.candEnd(se.ctx, se.f, se.stacks()[0], stackFailed, endFailed, "x")
	if _, ok := se.s.candLineByCommit(se.ctx, pr.ForgeID, pr.Repo, st.CommitSHA); ok {
		t.Error("an ended candidate's commit")
	}
}

// F32: an open pull request marked ready on a candidate keeps its title and
// the time it was marked, and the candidate's run is its full run at this head.
func TestMarkReadyOnACandidateForAnOpenPR(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	st := se.stacks()[0]
	read := func() (readyAt int64, sha, checks string) {
		t.Helper()
		var at sql.NullInt64
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT ready_at, ready_sha, ready_checks FROM pull_requests WHERE number = 7`).Scan(&at, &sha, &checks); err != nil {
			t.Fatal(err)
		}
		return at.Int64, sha, checks
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'open', ready_at = NULL, ready_sha = '', ready_checks = '["x"]' WHERE number = 7`); err != nil {
		t.Fatal(err)
	}
	pr := se.pr(7)
	if err := se.s.markReadyOn(se.ctx, pr, st); err != nil {
		t.Fatal(err)
	}
	at, sha, checks := read()
	if at == 0 || !sameSHA(sha, head7s) || checks != "[]" {
		t.Fatalf("after marking: ready_at %d ready_sha %q ready_checks %q", at, sha, checks)
	}
	if got := se.pr(7).Title; got != pr.Title {
		t.Errorf("title changed: %q -> %q", pr.Title, got)
	}
	var cand int64
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT ready_cand FROM pull_requests WHERE number = 7`).Scan(&cand); err != nil || cand != st.ID {
		t.Errorf("ready_cand %d (%v), want the candidate %d", cand, err, st.ID)
	}
	se.setClock(se.clockNow().Add(time.Hour))
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET ready_sha = 'old' WHERE number = 7`); err != nil {
		t.Fatal(err)
	}
	if err := se.s.markReadyOn(se.ctx, se.pr(7), st); err != nil {
		t.Fatal(err)
	}
	if at2, sha2, _ := read(); at2 != at || !sameSHA(sha2, head7s) {
		t.Errorf("again: ready_at %d (was %d) ready_sha %q", at2, at, sha2)
	}
}

// F33: a head that failed on a candidate with heads ahead of it says so, and
// names them; the first place has none to name.
func TestCandEjectTextNamesTheHeadsAhead(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	sts := se.stacks()
	if len(sts) != 2 {
		t.Fatalf("candidates: %d", len(sts))
	}
	se.s.candEnd(se.ctx, se.f, sts[0], stackFailed, endFailed, "lint failed")
	se.s.candEnd(se.ctx, se.f, sts[1], stackFailed, endFailed, "lint failed")
	if got := se.s.candEjectText(se.ctx, se.pr(8)); !strings.Contains(got, "and the heads ahead of it (#7)") || !strings.Contains(got, "main at "+short(sts[1].BaseSHA)) {
		t.Errorf("#8: %q", got)
	}
	if got := se.s.candEjectText(se.ctx, se.pr(7)); got == "" || strings.Contains(got, "heads ahead") {
		t.Errorf("#7: %q", got)
	}
	// The base branch's name is one quoted word of the command (WP-2640).
	hostile := se.pr(7)
	hostile.BaseRef = "x;id"
	if got := se.s.candEjectText(se.ctx, hostile); !strings.Contains(got, "git fetch origin 'x;id' && git merge FETCH_HEAD") {
		t.Errorf("eject text doesn't quote the base: %q", got)
	}
}

// What fails on the base can't be read: that is an error to the line's
// order and fixer, not a base with nothing failing, so lineGather decides
// nothing on it and a candidate's failure of the base's own job isn't taken
// for the pull request's (c6385 of #569).
func TestLineUnreadableBaseChecksIsAnError(t *testing.T) {
	se := newStackEnv(t)
	se.redBase("ci / lint (push)")
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	if _, failing, err := se.s.lineOrder(se.ctx, []*PullRequest{pr}, "tip-1"); err != nil || len(failing) != 1 {
		t.Fatalf("read: %v, %v", failing, err)
	}
	defer se.breakTable("ci_checks")()
	if failing, err := se.s.baseFailingAt(se.ctx, pr, "tip-1"); err == nil {
		t.Errorf("an unreadable base read as failing %v", failing)
	}
	if _, failing, err := se.s.baseFailing(se.ctx, pr); err == nil {
		t.Errorf("an unreadable base at its stored tip read as failing %v", failing)
	}
	if _, _, err := se.s.lineOrder(se.ctx, []*PullRequest{pr}, "tip-1"); err == nil {
		t.Error("the line was ordered without what fails on its base")
	}
}

// The forge doesn't take the request to run a failed candidate's jobs again:
// the candidate isn't marked run again, so its first failure isn't read as a
// second and the front stays; the next step asks again (c6393 of #569).
func TestLineRejectedRerunIsNotARerun(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	se.stackRun(0, CheckFailed, treeA, "7 "+head7s)
	se.sg.sm.Lock()
	se.sg.retryErr = errors.New("502 from the forge")
	se.sg.sm.Unlock()
	se.line()
	se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
	se.line()
	if sts := se.stacks(); sts[0].RerunAt != 0 || sts[0].Ended {
		t.Fatalf("a rejected re-run counted: reran %d, ended %v %q", sts[0].RerunAt, sts[0].Ended, sts[0].EndReason)
	}
	se.sg.sm.Lock()
	se.sg.retryErr = nil
	se.sg.sm.Unlock()
	se.setClock(se.clockNow().Add(lineRerunRetry))
	se.line()
	if sts := se.stacks(); sts[0].RerunAt == 0 || sts[0].Ended {
		t.Fatalf("not run again once the forge took it: %+v", sts[0])
	}
	se2 := newStackEnv(t)
	se2.draftGreen(head7s, 5)
	se2.step()
	se2.line()
	se2.stackRun(0, CheckFailed, treeA, "7 "+head7s)
	se2.sg.sm.Lock()
	se2.sg.retryErr = errors.New("502 from the forge")
	se2.sg.sm.Unlock()
	se2.setClock(se2.clockNow().Add(stackRunMax + time.Minute))
	se2.line()
	if sts := se2.stacks(); sts[0].RerunAt == 0 {
		t.Fatalf("a forge that refuses for good holds the front forever: %+v", sts[0])
	}
	se2.setClock(se2.clockNow().Add(lineRerunSettle + time.Minute))
	se2.line()
	if sts := se2.stacks(); !sts[0].Ended || sts[0].EndReason != endFailed {
		t.Errorf("the failure didn't count after the run limit: %s ended %v %q", sts[0].State, sts[0].Ended, sts[0].EndReason)
	}
	if p := se2.pr(7); p.QueuedAt != nil {
		t.Errorf("#7 still in the line after its candidate failed for good")
	}
}

// checksErrForge can't read a commit's checks.
type checksErrForge struct{ *shipForge }

func (checksErrForge) CommitChecks(context.Context, *Forge, string, string) ([]CommitCheck, error) {
	return nil, errors.New("forge down")
}

// quietEnv: a candidate whose run has passed all but one check, the last
// pending; stamp(d) gives each check a status posted d before the clock.
func quietEnv(t *testing.T) (*stackEnv, *queueStack, func(d time.Duration)) {
	t.Helper()
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	st := se.stacks()[0]
	stamp := func(d time.Duration) {
		at := se.clockNow().Add(-d).UTC().Format(time.RFC3339)
		var checks []CommitCheck
		for j, name := range []string{"ci / lint (push)", "ci / e2e (push)", "ci / backend (push)"} {
			c := CommitCheck{Name: name, State: CheckSuccess, ID: int64(700 + j), Created: at}
			if j == 2 {
				c.State = CheckPending
			}
			checks = append(checks, c)
		}
		se.sg.setChecks(se.shas[0], checks...)
	}
	return se, st, stamp
}

// WP-1990: a candidate older than the run limit whose checks changed within
// it is still running (2026-11-26: only a runner-starved aggregate was left),
// and is lost once nothing has changed for the limit.
func TestLineCandidateWaitingForARunnerIsNotLost(t *testing.T) {
	se, st, stamp := quietEnv(t)
	se.setClock(se.clockNow().Add(stackRunMax + time.Minute))
	stamp(10 * time.Minute)
	if got := se.s.pollCand(se.ctx, se.f, st); got.state != candRunning {
		t.Fatalf("recent status: %+v", got)
	}
	stamp(stackRunMax + time.Minute)
	if got := se.s.pollCand(se.ctx, se.f, st); got.state != candLost || got.reason != endLost {
		t.Errorf("quiet for the limit: %+v", got)
	}
}

// A candidate past the ceiling is lost whatever its statuses say.
func TestLineCandidateIsLostAtTheCeiling(t *testing.T) {
	se, st, stamp := quietEnv(t)
	se.setClock(se.clockNow().Add(stackRunCeiling + time.Minute))
	stamp(time.Minute)
	if got := se.s.pollCand(se.ctx, se.f, st); got.state != candLost || got.reason != endLost {
		t.Errorf("past the ceiling: %+v", got)
	}
}

// A candidate that passed late in its run still has time to merge: it is
// dropped only at the merge ceiling.
func TestLinePassedCandidateIsLostAtTheMergeCeiling(t *testing.T) {
	for _, state := range []string{stackPassed, stackReady} {
		t.Run(state, func(t *testing.T) {
			se, st, _ := quietEnv(t)
			if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE queue_stacks SET state = ? WHERE id = ?`, state, st.ID); err != nil {
				t.Fatal(err)
			}
			made := st.CreatedAt
			for _, at := range []struct {
				age  time.Duration
				want string
			}{{stackRunCeiling + time.Minute, candPassed}, {stackMergeCeiling, candLost}} {
				se.setClock(made.Add(at.age))
				ls, err := se.s.lineGather(se.ctx, lineOf(se.pr(7)))
				if err != nil {
					t.Fatal(err)
				}
				if len(ls.snap.Cands) != 1 || ls.snap.Cands[0].State != at.want {
					t.Errorf("at %s: %+v, want %s", at.age, ls.snap.Cands, at.want)
				}
			}
		})
	}
}

// Checks that can't be read don't end a candidate at the run limit (it may be
// moving), only at the ceiling.
func TestLineCandidateWithUnreadableChecksIsLostAtTheCeiling(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	st := se.stacks()[0]
	se.s.Forges = checksErrForge{se.sg}
	se.setClock(se.clockNow().Add(stackRunMax + time.Minute))
	if got := se.s.pollCand(se.ctx, se.f, st); got.state != candRunning {
		t.Fatalf("past the run limit: %+v", got)
	}
	se.setClock(se.clockNow().Add(stackRunCeiling))
	if got := se.s.pollCand(se.ctx, se.f, st); got.state != candLost || got.reason != endLost {
		t.Errorf("past the ceiling: %+v", got)
	}
}

// The front left the line after the step read it: its branch isn't brought
// up to date and its draft isn't marked ready (as for a merge). Staying, it
// is updated, so a lineHolds that always said no would fail (WP-1700).
func TestLineUpdateActSkipsAFrontThatLeft(t *testing.T) {
	for _, leaves := range []bool{true, false} {
		t.Run(fmt.Sprintf("leaves=%v", leaves), func(t *testing.T) {
			se := newStackEnv(t)
			if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
				t.Fatal(err)
			}
			se.sg.behind = map[string]bool{head7s: true}
			se.draftGreen(head7s, 5)
			pr := se.pr(7)
			if pr.QueuedAt == nil {
				se.s.joinLine(se.ctx, pr)
				pr = se.pr(7)
			}
			ls, err := se.s.lineGather(se.ctx, lineOf(pr))
			if err != nil {
				t.Fatal(err)
			}
			acts := planLine(ls.snap)
			if len(acts) != 1 || acts[0].Kind != lineUpdate {
				t.Fatalf("plan: %+v", acts)
			}
			before := len(se.sg.updatedPRs())
			se.sg.baseTip = "tip-9"
			se.sg.behind = map[string]bool{head7s: true}
			stateBefore := se.pr(7).State
			if leaves {
				se.s.leaveQueue(se.ctx, pr)
			}
			se.s.lineAct(se.ctx, ls, acts[0])
			se.s.Wait()
			u := se.sg.updatedPRs()
			if leaves {
				if len(u) != before {
					t.Errorf("updated after it left the line: %v", u)
				}
				if p := se.pr(7); p.State != stateBefore {
					t.Errorf("state %s after it left the line, was %s", p.State, stateBefore)
				}
			} else if len(u) != before+1 {
				t.Errorf("not updated though it holds its place: %v (before %d)", u, before)
			}
		})
	}
}

// baseFailing with no stored tip of the base reads nothing failing; a tip
// that can't be read is an error.
func TestBaseFailingWithoutATipAndUnreadable(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	if _, err := se.s.db.W.ExecContext(se.ctx, `DELETE FROM branch_activity`); err != nil {
		t.Fatal(err)
	}
	if tip, failing, err := se.s.baseFailing(se.ctx, pr); err != nil || tip != "" || len(failing) != 0 {
		t.Errorf("no stored tip: %q %v %v", tip, failing, err)
	}
	defer se.breakTable("branch_activity")()
	if tip, failing, err := se.s.baseFailing(se.ctx, pr); err == nil {
		t.Errorf("an unreadable tip read as %q failing %v", tip, failing)
	}
}

// queueAhead orders as the line does: the pull request that fixes a red base
// isn't behind the one armed before it (c6396 of #569).
func TestQueueAheadPutsTheFixerFirst(t *testing.T) {
	se := newStackEnv(t)
	se.redBase("ci / lint (push)")
	se.draftGreen(head7s, 5)
	se.sg.setChecks(head8s,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 7, Description: "Successful in 4m"},
		CommitCheck{Name: "ci / e2e (pull_request)", State: CheckSuccess, ID: 8, Description: "Has been skipped"},
		CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess, ID: 9, Description: "Successful in 1m"})
	se.poll()
	se.s.Wait()
	if a, err := se.s.queueAhead(se.ctx, se.pr(8)); err != nil || len(a) != 0 {
		t.Errorf("ahead of #8, which fixes main: %v, %v", a, err)
	}
	if a, err := se.s.queueAhead(se.ctx, se.pr(7)); err != nil || len(a) != 1 || a[0].Number != 8 {
		t.Errorf("ahead of #7: %v, %v", a, err)
	}
	restore := se.breakTable("ci_checks")
	defer restore()
	if _, err := se.s.queueAhead(se.ctx, se.pr(7)); err == nil {
		t.Error("the order was given without what fails on the base")
	}
}

// The front left the line after the step read it (its babysit asked a person
// about a round's held change): the step doesn't mark it ready on its passed
// candidate or merge it (c6384 of #569). Staying, the same step acts on it
// (WP-1700).
func TestLineMergeActSkipsAFrontThatLeft(t *testing.T) {
	for _, leaves := range []bool{true, false} {
		t.Run(fmt.Sprintf("leaves=%v", leaves), func(t *testing.T) {
			se := newStackEnv(t)
			se.draftGreen(head7s, 5)
			se.step()
			se.line()
			se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
			se.sg.trees = map[string]string{"3e7000000": treeA}
			pr := se.pr(7)
			ls, err := se.s.lineGather(se.ctx, lineOf(pr))
			if err != nil {
				t.Fatal(err)
			}
			acts := planLine(ls.snap)
			if len(acts) != 1 || acts[0].Kind != lineMerge {
				t.Fatalf("plan: %+v", acts)
			}
			if leaves {
				se.s.leaveQueue(se.ctx, pr)
			}
			se.s.lineAct(se.ctx, ls, acts[0])
			se.s.Wait()
			if !leaves {
				if p := se.pr(7); p.State == "draft" {
					t.Errorf("not marked ready though it holds its place: %s", p.State)
				}
				if sts := se.stacks(); sts[0].State != stackReady {
					t.Errorf("its candidate was not recorded ready: %s", sts[0].State)
				}
				return
			}
			if m := se.sg.merged(); len(m) != 0 {
				t.Errorf("merged after it left the line: %+v", m)
			}
			if p := se.pr(7); p.State != "draft" {
				t.Errorf("marked ready after it left the line: %s", p.State)
			}
			if sts := se.stacks(); sts[0].State == stackReady {
				t.Errorf("its candidate was recorded ready")
			}
		})
	}
}

// A candidate for #7 and #8 ends base_red after #7 merged: it is recorded as
// the test of #8 on the tip that holds #7, which is what keeps #8 from being
// started again while that tip is red (c6389 of #569).
func TestLineBaseRedIsRecordedOnTheTipItEndedOn(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	pr := se.pr(7)
	ref := lineOf(pr)
	ls, err := se.s.lineGather(se.ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	var both *queueStack
	for _, st := range ls.rows {
		if len(st.Heads) == 2 {
			both = st
		}
	}
	if both == nil {
		t.Fatalf("no candidate for #7 and #8: %q", se.madeHeads())
	}
	se.sg.baseTip = "3e7000000"
	se.sg.parents["3e7000000"] = []string{both.BaseSHA, head7s}
	if ls, err = se.s.lineGather(se.ctx, ref); err != nil {
		t.Fatal(err)
	}
	both = ls.rows[both.ID]
	if both == nil || both.Merged != 1 || ls.tip != "3e7000000" {
		t.Fatalf("gather: candidate %+v, tip %q; want Merged 1 on the new tip", both, ls.tip)
	}
	se.s.lineAct(se.ctx, ls, lineAction{Kind: lineEnd, Cand: both.ID, End: endBaseRed, Why: "it failed only what fails on the base's tip"})
	rest := both.Heads[1:]
	if tried, err := se.s.lineTried(se.ctx, ref, "3e7000000", true); err != nil || !tried[candKey(rest)] {
		t.Errorf("#8 alone isn't remembered on the tip that holds #7: %v, %v", tried, err)
	}
	if tried, err := se.s.lineTried(se.ctx, ref, "tip-9", true); err != nil || tried[candKey(rest)] {
		t.Errorf("remembered on another tip too (%v)", err)
	}
}

// A tried head set that can't be read stops the gather: left out, its heads
// would be started again on every step (c6474).
func TestLineGatherStopsOnAnUnreadableTriedSet(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, commit_sha, state, created_at, ended_at)
		VALUES (?, ?, ?, ?, 'x', 'not json', 'wp-queue/main/bad', 'bad0001', ?, 1, ?)`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, stackFailed, se.s.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.lineTried(se.ctx, lineOf(pr), "", false); err == nil {
		t.Error("lineTried read an unreadable head set as none")
	}
	if _, err := se.s.lineGather(se.ctx, lineOf(pr)); err == nil {
		t.Error("the gather went on without the head sets tried")
	}
}

// Unread, the line's pause and a live candidate fail closed: no candidates
// are built, and a branch isn't updated under a candidate (WP-1700).
func TestLineFallbackAndInCandidateFailClosedWhenUnread(t *testing.T) {
	se := newStackEnv(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
		t.Fatal(err)
	}
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	ref := lineOf(pr)
	if se.s.lineFallback(se.ctx, ref) || se.s.inCandidate(se.ctx, pr.ID) {
		t.Fatal("no candidate rows, yet the line is paused or a candidate holds #7")
	}
	restore := se.breakTable("queue_stacks")
	if !se.s.lineFallback(se.ctx, ref) {
		t.Error("an unread pause isn't taken as paused")
	}
	if !se.s.inCandidate(se.ctx, pr.ID) {
		t.Error("an unread candidate list isn't taken as holding #7")
	}
	restore()
	if se.s.lineFallback(se.ctx, ref) || se.s.inCandidate(se.ctx, pr.ID) {
		t.Error("the fail-closed answer stuck once the table was read again")
	}
}

// A live candidate row that can't be read is ended, so nothing is left live
// for the planner to start the same heads against again every step (WP-1700).
func TestLineGatherSkipsAnUnreadableLiveCandidate(t *testing.T) {
	se := newStackEnv(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
		t.Fatal(err)
	}
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, created_at)
		VALUES (?, ?, ?, ?, 'x', '[]', 'wp-queue/main/bad', 1)`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID); err != nil {
		t.Fatal(err)
	}
	live := func() int {
		var n int
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM queue_stacks WHERE ended_at IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := 0; i < 2; i++ {
		ls, err := se.s.lineGather(se.ctx, lineOf(pr))
		if err != nil {
			t.Fatal(err)
		}
		if len(ls.snap.Cands) != 0 || len(ls.rows) != 0 {
			t.Errorf("gather %d: the unreadable row is in the snapshot: %+v", i, ls.snap.Cands)
		}
		if n := live(); n != 0 {
			t.Fatalf("gather %d: %d rows still live", i, n)
		}
	}
	var state, reason string
	var ended sql.NullInt64
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT state, end_reason, ended_at FROM queue_stacks`).Scan(&state, &reason, &ended); err != nil {
		t.Fatal(err)
	}
	if state != stackCancelled || reason != endUnreadable || !ended.Valid {
		t.Errorf("the bad row: state %q reason %q ended %v", state, reason, ended)
	}
}

// A round with failed checks whose base can't be read is classified without
// the base's failures, and the read is logged (WP-1700).
func TestLedgerWithAnUnreadBaseIsClassifiedWithoutIt(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.redBase("ci / backend (push)")
	pr := se.pr(7)
	todo := &PRTodo{Checks: []CheckLog{{Name: "ci / backend (pull_request)", State: CheckFailed, Log: "FAIL TestX"}}}
	classify := func() *BabysitRound {
		round := &BabysitRound{N: 1, At: se.clockNow()}
		se.s.classifyLiveRound(se.ctx, &Babysit{}, pr, todo, round)
		return round
	}
	round := classify()
	if len(round.Ledger) != 1 || round.Ledger[0].Class != RoundBase {
		t.Fatalf("control: a check the base fails too: %+v", round.Ledger)
	}
	logs := &lockedBuf{}
	se.s.log = slog.New(slog.NewTextHandler(logs, nil))
	restore := se.breakTable("branch_activity")
	round = classify()
	restore()
	if len(round.Ledger) != 1 || round.Ledger[0].Class == RoundBase || round.Class == "" {
		t.Errorf("an unread base was taken as red: %+v class %q", round.Ledger, round.Class)
	}
	if !strings.Contains(logs.String(), "read what fails on the base for a round's ledger") {
		t.Errorf("no warning:\n%s", logs.String())
	}
}

// An unreadable live row is ended like any other candidate: its running run
// is cancelled and its branch deleted (audit 1535).
func TestLineGatherEndsAnUnreadableLiveCandidateLikeAnyOther(t *testing.T) {
	se := newStackEnv(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
		t.Fatal(err)
	}
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, commit_sha, state, created_at)
		VALUES (?, ?, ?, ?, 'x', '[]', 'wp-queue/main/bad', 'bad0001', ?, 1)`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, stackRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.lineGather(se.ctx, lineOf(pr)); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT end_reason FROM queue_stacks`).Scan(&reason); err != nil || reason != endUnreadable {
		t.Fatalf("end_reason %q, %v", reason, err)
	}
	se.sg.sm.Lock()
	defer se.sg.sm.Unlock()
	if len(se.sg.cancelled) != 1 || se.sg.cancelled[0] != "bad0001" {
		t.Errorf("runs cancelled: %v", se.sg.cancelled)
	}
	if len(se.sg.deleted) != 1 || se.sg.deleted[0] != "wp-queue/main/bad" {
		t.Errorf("branches deleted: %v", se.sg.deleted)
	}
}

// A ready candidate whose row can't be read still gives back the readiness
// a pull request got from it (audit 1535): the one recorded as marked ready
// on it, not its pr_id. A candidate for [7,8] has 8 as its pr_id while the
// line marks 7 ready on it; 8, ready on its own full run, keeps that (c6438).
func TestLineGatherDiscardsTheReadyMarkOfAnUnreadableCandidate(t *testing.T) {
	se := newStackEnv(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
		t.Fatal(err)
	}
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 6)
	pr7, pr8 := se.pr(7), se.pr(8)
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, commit_sha, state, created_at)
		VALUES (?, ?, ?, ?, 'x', '[]', 'wp-queue/main/bad', 'bad0001', ?, 1)`, pr8.ForgeID, pr8.Repo, pr8.BaseRef, pr8.ID, stackReady)
	if err != nil {
		t.Fatal(err)
	}
	cand, _ := res.LastInsertId()
	for _, r := range []struct {
		id   int64
		head string
		cand int64
	}{{pr7.ID, head7s, cand}, {pr8.ID, head8s, 0}} {
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'open', wip_auto = 1, ready_at = 1, ready_sha = ?, ready_cand = ? WHERE id = ?`, r.head, r.cand, r.id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := se.s.lineGather(se.ctx, lineOf(pr7)); err != nil {
		t.Fatal(err)
	}
	if got := se.pr(7).State; got != "draft" {
		t.Errorf("the pull request marked ready on the unreadable candidate is %q, want draft", got)
	}
	if got := se.pr(8).State; got != "open" {
		t.Errorf("the candidate's pr_id, ready on its own run, is %q, want open", got)
	}
}

// A live row one of whose columns can't be scanned is ended too: scanStack
// hands back what it read so lineCands knows the row (audit 1535).
func TestLineGatherEndsAnUnscannableLiveCandidate(t *testing.T) {
	se := newStackEnv(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET line_candidates = 0`); err != nil {
		t.Fatal(err)
	}
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, commit_sha, state, created_at)
		VALUES (?, ?, ?, ?, 'x', '[{"pr_id":1,"number":7,"sha":"abc"}]', 'wp-queue/main/bad', 'bad0001', ?, 1)`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, stackRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE queue_stacks SET reran = 'x'`); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.lineGather(se.ctx, lineOf(pr)); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT end_reason FROM queue_stacks`).Scan(&reason); err != nil || reason != endUnreadable {
		t.Fatalf("end_reason %q, %v", reason, err)
	}
}

// fixesBase can't say a head doesn't fix the base from state it didn't read:
// that is an error, so the line decides nothing. A forge that can't answer
// for one head isn't (audit 1535).
func TestFixesBaseErrorsOnUnreadChecks(t *testing.T) {
	se := newStackEnv(t)
	se.redBase("ci / lint (push)")
	se.sg.setChecks(head8s,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 7, Description: "Successful in 4m"},
		CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess, ID: 9, Description: "Successful in 1m"})
	se.poll()
	se.s.Wait()
	pr := se.pr(8)
	failing := map[string]bool{checkJob("ci / lint (push)"): true}
	se.s.baseRed.Clear()
	logs := &lockedBuf{}
	se.s.log = slog.New(slog.NewTextHandler(logs, nil))
	se.sg.sm.Lock()
	se.sg.containsErr = errors.New("502 from the forge")
	se.sg.sm.Unlock()
	if ok, err := se.s.fixesBase(se.ctx, pr, "tip-1", failing); ok || err != nil {
		t.Errorf("a forge that can't answer: %v, %v; want false, nil", ok, err)
	}
	if !strings.Contains(logs.String(), "ask whether a head holds the base's tip") {
		t.Errorf("no warning:\n%s", logs.String())
	}
	se.sg.sm.Lock()
	se.sg.containsErr = nil
	se.sg.sm.Unlock()
	if ok, err := se.s.fixesBase(se.ctx, pr, "tip-1", failing); !ok || err != nil {
		t.Fatalf("control: %v, %v", ok, err)
	}
	se.s.baseRed.Clear()
	restore := se.breakTable("ci_checks")
	defer restore()
	if ok, err := se.s.fixesBase(se.ctx, pr, "tip-1", failing); ok || err == nil {
		t.Errorf("unread checks: %v, %v; want an error", ok, err)
	}
	if _, _, err := se.s.lineFixer(se.ctx, []*PullRequest{pr}, "tip-1"); err == nil {
		t.Error("lineFixer chose without reading")
	}
}

// lineHolds says no when its read fails (audit 1535).
func TestLineHoldsIsNoWhenUnread(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	ref := lineOf(pr)
	if !se.s.lineHolds(se.ctx, ref, pr.ID) {
		t.Fatal("control: #7 is armed in the line")
	}
	defer se.breakTable("pull_requests")()
	if se.s.lineHolds(se.ctx, ref, pr.ID) {
		t.Error("an unread pull request holds its place")
	}
}

// candRerun, with the forge failing in the ways it can (audit 1535).
func TestLineRerunWhenTheForgeFails(t *testing.T) {
	failed := func(t *testing.T, set func(g *shipForge)) (*stackEnv, []string) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.step()
		se.line()
		se.stackRun(0, CheckFailed, treeA, "7 "+head7s)
		se.sg.sm.Lock()
		set(se.sg)
		se.sg.sm.Unlock()
		se.line()
		se.sg.sm.Lock()
		defer se.sg.sm.Unlock()
		return se, append([]string(nil), se.sg.retries...)
	}
	t.Run("can't tell whether it can", func(t *testing.T) {
		se, retries := failed(t, func(g *shipForge) { g.canRetryErr = errors.New("502 from the forge") })
		if len(retries) != 0 {
			t.Errorf("RetryChecks was asked when CanRetryChecks failed: %v", retries)
		}
		if sts := se.stacks(); sts[0].RerunAt != 0 || sts[0].Ended {
			t.Errorf("a re-run that was never asked counted: reran %d ended %v", sts[0].RerunAt, sts[0].Ended)
		}
	})
	t.Run("some re-run before the failure", func(t *testing.T) {
		se, retries := failed(t, func(g *shipForge) { g.retryErr, g.retryPartial = errors.New("502 from the forge"), 2 })
		if len(retries) == 0 {
			t.Error("the re-run wasn't asked")
		}
		if sts := se.stacks(); sts[0].RerunAt == 0 || sts[0].Ended {
			t.Errorf("a re-run that part ran again was taken back: %+v", sts[0])
		}
	})
}

// A forge that refuses a re-run is asked again lineRerunRetry later, not on
// every step of the line (audit 1537).
func TestLineRefusedRerunIsAskedAgainSpaced(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	se.stackRun(0, CheckFailed, treeA, "7 "+head7s)
	se.sg.sm.Lock()
	se.sg.retryErr = errors.New("502 from the forge")
	se.sg.sm.Unlock()
	asks := func() int {
		se.sg.sm.Lock()
		defer se.sg.sm.Unlock()
		return len(se.sg.retries)
	}
	se.line()
	se.line()
	se.setClock(se.clockNow().Add(lineRerunRetry - time.Second))
	se.line()
	if n := asks(); n != 1 {
		t.Fatalf("the forge was asked %d times within lineRerunRetry, want 1", n)
	}
	if sts := se.stacks(); sts[0].RerunAt != 0 || sts[0].Ended {
		t.Errorf("a refused re-run counted: reran %d ended %v", sts[0].RerunAt, sts[0].Ended)
	}
	se.setClock(se.clockNow().Add(2 * time.Second))
	se.line()
	if n := asks(); n != 2 {
		t.Errorf("the forge was asked %d times after lineRerunRetry, want 2", n)
	}
}

// A re-run is counted only by a write after the forge's answer: a refusal
// writes nothing, so a failing write can't leave the first failure counted
// as the second; a re-run the forge took whose count can't be written isn't
// counted, and is asked again (c6439).
func TestLineRerunCountedOnlyOnceWritten(t *testing.T) {
	setup := func(t *testing.T, trigger string, refuse bool) *stackEnv {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.step()
		se.line()
		se.stackRun(0, CheckFailed, treeA, "7 "+head7s)
		if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER no_reran BEFORE UPDATE OF reran ON queue_stacks WHEN `+trigger+` BEGIN SELECT RAISE(FAIL, 'disk I/O error'); END`); err != nil {
			t.Fatal(err)
		}
		if refuse {
			se.sg.sm.Lock()
			se.sg.retryErr = errors.New("502 from the forge")
			se.sg.sm.Unlock()
		}
		return se
	}
	asks := func(se *stackEnv) int {
		se.sg.sm.Lock()
		defer se.sg.sm.Unlock()
		return len(se.sg.retries)
	}
	t.Run("refused, and taking a mark back would fail", func(t *testing.T) {
		se := setup(t, "NEW.reran = 0", true)
		se.line()
		se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
		se.line()
		if sts := se.stacks(); sts[0].RerunAt != 0 || sts[0].Ended {
			t.Errorf("a refused re-run counted: reran %d ended %v %q", sts[0].RerunAt, sts[0].Ended, sts[0].EndReason)
		}
	})
	t.Run("taken, and its count can't be written", func(t *testing.T) {
		se := setup(t, "NEW.reran != 0", false)
		se.line()
		if n := asks(se); n != 1 {
			t.Fatalf("the forge was asked %d times, want 1", n)
		}
		if sts := se.stacks(); sts[0].RerunAt != 0 || sts[0].Ended {
			t.Errorf("an unwritten re-run: reran %d ended %v %q", sts[0].RerunAt, sts[0].Ended, sts[0].EndReason)
		}
		se.line()
		if n := asks(se); n != 2 {
			t.Errorf("the forge was asked %d times after the count couldn't be written, want 2", n)
		}
	})
}

// A conflict eject records who conflicted before the candidate ends; when
// that write fails the candidate stays live for the next step (audit 1535).
func TestLineEjectConflictWriteFailureLeavesTheCandidateLive(t *testing.T) {
	se := newStackEnv(t)
	se.queueAll()
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.draftGreen(head9s, 9)
	se.step()
	i := se.candEndingAt(8)
	se.stackConflictOn(i, "8 "+head8s, se.stacks()[i].BaseSHA, "7 "+head7s)
	if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER no_conflict_write BEFORE UPDATE OF conflict_pr ON queue_stacks
		BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	se.step()
	if st := se.stacks()[i]; st.Ended {
		t.Fatalf("the candidate ended without its conflict recorded: %q", st.EndReason)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `DROP TRIGGER no_conflict_write`); err != nil {
		t.Fatal(err)
	}
	se.step()
	se.conflictEnded(i, 8, false)
}

func TestLineBatchDepthFromTheLastEndedBatch(t *testing.T) {
	type end struct {
		state string
		k     int
	}
	cases := []struct {
		name string
		rows []end
		want int
	}{
		{"none", nil, 2},
		{"merged 2", []end{{stackMerged, 2}}, 4},
		{"merged 4", []end{{stackMerged, 4}}, 8},
		{"merged 8", []end{{stackMerged, 8}}, 8},
		{"conflict of 5", []end{{stackConflict, 5}}, 5},
		{"conflict of 2", []end{{stackConflict, 2}}, 2},
		{"failed", []end{{stackFailed, 6}}, 3},
		{"the newest decides", []end{{stackMerged, 4}, {stackFailed, 4}}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			se := newStackEnv(t)
			se.draftGreen(head7s, 5)
			pr := se.pr(7)
			for i, r := range c.rows {
				hs := make([]stackHead, r.k)
				for j := range hs {
					hs[j] = stackHead{PRID: int64(j + 1), Number: j + 1, SHA: fmt.Sprintf("%040d", j+1)}
				}
				hj, _ := json.Marshal(hs)
				if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, commit_sha, state, created_at, ended_at)
					VALUES (?, ?, ?, ?, 'x', ?, ?, ?, ?, 1, ?)`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, string(hj), fmt.Sprintf("wp-queue/main/d%d", i), fmt.Sprintf("d%06d", i), r.state, 100+i); err != nil {
					t.Fatal(err)
				}
			}
			if got := se.s.lineBatchDepth(se.ctx, lineOf(pr)); got != c.want {
				t.Errorf("lineBatchDepth = %d, want %d", got, c.want)
			}
		})
	}
}

// A candidate of two heads passes before the front's own: the front merges on
// it, which leaves it ready with a head to go. That head, still a draft, is
// marked ready on it too and merges with no run between (WP-1994).
func TestLineMarksEachDraftOfACandidateReadyAsItsTurnComes(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if got := se.madeHeads(); len(got) != 2 || got[1] != "7,8" {
		t.Fatalf("candidates made: %v", got)
	}
	se.stackRun(1, CheckSuccess, treeB, "7 "+head7s, "8 "+head8s)
	se.sg.trees = map[string]string{"3e7000000": treeA, "3e8000000": treeB}
	se.line()
	if pr := se.pr(7); pr.State != "open" || pr.ReadyAt == nil {
		t.Fatalf("#7 not marked ready on the candidate: %+v (%q)", pr, se.babysitOf(7).Wait)
	}
	if pr := se.pr(8); pr.ReadyAt != nil {
		t.Fatalf("#8 marked ready before its turn: %+v", pr)
	}
	se.editSkipped(head7s, 30)
	se.step()
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != head7s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(7).Wait)
	}
	se.line()
	if pr := se.pr(8); pr.State != "open" || pr.ReadyAt == nil {
		t.Fatalf("#8 not marked ready on the candidate after #7 merged: %+v (%q)", pr, se.babysitOf(8).Wait)
	}
	se.editSkipped(head8s, 40)
	se.step()
	if m := se.sg.merged(); len(m) != 2 || m[1].HeadSHA != head8s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(8).Wait)
	}
	if len(se.made) != 2 {
		t.Errorf("candidates made: %v", se.madeHeads())
	}
}

// failStackStatusOnce fails the first post of the stack status.
type failStackStatusOnce struct {
	*shipForge
	failed bool
}

func (f *failStackStatusOnce) SetCommitStatus(ctx context.Context, fg *Forge, repo, sha string, st CommitStatusPost) error {
	if st.Context == stackContext && !f.failed {
		f.failed = true
		return fmt.Errorf("the forge answered 502")
	}
	return f.shipForge.SetCommitStatus(ctx, fg, repo, sha, st)
}

// A later head that couldn't be marked ready is asked again on the next step:
// the candidate, whose run already merged the head before it, is kept.
func TestLineKeepsACandidateWhoseLaterHeadCouldNotBeMarkedReady(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	se.stackRun(1, CheckSuccess, treeB, "7 "+head7s, "8 "+head8s)
	se.sg.trees = map[string]string{"3e7000000": treeA, "3e8000000": treeB}
	se.line()
	f := &failStackStatusOnce{shipForge: se.sg}
	se.s.Forges = f
	se.editSkipped(head7s, 30)
	se.step()
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != head7s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(7).Wait)
	}
	if !f.failed {
		t.Fatal("the step never posted the stack status for #8")
	}
	se.line()
	if pr := se.pr(8); pr.State != "open" || pr.ReadyAt == nil {
		t.Fatalf("#8 not marked ready on the next step: %+v (%q)", pr, se.babysitOf(8).Wait)
	}
	se.editSkipped(head8s, 40)
	se.step()
	if m := se.sg.merged(); len(m) != 2 || m[1].HeadSHA != head8s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(8).Wait)
	}
	if len(se.made) != 2 {
		t.Errorf("candidates made: %v", se.madeHeads())
	}
}

// WP-2520: every line/base mismatch persists its exact end_reason and a
// specific note instead of collapsing into generic line_changed.
func TestLineExactCancellationReasons(t *testing.T) {
	t.Run("front_merged_outside", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		if len(se.made) != 2 {
			t.Fatalf("candidates made: %v", se.madeHeads())
		}
		// #7 merged via squash/outside commit (not matching stackChainN), moving main.
		se.sg.sm.Lock()
		se.sg.parents["squash7"] = []string{"tip-1"}
		se.sg.baseTip = "squash7"
		se.sg.sm.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), se.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		sts := se.stacks()
		for i, st := range sts[:2] {
			if !st.Ended || st.EndReason != endFrontMergedOutside || !strings.Contains(st.Note, "#7 merged outside") {
				t.Errorf("cand %d (%s): ended=%v reason=%q note=%q, want %q", i, st.name(), st.Ended, st.EndReason, st.Note, endFrontMergedOutside)
			}
		}
	})

	t.Run("base_moved", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		// An unrelated push/commit moves main while #7 and #8 are still open.
		se.sg.sm.Lock()
		se.sg.parents["unrelated-tip"] = []string{"tip-1"}
		se.sg.baseTip = "unrelated-tip"
		se.sg.sm.Unlock()
		se.line()
		sts := se.stacks()
		for i, st := range sts[:2] {
			if !st.Ended || st.EndReason != endBaseMoved {
				t.Errorf("cand %d (%s): ended=%v reason=%q note=%q, want %q", i, st.name(), st.Ended, st.EndReason, st.Note, endBaseMoved)
			}
		}
	})

	t.Run("head_moved_and_head_moved_ahead", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		// #7 pushes a new head SHA (causing lineGather to drop #7 from ls.order).
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET head_sha = '7777777new1' WHERE id = ?`, se.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		sts := se.stacks()
		if !sts[0].Ended || sts[0].EndReason != endHeadMoved || !strings.Contains(sts[0].Note, "#7's head moved") {
			t.Errorf("cand 0 (%s): ended=%v reason=%q note=%q, want %q", sts[0].name(), sts[0].Ended, sts[0].EndReason, sts[0].Note, endHeadMoved)
		}
		if !sts[1].Ended || sts[1].EndReason != endHeadMovedAhead || !strings.Contains(sts[1].Note, "#7 ahead of it moved") {
			t.Errorf("cand 1 (%s): ended=%v reason=%q note=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, sts[1].Note, endHeadMovedAhead)
		}
	})

	t.Run("head_left_line", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		// #7 leaves the line at the same SHA (e.g. disarmed/un-queued).
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET queued_at = NULL WHERE id = ?`, se.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		sts := se.stacks()
		for i, st := range sts[:2] {
			if !st.Ended || st.EndReason != endHeadLeftLine || !strings.Contains(st.Note, "#7 left the line") {
				t.Errorf("cand %d (%s): ended=%v reason=%q note=%q, want %q", i, st.name(), st.Ended, st.EndReason, st.Note, endHeadLeftLine)
			}
		}
	})

	t.Run("head_added_ahead_pinned_vs_urgent", func(t *testing.T) {
		se := newStackEnv(t)
		// Start with only #8 settled so candidate [#8] runs.
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		if got := strings.Join(se.madeHeads(), " "); got != "8" {
			t.Fatalf("candidates made: %q", got)
		}
		// Now #7 (older-armed normal PR) settles: #8 stays pinned so in-flight
		// CI is not destroyed; #7 rides the speculative lookahead [#8, #7].
		se.draftGreen(head7s, 5)
		se.step()
		se.line()
		if sts := se.stacks(); sts[0].Ended {
			t.Errorf("cand 0 (%s) was preempted by older-armed normal PR: reason=%q", sts[0].name(), sts[0].EndReason)
		}
		// If #7 becomes ci-urgent, it preempts non-urgent [#8] with head_added_ahead.
		se.labelUrgent(7)
		se.line()
		sts := se.stacks()
		if !sts[0].Ended || sts[0].EndReason != endHeadAddedAhead || !strings.Contains(sts[0].Note, "#7 joined the line ahead") {
			t.Errorf("cand 0 (%s): ended=%v reason=%q note=%q, want %q", sts[0].name(), sts[0].Ended, sts[0].EndReason, sts[0].Note, endHeadAddedAhead)
		}
	})

	t.Run("reordered", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		// #8 becomes ci-urgent, overtaking #7 so line reorders to [#8, #7].
		lbl, _ := json.Marshal([]string{CIUrgentLabel})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET labels = ? WHERE id = ?`, string(lbl), se.pr(8).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		sts := se.stacks()
		if !sts[0].Ended || sts[0].EndReason != endHeadAddedAhead {
			t.Errorf("cand 0 (%s): ended=%v reason=%q note=%q, want %q", sts[0].name(), sts[0].Ended, sts[0].EndReason, sts[0].Note, endHeadAddedAhead)
		}
		if !sts[1].Ended || sts[1].EndReason != endReordered || !strings.Contains(sts[1].Note, "reordered") {
			t.Errorf("cand 1 (%s): ended=%v reason=%q note=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, sts[1].Note, endReordered)
		}
	})
}

// WP-2520: a merge-line candidate that fails on a flaky test, gets rerun via
// candRerun, and passes files a flake bug through fileFlake, never double-files
// on subsequent steps, and appends a sighting comment on a second candidate.
func TestLineCandRerunPassFilesFlakeAndDedups(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if len(se.made) != 2 {
		t.Fatalf("candidates made: %v", se.madeHeads())
	}
	h7, h8 := "7 "+head7s, "8 "+head8s
	// Candidate 0 (#7) fails with a flaky Go test log.
	se.stackRun(0, CheckFailed, treeA, h7)
	se.sg.sm.Lock()
	se.sg.logs[se.shas[0]+" ci / backend (push)"] = flakyLog
	se.sg.logs[se.shas[0]+" ci / e2e (push)"] = "Error: a needed job ended as 'failure'\n"
	se.sg.sm.Unlock()

	se.line()
	sts := se.stacks()
	if sts[0].RerunAt == 0 || sts[0].FlakeRerun == "" {
		t.Fatalf("candRerun did not capture flake_rerun: %+v", sts[0])
	}
	if bugs := se.flakeBugs(); len(bugs) != 0 {
		t.Fatalf("flake filed before rerun passed: %v", bugs)
	}

	// Advance past settle and pass candidate 0 -> files flake bug once.
	se.sg.trees = map[string]string{"3e7000000": treeA, "3e8000000": treeB}
	se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
	se.stackRun(0, CheckSuccess, treeA, h7)
	se.line()

	bugs := se.flakeBugs()
	if len(bugs) != 1 {
		t.Fatalf("expected 1 flake bug, got %v", bugs)
	}
	var key string
	for k, title := range bugs {
		key = k
		if title != "Flaky in CI: TestAgentActivity" {
			t.Errorf("title %q, want Flaky in CI: TestAgentActivity", title)
		}
	}
	d, err := se.s.GetIssue(se.ctx, se.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	if d.Type != "bug" || !strings.Contains(d.Description, "merge-line candidate main + #7") || !strings.Contains(d.Description, "WARNING: DATA RACE") {
		t.Errorf("unexpected bug: %+v\n%s", d.Issue, d.Description)
	}
	if fr := parseFlakeRerun(se.stacks()[0].FlakeRerun); !fr.Filed {
		t.Errorf("flake_rerun not marked filed: %+v", fr)
	}

	// Another line step must NOT file a duplicate or comment again.
	se.line()
	cs, err := se.s.ListComments(se.ctx, se.admin, key)
	if err != nil || len(cs) != 0 {
		t.Fatalf("duplicate comment after repeated step: %v %+v", err, cs)
	}

	// Merge #7 on candidate 0 so candidate 1 (#7 + #8) becomes the active front candidate.
	se.editSkipped(head7s, 30)
	se.step()
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != head7s {
		t.Fatalf("merges %+v (%q)", m, se.babysitOf(7).Wait)
	}

	// Candidate 1 (#7 + #8) hits the same flake, reruns, and passes ->
	// deduplicates against the open bug and adds a sighting comment.
	se.stackRun(1, CheckFailed, treeB, h7, h8)
	se.sg.sm.Lock()
	se.sg.logs[se.shas[1]+" ci / backend (push)"] = flakyLog
	se.sg.sm.Unlock()
	se.line()
	se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
	se.stackRun(1, CheckSuccess, treeB, h7, h8)
	se.line()

	if bugs := se.flakeBugs(); len(bugs) != 1 {
		t.Fatalf("second sighting created duplicate bug: %v", bugs)
	}
	cs, err = se.s.ListComments(se.ctx, se.admin, key)
	if err != nil || len(cs) != 1 || !strings.Contains(cs[0].Body, "Flaky again.") || !strings.Contains(cs[0].Body, "merge-line candidate main + #7 + #8") {
		t.Fatalf("expected 1 deduped sighting comment, got %v %+v", err, cs)
	}
}

// WP-2520: a candidate failure caused by a CI runner fault (not a test flake)
// does not file a flaky-test bug even when candRerun passes.
func TestLineCandRerunRunnerFaultDoesNotFileFlake(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	h7 := "7 " + head7s
	se.stackRun(0, CheckFailed, treeA, h7)
	se.sg.sm.Lock()
	se.sg.logs[se.shas[0]+" ci / backend (push)"] = "write /tmp/x: no space left on device\n"
	se.sg.logs[se.shas[0]+" ci / lint (push)"] = "Error: a needed job ended as 'failure'\n"
	se.sg.logs[se.shas[0]+" ci / e2e (push)"] = "Error: a needed job ended as 'failure'\n"
	se.sg.sm.Unlock()
	se.line()
	se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
	se.stackRun(0, CheckSuccess, treeA, h7)
	se.line()
	if bugs := se.flakeBugs(); len(bugs) != 0 {
		t.Errorf("runner fault was filed as a flaky test: %v", bugs)
	}
}

// Audit #4967.4: a cancelled check on a merge-line candidate must not fall back
// to poll.check and file a false flake bug when the rerun passes.
func TestLineCandRerunCancelledCheckDoesNotFileFlake(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	h7 := "7 " + head7s
	sha := se.shas[0]
	se.sg.setChecks(sha, CommitCheck{
		Name:        "ci / backend (push)",
		State:       CheckFailed,
		ID:          500,
		Description: "Has been cancelled",
		URL:         "https://forge/me/app/actions/runs/" + sha + "/jobs/0",
	})
	se.line()
	if sts := se.stacks(); sts[0].RerunAt == 0 {
		t.Fatalf("expected candRerun to run: %+v", sts[0])
	}
	se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
	se.stackRun(0, CheckSuccess, treeA, h7)
	se.line()
	if bugs := se.flakeBugs(); len(bugs) != 0 {
		t.Errorf("cancelled check was filed as a flaky test: %v", bugs)
	}
}

// Audit #4967.5: after an earlier head (#7) merges cleanly onto main in [#7, #8],
// an unrelated commit pushed onto main afterward must record base_moved, not
// front_merged_outside.
func TestLineBaseMovedAfterCleanEarlierHeadMerge(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if len(se.made) != 2 {
		t.Fatalf("candidates made: %v", se.madeHeads())
	}
	// #7 merges cleanly onto tip-1 as merge7 (parents ["tip-1", head7s]),
	// then an unrelated commit is pushed on top of merge7.
	se.sg.sm.Lock()
	se.sg.parents["merge7"] = []string{"tip-1", head7s}
	se.sg.parents["unrelated-after-7"] = []string{"merge7"}
	se.sg.baseTip = "unrelated-after-7"
	se.sg.sm.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), se.pr(7).ID); err != nil {
		t.Fatal(err)
	}
	se.line()
	sts := se.stacks()
	// Audit #5042.4: candidate 0 (#7 alone) has no proper prefix; its only head
	// merged outside it, so it must record front_merged_outside.
	if !sts[0].Ended || sts[0].EndReason != endFrontMergedOutside {
		t.Errorf("cand 0 (%s): ended=%v reason=%q note=%q, want %q", sts[0].name(), sts[0].Ended, sts[0].EndReason, sts[0].Note, endFrontMergedOutside)
	}
	if !sts[1].Ended || sts[1].EndReason != endBaseMoved {
		t.Errorf("cand 1 (%s): ended=%v reason=%q note=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, sts[1].Note, endBaseMoved)
	}
}

// Audit #5042.8: when an earlier head's merge_sha is recorded, candCleanPrefix
// detects the clean merge even after more than 20 unrelated commits land on top.
func TestLineBaseMovedAfterCleanEarlierHeadMergeBeyond20Commits(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	if len(se.made) != 2 {
		t.Fatalf("candidates made: %v", se.madeHeads())
	}
	se.sg.sm.Lock()
	se.sg.parents["merge7"] = []string{"tip-1", head7s}
	prev := "merge7"
	for i := 1; i <= 25; i++ {
		c := fmt.Sprintf("unrelated-%02d", i)
		se.sg.parents[c] = []string{prev}
		prev = c
	}
	se.sg.baseTip = prev
	se.sg.sm.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merge_sha = 'merge7', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), se.pr(7).ID); err != nil {
		t.Fatal(err)
	}
	se.line()
	sts := se.stacks()
	if !sts[0].Ended || sts[0].EndReason != endFrontMergedOutside {
		t.Errorf("cand 0 (%s): ended=%v reason=%q, want %q", sts[0].name(), sts[0].Ended, sts[0].EndReason, endFrontMergedOutside)
	}
	if !sts[1].Ended || sts[1].EndReason != endBaseMoved {
		t.Errorf("cand 1 (%s): ended=%v reason=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, endBaseMoved)
	}
}

// Audit #5042.1: a fail-fast job labelled "Has been cancelled" whose log shows
// a step failure (stepFailedLog) IS captured for merge-line flake filing.
func TestLineCandRerunFailFastCancelledCheckFilesFlake(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	h7 := "7 " + head7s
	sha := se.shas[0]
	se.sg.setChecks(sha, CommitCheck{
		Name:        "ci / backend (push)",
		State:       CheckFailed,
		ID:          501,
		Description: "Has been cancelled",
		URL:         "https://forge/me/app/actions/runs/" + sha + "/jobs/0",
	})
	se.sg.sm.Lock()
	se.sg.logs[sha+" ci / backend (push)"] = "--- FAIL: TestFailFastFlake (0.01s)\n[runner]: exitcode '1': failure\n"
	se.sg.sm.Unlock()
	se.line()
	if sts := se.stacks(); sts[0].RerunAt == 0 || sts[0].FlakeRerun == "" {
		t.Fatalf("expected candRerun to capture fail-fast flake check: %+v", sts[0])
	}
	se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
	se.stackRun(0, CheckSuccess, treeA, h7)
	se.line()
	if bugs := se.flakeBugs(); len(bugs) != 1 {
		t.Fatalf("expected 1 flake bug for fail-fast cancelled check, got %v", bugs)
	}
}

// Audit #5042.2: a candidate whose candRerun passed on the forge before every
// head merged onto the tip still files its proven flake when lineCands ends it
// as merged; if the rerun did NOT pass, merging heads does not file a flake.
func TestLineCandRerunFilesFlakeWhenEndedAsMerged(t *testing.T) {
	t.Run("passed rerun before merge files flake", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.step()
		se.line()
		h7 := "7 " + head7s
		se.stackRun(0, CheckFailed, treeA, h7)
		se.sg.sm.Lock()
		se.sg.logs[se.shas[0]+" ci / backend (push)"] = "--- FAIL: TestMergedBeforePollFlake (0.01s)\n"
		se.sg.sm.Unlock()
		se.line()
		if sts := se.stacks(); sts[0].RerunAt == 0 || sts[0].FlakeRerun == "" {
			t.Fatalf("expected candRerun to store flake_rerun: %+v", sts[0])
		}
		// Rerun succeeds on the forge, AND #7 merges cleanly onto tip before the next line().
		se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
		se.stackRun(0, CheckSuccess, treeA, h7)
		se.sg.sm.Lock()
		se.sg.parents["merge7"] = []string{"tip-1", head7s}
		se.sg.baseTip = "merge7"
		se.sg.sm.Unlock()
		se.line()
		sts := se.stacks()
		if !sts[0].Ended || sts[0].State != stackMerged {
			t.Fatalf("expected candidate ended as merged: %+v", sts[0])
		}
		if bugs := se.flakeBugs(); len(bugs) != 1 {
			t.Fatalf("expected 1 flake bug when rerun passed before merge, got %v", bugs)
		}
	})

	t.Run("still-failing rerun before merge does not file flake", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.step()
		se.line()
		h7 := "7 " + head7s
		se.stackRun(0, CheckFailed, treeA, h7)
		se.sg.sm.Lock()
		se.sg.logs[se.shas[0]+" ci / backend (push)"] = "--- FAIL: TestNotFlake (0.01s)\n"
		se.sg.sm.Unlock()
		se.line()
		// Rerun is still failed; #7 merges onto tip anyway.
		se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
		se.sg.sm.Lock()
		se.sg.parents["merge7"] = []string{"tip-1", head7s}
		se.sg.baseTip = "merge7"
		se.sg.sm.Unlock()
		se.line()
		if bugs := se.flakeBugs(); len(bugs) != 0 {
			t.Fatalf("expected 0 flake bugs when rerun did not pass, got %v", bugs)
		}
	})
}

// Review c10585: failing to mark the front ready on a passed candidate records
// endReadyFailed ("ready_failed"), not endLineChanged.
func TestLineMarkReadyFailureRecordsReadyFailed(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	se.s.Forges = &failStackStatusOnce{shipForge: se.sg}
	se.line()
	sts := se.stacks()
	if !sts[0].Ended || sts[0].EndReason != endReadyFailed {
		t.Errorf("cand 0: ended=%v reason=%q note=%q, want %q", sts[0].Ended, sts[0].EndReason, sts[0].Note, endReadyFailed)
	}
}

// Audit #5080.3: candPrefixOutside only upgrades base_moved to
// front_merged_outside when a leading merged prefix is positively proven to
// have merged outside; deep histories without merge_sha and transient forge
// errors in stackParents stay conservatively base_moved, while a proven
// squash/outside merge still records front_merged_outside.
func TestLineBaseMovedPrefixVerificationAudit5080(t *testing.T) {
	t.Run("beyond 20 commits without merge_sha stays base_moved", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		se.sg.sm.Lock()
		se.sg.parents["merge7"] = []string{"tip-1", head7s}
		prev := "merge7"
		for i := 1; i <= 25; i++ {
			c := fmt.Sprintf("unrelated-%02d", i)
			se.sg.parents[c] = []string{prev}
			prev = c
		}
		se.sg.baseTip = prev
		se.sg.sm.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), se.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		sts := se.stacks()
		if !sts[0].Ended || sts[0].EndReason != endFrontMergedOutside {
			t.Errorf("cand 0 (%s): ended=%v reason=%q, want %q", sts[0].name(), sts[0].Ended, sts[0].EndReason, endFrontMergedOutside)
		}
		if !sts[1].Ended || sts[1].EndReason != endBaseMoved {
			t.Errorf("cand 1 (%s): ended=%v reason=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, endBaseMoved)
		}
	})

	t.Run("stackParents error during lineChangedWhy without merge_sha stays base_moved", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		se.sg.sm.Lock()
		// unrelated-top has a single parent so candMerged returns -1 cleanly;
		// missing-parent is absent so stackParents fails during lineChangedWhy.
		se.sg.parents["unrelated-top"] = []string{"missing-parent"}
		se.sg.baseTip = "unrelated-top"
		se.sg.sm.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), se.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		sts := se.stacks()
		if !sts[1].Ended || sts[1].EndReason != endBaseMoved {
			t.Errorf("cand 1 (%s): ended=%v reason=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, endBaseMoved)
		}
	})

	t.Run("proven squash merge_sha beyond 20 commits still records front_merged_outside", func(t *testing.T) {
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		se.sg.sm.Lock()
		se.sg.parents["squash7"] = []string{"tip-1"}
		prev := "squash7"
		for i := 1; i <= 25; i++ {
			c := fmt.Sprintf("unrelated-%02d", i)
			se.sg.parents[c] = []string{prev}
			prev = c
		}
		se.sg.baseTip = prev
		se.sg.sm.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merge_sha = 'squash7', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), se.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		sts := se.stacks()
		if !sts[1].Ended || sts[1].EndReason != endFrontMergedOutside {
			t.Errorf("cand 1 (%s): ended=%v reason=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, endFrontMergedOutside)
		}
	})
}

// Review c10850: front_merged_outside for a merged prefix is said only of a
// history read whole. The first-parent path alone is not that: what a commit
// on it merged in may hold the candidate's chain, unless it is a head the
// candidate recorded.
func TestLineFrontMergedOutsideNeedsWholeHistory(t *testing.T) {
	setup := func(t *testing.T, tip string, parents map[string][]string) []*queueStack {
		t.Helper()
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		if len(se.made) != 2 {
			t.Fatalf("candidates made: %v", se.madeHeads())
		}
		se.sg.sm.Lock()
		for c, ps := range parents {
			se.sg.parents[c] = ps
		}
		se.sg.baseTip = tip
		se.sg.sm.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), se.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		se.line()
		return se.stacks()
	}

	t.Run("the chain on a second parent's side stays base_moved", func(t *testing.T) {
		// #7 merged as the chain's commit (merge7). Main was then pushed as
		// a merge of it into local work cut from the old tip: the first
		// parents run local, tip-1, and never pass merge7.
		sts := setup(t, "foxtrot", map[string][]string{
			"merge7":  {"tip-1", head7s},
			"local":   {"tip-1"},
			"foxtrot": {"local", "merge7"},
		})
		if !sts[1].Ended || sts[1].EndReason != endBaseMoved {
			t.Errorf("cand 1 (%s): ended=%v reason=%q note=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, sts[1].Note, endBaseMoved)
		}
	})

	t.Run("another branch merged on the way stays base_moved", func(t *testing.T) {
		// Nothing says what other9 holds, so #7's squash isn't proven the
		// only way it reached main.
		sts := setup(t, "merge9", map[string][]string{
			"squash7": {"tip-1"},
			"merge9":  {"squash7", "other9"},
		})
		if !sts[1].Ended || sts[1].EndReason != endBaseMoved {
			t.Errorf("cand 1 (%s): ended=%v reason=%q note=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, sts[1].Note, endBaseMoved)
		}
	})

	t.Run("its own head merged onto a moved base is front_merged_outside", func(t *testing.T) {
		// #7 merged by hand after main moved: a merge commit of its head,
		// but on another tip than the candidate's base. The head it merged
		// in is the one the candidate recorded, so the history is whole.
		sts := setup(t, "hand7", map[string][]string{
			"moved": {"tip-1"},
			"hand7": {"moved", head7s},
		})
		if !sts[1].Ended || sts[1].EndReason != endFrontMergedOutside || !strings.Contains(sts[1].Note, "#7 merged outside") {
			t.Errorf("cand 1 (%s): ended=%v reason=%q note=%q, want %q", sts[1].name(), sts[1].Ended, sts[1].EndReason, sts[1].Note, endFrontMergedOutside)
		}
	})
}

// Review c10796 / Audit #5230.2: candFlakeProven must persist Filed = true on
// queue_stacks BEFORE filing the flake issue/comment so neither a failing
// UPDATE nor concurrent callers (mergeNow -> candMergedOn racing lineStep ->
// lineCands) can post duplicate sightings.
func TestLineCandFlakeProvenClaimBeforeFiling(t *testing.T) {
	setupPassedRerun := func(t *testing.T) (*stackEnv, *queueStack) {
		t.Helper()
		se := newStackEnv(t)
		se.draftGreen(head7s, 5)
		se.step()
		se.line()
		h7 := "7 " + head7s
		se.stackRun(0, CheckFailed, treeA, h7)
		se.sg.sm.Lock()
		se.sg.logs[se.shas[0]+" ci / backend (push)"] = flakyLog
		se.sg.sm.Unlock()
		se.line()
		sts := se.stacks()
		if sts[0].RerunAt == 0 || sts[0].FlakeRerun == "" {
			t.Fatalf("expected candRerun to capture flake_rerun: %+v", sts[0])
		}
		// Advance past settle and mark the candidate passed directly in DB
		// without filing yet, matching a passed rerun about to call candFlakeProven.
		se.setClock(se.clockNow().Add(lineRerunSettle + time.Minute))
		se.stackRun(0, CheckSuccess, treeA, h7)
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE queue_stacks SET state = ?, tree = ? WHERE id = ?`, stackPassed, treeA, sts[0].ID); err != nil {
			t.Fatal(err)
		}
		return se, se.stacks()[0]
	}

	t.Run("failed queue_stacks UPDATE files nothing instead of spamming duplicates", func(t *testing.T) {
		se, _ := setupPassedRerun(t)
		if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER fail_qs_flake_update BEFORE UPDATE OF flake_rerun ON queue_stacks
			BEGIN SELECT RAISE(ABORT, 'simulated update failure'); END`); err != nil {
			t.Fatal(err)
		}
		// Repeated line steps while UPDATE fails must not file anything.
		se.line()
		se.line()
		if bugs := se.flakeBugs(); len(bugs) != 0 {
			t.Fatalf("flake filed despite failing queue_stacks UPDATE: %v", bugs)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `DROP TRIGGER fail_qs_flake_update`); err != nil {
			t.Fatal(err)
		}
		// Once the UPDATE can succeed, the next step files exactly once.
		se.line()
		bugs := se.flakeBugs()
		if len(bugs) != 1 {
			t.Fatalf("expected 1 flake bug after UPDATE recovered, got %v", bugs)
		}
		for key := range bugs {
			cs, err := se.s.ListComments(se.ctx, se.admin, key)
			if err != nil || len(cs) != 0 {
				t.Fatalf("unexpected duplicate comments: %v %+v", err, cs)
			}
		}
	})

	t.Run("concurrent callers with stale unfiled copies file exactly once", func(t *testing.T) {
		se, st := setupPassedRerun(t)
		c1 := *st
		c2 := *st
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		for _, copySt := range []*queueStack{&c1, &c2} {
			go func(s *queueStack) {
				defer wg.Done()
				<-start
				se.s.candFlakeProven(se.ctx, s)
			}(copySt)
		}
		close(start)
		wg.Wait()

		bugs := se.flakeBugs()
		if len(bugs) != 1 {
			t.Fatalf("expected 1 flake bug from concurrent calls, got %v", bugs)
		}
		for key := range bugs {
			cs, err := se.s.ListComments(se.ctx, se.admin, key)
			if err != nil || len(cs) != 0 {
				t.Fatalf("concurrent candFlakeProven posted duplicate sighting comments: %v %+v", err, cs)
			}
		}
	})

	t.Run("failed issue insert rolls back queue_stacks claim atomically without a revert UPDATE (5244.2)", func(t *testing.T) {
		se, st := setupPassedRerun(t)
		if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER fail_flake_issue_insert BEFORE INSERT ON issues
			BEGIN SELECT RAISE(ABORT, 'simulated issue insert failure'); END`); err != nil {
			t.Fatal(err)
		}
		// Even if a second UPDATE to revert flake_rerun would fail, SQLite's
		// single-transaction rollback restores flake_rerun without any revert UPDATE.
		se.s.candFlakeProven(se.ctx, st)
		if parseFlakeRerun(st.FlakeRerun).Filed {
			t.Fatalf("in-memory FlakeRerun marked Filed after failed issue insert: %s", st.FlakeRerun)
		}
		if parseFlakeRerun(se.stacks()[0].FlakeRerun).Filed {
			t.Fatalf("DB queue_stacks.flake_rerun stayed Filed after failed issue insert: %s", se.stacks()[0].FlakeRerun)
		}
		if bugs := se.flakeBugs(); len(bugs) != 0 {
			t.Fatalf("expected 0 flake bugs on failed insert, got %v", bugs)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `DROP TRIGGER fail_flake_issue_insert`); err != nil {
			t.Fatal(err)
		}
		// Once the failure clears, the next call files exactly once.
		se.s.candFlakeProven(se.ctx, se.stacks()[0])
		if !parseFlakeRerun(se.stacks()[0].FlakeRerun).Filed {
			t.Fatalf("DB queue_stacks.flake_rerun not marked Filed after recovery")
		}
		if bugs := se.flakeBugs(); len(bugs) != 1 {
			t.Fatalf("expected 1 flake bug after recovery, got %v", bugs)
		}
	})

	t.Run("failed comment insert rolls back queue_stacks claim atomically (5244.2)", func(t *testing.T) {
		se, st := setupPassedRerun(t)
		// Pre-create an open flake bug with the same title so candFlakeProven
		// takes the addComment path.
		fr := parseFlakeRerun(st.FlakeRerun)
		existing, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
			Project: itoa64(se.p.ID), Type: "bug", Title: flakeTitle(fr.Checks),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER fail_flake_comment_insert BEFORE INSERT ON comments
			BEGIN SELECT RAISE(ABORT, 'simulated comment insert failure'); END`); err != nil {
			t.Fatal(err)
		}
		se.s.candFlakeProven(se.ctx, st)
		if parseFlakeRerun(st.FlakeRerun).Filed {
			t.Fatalf("in-memory FlakeRerun marked Filed after failed comment insert: %s", st.FlakeRerun)
		}
		if parseFlakeRerun(se.stacks()[0].FlakeRerun).Filed {
			t.Fatalf("DB queue_stacks.flake_rerun stayed Filed after failed comment insert: %s", se.stacks()[0].FlakeRerun)
		}
		if cs, err := se.s.ListComments(se.ctx, se.admin, existing.Key); err != nil || len(cs) != 0 {
			t.Fatalf("unexpected comments after failed insert: %v %+v", err, cs)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `DROP TRIGGER fail_flake_comment_insert`); err != nil {
			t.Fatal(err)
		}
		se.s.candFlakeProven(se.ctx, se.stacks()[0])
		if !parseFlakeRerun(se.stacks()[0].FlakeRerun).Filed {
			t.Fatalf("DB queue_stacks.flake_rerun not marked Filed after recovery")
		}
		if cs, err := se.s.ListComments(se.ctx, se.admin, existing.Key); err != nil || len(cs) != 1 {
			t.Fatalf("expected exactly 1 sighting comment after recovery, got %v %+v", err, cs)
		}
	})
}

// WP-2851: merge-queue candidate pushes for ci-urgent pull requests carry the
// -urgent suffix under wp-queue/ so workflows route them to forgejo-ci-urgent,
// while non-urgent speculative candidates behind them stay on the normal lane.
// Under pool saturation, an urgent front is isolated from non-urgent PRs behind
// it rather than batched with them.
func TestLineUrgentPRUsesUrgentCandidateBranch(t *testing.T) {
	t.Run("unsaturated", func(t *testing.T) {
		se := newStackEnv(t)
		se.labelUrgent(7)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.draftGreen(head9s, 9)
		se.step()
		se.line()
		if got := strings.Join(se.madeHeads(), " "); got != "7 7,8" {
			t.Fatalf("candidates made: %q (%+v)", got, se.made)
		}
		if b := se.made[0].Branch; !strings.HasPrefix(b, "wp-queue/") || !strings.HasSuffix(b, "-urgent") {
			t.Errorf("urgent front candidate branch = %q, want wp-queue/...-urgent", b)
		}
		if b := se.made[1].Branch; strings.HasSuffix(b, "-urgent") {
			t.Errorf("non-urgent speculative candidate branch = %q, must not steal urgent lane", b)
		}
	})
	t.Run("saturated_isolates_urgent_prefix", func(t *testing.T) {
		se := newStackEnv(t)
		se.s.poolSat.Store(se.pr(7).ForgeID, poolVerdict{at: se.clockNow(), saturated: true})
		se.labelUrgent(7)
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.draftGreen(head9s, 9)
		se.step()
		se.line()
		if got := strings.Join(se.madeHeads(), " "); got != "7" {
			t.Fatalf("saturated urgent candidates made: %q, want isolated urgent front \"7\"", got)
		}
		if b := se.made[0].Branch; !strings.HasPrefix(b, "wp-queue/") || !strings.HasSuffix(b, "-urgent") {
			t.Errorf("saturated urgent candidate branch = %q, want wp-queue/...-urgent", b)
		}
	})
}

// WP-2851: when the base branch is red, a confirmed base-recovery fixer PR at
// the front gets an urgent candidate branch even without a manual ci-urgent
// label, while a non-fixer non-urgent PR on a red base stays on the normal lane.
func TestLineBaseRecoveryFixerUsesUrgentCandidateBranch(t *testing.T) {
	t.Run("fixer_gets_urgent_branch", func(t *testing.T) {
		se := newStackEnv(t)
		se.redBase("ci / lint (push)")
		se.sg.setChecks(head7s,
			CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 5, Description: "Successful in 4m"},
			CommitCheck{Name: "ci / e2e (pull_request)", State: CheckSuccess, ID: 6, Description: "Has been skipped"})
		se.sg.setChecks(head8s,
			CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 7, Description: "Successful in 4m"},
			CommitCheck{Name: "ci / e2e (pull_request)", State: CheckSuccess, ID: 8, Description: "Has been skipped"},
			CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess, ID: 9, Description: "Successful in 1m"})
		se.poll()
		se.step()
		se.line()
		var live []*queueStack
		for _, st := range se.stacks() {
			if !st.Ended {
				live = append(live, st)
			}
		}
		if len(live) != 1 || len(live[0].Heads) != 1 || live[0].Heads[0].Number != 8 {
			t.Fatalf("live candidates = %+v (all made: %q), want single live fixer #8", live, strings.Join(se.madeHeads(), " "))
		}
		if b := live[0].Branch; !strings.HasPrefix(b, "wp-queue/") || !strings.HasSuffix(b, "-urgent") {
			t.Errorf("base-recovery candidate branch = %q, want wp-queue/...-urgent", b)
		}
	})
	t.Run("fixer_on_tip_full_running_without_label_gets_urgent_branch", func(t *testing.T) {
		se := newStackEnv(t)
		se.redBase("ci / lint (push)")
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET armed_at = NULL, queued_at = NULL WHERE number IN (7, 8, 9)`); err != nil {
			t.Fatal(err)
		}
		const head10 = "aaaa1010aaaa"
		se.pullHook("opened", ForgePR{
			Number: 10, State: "open", Title: "Fix lint on main", HeadRef: "fix-lint", BaseRef: "main",
			HeadSHA: head10, Author: "robin", URL: "https://forge.example.com/me/app/pulls/10",
		})
		se.s.Wait()
		se.drain()
		pr10 := se.pr(10)
		// Disarm before polling checks so auto-arm does not merge #10 on tip
		// before we put it in the markReadyByEdit full-running state.
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET armed_at = NULL, queued_at = NULL WHERE id = ?`, pr10.ID); err != nil {
			t.Fatal(err)
		}
		se.sg.setChecks(head10,
			CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 10, Description: "Successful in 4m"},
			CommitCheck{Name: "ci / e2e (pull_request)", State: CheckSuccess, ID: 11, Description: "Has been skipped"},
			CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess, ID: 12, Description: "Successful in 1m"})
		se.poll()
		se.s.Wait()
		// Simulate a person's PR marked ready by their own edit (WipAuto=0,
		// ReadyAt set at head10 with ready_status_id=12 while full-tier checks
		// have not yet reported a newer status): lineFrontFacts marks
		// OnTip=true, FullRunning=true, FullUrgent=false (no ci-urgent label),
		// so planLine must still start an urgent place-1 candidate.
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = ?, queued_at = ?, ready_at = ?, ready_sha = ?, ready_status_id = 12, ready_checks = ? WHERE id = ?`,
			se.s.nowMS(), se.admin.User.ID, se.s.nowMS(), se.s.nowMS(), head10, `["ci / backend (pull_request)","ci / e2e (pull_request)","ci / lint (pull_request)"]`, pr10.ID); err != nil {
			t.Fatal(err)
		}
		se.sg.behind = map[string]bool{}
		ls, err := se.s.lineGather(se.ctx, lineRef{forge: pr10.ForgeID, repo: pr10.Repo, base: "main"})
		if err != nil {
			t.Fatalf("lineGather: %v", err)
		}
		if len(ls.snap.Entries) != 1 || !ls.snap.BaseRed || !ls.snap.FrontFixes || !ls.snap.Entries[0].OnTip || !ls.snap.Entries[0].FullRunning || ls.snap.Entries[0].FullUrgent || !ls.snap.Entries[0].Urgent {
			t.Fatalf("unexpected gather snap: BaseRed=%v FrontFixes=%v Entries=%+v held=%+v", ls.snap.BaseRed, ls.snap.FrontFixes, ls.snap.Entries, ls.held)
		}
		se.s.lineChanged(se.ctx, lineRef{forge: pr10.ForgeID, repo: pr10.Repo, base: "main"})
		se.s.Wait()
		var live []*queueStack
		for _, st := range se.stacks() {
			if !st.Ended {
				live = append(live, st)
			}
		}
		if len(live) != 1 || len(live[0].Heads) != 1 || live[0].Heads[0].Number != 10 {
			t.Fatalf("live candidates = %+v (all made: %q), want single live urgent fixer #10", live, strings.Join(se.madeHeads(), " "))
		}
		if b := live[0].Branch; !strings.HasPrefix(b, "wp-queue/") || !strings.HasSuffix(b, "-urgent") {
			t.Errorf("on-tip base-recovery fixer candidate branch = %q, want wp-queue/...-urgent", b)
		}
	})
	t.Run("non_fixer_stays_normal", func(t *testing.T) {
		se := newStackEnv(t)
		se.redBase("ci / nightly (push)")
		se.draftGreen(head7s, 5)
		se.draftGreen(head8s, 7)
		se.step()
		se.line()
		if got := strings.Join(se.madeHeads(), " "); got != "7" {
			t.Fatalf("candidates made: %q, want \"7\"", got)
		}
		if b := se.made[0].Branch; strings.HasSuffix(b, "-urgent") {
			t.Errorf("non-fixer candidate branch = %q, want normal branch", b)
		}
	})
}

// WP-2851: labelling a PR ci-urgent while its non-urgent candidate is running
// cancels the non-urgent candidate (reason urgent_lane) and starts an urgent
// candidate; a passed candidate is kept and merged; removing ci-urgent does not
// cancel an already-running urgent candidate.
func TestLineLateUrgentUpgradesRunningCandidate(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	if len(se.made) != 1 || strings.HasSuffix(se.made[0].Branch, "-urgent") {
		t.Fatalf("initial candidate = %+v, want 1 non-urgent candidate", se.made)
	}
	se.labelUrgent(7)
	se.line()
	sts := se.stacks()
	if len(sts) != 2 {
		t.Fatalf("stacks = %d (%+v), want old cancelled + new urgent", len(sts), sts)
	}
	if !sts[0].Ended || sts[0].State != stackCancelled || sts[0].EndReason != "urgent_lane" {
		t.Errorf("old candidate: ended=%v state=%q reason=%q, want cancelled/urgent_lane", sts[0].Ended, sts[0].State, sts[0].EndReason)
	}
	if sts[1].Ended || !strings.HasSuffix(sts[1].Branch, "-urgent") {
		t.Errorf("new candidate: ended=%v branch=%q, want running -urgent", sts[1].Ended, sts[1].Branch)
	}
	// Taking ci-urgent off later does not cancel the running urgent candidate.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET labels = '[]' WHERE id = ?`, se.pr(7).ID); err != nil {
		t.Fatal(err)
	}
	se.line()
	if sts := se.stacks(); len(sts) != 2 || sts[1].Ended {
		t.Errorf("removing urgent cancelled the running candidate: %+v", sts)
	}
}

// c12442: while a member's branch is moving nothing starts, so a running
// candidate isn't ended just to restart it on the urgent lane either.
func TestLineUrgentUpgradeWaitsForAMovingHead(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	se.labelUrgent(7)
	ref := lineRef{forge: se.pr(7).ForgeID, repo: se.pr(7).Repo, base: "main"}
	ls, err := se.s.lineGather(se.ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	prs, err := se.s.openPRsOn(se.ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := renumberKey(ls.order, prs)
	renumberSeen.Store(se.s.lineRunKey(ref), renumberMemo{tip: ls.tip, rest: key, until: se.s.nowMS() + renumberRetry, moved: true})
	se.line()
	if sts := se.stacks(); len(sts) != 1 || sts[0].Ended {
		t.Fatalf("stacks while a head moves = %+v, want the running candidate kept", sts)
	}
	renumberSeen.Delete(se.s.lineRunKey(ref))
	se.line()
	if sts := se.stacks(); len(sts) != 2 || sts[0].EndReason != endUrgentLane || !sts[1].urgent() {
		t.Errorf("stacks once it settled = %+v, want the urgent replacement", sts)
	}
}

// WP-2851: SetPRUrgent on an armed, queued PR immediately nudges the merge line
// to upgrade its running non-urgent candidate without waiting for the sweep.
func TestSetPRUrgentTriggersImmediateCandidateUpgrade(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	if len(se.made) != 1 || strings.HasSuffix(se.made[0].Branch, "-urgent") {
		t.Fatalf("initial candidate = %+v, want 1 non-urgent candidate", se.made)
	}
	if _, err := se.s.SetPRUrgent(se.ctx, se.admin, se.pr(7).ID, true); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	sts := se.stacks()
	if len(sts) != 2 {
		t.Fatalf("stacks after SetPRUrgent = %d (%+v), want automatic upgrade without manual line()", len(sts), sts)
	}
	if !sts[0].Ended || sts[0].EndReason != endUrgentLane {
		t.Errorf("old candidate: ended=%v reason=%q, want %q", sts[0].Ended, sts[0].EndReason, endUrgentLane)
	}
	if sts[1].Ended || !strings.HasSuffix(sts[1].Branch, "-urgent") {
		t.Errorf("upgraded candidate: ended=%v branch=%q, want running -urgent", sts[1].Ended, sts[1].Branch)
	}
}
