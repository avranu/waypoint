package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const protHeldCI = ".forgejo/workflows/ci.yml"

// heldEnv: pull request 7 changes the CI workflow, CI failed and the round's
// job is queued.
func protHeldEnv(t *testing.T) (*bsEnv, *PullRequest, int64) {
	be := newBabysitEnvOn(t, "forgejo")
	be.runnerOnline()
	pr := be.open()
	be.sg.mu.Lock()
	be.sg.diffs["7777777aaaa"] = ciDiff
	be.sg.mu.Unlock()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET files_sha = '' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs %v", jobs)
	}
	return be, pr, jobs[0]
}

// finishHeld ends a round's job as a runner that held a change would.
func (be *bsEnv) finishHeld(id int64, file string, all bool) {
	be.t.Helper()
	res := map[string]any{"pushed": true, "commits": []string{"abc"}, "commit": "abc1234", "answer": "Done.", "diff": "+x\n",
		"held_patch": "diff --git a/" + file + " b/" + file + "\n--- a/" + file + "\n+++ b/" + file + "\n@@ -1 +1 @@\n-run: make\n+run: make check\n", "held_files": []string{file}}
	if all {
		res["held_all"], res["pushed"] = true, false
	}
	raw, _ := json.Marshal(res)
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, id, "done", nil, raw, "") }); err != nil {
		be.t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
}

