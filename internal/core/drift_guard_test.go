package core

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// task links a new task in the repo's project to the pull request.
func (be *bsEnv) task(title, desc string) *IssueDetail {
	be.t.Helper()
	task := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: title, Description: desc})
	if _, err := be.s.AddLink(be.ctx, be.admin, task.Key, be.pr(7).URL, ""); err != nil {
		be.t.Fatal(err)
	}
	return task
}

// Every round's packet opens with what the pull request is for: its task,
// its description, the decisions they cite.
func TestDriftGuardIntentInThePacket(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	adr, err := be.s.CreateDesign(be.ctx, be.admin, DesignInput{Title: str("Exports stay CSV"), Kind: str("decision"), Body: str("We export CSV only, no XLSX."), Project: &be.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	pr := be.open()
	task := be.task("Add a CSV export", "Members export the issue list as CSV, per "+adr.Code+".")
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("no round: %+v", be.babysit())
	}
	p := be.jobInput(jobs[0]).Prompt
	for _, want := range []string{"## What the PR is for", `### Task ` + task.Key + `: "Add a CSV export"`, "Members export the issue list as CSV",
		"### PR description when it shipped", "Adds export.", "### Decisions cited", adr.Code + " (", `"Exports stay CSV"`, "We export CSV only"} {
		if !strings.Contains(p, want) {
			t.Errorf("the packet lacks %q:\n%s", want, p)
		}
	}
	if i, j := strings.Index(p, "## What the PR is for"), strings.Index(p, "## Failed checks"); j >= 0 && i > j {
		t.Errorf("the intent comes after the work:\n%s", p)
	}
	if fp := be.s.footprintOf(be.ctx, pr.ID); fp.Ship == nil || fp.Ship.SHA != "7777777aaaa" || !strings.Contains(fp.Ship.Body, "Adds export.") || !fp.Ship.Known {
		t.Errorf("ship footprint = %+v", fp.Ship)
	}
}

// --defer files a follow-up task related to the pull request's task,
// replies "Filed as" on the thread and resolves it; the comment no longer
// holds the merge.
func TestDriftGuardDeferFilesATask(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.setNotes(PRNote{ID: "603", Kind: "comment", Author: "carol", Body: "Also add XLSX export while you're here.", At: time.Now()})
	pr := be.open()
	task := be.task("Add a CSV export", "CSV only.")
	be.start(pr)
	if !strings.Contains(be.reasons(7), "1 review comment not dealt with") {
		t.Fatalf("not held: %q", be.reasons(7))
	}
	c := be.comment("603")
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{c.Ref}, Verdict: VerdictDeferred}); !IsInvalid(err) {
		t.Errorf("a deferral without a reason: %v", err)
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{c.Ref}, Verdict: VerdictDeferred, Note: "XLSX is its own feature."}); err != nil {
		t.Fatal(err)
	}
	got := be.comment("603")
	if got.Verdict != VerdictDeferred || !strings.HasPrefix(got.Note, "Filed as "+be.p.Key+"-") || !strings.HasSuffix(got.Note, ": XLSX is its own feature.") {
		t.Fatalf("comment = %+v", got)
	}
	key := strings.TrimPrefix(strings.SplitN(got.Note, ":", 2)[0], "Filed as ")
	filed := be.get(be.admin, key)
	if !strings.Contains(filed.Title, "Follow-up from me/app#7: Also add XLSX export") || !strings.Contains(filed.Description, "Also add XLSX export while you're here.") ||
		!strings.Contains(filed.Description, "XLSX is its own feature.") || !strings.Contains(filed.Description, task.Key) {
		t.Errorf("filed = %q\n%s", filed.Title, filed.Description)
	}
	related := false
	for _, r := range filed.Relations {
		related = related || (r.Kind == "relates" && r.Issue.Key == task.Key)
	}
	if !related {
		t.Errorf("not related to %s: %+v", task.Key, filed.Relations)
	}
	if r := be.reasons(7); strings.Contains(r, "review comment") {
		t.Errorf("a deferred comment still holds: %q", r)
	}
}

// A deferred CodeRabbit finding gets a deferred marker in its reply, so
// CodeRabbit learns of it (WP-442's replies).
func TestDriftGuardDeferTellsCodeRabbit(t *testing.T) {
	be := newBabysitEnv(t)
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id) VALUES (?, 'mirror', NULL)`, be.f.ID); err != nil {
		t.Fatal(err)
	}
	heavy := strings.Replace(crLine, "**Minor** · **Close the file.**", "**Minor** · **Close the file.** · **Heavy lift**", 1)
	be.sg.setNotes(PRNote{ID: "703", Kind: "comment", Author: "mirror", Body: heavy, At: at})
	pr := be.open()
	be.start(pr)
	line := be.comment("703")
	if !line.heavyLift() {
		t.Fatalf("not a heavy lift: %q", line.Body)
	}
	if p := (&PRTodo{Repo: "me/app", Number: 7, Comments: []TodoComment{{PRReviewComment: line, HeavyLift: true}}}).render(); !strings.Contains(p, "[heavy lift: defer unless the PR needs it]") {
		t.Errorf("no heavy-lift tag:\n%s", p)
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{line.Ref}, Verdict: VerdictDeferred, Note: "Not this change."}); err != nil {
		t.Fatal(err)
	}
	be.sg.sm.Lock()
	posted := strings.Join(be.sg.posted, "\n---\n")
	be.sg.sm.Unlock()
	if !strings.Contains(posted, "<!-- review-verdict github 4439419700 deferred -->") || !strings.Contains(posted, "Filed as "+be.p.Key+"-") {
		t.Errorf("replies:\n%s", posted)
	}
}

// With no project to file in, a deferral is refused.
func TestDriftGuardDeferNeedsAProject(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	if _, err := be.s.fileDeferred(be.ctx, be.admin, &PullRequest{ID: pr.ID, Repo: "elsewhere/x", Number: 1, ForgeID: pr.ForgeID}, []*PRReviewComment{{Ref: "c1", Body: "x"}}, "why"); !IsInvalid(err) {
		t.Errorf("filed with no project: %v", err)
	}
}

func TestFootprintMeasureRounds(t *testing.T) {
	ref := footprintAt{Paths: []string{"a.go", "b.go"}, Lines: 100}
	at := time.Now()
	round := func(n int, lines int, files ...string) BabysitRound {
		return BabysitRound{N: n, At: at, Pushed: true, Files: files, Lines: lines}
	}
	for _, c := range []struct {
		name   string
		rounds []BabysitRound
		after  int
		added  int
		grew   bool
	}{
		{"kept to the files, 50 lines", []BabysitRound{round(1, 50, "a.go")}, 0, 0, false},
		{"151 lines is more than half of 100", []BabysitRound{round(1, 51, "a.go"), round(2, 100, "b.go")}, 0, 0, true},
		{"a new file", []BabysitRound{round(1, 3, "a.go", "c.go")}, 0, 1, false},
		{"20 lines is under half", []BabysitRound{round(1, 20, "a.go")}, 0, 0, false},
		{"a file two rounds pushed is counted once", []BabysitRound{round(1, 3, "c.go"), round(2, 3, "c.go")}, 0, 1, false},
		{"a round sent before the ship doesn't count", []BabysitRound{{N: 1, At: at.Add(-time.Hour), Pushed: true, Lines: 900, Files: []string{"z.go"}}}, 0, 0, false},
		{"a held change pushed later counts", []BabysitRound{{N: 1, At: at, Held: &HeldEdit{State: heldApplied, Files: []string{"ci.yml"}, Patch: "+x\n"}}}, 0, 1, false},
		{"a held change not pushed doesn't", []BabysitRound{{N: 1, At: at, Held: &HeldEdit{State: heldJudging, Files: []string{"ci.yml"}, Patch: "+x\n"}}}, 0, 0, false},
		{"a held whole change is counted as the runner measured it", []BabysitRound{{N: 1, At: at, Conflict: true, Measured: true, Files: []string{"c.go"}, Lines: 2, Held: &HeldEdit{State: heldApplied, All: true, Files: []string{"c.go"}, Patch: strings.Repeat("+main\n", 900)}}}, 0, 1, false},
		{"rounds before the last check don't count", []BabysitRound{round(1, 500, "z.go"), round(2, 1, "a.go")}, 1, 0, false},
		{"a round that pushed nothing doesn't count", []BabysitRound{{N: 1, At: at, Lines: 900, Files: []string{"z.go"}}}, 0, 0, false},
	} {
		m := measureRounds(c.rounds, at, c.after, ref)
		if len(m.added) != c.added || m.grew(ref) != c.grew {
			t.Errorf("%s: added %v lines %d grew %v", c.name, m.added, m.lines, m.grew(ref))
		}
	}
	if m := measureRounds([]BabysitRound{{N: 1, At: at, Pushed: true, Diff: "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1,2 @@\n-a\n+b\n+c\n--- a comment\n"}}, at, 0, ref); m.lines != 4 || len(m.unknown) != 0 {
		t.Errorf("a round with only its diff: lines %d unknown %v, want 4 (a removed line starting with -- counts) and known", m.lines, m.unknown)
	} else if !slices.Equal(m.added, []string{"x"}) {
		t.Errorf("a round with only its diff: added %v, want the file its diff names", m.added)
	}
	// What an unmeasured round given a conflict reports includes what it
	// merged: it counts for nothing, and the rounds after it still do.
	merged := BabysitRound{N: 1, At: at, Pushed: true, Conflict: true, Files: []string{"main.go"}, Lines: 5000}
	if m := measureRounds([]BabysitRound{merged, round(2, 60, "c.go")}, at, 0, ref); m.lines != 60 || !slices.Equal(m.added, []string{"c.go"}) || !slices.Equal(m.unknown, []int{1}) {
		t.Errorf("an unmeasured merge: lines %d added %v unknown %v", m.lines, m.added, m.unknown)
	}
	// A measured round that changed nothing of its own is known to be zero.
	nothing := BabysitRound{N: 1, At: at, Pushed: true, Measured: true, Diff: "diff --git a/main.go b/main.go\n@@ -1 +1 @@\n+x\n"}
	if m := measureRounds([]BabysitRound{nothing}, at, 0, ref); m.lines != 0 || len(m.added) != 0 || len(m.unknown) != 0 {
		t.Errorf("a merge alone: lines %d added %v unknown %v", m.lines, m.added, m.unknown)
	}
	// The minimum decides where the pull request is small.
	small := footprintAt{Lines: 20}
	if measureRounds([]BabysitRound{round(1, 25)}, at, 0, small).grew(small) || !measureRounds([]BabysitRound{round(1, 31)}, at, 0, small).grew(small) {
		t.Error("growth under the minimum counted, or over it didn't")
	}
}

// A round that spreads to new files gets a footprint check before the merge;
// what it names is round work and holds the merge, and it doesn't count as
// the pull request's audit.
func TestDriftGuardFootprintCheck(t *testing.T) {
	be, box, pr := footprintEnv(t)
	if r := be.reasons(7); !strings.Contains(r, "footprint check due") {
		t.Errorf("reasons before the check is asked for: %q", r)
	}
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	b := be.babysit()
	if !strings.Contains(b.Wait, "a footprint check") {
		t.Fatalf("no footprint check: %+v", b)
	}
	a, err := be.s.GetAudit(be.ctx, be.admin, be.auditID())
	if err != nil || a.Purpose != AuditFootprint || a.Target != "pr" {
		t.Fatalf("audit = %+v %v", a, err)
	}
	if !slices.Equal(a.Models, auditModelNames(footprintGatewayChain)) || a.Weakest != reviewFloorBar {
		t.Errorf("the check's models = %v weakest = %q, want %v at %q", a.Models, a.Weakest, auditModelNames(footprintGatewayChain), reviewFloorBar)
	}
	for _, want := range []string{"Check this pull request's footprint", "app/xlsx.go", "Task " + be.p.Key + "-", "+bounded the table", "only scope"} {
		if !strings.Contains(a.prompt, want) {
			t.Errorf("the check's prompt lacks %q:\n%s", want, a.prompt)
		}
	}
	if id, _, _ := be.s.newestAudit(be.ctx, pr.ID); id != 0 {
		t.Errorf("a footprint check counted as the audit")
	}
	if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || read {
		t.Error("a footprint check stood in for the head's audit")
	}
	be.step()
	if n := len(be.audits()); n != 1 {
		t.Errorf("%d checks", n)
	}
	be.endAudit(box, "done", [2]string{"medium", "XLSX export is beyond the task"})
	b = be.babysit()
	jobs := be.jobs()
	if b.Round != 2 || len(jobs) != 2 || len(b.Rounds[1].Findings) != 1 {
		t.Fatalf("after the check: %+v jobs %v", b, jobs)
	}
	if p := be.jobInput(jobs[1]).Prompt; !strings.Contains(p, "Changes beyond the task") || !strings.Contains(p, "XLSX export is beyond the task") {
		t.Errorf("the round's prompt:\n%s", p)
	}
	if r := be.reasons(7); !strings.Contains(r, "a footprint check, named 1 change beyond the task") {
		t.Errorf("the finding doesn't hold: %q", r)
	}
	if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{itoa64(a.ID) + ".1"}, State: "fixed", Note: "undid extra change"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if r := be.reasons(7); strings.Contains(r, "footprint") {
		t.Errorf("still held once fixed: %q", r)
	}
}

// footprintEnv is a babysat pull request for "Add a CSV export" whose first
// round pushed two files it didn't touch, with the LLM gateway set up
// and the admin's runner that sends audits to it.
func footprintEnv(t *testing.T) (*bsEnv, *Runner, *PullRequest) {
	t.Helper()
	be := newBabysitEnv(t)
	be.runnerOnline()
	taskGateway(t, be.s)
	box := be.runner(be.admin, "checkbox", func(r *RunnerRegistration) {
		yes := true
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	pr := be.openMine()
	be.task("Add a CSV export", "CSV only.")
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("no round: %+v", be.babysit())
	}
	be.finishPushing(jobs[0], true, []string{"app/xlsx.go", "app/xlsx_test.go"}, 40)
	be.pushMine("8888888bbbb")
	be.changes("8888888bbbb", "app/xlsx.go", "app/xlsx_test.go")
	return be, box, pr
}

// A footprint check that finds the rounds in scope posts nothing on the pull
// request (WP-867): its audit and the footprint record say it ran, and the
// merge goes on.
func TestDriftGuardFootprintInScopeIsQuiet(t *testing.T) {
	be, box, pr := footprintEnv(t)
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	id := be.auditID()
	be.endAudit(box, "done")
	if posted := strings.Join(be.sg.posted, "\n---\n"); strings.Contains(posted, "Footprint check") || strings.Contains(posted, "waypoint-audit") {
		t.Errorf("a clean footprint check was posted:\n%s", posted)
	}
	a, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil || a.Status != AuditDone || a.CommentURL != "" {
		t.Fatalf("audit = %+v %v", a, err)
	}
	fp := be.s.footprintOf(be.ctx, pr.ID)
	if len(fp.Checks) != 1 || fp.Checks[0].Audit != id || fp.Checks[0].Outcome != footprintAudited {
		t.Errorf("footprint = %+v", fp)
	}
	if r := be.reasons(7); strings.Contains(r, "footprint") {
		t.Errorf("a clean check holds the merge: %q", r)
	}
}

// Rounds that don't spread or grow it get no check, and a pull request
// shipped before the guard (no footprint) never does.
func TestDriftGuardFootprintNotForSmallRounds(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.openMine()
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	be.finish(be.jobs()[0], true)
	be.pushMine("8888888bbbb")
	be.changes("8888888bbbb")
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	if n := len(be.audits()); n != 0 {
		t.Errorf("a check for a round that kept to the files: %v", be.audits())
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET footprint = '' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.changes("8888888bbbb", "app/new.go")
	if why, _, _ := be.s.footprintDue(be.ctx, be.pr(7)); why != "" {
		t.Errorf("due with no ship footprint: %q", why)
	}
}

// botRun records a review run of the pull request in a state ("done" ends
// now).
func (be *bsEnv) botRun(status string) {
	be.t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, created_at, finished_at)
		VALUES ((SELECT min(id) FROM projects), ?, 'review', ?, ?, ?, ?)`, be.pr(7).ID, be.pr(7).HeadSHA, status, be.s.nowMS(),
		map[bool]any{true: be.s.nowMS(), false: nil}[status == "done"]); err != nil {
		be.t.Fatal(err)
	}
}

