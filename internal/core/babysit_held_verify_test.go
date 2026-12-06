package core

import (
	"encoding/json"
	"strings"
	"testing"
)

// heldSharedScript is the shared runner script R-636's round edited on a pull
// request that didn't change it.
const heldSharedScript = ".forgejo/scripts/gotest-shard.sh"

func heldScriptPatch(body string) string {
	return "diff --git a/" + heldSharedScript + " b/" + heldSharedScript + "\n--- a/" + heldSharedScript + "\n+++ b/" + heldSharedScript + "\n@@ -1 +1 @@\n-go test ./...\n+" + body + "\n"
}

// heldCITasks are the shared-CI tasks filed, by key, with how many comments
// each has.
func (be *bsEnv) heldCITasks() map[string]int {
	be.t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT p.key || '-' || i.number, (SELECT count(*) FROM comments c WHERE c.issue_id = i.id)
		FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.title LIKE 'Fix shared CI%'`)
	if err != nil {
		be.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		_ = rows.Scan(&k, &n)
		out[k] = n
	}
	return out
}

// R-636: a round on a pull request that doesn't touch CI edited a shared
// runner script to get past an out-of-memory failure. The check splits it
// out: one CI task (another pull request's sighting joins it), the pull
// request rests, and no person is asked (WP-ADR169).
func TestHeldSharedCIFixIsSplitOutAndThePRRests(t *testing.T) {
	be, pr, job := protHeldEnv(t)
	raw, _ := json.Marshal(map[string]any{"decision": heldSplitCI, "weakens": false, "in_scope": false, "claims_verified": true,
		"reason":        "The shard runs out of memory on every pull request; this one's change doesn't cause it.",
		"ci_task_title": "gotest shards run out of memory", "ci_task_summary": "Lower the shard's parallelism."})
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = string(raw)
	be.finishHeldPatch(job, heldSharedScript, heldScriptPatch("go test -p 2 ./..."))
	h := be.heldOf()
	if h == nil || h.State != heldDeclined || !strings.Contains(h.Why, "split out as a shared CI fix") {
		t.Fatalf("held %+v", h)
	}
	if be.heldRequests() != 0 || len(be.heldJobs()) != 0 {
		t.Errorf("requests %d jobs %v", be.heldRequests(), be.heldJobs())
	}
	var n int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM requests`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d requests filed (%v)", n, err)
	}
	if b := be.babysit(); b.State != BabysitResting {
		t.Errorf("babysit %s (%q), want resting", b.State, b.Wait)
	}
	tasks := be.heldCITasks()
	if len(tasks) != 1 {
		t.Fatalf("CI tasks %v", tasks)
	}
	var key string
	for k := range tasks {
		key = k
	}
	if !strings.Contains(h.Why, key) {
		t.Errorf("why %q doesn't name %s", h.Why, key)
	}
	d, err := be.s.GetIssue(be.ctx, be.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	if d.Type != "bug" || PriorityName(d.Priority) != "high" || len(d.Labels) != 1 || d.Labels[0].Name != "ci" {
		t.Errorf("task %+v", d.Issue)
	}

	// The same fix seen on another pull request joins the open task.
	other := *pr
	other.Number = 8
	b := be.babysit()
	r := b.Rounds[len(b.Rounds)-1]
	if got, err := be.s.heldCITask(be.ctx, b, &other, &r, heldVerdict{decision: heldSplitCI, why: "again"}); err != nil || got != key {
		t.Fatalf("second sighting went to %q (%v), want %s", got, err, key)
	}
	if tasks := be.heldCITasks(); len(tasks) != 1 || tasks[key] != 2 {
		t.Errorf("CI tasks after a second sighting %v", tasks)
	}
}