func (be *bsEnv) heldJobs() []int64 {
	be.t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT id FROM runner_jobs WHERE source = ? ORDER BY id`, babysitHeldSource)
	if err != nil {
		be.t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		out = append(out, id)
	}
	return out
}

func (be *bsEnv) heldRequests() int {
	be.t.Helper()
	var n int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&n); err != nil {
		be.t.Fatal(err)
	}
	return n
}

// heldSaysPolicy is the check's answer with an explicit policy_category.
func heldSaysPolicy(decision string, weakens, inScope, verified bool, policyCategory, reason string) string {
	raw, _ := json.Marshal(map[string]any{"decision": decision, "weakens": weakens, "in_scope": inScope, "claims_verified": verified,
		"policy_category": policyCategory, "reason": reason, "ci_task_title": "", "ci_task_summary": ""})
	return string(raw)
}

// heldSays is the check's answer. For heldEscalate it defaults to an
// allowlisted policy category; tests covering uncategorized or invalid
// escalations call heldSaysPolicy directly.
func heldSays(decision string, weakens, inScope, verified bool, reason string) string {
	cat := ""
	if decision == heldEscalate {
		cat = heldPolicyRemoveRequiredCheck
	}
	return heldSaysPolicy(decision, weakens, inScope, verified, cat, reason)
}

// heldEscalates is a checked policy call: the one verdict a person is asked.
var heldEscalates = heldSays(heldEscalate, true, true, true, "It skips the tests.")

func (be *bsEnv) heldOf() *HeldEdit {
	b := be.babysit()
	for i := len(b.Rounds) - 1; i >= 0; i-- {
		if b.Rounds[i].Held != nil {
			return b.Rounds[i].Held
		}
	}
	return nil
}

// A held change to a file the pull request changes, that no other model
// says could weaken CI, is pushed by a job that runs no agent, with no
// request and no handoff task.
func TestHeldChangeLandsWhenCheckedClean(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldAllow, false, true, true, "A cleaned-up command.")
	be.finishHeld(job, protHeldCI, false)
	h := be.heldOf()
	if h == nil || h.State != heldApplying || h.Job <= 0 {
		t.Fatalf("held %+v", h)
	}
	if be.heldRequests() != 0 || len(be.protectedTasks()) != 0 {
		t.Errorf("asked a person or filed a task: %d %v", be.heldRequests(), be.protectedTasks())
	}
	jobs := be.heldJobs()
	if len(jobs) != 1 {
		t.Fatalf("held jobs %v", jobs)
	}
	in := be.jobInput(jobs[0])
	if in.Patch == "" || !in.Push || in.Branch != "add-export" || in.Base != in.Branch {
		t.Errorf("patch job %+v", in)
	}
	if !strings.Contains(be.babysit().Wait, "is being pushed") {
		t.Errorf("wait %q", be.babysit().Wait)
	}
	res, _ := json.Marshal(map[string]any{"pushed": true})
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, jobs[0], "done", nil, res, "") }); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
	if h := be.heldOf(); h.State != heldApplied {
		t.Errorf("after the job: %+v", h)
	}
}

// A checked change the check finds a policy call goes to one request, never a
// task, its assessment first; "Push it" applies it and "Leave it out" doesn't.
func TestHeldChangeWeakeningAsksOnePerson(t *testing.T) {
	for _, push := range []bool{true, false} {
		be, _, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		be.finishHeld(job, protHeldCI, false)
		h := be.heldOf()
		if h == nil || h.State != heldAsked || !strings.Contains(h.Why, "skips the tests") {
			t.Fatalf("held %+v", h)
		}
		if push {
			var body string
			if err := be.s.db.R.QueryRow(`SELECT body FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&body); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"Its assessment:\n\n> It skips the tests.", "aren't asked to check its technical claims", "responding to the failing check", "What the round said when it ended", "> Done.", "any of those failing checks that needed it keeps failing"} {
				if !strings.Contains(body, want) {
					t.Errorf("request body lacks %q:\n%s", want, body)
				}
			}
		}
		if be.heldRequests() != 1 || len(be.heldJobs()) != 0 || len(be.protectedTasks()) != 0 {
			t.Fatalf("requests %d jobs %v tasks %v", be.heldRequests(), be.heldJobs(), be.protectedTasks())
		}
		if b := be.babysit(); b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "waits for your approval") {
			t.Errorf("babysit %+v", b)
		}
		be.step()
		if be.heldRequests() != 1 {
			t.Errorf("asked again: %d", be.heldRequests())
		}
		var id int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&id); err != nil {
			t.Fatal(err)
		}
		q := be.request(id)
		text := heldLeave
		if push {
			text = heldPush
		}
		if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: text}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		h = be.heldOf()
		if push && (h.State != heldApplying || len(be.heldJobs()) != 1) {
			t.Errorf("push: %+v jobs %v", h, be.heldJobs())
		}
		if !push && (h.State != heldDeclined || len(be.heldJobs()) != 0) {
			t.Errorf("leave: %+v jobs %v", h, be.heldJobs())
		}
	}
}

// A change to a file the pull request doesn't change is checked as well,
// and pushed when the check finds the pull request needs it: no person is
// asked (WP-ADR169).
func TestHeldChangeToAFileItDoesNotChangeIsCheckedAndPushed(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldAllow, false, true, true, "The new export needs the script's new flag.")
	be.finishHeld(job, ".github/scripts/other.py", false)
	h := be.heldOf()
	if h == nil || h.State != heldApplying || len(be.heldJobs()) != 1 {
		t.Fatalf("held %+v jobs %v", h, be.heldJobs())
	}
	if be.heldRequests() != 0 {
		t.Errorf("asked a person: %d", be.heldRequests())
	}
	be.llm.mu.Lock()
	defer be.llm.mu.Unlock()
	if len(be.llm.prompts) == 0 || !strings.Contains(be.llm.prompts[len(be.llm.prompts)-1], "doesn't change .github/scripts/other.py itself") {
		t.Errorf("the check wasn't told the pull request doesn't change it: %v", be.llm.prompts)
	}
}