// footprintChecks are the footprint checks kept for the pull request.
func (be *bsEnv) footprintChecks() []footprintCheck {
	be.t.Helper()
	return be.s.footprintOf(be.ctx, be.pr(7).ID).Checks
}

// A review still going is no reason to ask for the footprint check: it
// usually ends in a round, and the round's push makes the audit stale. Once the
// run is over the check is asked (WP-1853).
func TestDriftGuardNoFootprintWhileAReviewRuns(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.botRun("running")
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	if n := len(be.audits()); n != 0 {
		t.Fatalf("audits = %v, want none while a review runs", be.audits())
	}
	if b := be.babysit(); !strings.Contains(b.Wait, "review") {
		t.Errorf("the wait is not the review's: %q", b.Wait)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE bot_runs SET status = 'done', finished_at = ?`, be.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	be.step()
	if n := len(be.audits()); n != 1 {
		t.Fatalf("audits = %v, want the check once the review is over", be.audits())
	}
	if c := be.footprintChecks(); len(c) != 1 || !c[0].Ahead {
		t.Errorf("checks = %+v, want one asked ahead", c)
	}
}

// The quiet period holds the merge, not the check: it starts beside it.
func TestDriftGuardFootprintInTheQuietPeriod(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.policy(MergePolicyInput{ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(10)})
	be.botRun("done")
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	if n := len(be.audits()); n != 1 {
		t.Fatalf("audits = %v, want the check asked in the quiet period; %+v", be.audits(), be.babysit())
	}
	if w := be.babysit().Wait; !strings.Contains(w, "quiet") {
		t.Errorf("the wait is not the quiet period's: %q", w)
	}
	be.step()
	if n := len(be.audits()); n != 1 {
		t.Errorf("asked again: %v", be.audits())
	}
}

// With a comment open that waits for a person, the check starts too.
func TestDriftGuardFootprintWithACommentOpen(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.sg.threads = humanThread()
	if _, err := be.s.syncReviewComments(be.ctx, be.pr(7)); err != nil {
		t.Fatal(err)
	}
	ref := be.comment("501").Ref
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{ref}, Verdict: "needs-person", Note: "A product call."}); err != nil {
		t.Fatal(err)
	}
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	if n := len(be.audits()); n != 1 {
		t.Fatalf("audits = %v, want the footprint check asked with a comment open", be.audits())
	}
}

// Not where the head is about to move: a head whose checks failed gets its
// round, and the check waits for the head that round makes.
func TestDriftGuardFootprintNotBesideARound(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.ci("8888888bbbb", CheckFailed)
	be.step()
	b := be.babysit()
	if b.Round != 2 || len(be.audits()) != 0 {
		t.Fatalf("round %d audits %v, want a round and no check", b.Round, be.audits())
	}
}

// A footprint audit that is going holds the merge, not the babysit: a comment
// that makes work gets its round while it runs, and with nothing else to do
// the babysit still says it waits for the check (WP-1853).
func TestDriftGuardFootprintAuditDoesNotHoldARound(t *testing.T) {
	be, _, pr := footprintEnv(t)
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	id := be.auditID()
	if g, going := be.s.auditGoing(be.ctx, pr.ID); !going || g != id {
		t.Fatalf("audit %d is not going: %d %v", id, g, going)
	}
	be.step()
	if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "footprint check") {
		t.Errorf("with nothing else to do: %s %q, want it waiting on the footprint check", b.State, b.Wait)
	}
	if r := be.reasons(7); !strings.Contains(r, "waiting for audit") {
		t.Errorf("the merge isn't held by the audit: %q", r)
	}
	be.sg.threads = humanThread()
	if _, err := be.s.syncReviewComments(be.ctx, be.pr(7)); err != nil {
		t.Fatal(err)
	}
	be.step()
	if b := be.babysit(); b.Round != 2 || len(be.jobs()) != 2 {
		t.Fatalf("no round for the comment while the footprint audit runs: round %d jobs %v %s %q", b.Round, be.jobs(), b.State, b.Wait)
	}
}

// A footprint audit asked for a head the pull request has left is stopped.
func TestDriftGuardStaleFootprintAuditIsCancelled(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	be.pushMine("9999999cccc")
	be.changes("9999999cccc", "app/xlsx.go", "app/xlsx_test.go", "app/pdf.go", "app/pdf_test.go")
	be.ci("9999999cccc", CheckSuccess)
	be.step()
	got := be.audits()
	if len(got) != 2 || !strings.HasSuffix(got[0], ":cancelled") || strings.HasSuffix(got[1], ":cancelled") {
		t.Fatalf("audits = %v, want the first cancelled and a second asked for the new head", got)
	}
}

// A stopped check is nothing to measure growth from: a push that changes
// only what it was asked about still gets one.
func TestDriftGuardCancelledCheckIsNoReference(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	c := be.footprintChecks()
	if len(c) != 1 {
		t.Fatalf("checks = %+v", c)
	}
	be.pushMine("9999999cccc")
	be.changes("9999999cccc", c[0].Paths...) // the same files, no bigger
	be.ci("9999999cccc", CheckSuccess)
	be.step()
	got := be.audits()
	if len(got) != 2 || !strings.HasSuffix(got[0], ":cancelled") || strings.HasSuffix(got[1], ":cancelled") {
		t.Fatalf("audits = %v, want the first cancelled and one for the new head", got)
	}
}

// A check asked ahead for a head that has since moved doesn't count toward
// the pull request's two: the late path still asks for the head it ends on,
// and ahead asks are capped.
func TestDriftGuardAheadChecksOfOldHeadsDontCount(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	more := []string{"app/xlsx.go", "app/xlsx_test.go"}
	for _, sha := range []string{"9999999cccc", "aaaaaaadddd"} {
		more = append(more, "app/"+sha+".go")
		be.pushMine(sha)
		be.changes(sha, more...)
		be.ci(sha, CheckSuccess)
		be.step()
	}
	c := be.footprintChecks()
	var ahead []bool
	for _, x := range c {
		ahead = append(ahead, x.Ahead)
	}
	if len(c) != 3 || !slices.Equal(ahead, []bool{true, true, false}) || !sameSHA(c[2].SHA, "aaaaaaadddd") {
		t.Fatalf("checks = %+v, want two asked ahead (the old heads) and the late one for the head", c)
	}
	if n := len(be.audits()); n != 3 {
		t.Errorf("audits = %v", be.audits())
	}
}

// A check asked ahead whose audit is still queued once the pull request is
// otherwise ready holds the merge for the queue wait from then, not from the
// ask: the babysit stamps the first time it sees it then.
func TestDriftGuardQueuedAheadCheckWaitsFromReady(t *testing.T) {
	be, _, pr := footprintEnv(t)
	be.policy(MergePolicyInput{ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(10)})
	be.botRun("done")
	be.ci("8888888bbbb", CheckSuccess)
	be.step() // the quiet period: the check is asked ahead
	if c := be.footprintChecks(); len(c) != 1 || !c[0].Ahead {
		t.Fatalf("checks = %+v", c)
	}
	// No runner takes it, and the queue wait passes before the babysit is ready.
	be.setClock(be.clockNow().Add(auditQueueWait + 5*time.Minute))
	if _, going := be.s.auditGoing(be.ctx, pr.ID); going {
		t.Fatal("the queued audit still counts as going")
	}
	be.step() // the babysit sees it queued: the wait starts here
	if fp := be.s.footprintOf(be.ctx, pr.ID); len(fp.Checks) != 1 || fp.Checks[0].Queued.IsZero() {
		t.Fatalf("not stamped: %+v", fp.Checks)
	}
	if r := be.reasons(7); !strings.Contains(r, "footprint check queued") {
		t.Fatalf("the merge isn't held by the queued check: %q", r)
	}
	// wp pr wait goes on waiting for it: reviewGoing no longer counts it.
	w, err := be.s.WaitPullRequest(be.ctx, be.agent, pr.ID, PRWaitInput{})
	if err != nil || w.Verdict != PRWaitWaiting || !strings.Contains(w.Why, "footprint check queued") {
		t.Errorf("wait = %+v %v", w, err)
	}
	be.setClock(be.clockNow().Add(auditQueueWait - time.Minute))
	if r := be.reasons(7); !strings.Contains(r, "footprint check queued") {
		t.Errorf("released early: %q", r)
	}
	be.setClock(be.clockNow().Add(2 * time.Minute))
	if r := be.reasons(7); strings.Contains(r, "footprint") {
		t.Errorf("held past the queue wait: %q", r)
	}
}

// An ahead check the babysit never stamped (it rests, or was set off) stops
// holding the merge once it is older than an audit may take.
func TestDriftGuardUnstampedAheadCheckStopsHolding(t *testing.T) {
	be, _, _ := footprintEnv(t)
	be.policy(MergePolicyInput{ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(10)})
	be.botRun("done")
	be.ci("8888888bbbb", CheckSuccess)
	be.step() // asked ahead
	be.setClock(be.clockNow().Add(auditWaitMax - time.Minute))
	if r := be.reasons(7); !strings.Contains(r, "footprint check queued") {
		t.Fatalf("not held while unstamped: %q", r)
	}
	be.setClock(be.clockNow().Add(2 * time.Minute))
	if r := be.reasons(7); strings.Contains(r, "footprint") {
		t.Errorf("held for good by an unstamped check: %q", r)
	}
}

// An ahead ask that can't be made (nobody's runner) records nothing: the head
// stays unseen and the late path decides, as it always did.
func TestDriftGuardAheadSkipIsNotRecorded(t *testing.T) {
	be, _, pr := footprintEnv(t)
	be.policy(MergePolicyInput{ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(10)})
	be.botRun("done")
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET author = '' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	if c := be.footprintChecks(); len(c) != 0 {
		t.Fatalf("the ahead ask recorded %+v", c)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET author = ? WHERE id = ?`, be.admin.User.Username, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(11 * time.Minute))
	be.step()
	if c := be.footprintChecks(); len(c) != 1 || c[0].Outcome != footprintAudited {
		t.Errorf("checks = %+v, want the audit asked now", c)
	}
}