// A rejected change, or one no model outside Claude's family could check,
// isn't pushed and asks nobody: the next round is told why (WP-ADR169).
func TestHeldRejectGoesBackToTheAgent(t *testing.T) {
	for name, answer := range map[string]string{
		"reject":   heldSays(heldReject, true, false, true, "It drops the race detector."),
		"no model": "",
		// A policy call whose claims weren't checked is no policy call.
		"unverified escalation": heldSays(heldEscalate, true, true, false, "It drops the race detector."),
	} {
		t.Run(name, func(t *testing.T) {
			be, pr, job := protHeldEnv(t)
			if answer != "" {
				be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = answer
			}
			be.finishHeld(job, protHeldCI, false)
			h := be.heldOf()
			if h == nil || h.State != heldDeclined || h.Why == "" {
				t.Fatalf("held %+v", h)
			}
			if be.heldRequests() != 0 || len(be.heldJobs()) != 0 {
				t.Errorf("requests %d jobs %v", be.heldRequests(), be.heldJobs())
			}
			b := be.babysit()
			next := &BabysitRound{N: len(b.Rounds) + 1}
			prompt := babysitPrompt(pr, b, next, &PRTodo{}, nil)
			if !strings.Contains(prompt, "were not pushed, and why") || !strings.Contains(prompt, h.Why) {
				t.Errorf("the next round isn't told why:\n%s", prompt)
			}
			var p strings.Builder
			writeAllRounds(&p, b)
			if !strings.Contains(p.String(), h.Why) {
				t.Errorf("the assessor isn't told why:\n%s", p.String())
			}
		})
	}
}

// A checked policy call is the one verdict a person is asked about, with the
// check's assessment first; a patch with a code fence of its own can't close
// the request's (audit #1100.4).
func TestHeldPolicyCallAsksOnceAndFencesThePatch(t *testing.T) {
	be, _, job := protHeldEnv(t)
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldEscalate, false, true, true, "It removes the required license check.")
	patch := "diff --git a/" + protHeldCI + " b/" + protHeldCI + "\n--- a/" + protHeldCI + "\n+++ b/" + protHeldCI + "\n@@ -1 +1,3 @@\n-run: make license\n+run: |\n+  echo '```'\n+  make\n"
	be.finishHeldPatch(job, protHeldCI, patch)
	if h := be.heldOf(); h == nil || h.State != heldAsked || be.heldRequests() != 1 {
		t.Fatalf("held %+v requests %d", h, be.heldRequests())
	}
	var body string
	if err := be.s.db.R.QueryRow(`SELECT body FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Its assessment:\n\n> It removes the required license check.") {
		t.Errorf("the assessment isn't first:\n%s", body)
	}
	if !strings.Contains(body, "````diff\n") || !strings.Contains(body, "echo '```'\n+  make\n````") {
		t.Errorf("the patch's own fence isn't escaped:\n%s", body)
	}
}

// A request askHeld filed that was closed already isn't waited on again
// (audit #1100.1): answered "Leave it out" or dismissed declines the change,
// answered "Push it" pushes it, and an open one is still waited on.
func TestHeldAskedRequestClosedIsNotWaitedOn(t *testing.T) {
	for _, c := range []struct {
		state, answer, want string
	}{
		{RequestOpen, "", heldAsked},
		{RequestAnswered, heldLeave, heldDeclined},
		{RequestDismissed, "", heldDeclined},
		{RequestAnswered, heldPush, heldApplying},
	} {
		be, _, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		be.finishHeld(job, protHeldCI, false)
		id := be.heldRequestID()
		if _, err := be.s.db.W.Exec(`UPDATE requests SET state = ?, answer = ? WHERE id = ?`, c.state, c.answer, id); err != nil {
			t.Fatal(err)
		}
		// The request's answer was lost (a restart): the change is back to
		// unasked, with its request recorded.
		b := be.babysit()
		b.Rounds[len(b.Rounds)-1].Held.State = heldUnasked
		be.s.saveRounds(be.ctx, b)
		be.step()
		be.s.Wait()
		be.s.Wait()
		if h := be.heldOf(); h.State != c.want || be.heldRequests() != 1 {
			t.Errorf("%s %q: held %+v, requests %d", c.state, c.answer, h, be.heldRequests())
		}
	}
}