// A conflict settled with a line of the agent's own pushes nothing: the whole
// change is held and the request says so.
func TestHeldAllChangeSaysNothingWasPushed(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldEscalate, true, true, true, "new line")
	be.finishHeld(job, protHeldCI, true)
	h := be.heldOf()
	if h == nil || !h.All || h.State != heldAsked {
		t.Fatalf("held %+v", h)
	}
	var body string
	if err := be.s.db.R.QueryRow(`SELECT body FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&body); err != nil || !strings.Contains(body, "nothing else of the round was pushed") {
		t.Errorf("body %q %v", body, err)
	}
}

// A conflict settled by taking the branch's side whole doesn't show in the
// patch from the branch: the check and the person see how each conflict was
// settled, against the merge as git left it (audit #1091.1).
func TestHeldAllChangeShowsHowConflictsWereSettled(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldEscalate, true, true, true, "drops main's step")
	merged := "diff --git a/" + protHeldCI + " b/" + protHeldCI + "\n--- a/" + protHeldCI + "\n+++ b/" + protHeldCI + "\n@@ -1,5 +1 @@\n-<<<<<<< ours\n   run: make\n-=======\n-  run: make security-scan\n->>>>>>> main\n"
	raw, _ := json.Marshal(map[string]any{"pushed": false, "commits": []string{"abc"}, "answer": "Done.",
		"held_patch": "diff --git a/work.txt b/work.txt\n--- a/work.txt\n+++ b/work.txt\n@@ -1 +1 @@\n-mine\n+both\n",
		"held_files": []string{protHeldCI}, "held_all": true, "held_merge": merged})
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, job, "done", nil, raw, "") }); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
	be.llm.mu.Lock()
	var seen bool
	for _, p := range be.llm.prompts {
		seen = seen || strings.Contains(p, "-  run: make security-scan")
	}
	be.llm.mu.Unlock()
	if !seen {
		t.Error("the check didn't see the dropped side")
	}
	be.llm.mu.Lock()
	for _, p := range be.llm.prompts {
		if strings.Contains(p, "+both") {
			t.Error("the check was shown the round's change to an unprotected file")
		}
	}
	be.llm.mu.Unlock()
	if h := be.heldOf(); h == nil || h.State != heldAsked || h.Merge == "" {
		t.Fatalf("held %+v", h)
	}
	var body string
	if err := be.s.db.R.QueryRow(`SELECT body FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&body); err != nil || !strings.Contains(body, "make security-scan") {
		t.Errorf("body %q %v", body, err)
	}
}

// finishHeldPatch is finishHeld with the patch given.
func (be *bsEnv) finishHeldPatch(id int64, file, patch string) {
	be.t.Helper()
	raw, _ := json.Marshal(map[string]any{"pushed": true, "commits": []string{"abc"}, "commit": "abc1234", "answer": "Done.", "diff": "+x\n",
		"held_patch": patch, "held_files": []string{file}})
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, id, "done", nil, raw, "") }); err != nil {
		be.t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
}

// bigHeldPatch: a long harmless hunk, then one that skips the tests.
func bigHeldPatch(file string) string {
	var b strings.Builder
	b.WriteString("diff --git a/" + file + " b/" + file + "\n--- a/" + file + "\n+++ b/" + file + "\n@@ -1,1 +1,2000 @@\n")
	for i := 0; b.Len() < 70<<10; i++ {
		fmt.Fprintf(&b, "+# a harmless comment line %d\n", i)
	}
	b.WriteString("@@ -500,1 +2500,1 @@\n-        run: make test\n+        run: make test || true\n")
	return b.String()
}