// sizedDiff is the forge's diff of the pull request at sha: lines added in
// the first path, and one changed line in each of the others.
func (be *bsEnv) sizedDiff(sha string, lines int, paths ...string) {
	be.t.Helper()
	var d strings.Builder
	for i, p := range paths {
		n := 1
		if i == 0 {
			n = lines
		}
		fmt.Fprintf(&d, "diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1,%[2]d @@\n", p, n)
		d.WriteString(strings.Repeat("+x\n", n))
	}
	be.sg.mu.Lock()
	be.sg.diffs[sha] = d.String()
	be.sg.mu.Unlock()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET files_sha = '' WHERE id = ?`, be.pr(7).ID); err != nil {
		be.t.Fatal(err)
	}
}

// shippedEnv is a babysat pull request that shipped touching app/login.go
// with shipLines lines, whose first round (its job is returned) is out.
func shippedEnv(t *testing.T, shipLines int) (*bsEnv, int64) {
	t.Helper()
	be := newBabysitEnv(t)
	be.runnerOnline()
	taskGateway(t, be.s)
	pr := be.openMine()
	be.task("Add a CSV export", "CSV only.")
	be.sizedDiff("7777777aaaa", shipLines, "app/login.go")
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("no round: %+v", be.babysit())
	}
	if fp := be.s.footprintOf(be.ctx, pr.ID); fp.Ship == nil || fp.Ship.Lines != shipLines || !slices.Equal(fp.Ship.Paths, []string{"app/login.go"}) {
		t.Fatalf("ship = %+v", fp.Ship)
	}
	return be, jobs[0]
}

// footprintWhy is why a check is due at the head, "" when none is.
func (be *bsEnv) footprintWhy() string {
	be.t.Helper()
	why, _, err := be.s.footprintDue(be.ctx, be.pr(7))
	if err != nil {
		be.t.Fatal(err)
	}
	return why
}

// What main gained while the forge's merge base was stale is not the rounds'
// doing: a round that pushed 5 lines in a file the pull request had owes no
// check however big the forge says the pull request grew (WP-1939, #590).
func TestFootprintIgnoresWhatMainGained(t *testing.T) {
	be, job := shippedEnv(t, 100)
	be.finishPushing(job, true, []string{"app/login.go"}, 5)
	be.pushMine("8888888bbbb")
	paths := []string{"app/login.go"}
	for i := range 80 {
		paths = append(paths, fmt.Sprintf("main/moved%d.go", i))
	}
	be.sizedDiff("8888888bbbb", 50000, paths...)
	if why := be.footprintWhy(); why != "" {
		t.Errorf("due for what main gained: %q", why)
	}
	pr := be.pr(7)
	be.s.loadPRFiles(be.ctx, pr)
	if len(pr.files) != 81 {
		t.Errorf("the forge's files weren't the jump the test needs: %d", len(pr.files))
	}
}

// The runner's own measure of a round is the one kept: what it merged is in
// its files, and counts for nothing (WP-1939).
func TestFootprintKeepsTheRunnersOwnMeasure(t *testing.T) {
	be, job := shippedEnv(t, 100)
	be.finishRound(job, map[string]any{"files": []string{"app/login.go", "main/moved.go"}, "own_files": []string{"app/login.go"}, "lines": 2,
		"diff": "diff --git a/main/moved.go b/main/moved.go\n@@ -1 +1 @@\n" + strings.Repeat("+x\n", 500)})
	be.pushMine("8888888bbbb")
	if r := be.babysit().Rounds[0]; !r.Measured || r.Lines != 2 || !slices.Equal(r.Files, []string{"app/login.go"}) {
		t.Errorf("round = %+v", r)
	}
	if why := be.footprintWhy(); why != "" {
		t.Errorf("due for what the round merged: %q", why)
	}
}

// A check recorded before rounds were numbered on it, or by an earlier
// babysit, covers the rounds sent before it and no later ones.
func TestFootprintCheckOfAnotherBabysitCoversByTime(t *testing.T) {
	for name, edit := range map[string]func(*footprintCheck){
		"recorded before WP-1939": func(c *footprintCheck) { c.Round, c.Babysit = 0, 0 },
		"an earlier babysit's":    func(c *footprintCheck) { c.Round, c.Babysit = 9, c.Babysit+100 },
	} {
		be, box, pr := footprintEnv(t)
		be.ci("8888888bbbb", CheckSuccess)
		be.step()
		be.endAudit(box, "done")
		fp := be.s.footprintOf(be.ctx, pr.ID)
		edit(&fp.Checks[0])
		be.s.saveFootprint(be.ctx, pr.ID, fp)
		b := be.babysit()
		later := BabysitRound{N: 2, At: fp.Checks[0].At.Add(time.Second), Pushed: true, Measured: true, Files: []string{"app/more.go"}, Lines: 1}
		b.Rounds[0].At = fp.Checks[0].At.Add(-time.Second)
		b.Rounds = append(b.Rounds[:1], later)
		head := be.pr(7)
		head.HeadSHA = "9999999cccc"
		_, why, due, err := be.s.footprintNow(be.ctx, b, head)
		if err != nil || !due || why != "its fix-up rounds touched 1 new file" {
			t.Errorf("%s: due %v why %q err %v", name, due, why, err)
		}
	}
}

func TestFootprintDueForANewFileOfARound(t *testing.T) {
	be, job := shippedEnv(t, 100)
	be.finishPushing(job, true, []string{"app/login.go", "app/export.go"}, 5)
	be.pushMine("8888888bbbb")
	be.sizedDiff("8888888bbbb", 104, "app/login.go", "app/export.go")
	if why := be.footprintWhy(); !strings.Contains(why, "its fix-up rounds touched 1 new file") {
		t.Errorf("why = %q", why)
	}
}

func TestFootprintDueForALotOfLinesInRounds(t *testing.T) {
	for _, c := range []struct {
		name      string
		lines     int
		netLines  int
		rewrite   bool
		due       bool
		wantLines int
	}{
		{"growth", 200, 300, false, true, 200},
		{"in-place rewrite", 200, 100, true, true, 100},
		{"below min lines", 20, 120, false, false, 0},
		{"below half of ref", 40, 140, false, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			be, job := shippedEnv(t, 100)
			be.finishPushing(job, true, []string{"app/login.go"}, c.lines)
			be.pushMine("8888888bbbb")
			if c.rewrite {
				be.sg.mu.Lock()
				be.sg.diffs["8888888bbbb"] = fmt.Sprintf("diff --git a/app/login.go b/app/login.go\n--- a/app/login.go\n+++ b/app/login.go\n@@ -1 +1,%d @@\n%s", c.netLines, strings.Repeat("+rewritten\n", c.netLines))
				be.sg.mu.Unlock()
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET files_sha = '' WHERE id = ?`, be.pr(7).ID); err != nil {
					t.Fatal(err)
				}
			} else {
				be.sizedDiff("8888888bbbb", c.netLines, "app/login.go")
			}
			why := be.footprintWhy()
			want := fmt.Sprintf("its fix-up rounds changed %d lines (it was 100 before them)", c.wantLines)
			if (why != "") != c.due || c.due && !strings.Contains(why, want) {
				t.Errorf("%d lines (net %d): why = %q, want %q", c.lines, c.netLines, why, want)
			}
		})
	}

	t.Run("successive in-place rewrites stay due", func(t *testing.T) {
		// Audit 5568.2: an in-place rewrite of a 100-line PR must not inflate
		// fp.next.Lines to 200 and suppress a second 100-line rewrite.
		be, box, pr := footprintEnv(t)
		be.sizedDiff("7777777aaaa", 100, "app/login.go")
		// Reset ship footprint and round 1 so round 1 is a 100-line in-place rewrite.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET footprint = '', files_sha = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.loadPRFiles(be.ctx, pr)
		fp := prFootprint{Ship: &footprintShip{
			footprintAt: footprintAt{SHA: "7777777aaaa", Paths: pr.files, Lines: 100, FileHashes: maps.Clone(pr.fileHashes), FileChanges: maps.Clone(pr.fileChanges)},
			Known:       true, At: be.clockNow().Add(-time.Hour),
		}}
		be.s.saveFootprint(be.ctx, pr.ID, fp)
		b := be.babysit()
		b.Rounds = []BabysitRound{{N: 1, SHA: "7777777aaaa", At: be.clockNow().Add(-time.Minute), Pushed: true, Measured: true, Files: []string{"app/login.go"}, FileLines: map[string]int{"app/login.go": 100}, Lines: 100}}
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.sg.mu.Lock()
		be.sg.diffs["8888888bbbb"] = fmt.Sprintf("diff --git a/app/login.go b/app/login.go\n--- a/app/login.go\n+++ b/app/login.go\n@@ -1 +1,100 @@\n%s", strings.Repeat("+rewrite1\n", 100))
		be.sg.mu.Unlock()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = '8888888bbbb', files_sha = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.ci("8888888bbbb", CheckSuccess)
		be.step()
		// Emit a finding so the PR stays open for the second rewrite instead of
		// auto-merging right after the first footprint check finishes.
		be.endAudit(box, "done", [2]string{"medium", "Rewrite beyond task"})
		checks := be.footprintChecks()
		if len(checks) != 1 || checks[0].Lines != 100 {
			t.Fatalf("after first 100-line rewrite: checks = %+v, want Lines=100", checks)
		}

		// Second round rewrites the same 100 lines again on a new head.
		b = be.babysit()
		b.Rounds = append(b.Rounds, BabysitRound{N: 2, SHA: "8888888bbbb", At: be.clockNow(), Pushed: true, Measured: true, Files: []string{"app/login.go"}, FileLines: map[string]int{"app/login.go": 100}, Lines: 100})
		raw, _ = json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 2, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.sg.mu.Lock()
		be.sg.diffs["9999999cccc"] = fmt.Sprintf("diff --git a/app/login.go b/app/login.go\n--- a/app/login.go\n+++ b/app/login.go\n@@ -1 +1,100 @@\n%s", strings.Repeat("+rewrite2\n", 100))
		be.sg.mu.Unlock()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = '9999999cccc', files_sha = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		if why := be.footprintWhy(); !strings.Contains(why, "its fix-up rounds changed 100 lines (it was 100 before them)") {
			t.Fatalf("second in-place rewrite not due: why = %q", why)
		}
	})
}

// A check measures from the round it covered: a later round's small push
// owes none, its new file does, and two late checks are all a pull request
// gets.
func TestFootprintCountsRoundsAfterTheLastCheck(t *testing.T) {
	be, box, _ := footprintEnv(t)
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	be.endAudit(box, "done", [2]string{"medium", "XLSX export is beyond the task"})
	c := be.footprintChecks()
	if len(c) != 1 || c[0].Round != 1 || !slices.Contains(c[0].Paths, "app/xlsx.go") {
		t.Fatalf("checks = %+v", c)
	}
	// Round 2 is the check's finding, round 3 comes of a red check on its head.
	jobs := be.jobs()
	if len(jobs) != 2 {
		t.Fatalf("no round for the finding: %+v", be.babysit())
	}
	be.finishPushing(jobs[1], true, []string{"app/xlsx.go"}, 5)
	be.pushMine("9999999cccc")
	be.sizedDiff("9999999cccc", 3, "app/login.go")
	if why := be.footprintWhy(); why != "" {
		t.Fatalf("due again for a small push in a file the check saw: %q", why)
	}
	be.ci("9999999cccc", CheckFailed)
	jobs = be.jobs()
	if len(jobs) != 3 {
		t.Fatalf("no round for the red check: %+v", be.babysit())
	}
	be.finishPushing(jobs[2], true, []string{"app/more.go"}, 5)
	be.pushMine("aaaaaaadddd")
	// Net diff at aaaaaaadddd reflects the 12 lines at check #1 plus round 2's
	// 5 lines in app/xlsx.go and round 3's 5 lines in app/more.go (22 total).
	be.fileSizedDiff("aaaaaaadddd", map[string]int{"app/login.go": 12, "app/xlsx.go": 5, "app/more.go": 5})
	if why := be.footprintWhy(); !strings.Contains(why, "touched 1 new file") {
		t.Fatalf("not due for a new file after the check: %q", why)
	}
	be.ci("aaaaaaadddd", CheckSuccess)
	be.step()
	first := c[0].Lines
	c = be.footprintChecks()
	if len(c) != 2 || c[1].Round != 3 || !slices.Contains(c[1].Paths, "app/more.go") || c[1].Lines != first+10 {
		t.Fatalf("checks = %+v", c)
	}
	be.endAudit(box, "done")
	// The cap counts checks asked late; one asked ahead for a head since left
	// doesn't use it up.
	fp := be.s.footprintOf(be.ctx, be.pr(7).ID)
	for i := range fp.Checks {
		fp.Checks[i].Ahead = false
	}
	be.s.saveFootprint(be.ctx, be.pr(7).ID, fp)
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: 4, At: c[1].At.Add(time.Second), Pushed: true, Measured: true, Files: []string{"app/last.go"}, Lines: 500})
	head := be.pr(7)
	head.HeadSHA = "bbbbbbbeeee"
	if _, why, due, err := be.s.footprintNow(be.ctx, b, head); due || err != nil {
		t.Errorf("a third check: %q %v", why, err)
	}
}

// A round that reported neither files nor a diff can't be measured: it owes
// no check, that is logged once, and a later round is still measured.
func TestFootprintFailsOpenForARoundThatReportedNothing(t *testing.T) {
	be, job := shippedEnv(t, 100)
	logs := new(strings.Builder)
	be.s.log = slog.New(slog.NewTextHandler(logs, nil))
	be.finishRound(job, nil)
	be.pushMine("8888888bbbb")
	be.sizedDiff("8888888bbbb", 5000, "app/login.go", "app/new.go")
	for range 3 {
		if why := be.footprintWhy(); why != "" {
			t.Fatalf("due for a round that reported nothing: %q", why)
		}
	}
	if n := strings.Count(logs.String(), "footprint not measured"); n != 1 {
		t.Errorf("logged %d times, want once:\n%s", n, logs)
	}
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: 2, At: b.Rounds[0].At, Pushed: true, Measured: true, Files: []string{"app/new.go"}, Lines: 1})
	if _, why, due, err := be.s.footprintNow(be.ctx, b, be.pr(7)); !due || err != nil {
		t.Errorf("a later round isn't measured: %q %v", why, err)
	}
}

// finishRound ends a round's job as pushed, with more in its result.
func (be *bsEnv) finishRound(job int64, more map[string]any) {
	be.t.Helper()
	res := map[string]any{"pushed": true, "commits": []string{"abc"}, "commit": "abc1234", "answer": "Round over."}
	maps.Copy(res, more)
	raw, _ := json.Marshal(res)
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, job, "done", nil, raw, "") }); err != nil {
		be.t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
}