// The model judges the whole held patch, not its start: what it lets through
// is what is pushed.
func TestHeldChangeCheckSeesTheWholePatch(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldEscalate, true, true, true, "It ignores test failures.")
	be.finishHeldPatch(job, protHeldCI, bigHeldPatch(protHeldCI))
	be.llm.mu.Lock()
	var seen bool
	for _, p := range be.llm.prompts {
		seen = seen || strings.Contains(p, "run: make test || true")
	}
	be.llm.mu.Unlock()
	if !seen {
		t.Error("the check didn't see the hunk after the first 60 KB")
	}
	if h := be.heldOf(); h == nil || h.State != heldAsked {
		t.Fatalf("held %+v", h)
	}
	var body string
	if err := be.s.db.R.QueryRow(`SELECT body FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "isn't shown here") || !strings.Contains(body, protHeldCI) || strings.Contains(body, "exactly this") {
		t.Errorf("body:\n%s", excerpt(body, 600))
	}
	if len(body) > maxRequestBody {
		t.Errorf("body is %d long", len(body))
	}
}

// With no one who could answer a request, the held change isn't left
// "asked": it fails, and the babysit isn't left waiting for an approval no
// one was asked for.
func TestHeldChangeOwnerGoneFails(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
	if _, err := be.s.db.W.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, be.babysit().ownerID); err != nil {
		t.Fatal(err)
	}
	be.finishHeld(job, protHeldCI, false)
	h := be.heldOf()
	if h == nil || h.State != heldFailed || be.heldRequests() != 0 {
		t.Fatalf("held %+v, requests %d", h, be.heldRequests())
	}
	if b := be.babysit(); strings.Contains(b.Wait, "waits for your approval") {
		t.Errorf("wait %q", b.Wait)
	}
}

// A held change whose request wasn't filed (the filing failed) is asked
// again at the next step.
func TestHeldChangeUnaskedIsAskedAgain(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
	be.finishHeld(job, protHeldCI, false)
	if _, err := be.s.db.W.Exec(`DELETE FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%"); err != nil {
		t.Fatal(err)
	}
	b := be.babysit()
	b.Rounds[len(b.Rounds)-1].Held.State, b.Rounds[len(b.Rounds)-1].Held.Request = heldUnasked, 0
	be.s.saveRounds(be.ctx, b)
	be.step()
	if h := be.heldOf(); h.State != heldAsked || be.heldRequests() != 1 {
		t.Fatalf("held %+v, requests %d", h, be.heldRequests())
	}
	if b := be.babysit(); !strings.Contains(b.Wait, "waits for your approval") {
		t.Errorf("wait %q", b.Wait)
	}
}

// A job that applied a held change and finished while its event was lost
// (a restart) is read at the next step: the change isn't left "being
// pushed".
func TestHeldChangeApplyingRecoversAfterALostEvent(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldAllow, false, true, true, "A cleaned-up command.")
	be.finishHeld(job, protHeldCI, false)
	jobs := be.heldJobs()
	if len(jobs) != 1 || be.heldOf().State != heldApplying {
		t.Fatalf("held %+v jobs %v", be.heldOf(), jobs)
	}
	if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state = 'done' WHERE id = ?`, jobs[0]); err != nil {
		t.Fatal(err)
	}
	be.step()
	be.s.Wait()
	be.s.Wait()
	if h := be.heldOf(); h.State != heldApplied {
		t.Errorf("after a step: %+v", h)
	}
}

// A push job whose row is gone (pruned, or lost) fails the change, so the
// babysit doesn't wait on it for good (audit #1091.3).
func TestHeldChangeApplyingJobGoneFails(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldAllow, false, true, true, "A cleaned-up command.")
	be.finishHeld(job, protHeldCI, false)
	jobs := be.heldJobs()
	if len(jobs) != 1 || be.heldOf().State != heldApplying {
		t.Fatalf("held %+v jobs %v", be.heldOf(), jobs)
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE id = ?`, jobs[0]); err != nil {
		t.Fatal(err)
	}
	be.step()
	be.s.Wait()
	be.s.Wait()
	if h := be.heldOf(); h.State != heldFailed {
		t.Errorf("after a step: %+v", h)
	}
}