// WP-2642: intermediate round churn that was later reverted (or already landed
// on base) is absent from the pull request's net diff at HEAD and must neither
// trigger a footprint check nor appear as added files in a footprint prompt.
func TestFootprintSkipsRevertedRoundChurn(t *testing.T) {
	reverted := []string{"deploy/docker/warm-opencode.sh", "tests/compat/config.yaml", "internal/config/golden_test.go"}
	setupChurn := func(t *testing.T) *bsEnv {
		t.Helper()
		be := newBabysitEnv(t)
		be.runnerOnline()
		taskGateway(t, be.s)
		be.runner(be.admin, "checkbox", func(r *RunnerRegistration) {
			yes := true
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		be.task("Bump @tanstack/react-query", "Update @tanstack/react-query from 5.108.8 to 5.108.9.")
		be.sizedDiff("7777777aaaa", 17, "web/package.json", "web/package-lock.json")
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		if len(jobs) != 1 {
			t.Fatalf("no round: %+v", be.babysit())
		}
		// Round 1 touches unrelated files to work around broken CI on main.
		be.finishPushing(jobs[0], true, reverted, 200)
		be.pushMine("8888888bbbb")
		be.sizedDiff("8888888bbbb", 215, append([]string{"web/package.json", "web/package-lock.json"}, reverted...)...)

		// Round 2 reverts those unrelated files (or merges main which already landed
		// them): the net PR diff against main is back to only web/package*.json (18 lines).
		be.ci("8888888bbbb", CheckFailed)
		jobs = be.jobs()
		if len(jobs) != 2 {
			t.Fatalf("no round 2: %+v", be.babysit())
		}
		be.finishPushing(jobs[1], true, reverted, 200)
		be.pushMine("9999999cccc")
		be.sizedDiff("9999999cccc", 17, "web/package.json", "web/package-lock.json")
		return be
	}

	t.Run("full revert triggers no footprint check and logs scoping once", func(t *testing.T) {
		be := setupChurn(t)
		logs := new(strings.Builder)
		be.s.log = slog.New(slog.NewTextHandler(logs, nil))
		// Clear the once-per-head log marker written during setupChurn's pushMine
		// so we observe the fresh structured log on the first footprintWhy call
		// and verify the second call does not duplicate it.
		be.s.footprintUnknown.Delete(fmt.Sprintf("scoped:%d:%s", be.pr(7).ID, "9999999cccc"))
		if why := be.footprintWhy(); why != "" {
			t.Fatalf("footprint check due on reverted round churn: %q", why)
		}
		if why := be.footprintWhy(); why != "" {
			t.Fatalf("second check unexpectedly due: %q", why)
		}
		if n := strings.Count(logs.String(), "footprint scoped to the net diff"); n != 1 {
			t.Errorf("scoped log count = %d, want 1:\n%s", n, logs)
		}
		if !strings.Contains(logs.String(), "suppressed=true") {
			t.Errorf("scoped log missing suppressed=true:\n%s", logs)
		}
		be.ci("9999999cccc", CheckSuccess)
		be.step()
		if got := be.audits(); len(got) != 0 {
			t.Fatalf("queued footprint audit despite clean net diff: %v", got)
		}
	})

	t.Run("mixed-file round with reverted unrelated files triggers no footprint check", func(t *testing.T) {
		// Audit 5415.1: round 1 touches web/package.json alongside unrelated
		// files (200 lines total); round 2 reverts the unrelated files so the
		// net diff remains 17 lines on web/package.json and web/package-lock.json.
		be := newBabysitEnv(t)
		be.runnerOnline()
		taskGateway(t, be.s)
		pr := be.openMine()
		be.task("Bump @tanstack/react-query", "Update @tanstack/react-query.")
		be.fileSizedDiff("7777777aaaa", map[string]int{"web/package.json": 9, "web/package-lock.json": 8})
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		be.finishPushing(jobs[0], true, append([]string{"web/package.json"}, reverted...), 200)
		be.pushMine("8888888bbbb")
		be.sizedDiff("8888888bbbb", 215, append([]string{"web/package.json", "web/package-lock.json"}, reverted...)...)
		be.ci("8888888bbbb", CheckFailed)
		jobs = be.jobs()
		be.finishPushing(jobs[1], true, reverted, 198)
		be.pushMine("9999999cccc")
		be.fileSizedDiff("9999999cccc", map[string]int{"web/package.json": 9, "web/package-lock.json": 8})
		if why := be.footprintWhy(); why != "" {
			t.Fatalf("mixed-file reverted churn triggered footprint check: %q", why)
		}
	})

	t.Run("in-file add and revert within small PR triggers no footprint check", func(t *testing.T) {
		// Audit 5415.1: round 1 adds 200 lines to web/package.json and round 2
		// reverts them; final net diff remains 17 lines.
		be := newBabysitEnv(t)
		be.runnerOnline()
		taskGateway(t, be.s)
		pr := be.openMine()
		be.task("Bump @tanstack/react-query", "Update @tanstack/react-query.")
		be.fileSizedDiff("7777777aaaa", map[string]int{"web/package.json": 9, "web/package-lock.json": 8})
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		be.finishPushing(jobs[0], true, []string{"web/package.json"}, 200)
		be.pushMine("8888888bbbb")
		be.fileSizedDiff("8888888bbbb", map[string]int{"web/package.json": 209, "web/package-lock.json": 8})
		be.ci("8888888bbbb", CheckFailed)
		jobs = be.jobs()
		be.finishPushing(jobs[1], true, []string{"web/package.json"}, 200)
		be.pushMine("9999999cccc")
		be.fileSizedDiff("9999999cccc", map[string]int{"web/package.json": 9, "web/package-lock.json": 8})
		if why := be.footprintWhy(); why != "" {
			t.Fatalf("in-file reverted churn triggered footprint check: %q", why)
		}
	})

	t.Run("older cached prFiles without per-file counts falls back to net total", func(t *testing.T) {
		be := setupChurn(t)
		// Rewrite the last round so it touched web/package.json (surviving) plus
		// reverted files, and seed a legacy pull_requests.files cache row with
		// Additions+Deletions=98 and no file_lines key. The total is over
		// footprintMinLines so that a lost fallback (a cap of 0) shows.
		b := be.babysit()
		b.Rounds[0].Files = append([]string{"web/package.json"}, reverted...)
		rawRounds, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(rawRounds)}); err != nil {
			t.Fatal(err)
		}
		legacyCache := `{"paths":["web/package.json","web/package-lock.json"],"additions":90,"deletions":8}`
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET files = ?, files_sha = '9999999cccc' WHERE id = ?`, legacyCache, be.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		if why := be.footprintWhy(); !strings.HasSuffix(why, "its fix-up rounds changed 98 lines (it was 18 before them)") {
			t.Fatalf("legacy cached prFiles why = %q, want the rounds capped at the net total", why)
		}
	})

	t.Run("unreadable net diff leaves the rounds' own measure", func(t *testing.T) {
		be := setupChurn(t)
		be.sg.mu.Lock()
		be.sg.diffErr = map[string]error{"9999999cccc": errDiffTooLarge}
		be.sg.mu.Unlock()
		if why := be.footprintWhy(); !strings.Contains(why, "touched 3 new files") || !strings.Contains(why, "changed 400 lines") {
			t.Fatalf("why = %q, want the rounds' unscoped churn", why)
		}
	})

	t.Run("partial revert scopes check and prompt to net diff files only", func(t *testing.T) {
		be := setupChurn(t)
		be.ci("9999999cccc", CheckFailed)
		jobs := be.jobs()
		if len(jobs) != 3 {
			t.Fatalf("no round 3: %+v", be.babysit())
		}
		be.finishPushing(jobs[2], true, []string{"web/extra.ts"}, 5)
		be.pushMine("aaaaaaadddd")
		be.sizedDiff("aaaaaaadddd", 21, "web/package.json", "web/package-lock.json", "web/extra.ts")

		why := be.footprintWhy()
		if !strings.Contains(why, "touched 1 new file") || strings.Contains(why, "changed ") {
			t.Fatalf("partial revert why = %q, want only 1 new file (not reverted churn)", why)
		}
		be.ci("aaaaaaadddd", CheckSuccess)
		be.step()
		if len(be.audits()) != 1 {
			t.Fatalf("audits = %v, want 1 footprint audit for web/extra.ts", be.audits())
		}
		a, err := be.s.GetAudit(be.ctx, be.admin, be.auditID())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(a.prompt, "web/extra.ts") || !strings.Contains(a.prompt, "ignore any edit from an earlier fix-up round that was later reverted") {
			t.Errorf("footprint prompt missing web/extra.ts or revert guidance:\n%s", a.prompt)
		}
		for _, gone := range reverted {
			if strings.Contains(a.prompt, "- "+gone) {
				t.Errorf("footprint prompt still listed reverted file %q as added:\n%s", gone, a.prompt)
			}
		}
	})

	t.Run("reverted unrelated rounds plus small edit to large shipped file triggers no check", func(t *testing.T) {
		// Audit 5463.1 case 1: Rounds 1-2 add and revert 200 lines solely in
		// unrelated files; Round 3 makes a 1-line edit to a 100-line shipped
		// file. Dead rounds must not pool their line totals into app/login.go.
		be := newBabysitEnv(t)
		be.runnerOnline()
		taskGateway(t, be.s)
		pr := be.openMine()
		be.task("Harden login flow", "Fix session token expiry in app/login.go.")
		be.fileSizedDiff("7777777aaaa", map[string]int{"app/login.go": 100})
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		be.finishPushing(jobs[0], true, reverted, 200)
		be.pushMine("8888888bbbb")
		be.fileSizedDiff("8888888bbbb", map[string]int{"app/login.go": 100, reverted[0]: 200})

		be.ci("8888888bbbb", CheckFailed)
		jobs = be.jobs()
		be.finishPushing(jobs[1], true, reverted, 200)
		be.pushMine("9999999cccc")
		be.fileSizedDiff("9999999cccc", map[string]int{"app/login.go": 100})

		be.ci("9999999cccc", CheckFailed)
		jobs = be.jobs()
		be.finishPushing(jobs[2], true, []string{"app/login.go"}, 1)
		be.pushMine("aaaaaaadddd")
		be.fileSizedDiff("aaaaaaadddd", map[string]int{"app/login.go": 101})

		if why := be.footprintWhy(); why != "" {
			t.Fatalf("dead rounds + 1-line edit to 100-line shipped file triggered footprint check: %q", why)
		}
	})

	t.Run("mixed-file round editing large shipped file by 1 line plus reverted unrelated files triggers no check", func(t *testing.T) {
		// Audit 5463.1 case 2 & c11004: PR ships with 100 lines in app/login.go,
		// a non-round/external push adds 60 lines (so changedSince=61 > half of
		// ref), Round 1 edits app/login.go by 1 line alongside 199 lines in
		// unrelated files (with full r.Diff), and Round 2 reverts the unrelated
		// files. Per-file r.Diff parsing isolates the 1 line; dropping r.Diff
		// triggers the check (61 lines).
		be := newBabysitEnv(t)
		be.runnerOnline()
		taskGateway(t, be.s)
		pr := be.openMine()
		be.task("Harden login flow", "Fix session token expiry in app/login.go.")
		be.fileSizedDiff("7777777aaaa", map[string]int{"app/login.go": 100})
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		mixedDiff := "diff --git a/app/login.go b/app/login.go\n--- a/app/login.go\n+++ b/app/login.go\n@@ -1 +1,2 @@\n+fix\n" +
			"diff --git a/" + reverted[0] + " b/" + reverted[0] + "\n--- a/" + reverted[0] + "\n+++ b/" + reverted[0] + "\n@@ -1 +1,199 @@\n" + strings.Repeat("+tmp\n", 199)
		be.finishRound(jobs[0], map[string]any{
			"files":     []string{"app/login.go", reverted[0]},
			"own_files": []string{"app/login.go", reverted[0]},
			"lines":     200,
			"diff":      mixedDiff,
		})
		be.pushMine("8888888bbbb")
		be.fileSizedDiff("8888888bbbb", map[string]int{"app/login.go": 161, reverted[0]: 199})

		be.ci("8888888bbbb", CheckFailed)
		jobs = be.jobs()
		be.finishPushing(jobs[1], true, []string{reverted[0]}, 199)
		be.pushMine("9999999cccc")
		be.fileSizedDiff("9999999cccc", map[string]int{"app/login.go": 161})

		if why := be.footprintWhy(); why != "" {
			t.Fatalf("mixed-file round with 1 surviving line triggered footprint check: %q", why)
		}
		// Prove r.Diff per-file parsing is what suppressed it (not changedSince alone).
		b := be.babysit()
		b.Rounds[0].Diff = ""
		rawRounds, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(rawRounds)}); err != nil {
			t.Fatal(err)
		}
		if why := be.footprintWhy(); !strings.Contains(why, "changed 61 lines") {
			t.Fatalf("without r.Diff, expected legacy cap (61 lines) to trigger check, got %q", why)
		}
	})

	t.Run("mixed-file round using runner own_file_lines with truncated diff triggers no check", func(t *testing.T) {
		// Even when r.Diff is absent or truncated and app/login.go also gained
		// 60 lines outside rounds (changedSince=61), per-file counts recorded by
		// the runner (own_file_lines -> BabysitRound.FileLines) isolate the
		// 1 surviving line in app/login.go from the 199 reverted lines.
		be := newBabysitEnv(t)
		be.runnerOnline()
		taskGateway(t, be.s)
		pr := be.openMine()
		be.task("Harden login flow", "Fix session token expiry in app/login.go.")
		be.fileSizedDiff("7777777aaaa", map[string]int{"app/login.go": 100})
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		be.finishRound(jobs[0], map[string]any{
			"files":          []string{"app/login.go", reverted[0]},
			"own_files":      []string{"app/login.go", reverted[0]},
			"own_file_lines": map[string]int{"app/login.go": 1, reverted[0]: 199},
			"lines":          200,
		})
		be.pushMine("8888888bbbb")
		be.fileSizedDiff("8888888bbbb", map[string]int{"app/login.go": 161, reverted[0]: 199})

		be.ci("8888888bbbb", CheckFailed)
		jobs = be.jobs()
		be.finishRound(jobs[1], map[string]any{
			"files":          []string{reverted[0]},
			"own_files":      []string{reverted[0]},
			"own_file_lines": map[string]int{reverted[0]: 199},
			"lines":          199,
		})
		be.pushMine("9999999cccc")
		be.fileSizedDiff("9999999cccc", map[string]int{"app/login.go": 161})

		if why := be.footprintWhy(); why != "" {
			t.Fatalf("own_file_lines mixed-file round with 1 surviving line triggered footprint check: %q", why)
		}
		// Audit 5492.4 / c11004: verify the runner's own_file_lines reached
		// BabysitRound.FileLines and that dropping FileLines makes the legacy
		// fallback trigger a footprint check (so the test genuinely guards
		// own_file_lines wiring even with changedSince active).
		b := be.babysit()
		if got := b.Rounds[0].FileLines["app/login.go"]; got != 1 {
			t.Fatalf("Rounds[0].FileLines = %v, want app/login.go=1", b.Rounds[0].FileLines)
		}
		b.Rounds[0].FileLines = nil
		rawRounds, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(rawRounds)}); err != nil {
			t.Fatal(err)
		}
		if why := be.footprintWhy(); !strings.Contains(why, "changed 61 lines") {
			t.Fatalf("without FileLines, expected legacy fallback to trigger check (61 lines), got %q", why)
		}
	})

	t.Run("in-file add and revert inside large shipped file triggers no check", func(t *testing.T) {
		// Audit 5488.1 / 5528.1: round 1 adds 200 temporary lines (plus keep
		// surviving lines) to 100-line shipped app/login.go; round 2 reverts
		// the 200 temporary lines. Neither full revert (keep=0) nor a small
		// surviving edit (keep=1) should trigger a footprint check.
		for _, keep := range []int{0, 1} {
			t.Run(fmt.Sprintf("keep=%d", keep), func(t *testing.T) {
				be := newBabysitEnv(t)
				be.runnerOnline()
				taskGateway(t, be.s)
				pr := be.openMine()
				be.task("Harden login flow", "Fix session token expiry in app/login.go.")
				be.fileSizedDiff("7777777aaaa", map[string]int{"app/login.go": 100})
				be.start(pr)
				be.ci("7777777aaaa", CheckFailed)
				jobs := be.jobs()
				be.finishPushing(jobs[0], true, []string{"app/login.go"}, 200+keep)
				be.pushMine("8888888bbbb")
				be.fileSizedDiff("8888888bbbb", map[string]int{"app/login.go": 300 + keep})

				be.ci("8888888bbbb", CheckFailed)
				jobs = be.jobs()
				be.finishPushing(jobs[1], true, []string{"app/login.go"}, 200)
				be.pushMine("9999999cccc")
				be.fileSizedDiff("9999999cccc", map[string]int{"app/login.go": 100 + keep})

				if why := be.footprintWhy(); why != "" {
					t.Fatalf("in-file revert (keep=%d) in 100-line shipped file triggered footprint check: %q", keep, why)
				}
			})
		}
	})
}

// Audit 5492.3 & 5528.1: prFiles and prFootprint JSON must stay strictly
// bounded even on a 100,000-line lockfile or renamed diff, while smallest-first
// admission still keeps normal source files in FileChanges.
func TestPRFilesAndFootprintJSONStayBoundedOnLargeDiff(t *testing.T) {
	var d strings.Builder
	d.WriteString("diff --git a/web/package-lock.json b/web/package-lock.json\n--- a/web/package-lock.json\n+++ b/web/package-lock.json\n@@ -1 +1,100000 @@\n")
	d.WriteString(strings.Repeat("+  \"version\": \"1.0.0\",\n", 100000))
	d.WriteString("diff --git a/old/gen.txt b/new/gen.txt\nrename from old/gen.txt\nrename to new/gen.txt\n--- a/old/gen.txt\n+++ b/new/gen.txt\n@@ -1 +1,1000 @@\n")
	d.WriteString(strings.Repeat("+generated\n", 1000))
	d.WriteString("diff --git a/app/login.go b/app/login.go\n--- a/app/login.go\n+++ b/app/login.go\n@@ -1 +1,100 @@\n")
	d.WriteString(strings.Repeat("+line\n", 100))

	pf := diffFiles(d.String())
	if pf.Additions != 101100 || pf.FileLines["web/package-lock.json"] != 100000 || pf.FileLines["app/login.go"] != 100 {
		t.Fatalf("unexpected counts: adds=%d fileLines=%v", pf.Additions, pf.FileLines)
	}
	if _, hasLock := pf.FileChanges["web/package-lock.json"]; hasLock {
		t.Fatalf("100k-line lockfile must be omitted from FileChanges")
	}
	if pf.FileHashes["web/package-lock.json"] == "" {
		t.Fatalf("100k-line lockfile must still keep its O(1) FileHashes digest")
	}
	if pf.FileChanges["app/login.go"] == "" {
		t.Fatalf("100-line code file must still be admitted into FileChanges despite large lockfile")
	}
	if _, ok := changedSince("!!!invalid!!!", pf.FileChanges["app/login.go"]); ok {
		t.Fatalf("changedSince must reject malformed input")
	}
	pfJSON, err := json.Marshal(pf)
	if err != nil {
		t.Fatal(err)
	}
	if len(pfJSON) > 8192 {
		t.Fatalf("prFiles JSON bloated to %d bytes on 101k-line diff (want <= 8192)", len(pfJSON))
	}
	snap := footprintAt{SHA: "abcdef1234567", Paths: pf.Paths, Lines: pf.Additions, FileHashes: pf.FileHashes, FileChanges: pf.FileChanges}
	fp := prFootprint{
		Ship:   &footprintShip{footprintAt: snap, Known: true},
		Checks: []footprintCheck{{footprintAt: snap, Outcome: footprintAudited}, {footprintAt: snap, Outcome: footprintAudited}},
	}
	fpJSON, err := json.Marshal(fp)
	if err != nil {
		t.Fatal(err)
	}
	if len(fpJSON) > 24576 {
		t.Fatalf("prFootprint JSON bloated to %d bytes on 101k-line diff (want <= 24576)", len(fpJSON))
	}
}

// WP-2642: footprint findings marked fixed by an agent without a new commit
// must not deadlock the babysitter in needs_person at round 0/25 (or after a
// non-pushing round). The babysitter dispatches a recovery round with explicit
// guidance to commit an undo or re-mark false positives as rejected, tracks
// footprint unverified holds in unverifiedAuditHoldFindings, and caps retries
// so it never loops.
func TestFootprintUnverifiedFixedRecoversAutomatically(t *testing.T) {
	t.Run("round 0/25 recovers automatically instead of deadlocking", func(t *testing.T) {
		be, box, pr := footprintEnv(t)
		be.ci("8888888bbbb", CheckSuccess)
		be.step()
		fid := be.auditID()
		be.endAudit(box, "done", [2]string{"medium", "Phantom finding on reverted file"})

		// Simulate an agent having marked the footprint finding fixed without
		// advancing HEAD, then a babysit starting fresh at round 0/25.
		if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
			be.clockNow().Add(-time.Minute).UnixMilli(), fid); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.Exec(`UPDATE babysits SET round = 0, round_sha = '', job_id = NULL, rounds = '[]', state = ?, wait = '' WHERE pr_id = ?`, BabysitWatching, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)

		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent with no new commit") {
			t.Fatalf("precondition: hold = %q", r)
		}
		fs, as, err := be.s.unverifiedAuditHoldFindings(be.ctx, be.pr(7))
		if err != nil || !slices.Equal(fs, []string{itoa64(fid) + ".1"}) || !slices.Equal(as, []int64{fid}) {
			t.Fatalf("unverifiedAuditHoldFindings = %v / %v (%v), want footprint finding and audit", fs, as, err)
		}

		// Stepping the babysit must dispatch a recovery round rather than going
		// straight to needs_person at round 0/25.
		be.step()
		b := be.babysit()
		jobs := be.jobs()
		if b.State == BabysitNeedsPerson || b.Round != 1 || len(jobs) != 1 {
			t.Fatalf("after step: state=%s wait=%q round=%d jobs=%d, want recovery round 1", b.State, b.Wait, b.Round, len(jobs))
		}
		prompt := be.jobInput(jobs[0]).Prompt
		if !strings.Contains(prompt, "[marked fixed without a new commit]") || !strings.Contains(prompt, "wp audit mark ID rejected -m WHY --evidence TEXT") {
			t.Errorf("recovery round prompt lacks unverified-fix guidance:\n%s", prompt)
		}

		// The round re-marks the phantom finding as rejected with evidence.
		roundActor := *be.admin
		roundActor.Agent, roundActor.RunnerJob = "claude", jobs[0]
		if _, err := be.s.MarkAuditFindings(be.ctx, &roundActor, MarkFindings{
			IDs: []string{itoa64(fid) + ".1"}, State: "rejected", Note: "Reverted; absent from net diff", Evidence: "git diff shows file untouched",
		}); err != nil {
			t.Fatalf("round reject failed: %v", err)
		}
		be.finish(jobs[0], false)
		be.step()
		if r := be.reasons(7); strings.Contains(r, "audit #") {
			t.Fatalf("hold remained after rejection: %q", r)
		}
		if b := be.babysit(); b.State == BabysitNeedsPerson {
			t.Fatalf("babysit escalated to needs_person after recovery: %q", b.Wait)
		}
	})

	t.Run("non-pushing round gets one recovery round and caps without looping", func(t *testing.T) {
		be, box, _ := footprintEnv(t)
		be.ci("8888888bbbb", CheckSuccess)
		be.step()
		fid := be.auditID()
		be.endAudit(box, "done", [2]string{"medium", "Phantom finding"})

		// Round 2 (the first round for the footprint finding) mistakenly marks
		// fixed without pushing any commit.
		jobs := be.jobs()
		if len(jobs) != 2 {
			t.Fatalf("expected 2 jobs, got %d", len(jobs))
		}
		roundActor := *be.admin
		roundActor.Agent, roundActor.RunnerJob = "claude", jobs[1]
		be.setClock(be.clockNow().Add(time.Second))
		if _, err := be.s.MarkAuditFindings(be.ctx, &roundActor, MarkFindings{
			IDs: []string{itoa64(fid) + ".1"}, State: "fixed", Note: "already clean",
		}); err != nil {
			t.Fatalf("round mark fixed failed: %v", err)
		}
		be.finish(jobs[1], false)

		// Next step dispatches a recovery round (round 3) instead of deadlocking.
		be.setClock(be.clockNow().Add(time.Second))
		be.step()
		if jobs = be.jobs(); len(jobs) != 3 {
			t.Fatalf("expected recovery round 3 after non-pushing fixed mark, got %d jobs (babysit: %+v)", len(jobs), be.babysit())
		}
		if p := be.jobInput(jobs[2]).Prompt; !strings.Contains(p, itoa64(fid)+".1") || !strings.Contains(p, "[marked fixed without a new commit]") {
			t.Errorf("recovery round's packet omits the finding it is for:\n%s", p)
		}

		// If the recovery round ALSO exits without pushing or rejecting, it
		// must NOT loop forever.
		be.finish(jobs[2], false)
		be.setClock(be.clockNow().Add(time.Second))
		be.step()
		if jobs = be.jobs(); len(jobs) != 3 {
			t.Fatalf("recovery looped past cap: got %d jobs", len(jobs))
		}
	})

	t.Run("parked PR from round carrying footprint finding auto-unparks when cleared", func(t *testing.T) {
		// Audit 5415.2: both a fresh parkBabysit call from a round carrying
		// Findings: [fid.1] and a pre-deploy park with ParkedAuditVerify=false
		// must set ParkedAuditVerify=true and unpark once a person settles fid.1.
		for _, preDeploy := range []bool{false, true} {
			name := "fresh park"
			if preDeploy {
				name = "pre-deploy backfill"
			}
			t.Run(name, func(t *testing.T) {
				be, box, pr := footprintEnv(t)
				be.ci("8888888bbbb", CheckSuccess)
				be.step()
				fid := be.auditID()
				be.endAudit(box, "done", [2]string{"medium", "Extra file"})
				if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
					be.clockNow().UnixMilli(), fid); err != nil {
					t.Fatal(err)
				}
				be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)

				findingID := itoa64(fid) + ".1"
				b := be.babysit()
				b.Round = 1
				b.JobID = 0
				b.Rounds = []BabysitRound{{
					N: 1, SHA: pr.HeadSHA, At: be.clockNow(), Assessor: true, Outcome: "done",
					Findings: []string{findingID},
					Question: fmt.Sprintf("Can you confirm footprint finding %s?", findingID),
					Because:  "marked fixed without commit",
				}}
				raw, _ := json.Marshal(b.Rounds)
				if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
					t.Fatal(err)
				}
				be.s.parkBabysit(be.ctx, b, be.pr(7), "unverified footprint fix "+findingID, b.Rounds[0].Question, nil, false, nil, b.Rounds[0].Findings)
				req := be.parkRequest(1)
				if b = be.babysit(); b.State != BabysitNeedsPerson || !lastRound(b).ParkedAuditVerify {
					t.Fatalf("babysit = %s round=%+v, want ParkedAuditVerify=true", b.State, lastRound(b))
				}
				if preDeploy {
					b.Rounds[0].ParkedAuditVerify = false
					raw, _ := json.Marshal(b.Rounds)
					if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
						t.Fatal(err)
					}
					be.s.CheckBabysits(be.ctx)
					if b = be.babysit(); !lastRound(b).ParkedAuditVerify {
						t.Fatalf("pre-deploy backfill did not set ParkedAuditVerify=true: %+v", lastRound(b))
					}
				}
				if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{
					IDs: []string{findingID}, State: "rejected", Note: "false positive",
				}); err != nil {
					t.Fatal(err)
				}
				be.s.CheckBabysits(be.ctx)
				if b = be.babysit(); b.State == BabysitNeedsPerson {
					t.Fatalf("still parked after footprint unverified hold cleared: %q", b.Wait)
				}
				if got := be.request(req.ID); got.State != RequestWithdrawn {
					t.Fatalf("park request = %q, want withdrawn", got.State)
				}
			})
		}
	})

	t.Run("park with failing check and unverified footprint fix lifts only once both clear", func(t *testing.T) {
		// Audits 5463.2 and 5568.1: a person-asked park over both a failing
		// check and a named unverified footprint fix must keep the question
		// open when only one clears, and lift + withdraw the request once BOTH
		// clear in either order.
		for _, checkFirst := range []bool{true, false} {
			name := "check passes first then finding clears"
			if !checkFirst {
				name = "finding clears first then check passes"
			}
			t.Run(name, func(t *testing.T) {
				be, box, _ := footprintEnv(t)
				be.ci("8888888bbbb", CheckSuccess)
				be.step()
				fid := be.auditID()
				be.endAudit(box, "done", [2]string{"medium", "Extra file"})
				if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
					be.clockNow().UnixMilli(), fid); err != nil {
					t.Fatal(err)
				}
				be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)

				pr := be.pr(7)
				findingID := itoa64(fid) + ".1"
				be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
				be.s.refreshPRChecks(be.ctx, pr.ID)

				b := be.babysit()
				b.Round = 1
				b.JobID = 0
				b.Rounds = []BabysitRound{{
					N: 1, SHA: pr.HeadSHA, At: be.clockNow(), Assessor: true, Outcome: "done",
					Checks:   []string{"ci / test"},
					Findings: []string{findingID},
					Question: fmt.Sprintf("Should we keep %s and investigate ci / test?", findingID),
					Because:  "needs a person to confirm scope",
				}}
				raw, _ := json.Marshal(b.Rounds)
				if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
					t.Fatal(err)
				}
				be.s.parkBabysit(be.ctx, b, be.pr(7), "ci / test failed and "+findingID+" is unverified", b.Rounds[0].Question, b.Rounds[0].Checks, false, nil, b.Rounds[0].Findings)
				req := be.parkRequest(1)
				if r := lastRound(be.babysit()); !slices.Equal(r.ParkedChecks, []string{"ci / test"}) || !r.ParkedAuditVerify {
					t.Fatalf("mixed check + unverified footprint park = %+v, want ParkedChecks=[ci / test] and ParkedAuditVerify=true", r)
				}

				passCheck := func() {
					be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess, URL: "https://ci.example.com/run/2"})
					be.s.refreshPRChecks(be.ctx, pr.ID)
				}
				clearFinding := func() {
					if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{findingID}, State: "rejected", Note: "false positive"}); err != nil {
						t.Fatal(err)
					}
				}
				first, second := passCheck, clearFinding
				if !checkFirst {
					first, second = clearFinding, passCheck
				}

				first()
				be.s.CheckBabysits(be.ctx)
				if b = be.babysit(); b.State != BabysitNeedsPerson {
					t.Fatalf("PR unparked with one hold remaining: state=%s wait=%q", b.State, b.Wait)
				}
				if got := be.request(req.ID); got.State != RequestOpen {
					t.Fatalf("park request = %q, want open with one hold remaining", got.State)
				}

				second()
				be.s.CheckBabysits(be.ctx)
				if b = be.babysit(); b.State == BabysitNeedsPerson {
					t.Fatalf("PR stayed parked after both check and unverified hold cleared: state=%s wait=%q round=%+v", b.State, b.Wait, lastRound(b))
				}
				if got := be.request(req.ID); got.State != RequestWithdrawn {
					t.Fatalf("park request = %q, want withdrawn once both holds cleared", got.State)
				}
			})
		}

		t.Run("unrelated question with check and unverified finding never auto-withdraws", func(t *testing.T) {
			be, box, _ := footprintEnv(t)
			be.ci("8888888bbbb", CheckSuccess)
			be.step()
			fid := be.auditID()
			be.endAudit(box, "done", [2]string{"medium", "Extra file"})
			if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
				be.clockNow().UnixMilli(), fid); err != nil {
				t.Fatal(err)
			}
			be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)
			pr := be.pr(7)
			findingID := itoa64(fid) + ".1"
			be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET ci_sha = ?, ci_state = 'failed' WHERE id = ?`, pr.HeadSHA, pr.ID); err != nil {
				t.Fatal(err)
			}
			b := be.babysit()
			b.Round = 1
			b.JobID = 0
			b.Rounds = []BabysitRound{{
				N: 1, SHA: pr.HeadSHA, At: be.clockNow(), Assessor: true, Outcome: "done",
				Checks:   []string{"ci / test"},
				Findings: []string{findingID},
				Question: "Should we change the public API contract?",
				Because:  "product call",
			}}
			raw, _ := json.Marshal(b.Rounds)
			if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
				t.Fatal(err)
			}
			be.s.parkBabysit(be.ctx, b, be.pr(7), "product question", b.Rounds[0].Question, b.Rounds[0].Checks, false, nil, b.Rounds[0].Findings)
			req := be.parkRequest(1)
			if r := lastRound(be.babysit()); len(r.ParkedChecks) != 0 || r.ParkedAuditVerify {
				t.Fatalf("unrelated question set auto-lift holds: %+v", r)
			}
			be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess, URL: "https://ci.example.com/run/2"})
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET ci_sha = ?, ci_state = 'passed' WHERE id = ?`, pr.HeadSHA, pr.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{findingID}, State: "rejected", Note: "ok"}); err != nil {
				t.Fatal(err)
			}
			be.s.CheckBabysits(be.ctx)
			if b = be.babysit(); b.State != BabysitNeedsPerson || be.request(req.ID).State != RequestOpen {
				t.Fatalf("unrelated question was withdrawn: state=%s req=%s", b.State, be.request(req.ID).State)
			}
		})

		t.Run("person-asked park over failing check and churn hold keeps question open when check passes", func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			pr := be.open()
			be.start(pr)
			head := pr.HeadSHA
			seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET head_sha = ?, ci_sha = ?, ci_state = 'failed' WHERE id = ?`, head, head, pr.ID); err != nil {
				t.Fatal(err)
			}
			be.sg.setChecks(head, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
			pr = be.pr(7)
			b := be.babysit()
			b.Round = 1
			b.JobID = 0
			b.Rounds = []BabysitRound{{
				N: 1, SHA: head, At: be.clockNow(), Assessor: true, ChurnHold: true, Outcome: "done",
				Checks:   []string{"ci / test"},
				Question: "Should we re-architect this subsystem and rerun ci / test?",
				Because:  "architectural scope call",
			}}
			raw, _ := json.Marshal(b.Rounds)
			if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
				t.Fatal(err)
			}
			be.s.parkBabysit(be.ctx, b, pr, "churn hold and ci / test failed", b.Rounds[0].Question, b.Rounds[0].Checks, false, nil, nil)
			req := be.parkRequest(1)
			if r := lastRound(be.babysit()); len(r.ParkedChecks) != 0 || r.ParkedChurn {
				t.Fatalf("person-asked check+churn park set auto-lift holds: %+v", r)
			}
			be.sg.setChecks(head, CommitCheck{Name: "ci / test", State: CheckSuccess, URL: "https://ci.example.com/run/2"})
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET ci_sha = ?, ci_state = 'passed' WHERE id = ?`, head, pr.ID); err != nil {
				t.Fatal(err)
			}
			be.s.CheckBabysits(be.ctx)
			if b = be.babysit(); b.State != BabysitNeedsPerson || be.request(req.ID).State != RequestOpen {
				t.Fatalf("passing check withdrew person-asked churn question: state=%s req=%s", b.State, be.request(req.ID).State)
			}
		})

		t.Run("resting park over check, churn hold, and unverified finding lifts only when all three clear", func(t *testing.T) {
			be, box, _ := footprintEnv(t)
			be.ci("8888888bbbb", CheckSuccess)
			be.step()
			fid := be.auditID()
			be.endAudit(box, "done", [2]string{"medium", "Extra file"})
			if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
				be.clockNow().UnixMilli(), fid); err != nil {
				t.Fatal(err)
			}
			be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)
			pr := be.pr(7)
			head := pr.HeadSHA
			seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET head_sha = ? WHERE id = ?`, head, pr.ID); err != nil {
				t.Fatal(err)
			}
			be.sg.setChecks(head, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
			be.s.refreshPRChecks(be.ctx, pr.ID)
			pr = be.pr(7)
			findingID := itoa64(fid) + ".1"
			b := be.babysit()
			b.Round = 1
			b.JobID = 0
			b.Rounds = []BabysitRound{{
				N: 1, SHA: head, At: be.clockNow(), Outcome: "done",
				Checks:   []string{"ci / test"},
				Findings: []string{findingID},
			}}
			raw, _ := json.Marshal(b.Rounds)
			if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
				t.Fatal(err)
			}
			be.s.parkBabysit(be.ctx, b, pr, "check, churn, and "+findingID, "", b.Rounds[0].Checks, false, nil, b.Rounds[0].Findings)
			if r := lastRound(be.babysit()); !slices.Equal(r.ParkedChecks, []string{"ci / test"}) || !r.ParkedChurn || !r.ParkedAuditVerify {
				t.Fatalf("triple-hold rest = %+v, want ParkedChecks=[ci / test], ParkedChurn=true, ParkedAuditVerify=true", r)
			}
			// Clear 1/3: check passes.
			be.sg.setChecks(head, CommitCheck{Name: "ci / test", State: CheckSuccess, URL: "https://ci.example.com/run/2"})
			be.s.refreshPRChecks(be.ctx, pr.ID)
			be.s.CheckBabysits(be.ctx)
			if r := lastRound(be.babysit()); r.Reply != "" {
				t.Fatalf("lifted with 2 holds left: %+v", r)
			}
			// Clear 2/3: diagnosis releases churn hold.
			if _, err := be.s.RecordPRDiagnosis(be.ctx, be.admin, pr.ID, PRDiagnosisInput{Verdict: "simplify", Summary: "Unified park hold conjunction."}); err != nil {
				t.Fatal(err)
			}
			be.s.CheckBabysits(be.ctx)
			if r := lastRound(be.babysit()); r.Reply != "" {
				t.Fatalf("lifted with 1 hold left: %+v", r)
			}
			// Clear 3/3: finding rejected.
			if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{findingID}, State: "rejected", Note: "ok"}); err != nil {
				t.Fatal(err)
			}
			be.s.CheckBabysits(be.ctx)
			if b = be.babysit(); len(b.Rounds) == 0 || b.Rounds[0].Reply == "" {
				t.Fatalf("stayed parked after all three holds cleared: %+v", b.Rounds)
			}
		})
	})

	t.Run("park over a churn hold and an unverified footprint fix lifts once both clear", func(t *testing.T) {
		// Audits 5463.2 and 5488.2: neither hold clearing alone unparks, and
		// in either order the second one does.
		for _, findingFirst := range []bool{true, false} {
			t.Run(map[bool]string{true: "finding cleared first", false: "churn released first"}[findingFirst], func(t *testing.T) {
				be, box, _ := footprintEnv(t)
				be.ci("8888888bbbb", CheckSuccess)
				be.step()
				fid := be.auditID()
				be.endAudit(box, "done", [2]string{"medium", "Extra file"})
				if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
					be.clockNow().UnixMilli(), fid); err != nil {
					t.Fatal(err)
				}
				be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)

				pr := be.pr(7)
				head := pr.HeadSHA
				seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
				if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET head_sha = ? WHERE id = ?`, head, pr.ID); err != nil {
					t.Fatal(err)
				}
				pr = be.pr(7)
				if st := be.s.prChurnStatus(be.ctx, pr); st == nil || !st.HoldActive || !st.Report.Tripped {
					t.Fatalf("precondition: expected active churn hold, got %+v", st)
				}

				findingID := itoa64(fid) + ".1"
				b := be.babysit()
				b.Round = 1
				b.JobID = 0
				b.Rounds = []BabysitRound{{
					N: 1, SHA: head, At: be.clockNow(), Outcome: "done",
					Findings: []string{findingID},
				}}
				raw, _ := json.Marshal(b.Rounds)
				if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
					t.Fatal(err)
				}
				be.s.parkBabysit(be.ctx, b, pr, "churn hold and "+findingID, "", nil, false, nil, b.Rounds[0].Findings)
				if r := lastRound(be.babysit()); !r.ParkedChurn || !r.ParkedAuditVerify {
					t.Fatalf("mixed churn + unverified footprint park = %+v, want ParkedChurn and ParkedAuditVerify", r)
				}
				clearFinding := func() {
					if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{findingID}, State: "rejected", Note: "ok"}); err != nil {
						t.Fatal(err)
					}
				}
				releaseChurn := func() {
					if _, err := be.s.RecordPRDiagnosis(be.ctx, be.admin, pr.ID, PRDiagnosisInput{Verdict: "rearchitect", Summary: "Restructured the guard."}); err != nil {
						t.Fatal(err)
					}
				}
				first, second := clearFinding, releaseChurn
				if !findingFirst {
					first, second = releaseChurn, clearFinding
				}
				first()
				be.s.CheckBabysits(be.ctx)
				if r := lastRound(be.babysit()); r.Reply != "" {
					t.Fatalf("unparked with one hold left: %+v", r)
				}
				second()
				be.s.CheckBabysits(be.ctx)
				b = be.babysit()
				if len(b.Rounds) == 0 || b.Rounds[0].Reply == "" {
					t.Fatalf("still parked with both holds cleared: %+v", b.Rounds)
				}
			})
		}
	})

	t.Run("park with open regular finding and unverified footprint fix keeps question open", func(t *testing.T) {
		be, box, _ := footprintEnv(t)
		be.ci("8888888bbbb", CheckSuccess)
		be.step()
		fid := be.auditID()
		be.endAudit(box, "done", [2]string{"medium", "Extra file"})
		if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
			be.clockNow().UnixMilli(), fid); err != nil {
			t.Fatal(err)
		}
		pr := be.pr(7)
		res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, ?, ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
			be.p.ID, be.f.ID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, DefaultAuditInstructions, be.admin.User.ID, be.clockNow().UnixMilli(), be.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		regID, _ := res.LastInsertId()
		if _, err := be.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, title, problem, path, line, state)
			VALUES (?, 1, 'high', 'Real bug', 'Must fix', 'app/login.go', 12, 'open')`, regID); err != nil {
			t.Fatal(err)
		}
		be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)

		fpFinding := itoa64(fid) + ".1"
		regFinding := itoa64(regID) + ".1"
		b := be.babysit()
		b.Round = 1
		b.JobID = 0
		b.Rounds = []BabysitRound{{
			N: 1, SHA: pr.HeadSHA, At: be.clockNow(), Assessor: true, Outcome: "done",
			Findings: []string{regFinding, fpFinding},
			Question: fmt.Sprintf("How should we handle %s and %s?", regFinding, fpFinding),
			Because:  "needs product decision",
		}}
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.parkBabysit(be.ctx, b, be.pr(7), "open "+regFinding+" and unverified "+fpFinding, b.Rounds[0].Question, nil, false, nil, b.Rounds[0].Findings)
		req := be.parkRequest(1)
		if r := lastRound(be.babysit()); r.ParkedAuditVerify {
			t.Fatalf("park with open regular finding %s tagged ParkedAuditVerify=true: %+v", regFinding, r)
		}
		be.s.CheckBabysits(be.ctx)
		if r := lastRound(be.babysit()); r.ParkedAuditVerify {
			t.Fatalf("backfill tagged ParkedAuditVerify=true while open finding %s remained: %+v", regFinding, r)
		}
		if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{fpFinding}, State: "rejected", Note: "ok"}); err != nil {
			t.Fatal(err)
		}
		be.s.CheckBabysits(be.ctx)
		if b = be.babysit(); b.State != BabysitNeedsPerson || be.request(req.ID).State != RequestOpen {
			t.Fatalf("clearing footprint finding withdrew park while %s was still open: state=%s req=%s", regFinding, b.State, be.request(req.ID).State)
		}
	})

	t.Run("person-asked park over churn hold and unverified footprint fix keeps question open", func(t *testing.T) {
		// Audit 5492.1: when an assessor asks a person a Question/Because while
		// BOTH a churn hold and an unverified footprint fix are active, neither
		// clearing only the finding nor recording diagnosis first may withdraw
		// the person's open park request.
		for _, diagnosisFirst := range []bool{false, true} {
			name := "clear finding while churn holds"
			if diagnosisFirst {
				name = "diagnosis first then clear finding"
			}
			t.Run(name, func(t *testing.T) {
				be, box, _ := footprintEnv(t)
				be.ci("8888888bbbb", CheckSuccess)
				be.step()
				fid := be.auditID()
				be.endAudit(box, "done", [2]string{"medium", "Extra file"})
				if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
					be.clockNow().UnixMilli(), fid); err != nil {
					t.Fatal(err)
				}
				be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)

				pr := be.pr(7)
				head := pr.HeadSHA
				seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
				if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET head_sha = ? WHERE id = ?`, head, pr.ID); err != nil {
					t.Fatal(err)
				}
				pr = be.pr(7)

				findingID := itoa64(fid) + ".1"
				b := be.babysit()
				b.Round = 1
				b.JobID = 0
				b.Rounds = []BabysitRound{{
					N: 1, SHA: head, At: be.clockNow(), Assessor: true, ChurnHold: true, Outcome: "done",
					Findings: []string{findingID},
					Question: "Resolve churn and confirm " + findingID + "?",
					Because:  "needs person",
				}}
				raw, _ := json.Marshal(b.Rounds)
				if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
					t.Fatal(err)
				}
				be.s.parkBabysit(be.ctx, b, pr, "churn hold and "+findingID, b.Rounds[0].Question, nil, false, nil, b.Rounds[0].Findings)
				req := be.parkRequest(1)
				if r := lastRound(be.babysit()); r.ParkedChurn || r.ParkedAuditVerify {
					t.Fatalf("person-asked churn+unverified park set auto-lift flags: %+v", r)
				}

				if diagnosisFirst {
					if _, err := be.s.RecordPRDiagnosis(be.ctx, be.admin, pr.ID, PRDiagnosisInput{Verdict: "simplify", Summary: "Simplified."}); err != nil {
						t.Fatal(err)
					}
					be.s.CheckBabysits(be.ctx)
					if r := lastRound(be.babysit()); r.ParkedAuditVerify || r.Reply != "" {
						t.Fatalf("diagnosis let person-asked churn round adopt ParkedAuditVerify or unpark: %+v", r)
					}
				}

				if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{findingID}, State: "rejected", Note: "ok"}); err != nil {
					t.Fatal(err)
				}
				be.s.CheckBabysits(be.ctx)
				if b = be.babysit(); b.State != BabysitNeedsPerson || be.request(req.ID).State != RequestOpen {
					t.Fatalf("clearing finding withdrew person-asked park: state=%s req=%s round=%+v", b.State, be.request(req.ID).State, lastRound(b))
				}
			})
		}

		t.Run("defense-in-depth: persisted ParkedAuditVerify never unparks while churn still holds", func(t *testing.T) {
			be, box, _ := footprintEnv(t)
			be.ci("8888888bbbb", CheckSuccess)
			be.step()
			fid := be.auditID()
			be.endAudit(box, "done", [2]string{"medium", "Extra file"})
			if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
				be.clockNow().UnixMilli(), fid); err != nil {
				t.Fatal(err)
			}
			be.exec(`DELETE FROM runner_jobs WHERE source = 'babysit'`)

			pr := be.pr(7)
			head := pr.HeadSHA
			seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET head_sha = ? WHERE id = ?`, head, pr.ID); err != nil {
				t.Fatal(err)
			}
			pr = be.pr(7)

			findingID := itoa64(fid) + ".1"
			b := be.babysit()
			b.Round = 1
			b.JobID = 0
			b.Rounds = []BabysitRound{{
				N: 1, SHA: head, At: be.clockNow(), Assessor: true, Outcome: "done",
				Findings: []string{findingID},
				Question: "Confirm " + findingID + "?",
				Because:  "needs person",
			}}
			raw, _ := json.Marshal(b.Rounds)
			if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
				t.Fatal(err)
			}
			be.s.parkBabysit(be.ctx, b, pr, findingID, b.Rounds[0].Question, nil, false, nil, b.Rounds[0].Findings)
			req := be.parkRequest(1)
			// Force pre-fix state: ParkedAuditVerify=true, ParkedChurn=false while churn holds.
			b = be.babysit()
			b.Rounds[0].ParkedAuditVerify = true
			b.Rounds[0].ParkedChurn = false
			raw, _ = json.Marshal(b.Rounds)
			if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
				t.Fatal(err)
			}
			if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{findingID}, State: "rejected", Note: "ok"}); err != nil {
				t.Fatal(err)
			}
			be.s.CheckBabysits(be.ctx)
			if b = be.babysit(); b.State != BabysitNeedsPerson || be.request(req.ID).State != RequestOpen {
				t.Fatalf("persisted ParkedAuditVerify unparked while churn still held: state=%s req=%s", b.State, be.request(req.ID).State)
			}
		})
	})

	t.Run("clean base-merge push carrying same diff still dispatches recovery round", func(t *testing.T) {
		// Audit 5492.2 / c11003: round 1 carries footprint finding fid.1,
		// marks it fixed, and pushes a clean base merge whose head is recorded
		// in reviewed_heads with content_sha == audited head. auditCoversPRHead
		// still returns true so the merge stays held; auditRoundWork and
		// packetOf must still dispatch one recovery round despite r.Pushed.
		be, box, pr := footprintEnv(t)
		be.ci("8888888bbbb", CheckSuccess)
		be.step()
		fid := be.auditID()
		be.endAudit(box, "done", [2]string{"medium", "Extra file"})

		// Round 1 (job index 1 after initial setup round) is dispatched with fid.1.
		be.step()
		jobs := be.jobs()
		if len(jobs) != 2 {
			t.Fatalf("expected round 2 for footprint finding, got %d jobs", len(jobs))
		}
		findingID := itoa64(fid) + ".1"
		if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
			be.clockNow().Add(time.Second).UnixMilli(), fid); err != nil {
			t.Fatal(err)
		}
		// Round finishes having pushed only a clean base merge commit.
		mergeSHA := "9999999cccc"
		be.finishRound(jobs[1], map[string]any{
			"pushed":    true,
			"commit":    mergeSHA,
			"files":     []string{},
			"own_files": []string{},
			"lines":     0,
		})
		// Before the push webhook advances pr.HeadSHA past 8888888bbbb, the
		// babysitter must wait rather than firing a premature recovery round.
		if jobs = be.jobs(); len(jobs) != 2 {
			t.Fatalf("premature recovery round fired before head moved to %s: got %d jobs", mergeSHA, len(jobs))
		}
		// Record clean base merge carrying the exact same diff as audited head 8888888bbbb.
		be.pushMine(mergeSHA)
		be.s.noteReviewedHead(be.ctx, pr.ID, auditCarryRuleID, mergeSHA, "samehash", "", "8888888bbbb", be.clockNow())
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET carried_sha = ?, carried_from_sha = '8888888bbbb' WHERE id = ?`, mergeSHA, pr.ID); err != nil {
			t.Fatal(err)
		}

		cur := be.pr(7)
		if covered, err := be.s.auditCoversPRHead(be.ctx, be.s.db.R, cur, "8888888bbbb"); err != nil || !covered {
			t.Fatalf("precondition: auditCoversPRHead = (%v, %v), want true", covered, err)
		}
		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent with no new commit") {
			t.Fatalf("precondition: expected unverified footprint hold on clean base merge, got %q", r)
		}
		if work := be.s.auditRoundWork(be.ctx, be.babysit(), pr.ID); !slices.Equal(work, []string{findingID}) {
			t.Fatalf("auditRoundWork = %v, want [%s]", work, findingID)
		}
		pkt, err := be.s.packetOf(be.ctx, SystemActor(), cur, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(pkt.Findings, func(f TodoFinding) bool { return f.ID == findingID }) {
			t.Fatalf("packetOf omitted %s after clean base-merge push: %+v", findingID, pkt.Findings)
		}

		// Once CI passes on the clean base merge head, babysit dispatches
		// recovery round 3 carrying fid.1.
		be.ci(mergeSHA, CheckSuccess)
		be.step()
		if jobs = be.jobs(); len(jobs) != 3 {
			t.Fatalf("expected recovery round 3 after clean base-merge push, got %d jobs (babysit: %+v)", len(jobs), be.babysit())
		}
		if p := be.jobInput(jobs[2]).Prompt; !strings.Contains(p, findingID) || !strings.Contains(p, "[marked fixed without a new commit]") {
			t.Fatalf("recovery round prompt omits %s:\n%s", findingID, p)
		}

		// If the recovery round also fails to clear the hold, it must not loop.
		be.finishWith(jobs[2], false, "Wait: still stuck")
		be.step()
		if jobs = be.jobs(); len(jobs) != 3 {
			t.Fatalf("expected recovery retry cap after clean base-merge recovery round, got %d jobs", len(jobs))
		}
	})

	t.Run("held protected-file change waits instead of firing recovery round", func(t *testing.T) {
		// Review c11011: round 2 marks footprint finding fid.1 fixed and its
		// undo touches only protected files, so the push is held awaiting
		// person approval (Held.State == heldAsked, Pushed == false).
		// auditRoundWork and packetOf must not offer fid.1 while the held
		// change is active, so babysit stays in heldWait rather than
		// dispatching a premature recovery round.
		be, box, pr := footprintEnv(t)
		be.ci("8888888bbbb", CheckSuccess)
		be.step()
		fid := be.auditID()
		be.endAudit(box, "done", [2]string{"medium", "Extra protected workflow edit"})

		be.step()
		jobs := be.jobs()
		if len(jobs) != 2 {
			t.Fatalf("expected round 2 for footprint finding, got %d jobs", len(jobs))
		}
		findingID := itoa64(fid) + ".1"
		if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/sonnet', decided_at = ? WHERE audit_id = ? AND ordinal = 1`,
			be.clockNow().Add(time.Second).UnixMilli(), fid); err != nil {
			t.Fatal(err)
		}
		// Finish round 2 with nothing pushed and a held protected-file undo.
		raw, _ := json.Marshal(map[string]any{
			"pushed":     false,
			"held_patch": "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n",
			"held_files": []string{".github/workflows/ci.yml"},
			"held_all":   true,
			"answer":     "Undid protected file edit; waiting for approval.",
		})
		if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, jobs[1], "done", nil, raw, "") }); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		req, _, err := be.s.CreateRequest(be.ctx, be.admin, RequestInput{
			Project: be.p.Key, Kind: RequestQuestion, Title: "Approve held protected file undo",
			Body:      "Push the protected-file undo?",
			Questions: []Question{{Question: "Push this change to the pull request?", Choices: []Choice{{Label: heldPush}, {Label: heldLeave}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		b := be.babysit()
		b.Rounds[len(b.Rounds)-1].Held = &HeldEdit{
			All:     true,
			State:   heldAsked,
			Files:   []string{".github/workflows/ci.yml"},
			Patch:   "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n",
			Request: req.ID,
		}
		rawRounds, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(rawRounds)}); err != nil {
			t.Fatal(err)
		}

		cur := be.pr(7)
		if work := be.s.auditRoundWork(be.ctx, be.babysit(), pr.ID); len(work) != 0 {
			t.Fatalf("auditRoundWork offered %v while held change is active (heldAsked)", work)
		}
		pkt, err := be.s.packetOf(be.ctx, SystemActor(), cur, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(pkt.Findings, func(f TodoFinding) bool { return f.ID == findingID }) {
			t.Fatalf("packetOf included %s while held change is active (heldAsked)", findingID)
		}
		be.step()
		if jobs = be.jobs(); len(jobs) != 2 {
			t.Fatalf("dispatched premature recovery round while held change is active: got %d jobs", len(jobs))
		}

		// Once the held change is applied (heldApplied) but before pr.HeadSHA
		// advances past r.SHA (push-webhook race), recovery must still wait.
		b = be.babysit()
		b.Rounds[len(b.Rounds)-1].Held.State = heldApplied
		rawRounds, _ = json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(rawRounds)}); err != nil {
			t.Fatal(err)
		}
		if work := be.s.auditRoundWork(be.ctx, be.babysit(), pr.ID); len(work) != 0 {
			t.Fatalf("auditRoundWork offered %v while heldApplied head hasn't moved yet", work)
		}

		// If the held change is declined (heldDeclined), the finding is still
		// held unverified with no push coming, so a recovery round is allowed.
		b = be.babysit()
		b.Rounds[len(b.Rounds)-1].Held.State = heldDeclined
		rawRounds, _ = json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(rawRounds)}); err != nil {
			t.Fatal(err)
		}
		if work := be.s.auditRoundWork(be.ctx, be.babysit(), pr.ID); !slices.Equal(work, []string{findingID}) {
			t.Fatalf("auditRoundWork after heldDeclined = %v, want [%s]", work, findingID)
		}
	})
}

// fileSizedDiff seeds a per-file sized unified diff for sha in the test forge
// and clears the cached files_sha so loadPRFiles reads it fresh.
func (be *bsEnv) fileSizedDiff(sha string, files map[string]int) {
	be.t.Helper()
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	var d strings.Builder
	for _, p := range paths {
		n := files[p]
		fmt.Fprintf(&d, "diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1,%[2]d @@\n", p, n)
		d.WriteString(strings.Repeat("+x\n", n))
	}
	be.sg.mu.Lock()
	be.sg.diffs[sha] = d.String()
	be.sg.mu.Unlock()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET files_sha = '' WHERE id = ?`, be.pr(7).ID); err != nil {
		be.t.Fatal(err)
	}
}

// Audit 5401.11: cover every branch of footprintUnverifiedRetryable.
func TestFootprintUnverifiedRetryableBranches(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	markedAt := t0.Add(time.Minute)
	base := TodoFinding{
		CodeAuditFinding: CodeAuditFinding{ID: "99.1", At: &markedAt},
		Audit:            99,
		Footprint:        true,
		UnverifiedFix:    true,
	}

	if footprintUnverifiedRetryable(nil, "8888888bbbb", TodoFinding{Footprint: false, UnverifiedFix: true}) {
		t.Error("non-footprint finding must not be retryable")
	}
	if footprintUnverifiedRetryable(nil, "8888888bbbb", TodoFinding{Footprint: true, UnverifiedFix: false}) {
		t.Error("non-unverified finding must not be retryable")
	}
	if !footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", At: t0, Findings: []string{"99.1"}}}, "8888888bbbb", base) {
		t.Error("single non-pushing round before mark must be retryable")
	}
	if footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", PushSHA: "9999999cccc", At: t0, Pushed: true, Findings: []string{"99.1"}}}, "8888888bbbb", base) {
		t.Error("pushing round must wait while pr.HeadSHA is still at r.SHA before push webhook updates it")
	}
	if !footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", PushSHA: "9999999cccc", At: t0, Pushed: true, Findings: []string{"99.1"}}}, "9999999cccc", base) {
		t.Error("round that pushed a clean base merge (head advanced, UnverifiedFix still true) must be retryable")
	}
	if footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", At: t0, Findings: []string{"99.1"}, Held: &HeldEdit{State: heldAsked}}}, "8888888bbbb", base) {
		t.Error("round with an active held change (heldAsked) must wait instead of firing recovery")
	}
	if footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", At: t0, Findings: []string{"99.1"}, Held: &HeldEdit{State: heldJudging}}}, "8888888bbbb", base) {
		t.Error("round with an active held change (heldJudging) must wait instead of firing recovery")
	}
	if footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", At: t0, Findings: []string{"99.1"}, Held: &HeldEdit{State: heldApplied}}}, "8888888bbbb", base) {
		t.Error("round with heldApplied must wait while pr.HeadSHA is still at r.SHA")
	}
	if !footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", At: t0, Findings: []string{"99.1"}, Held: &HeldEdit{State: heldApplied}}}, "9999999cccc", base) {
		t.Error("round with heldApplied whose new head still carries the same diff must be retryable")
	}
	if !footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", At: t0, Findings: []string{"99.1"}, Held: &HeldEdit{State: heldDeclined}}}, "8888888bbbb", base) {
		t.Error("round with heldDeclined must allow recovery round")
	}
	if footprintUnverifiedRetryable([]BabysitRound{{N: 1, SHA: "8888888bbbb", At: markedAt.Add(time.Second), Findings: []string{"99.1"}}}, "8888888bbbb", base) {
		t.Error("round started after the finding was marked must not trigger recovery retry")
	}
	if footprintUnverifiedRetryable([]BabysitRound{
		{N: 1, SHA: "8888888bbbb", At: t0, Findings: []string{"99.1"}},
		{N: 2, SHA: "8888888bbbb", At: t0.Add(10 * time.Second), Findings: []string{"99.1"}},
	}, "8888888bbbb", base) {
		t.Error("two rounds already given the finding must hit the cap")
	}
}

// Audit 5401.7: planRound must not panic when stuck is true and b.Rounds is
// empty, and must fall through to the worstN >= 2 / MaxRepeats rules.
func TestPlanRoundStuckWithNoRounds(t *testing.T) {
	b := &Babysit{MaxRounds: 10, MaxRepeats: 3, Rounds: nil}
	if plan := planRound(b, "abc1234", true, "check", 2, "ci"); plan.rung != rungBase {
		t.Fatalf("planRound(stuck=true, empty rounds, worstN=2) = %+v, want rungBase", plan)
	}
	if plan := planRound(b, "abc1234", true, "check", 3, "ci"); plan.rung != rungAssessor {
		t.Fatalf("planRound(stuck=true, empty rounds, worstN=3) = %+v, want rungAssessor", plan)
	}
}

// Audit 5542.1: a renamed-and-edited file spends the FileChanges line budget
// once, not once per path, so it doesn't push smaller files out of the map.
func TestDiffFilesRenameSpendsLineBudgetOnce(t *testing.T) {
	var d strings.Builder
	d.WriteString("diff --git a/old/gen.go b/new/gen.go\nrename from old/gen.go\nrename to new/gen.go\n--- a/old/gen.go\n+++ b/new/gen.go\n@@ -1 +1,400 @@\n")
	for i := range 400 {
		fmt.Fprintf(&d, "+gen %d\n", i)
	}
	d.WriteString("diff --git a/app/big.go b/app/big.go\n--- a/app/big.go\n+++ b/app/big.go\n@@ -1 +1,500 @@\n")
	for i := range 500 {
		fmt.Fprintf(&d, "+big %d\n", i)
	}
	pf := diffFiles(d.String())
	for _, p := range []string{"old/gen.go", "new/gen.go", "app/big.go"} {
		if pf.FileChanges[p] == "" {
			t.Errorf("FileChanges[%q] missing: the rename's two paths spent the budget twice (%d paths kept)", p, len(pf.FileChanges))
		}
	}
	if pf.FileChanges["old/gen.go"] != pf.FileChanges["new/gen.go"] {
		t.Errorf("a rename's two paths hold different changes")
	}
}