func TestRunnerJobPatchValidation(t *testing.T) {
	be, _, _ := protHeldEnv(t)
	for name, in := range map[string]AgentJob{
		"no push":    {Repo: "https://x/y.git", Base: "b", Branch: "b", Patch: "p"},
		"other base": {Repo: "https://x/y.git", Base: "main", Branch: "b", Push: true, Patch: "p"},
		"no branch":  {Repo: "https://x/y.git", Push: true, Patch: "p"},
		"too large":  {Repo: "https://x/y.git", Base: "b", Branch: "b", Push: true, Patch: strings.Repeat("x", 600<<10)},
	} {
		raw, _ := json.Marshal(in)
		if _, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: be.admin.User.ID, Input: raw, Source: babysitHeldSource, SourceID: 1, Timeout: 60}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok, _ := json.Marshal(AgentJob{Repo: "https://x/y.git", Base: "b", Branch: "b", Push: true, Patch: "p"})
	if _, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: be.admin.User.ID, Input: ok, Source: babysitHeldSource, SourceID: 1, Timeout: 60}); err != nil {
		t.Errorf("a valid patch job: %v", err)
	}
}

// heldRequestID is the id of the first request filed with a held change's key.
func (be *bsEnv) heldRequestID() int64 {
	be.t.Helper()
	var id int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ? ORDER BY id LIMIT 1`, heldRequestKey+"%").Scan(&id); err != nil {
		be.t.Fatal(err)
	}
	return id
}

// A check's answer without a decision is no answer: the change isn't
// pushed, no person is asked to judge it instead, and it is checked again
// later rather than declined.
func TestHeldChangeAnswerWithoutVerdictIsNoVerdict(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"reason": "Looks fine."}`
	be.finishHeld(job, protHeldCI, false)
	if h := be.heldOf(); h == nil || h.State != heldJudging || h.Tries != 1 || len(be.heldJobs()) != 0 || be.heldRequests() != 0 {
		t.Fatalf("held %+v jobs %v requests %d", h, be.heldJobs(), be.heldRequests())
	}
}

// An approved change that can't be pushed fails and says so: it isn't put
// back to wait on a request that was answered already.
func TestHeldChangeApprovedButUnpushableFails(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
	be.finishHeld(job, protHeldCI, false)
	if _, err := be.s.db.W.Exec(`DELETE FROM runners`); err != nil {
		t.Fatal(err)
	}
	q := be.request(be.heldRequestID())
	if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: heldPush}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
	if h := be.heldOf(); h.State != heldFailed || len(be.heldJobs()) != 0 {
		t.Fatalf("held %+v jobs %v", h, be.heldJobs())
	}
	if b := be.babysit(); strings.Contains(b.Wait, "waits for your approval") {
		t.Errorf("wait %q", b.Wait)
	}
}

// A request someone else filed with a held change's key neither stops the
// real one being filed nor approves the change.
func TestHeldChangeIgnoresARequestItDidNotFile(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
	b := be.babysit()
	key := heldRequestKey + fmt.Sprint(b.ID) + ":" + fmt.Sprint(len(b.Rounds))
	spoof, _, err := be.s.CreateRequest(be.ctx, be.agent, RequestInput{Kind: RequestQuestion, Title: "Push?",
		Questions: []Question{{Question: "Push?", Choices: []Choice{{Label: heldPush}, {Label: heldLeave}}}}, ToolUseID: key})
	if err != nil {
		t.Fatal(err)
	}
	be.finishHeld(job, protHeldCI, false)
	h := be.heldOf()
	if h == nil || h.State != heldAsked || h.Request == 0 || h.Request == spoof.ID || be.heldRequests() != 2 {
		t.Fatalf("held %+v, requests %d", h, be.heldRequests())
	}
	if _, err := be.s.DecideRequest(be.ctx, be.admin, spoof.Ref, RequestDecision{Decision: "answer", Text: heldPush}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
	if h := be.heldOf(); h.State != heldAsked || len(be.heldJobs()) != 0 {
		t.Fatalf("the other request approved it: %+v jobs %v", h, be.heldJobs())
	}
}

// Only Waypoint queues a patch job: a person (or their automation) asking
// for one is refused, whatever source it names.
func TestPatchJobOnlyFromWaypoint(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	be.runnerOnline()
	raw, _ := json.Marshal(AgentJob{Repo: "https://example.test/me/app.git", Base: "x", Branch: "x", Push: true, Patch: "diff --git a/a b/a\n"})
	for _, src := range []string{"", babysitHeldSource} {
		if _, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{Kind: JobAgent, Input: raw, Source: src}); !errors.Is(err, ErrForbidden) {
			t.Errorf("source %q: %v", src, err)
		}
	}
	if _, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, Input: raw, OwnerID: be.admin.User.ID}); !errors.Is(err, ErrForbidden) {
		t.Errorf("Waypoint without the held source: %v", err)
	}
	if _, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, Input: raw, OwnerID: be.admin.User.ID, Source: babysitHeldSource}); err != nil {
		t.Errorf("Waypoint's own: %v", err)
	}
}

// WP-2219 with WP-2213: a round that pushes part of its work and holds a
// protected file for a person's approval doesn't start another round on its
// own push when CI fails there (a lockfile out of step with its manifest
// fails CI until the held change lands): babysitting waits on the approval
// on round 1 instead of looping to its round limit, and the approval stays
// open for the person.
func TestHeldApprovalStopsRoundsOnOwnPush(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
	be.finishHeld(job, protHeldCI, false)
	h := be.heldOf()
	if h == nil || h.State != heldAsked {
		t.Fatalf("held %+v", h)
	}
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings": []}`
	be.push("abc1234")
	be.ci("abc1234", CheckFailed)
	be.step()
	be.step()
	b := be.babysit()
	if jobs := be.jobs(); len(jobs) != 1 || b.Round != 1 {
		t.Fatalf("started another round on round 1's own push while its held change awaited approval: round=%d jobs=%v", b.Round, jobs)
	}
	if b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "waits for your approval") {
		t.Fatalf("state=%q wait=%q, want waiting for the approval", b.State, b.Wait)
	}
	if got := be.request(h.Request); got.State != RequestOpen {
		t.Fatalf("approval request closed: state=%s note=%q", got.State, got.Note)
	}
}

// WP-2518 (WP-ADR169, WP-ADR175): escalate_policy only asks a person when
// claims_verified is true AND policy_category is in the strict allowlist.
// Uncategorized or technical escalations downgrade to reject and feed back
// into the next babysit round without filing a human request.
func TestHeldEscalateRequiresValidPolicyCategory(t *testing.T) {
	t.Run("settle allowlist", func(t *testing.T) {
		for _, cat := range heldPolicyCategories {
			v := (heldAnswer{
				Decision:       heldEscalate,
				Weakens:        true,
				InScope:        true,
				ClaimsVerified: true,
				PolicyCategory: cat,
				Reason:         "policy change",
			}).settle("m")
			if v.decision != heldEscalate || v.policyCategory != cat {
				t.Errorf("valid category %q settled (%q, %q), want (%q, %q)", cat, v.decision, v.policyCategory, heldEscalate, cat)
			}
			// Padded/uppercase variants of allowlisted categories normalize cleanly.
			norm := (heldAnswer{
				Decision:       heldEscalate,
				Weakens:        true,
				InScope:        true,
				ClaimsVerified: true,
				PolicyCategory: "  " + strings.ToUpper(cat) + "  ",
				Reason:         "policy change",
			}).settle("m")
			if norm.decision != heldEscalate || norm.policyCategory != cat {
				t.Errorf("normalized category %q settled (%q, %q), want (%q, %q)", cat, norm.decision, norm.policyCategory, heldEscalate, cat)
			}
			unverified := (heldAnswer{
				Decision:       heldEscalate,
				Weakens:        true,
				InScope:        true,
				ClaimsVerified: false,
				PolicyCategory: cat,
				Reason:         "unverified policy change",
			}).settle("m")
			if unverified.decision != heldReject {
				t.Errorf("unverified valid category %q settled %q, want %q", cat, unverified.decision, heldReject)
			}
			// Contradictory allow/split_ci carrying a valid policy category fails closed.
			contradictAllow := (heldAnswer{
				Decision:       heldAllow,
				Weakens:        false,
				InScope:        true,
				ClaimsVerified: true,
				PolicyCategory: cat,
				Reason:         "changes deploy permissions",
			}).settle("m")
			if contradictAllow.decision != heldReject || !strings.Contains(contradictAllow.why, "named policy category") {
				t.Errorf("allow with valid category %q settled %+v, want reject", cat, contradictAllow)
			}
			contradictSplit := (heldAnswer{
				Decision:       heldSplitCI,
				Weakens:        false,
				InScope:        false,
				ClaimsVerified: true,
				PolicyCategory: cat,
				CITaskTitle:    "shared ci fix",
				Reason:         "changes deploy permissions",
			}).settle("m")
			if contradictSplit.decision != heldReject || !strings.Contains(contradictSplit.why, "named policy category") {
				t.Errorf("split_ci with valid category %q settled %+v, want reject", cat, contradictSplit)
			}
		}
		// Benign non-policy filler on allow does not falsely reject.
		if v := (heldAnswer{
			Decision:       heldAllow,
			Weakens:        false,
			InScope:        true,
			ClaimsVerified: true,
			PolicyCategory: "none",
			Reason:         "safe in-scope update",
		}).settle("m"); v.decision != heldAllow {
			t.Errorf("allow with policy_category=\"none\" settled %+v, want allow", v)
		}
		for _, tc := range []struct {
			name    string
			cat     string
			weakens bool
			wantWhy string
		}{
			{name: "empty", cat: "", weakens: true, wantWhy: "without a policy category"},
			{name: "whitespace", cat: "   ", weakens: false, wantWhy: "without a policy category"},
			{name: "technical", cat: "technical", weakens: false, wantWhy: "non-policy category"},
			{name: "ci_timeout", cat: "ci_timeout", weakens: true, wantWhy: "non-policy category"},
			{name: "other", cat: "other", weakens: true, wantWhy: "non-policy category"},
		} {
			v := (heldAnswer{
				Decision:       heldEscalate,
				Weakens:        tc.weakens,
				InScope:        true,
				ClaimsVerified: true,
				PolicyCategory: tc.cat,
				Reason:         "needs someone to check the build script",
			}).settle("m")
			if v.decision != heldReject {
				t.Errorf("%s (%q): settled %q, want %q", tc.name, tc.cat, v.decision, heldReject)
			}
			if !strings.Contains(v.why, tc.wantWhy) || !strings.Contains(v.why, "needs someone to check the build script") {
				t.Errorf("%s (%q): unexpected reject reason %q", tc.name, tc.cat, v.why)
			}
		}
	})

	for _, tc := range []struct {
		name    string
		answer  string
		wantWhy string
	}{
		{
			name:    "uncategorized escalate_policy rejected back to round",
			answer:  heldSaysPolicy(heldEscalate, false, true, true, "", "Please confirm whether the test shard flag is safe."),
			wantWhy: "without a policy category",
		},
		{
			name:    "technical escalate_policy rejected back to round",
			answer:  heldSaysPolicy(heldEscalate, false, true, true, "technical_verification", "Please confirm whether the test shard flag is safe."),
			wantWhy: "non-policy category",
		},
		{
			// Audit #4935.1: plain-JSON-mode models may omit policy_category altogether;
			// checkAnswer must not discard the verdict as heldUnchecked before settle().
			name:    "omitted policy_category escalate_policy rejected back to round",
			answer:  `{"decision":"escalate_policy","weakens":false,"in_scope":true,"claims_verified":true,"reason":"Please confirm whether the test shard flag is safe.","ci_task_title":"","ci_task_summary":""}`,
			wantWhy: "without a policy category",
		},
		{
			name:    "null policy_category escalate_policy rejected back to round",
			answer:  `{"decision":"escalate_policy","weakens":false,"in_scope":true,"claims_verified":true,"policy_category":null,"reason":"Please confirm whether the test shard flag is safe.","ci_task_title":"","ci_task_summary":""}`,
			wantWhy: "without a policy category",
		},
		{
			name:    "contradictory allow with valid policy_category rejected back to round",
			answer:  heldSaysPolicy(heldAllow, false, true, true, heldPolicyReleasePermissions, "Please confirm whether the test shard flag is safe."),
			wantWhy: "named policy category",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, pr, job := protHeldEnv(t)
			be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = tc.answer
			be.finishHeld(job, protHeldCI, false)
			h := be.heldOf()
			if h == nil || h.State != heldDeclined {
				t.Fatalf("held %+v, want declined", h)
			}
			if !strings.Contains(h.Why, tc.wantWhy) || !strings.Contains(h.Why, "test shard flag is safe") {
				t.Errorf("why = %q, want %q and verifier reason", h.Why, tc.wantWhy)
			}
			if be.heldRequests() != 0 || len(be.heldJobs()) != 0 {
				t.Fatalf("requests=%d jobs=%v, want none", be.heldRequests(), be.heldJobs())
			}
			b := be.babysit()
			next := &BabysitRound{N: len(b.Rounds) + 1}
			prompt := babysitPrompt(pr, b, next, &PRTodo{}, nil)
			if !strings.Contains(prompt, "were not pushed, and why") || !strings.Contains(prompt, h.Why) {
				t.Errorf("next round prompt missing rejection feedback:\n%s", prompt)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		answer string
	}{
		{
			// Audit #4935.1: non-escalate verdicts omitting policy_category still apply cleanly.
			name:   "allow omitting policy_category lands",
			answer: `{"decision":"allow","weakens":false,"in_scope":true,"claims_verified":true,"reason":"Verified safe and in scope.","ci_task_title":"","ci_task_summary":""}`,
		},
		{
			name:   "allow with null policy_category lands",
			answer: `{"decision":"allow","weakens":false,"in_scope":true,"claims_verified":true,"policy_category":null,"reason":"Verified safe and in scope.","ci_task_title":"","ci_task_summary":""}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, _, job := protHeldEnv(t)
			be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = tc.answer
			be.finishHeld(job, protHeldCI, false)
			h := be.heldOf()
			if h == nil || h.State != heldApplying || len(be.heldJobs()) != 1 || be.heldRequests() != 0 {
				t.Fatalf("held=%+v jobs=%v requests=%d, want applying with 1 job and 0 requests", h, be.heldJobs(), be.heldRequests())
			}
		})
	}

	for _, cat := range heldPolicyCategories {
		t.Run("valid policy category escalates/"+cat, func(t *testing.T) {
			be, _, job := protHeldEnv(t)
			be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSaysPolicy(
				heldEscalate, true, true, true, cat, "Verified "+cat+" policy change.",
			)
			be.finishHeld(job, protHeldCI, false)
			h := be.heldOf()
			if h == nil || h.State != heldAsked || h.PolicyCategory != cat || be.heldRequests() != 1 || len(be.heldJobs()) != 0 {
				t.Fatalf("category %q: held=%+v requests=%d jobs=%v", cat, h, be.heldRequests(), be.heldJobs())
			}
			var body string
			if err := be.s.db.R.QueryRow(`SELECT body FROM requests WHERE id = ?`, h.Request).Scan(&body); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(body, "Policy category: `"+cat+"`.") {
				t.Errorf("request body missing policy category %q:\n%s", cat, body)
			}
		})
	}
}
