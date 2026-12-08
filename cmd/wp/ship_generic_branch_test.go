package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// On a generic branch like t3/<hash>, wp ship KEY must still ship when
// follow-up fix commits omit the issue key (or when a pre-PR review already
// held the branch), instead of silently closing the open issue Done with no
// pull request (WP-2259). Safety invariants for closed tasks, unrelated
// branches, mixed-task branches, --no-ship, and multi-key partial matches stay
// intact.
func TestShipGenericBranchFollowUpCommits(t *testing.T) {
	var holdNext atomic.Bool
	e := newEnvServing(t, nil, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if holdNext.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"held":"Pushed. Waypoint reviews this change before opening its pull request."}`))
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	me := e.login()
	ctx := context.Background()
	fg := &openForge{}
	e.svc.Forges = fg
	kind, base, token := "forgejo", "https://git.example.com", "tok"
	f, err := e.svc.CreateForge(ctx, me, core.ForgeInput{Kind: &kind, BaseURL: &base, Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	forgePeople(t, e, me, f)
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/waypoint", false); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	bare := filepath.Join(t.TempDir(), "origin.git")
	sh(t, "", "init", "-q", "--bare", bare)
	dir := gitRepo(t, "git@git.example.com:robin/waypoint.git")
	sh(t, dir, "config", "url."+bare+".pushInsteadOf", "git@git.example.com:robin/waypoint.git")
	sh(t, dir, "checkout", "-q", "-b", "main")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "first")
	sh(t, dir, "push", "-q", "origin", "main")

	task := func(title string) string {
		t.Helper()
		iss, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: p.Key, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return iss.Key
	}
	pushedBranch := func(name string, subjects ...string) {
		t.Helper()
		sh(t, dir, "checkout", "-q", "main")
		sh(t, dir, "checkout", "-q", "-b", name)
		for _, subj := range subjects {
			sh(t, dir, "commit", "-q", "--allow-empty", "-m", subj)
		}
		sh(t, dir, "push", "-q", "-u", "origin", name)
	}
	prLinks := func(out string) string {
		t.Helper()
		m := regexp.MustCompile(`waypoint#(\d+)|(?m)^PR (\d+)\b`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no pull request in:\n%s", out)
		}
		return e.wp("pr", "show", m[1]+m[2])
	}
	inReview := func(key string) bool { return strings.Contains(e.wp("show", key), "[In Review]") }
	isDone := func(key string) bool { return strings.Contains(e.wp("show", key), "[Done]") }

	// 1. Core WP-2259 bug: t3/<hash> branch with pushed commit naming KEY +
	// pushed follow-up fix commit omitting KEY, no PR yet -> must ship, not Done.
	t1 := task("Generic branch follow-up fix")
	pushedBranch("t3/5d7325cd", "Implement feature ("+t1+")", "Fix Audit #2772.1")
	out := e.wp("ship", t1, "-m", "Ship after review")
	if len(fg.created) != 1 || !inReview(t1) || isDone(t1) {
		t.Fatalf("t3/<hash> with follow-up commit didn't ship (%d opened, done=%v):\n%s", len(fg.created), isDone(t1), out)
	}
	if links := prLinks(out); !strings.Contains(links, t1) {
		t.Errorf("PR not linked to %s:\n%s", t1, links)
	}

	// 2. Follow-up commit with dash-number technical tokens (UTF-8, HTTP-2,
	// SHA-256, non-0) must not be mistaken for another task key.
	t2 := task("Technical tokens in follow-up")
	pushedBranch("t3/abc12345", "Add encoder ("+t2+")", "Fix UTF-8 and SHA-256 edge case for HTTP-2 non-0 exit")
	out = e.wp("ship", t2, "-m", "Ship it")
	if len(fg.created) != 2 || !inReview(t2) {
		t.Fatalf("technical dash-number tokens blocked ship (%d opened):\n%s", len(fg.created), out)
	}

	// 3. Held task (no key argument on CLI) on t3/<hash> branch with follow-up commit.
	t3 := task("Held on generic branch")
	pushedBranch("t3/held9999", "Add widget ("+t3+")", "Address review feedback")
	e.wp("take", t3)
	out = e.wp("ship", "-m", "Ship held")
	if len(fg.created) != 3 || !inReview(t3) {
		t.Fatalf("held task on t3/<hash> didn't ship (%d opened):\n%s", len(fg.created), out)
	}
	if links := prLinks(out); !strings.Contains(links, t3) {
		t.Errorf("PR not linked to held task %s:\n%s", t3, links)
	}

	// 4. Held pre-PR review on t3/<hash> where NO commit subject names the key:
	// first wp ship pushes and gets held; agent commits & pushes fix without key;
	// second wp ship must still ship and open the PR instead of closing Done.
	t4 := task("Held pre-PR review without key in commits")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldonly")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Implement change without key")
	holdNext.Store(true)
	out = e.wp("ship", t4, "-m", "First ship")
	holdNext.Store(false)
	if !strings.Contains(out, "Waypoint reviews") || len(fg.created) != 3 {
		t.Fatalf("first ship wasn't held (%d opened):\n%s", len(fg.created), out)
	}
	// Commit a fix omitting the key and push it manually before the final wp ship.
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix Audit #2772.1")
	sh(t, dir, "push", "-q")
	out = e.wp("ship", t4, "-m", "Final ship")
	if len(fg.created) != 4 || !inReview(t4) || isDone(t4) {
		t.Fatalf("held branch with no key in commits didn't ship (%d opened, done=%v):\n%s", len(fg.created), isDone(t4), out)
	}
	if links := prLinks(out); !strings.Contains(links, t4) {
		t.Errorf("PR not linked to %s:\n%s", t4, links)
	}

	// 5. Multi-key ship on generic branch with follow-up fix commit omitting both keys.
	mk1, mk2 := task("Multi one"), task("Multi two")
	pushedBranch("t3/multikey", "First part ("+mk1+")", "Second part ("+mk2+")", "Fix Audit #2772.2")
	out = e.wp("ship", mk1, mk2, "-m", "Ship both")
	if len(fg.created) != 5 || !inReview(mk1) || !inReview(mk2) {
		t.Fatalf("multi-key with follow-up commit didn't ship (%d opened):\n%s", len(fg.created), out)
	}

	// 6. Branch named for another task, reused for a new task with a follow-up fix
	// commit omitting the key (and no commits naming the branch's task): ships and
	// links the new task, not the branch's task.
	other := task("Other task")
	reused := task("Reused branch task")
	pushedBranch(strings.ToLower(other)+"-reused", "Fix bug ("+reused+")", "Fix Audit #1.1")
	e.wp("take", reused)
	out = e.wp("ship", "-m", "Ship reused")
	if len(fg.created) != 6 || !inReview(reused) {
		t.Fatalf("reused branch with follow-up commit didn't ship (%d opened):\n%s", len(fg.created), out)
	}
	if links := prLinks(out); !strings.Contains(links, reused) || strings.Contains(links, other) {
		t.Errorf("reused branch linked wrong task:\n%s", links)
	}
	if inReview(other) {
		t.Errorf("other task %s moved to In Review", other)
	}

	// 7. Safety: genuinely closed/merged task on generic branch with follow-up
	// commit must NOT re-ship.
	closedTask := task("Already closed")
	pushedBranch("t3/closed1", "The work ("+closedTask+")", "Fix audit")
	e.wp("ship", closedTask, "-m", "Done already", "--no-ship")
	if out, code := e.run("ship", closedTask, "-m", "Again"); len(fg.created) != 6 || !strings.Contains(out, "already Done") {
		t.Errorf("closed task re-shipped (%d opened, exit %d):\n%s", len(fg.created), code, out)
	}

	// 8. Safety: unrelated branch with commits naming a DIFFERENT task must NOT ship.
	unrelated := task("Unrelated review")
	pushedBranch("t3/unrelated", "Work for ("+other+")", "Fix typo")
	out = e.wp("ship", unrelated, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(unrelated) || !strings.Contains(out, "Notice:") {
		t.Errorf("unrelated branch shipped (%d opened, done=%v):\n%s", len(fg.created), isDone(unrelated), out)
	}

	// 9. Safety: mixed branch with a commit naming another task + a commit naming
	// this task must NOT ship.
	mixed := task("Mixed on generic branch")
	pushedBranch("t3/mixed", "Add parser ("+other+")", "Fix redirect ("+mixed+")")
	out = e.wp("ship", mixed, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(mixed) || !strings.Contains(out, "wp pr open --issue "+mixed) {
		t.Errorf("mixed branch shipped (%d opened):\n%s", len(fg.created), out)
	}

	// 10. Safety: --no-ship still finishes without shipping or printing Notice.
	noShip := task("Explicit no-ship")
	pushedBranch("t3/noship", "Implement ("+noShip+")", "Fix audit")
	out = e.wp("ship", noShip, "-m", "Not this task's", "--no-ship")
	if len(fg.created) != 6 || !isDone(noShip) || strings.Contains(out, "Notice:") {
		t.Errorf("--no-ship behaved unexpectedly (%d opened, done=%v):\n%s", len(fg.created), isDone(noShip), out)
	}

	// 11. Safety: multi-key partial match (only part1 named, part2 has no commit)
	// must NOT ship.
	part1, part2 := task("Partial one"), task("Partial two")
	pushedBranch("t3/partial", "Implement ("+part1+")", "Fix audit")
	out = e.wp("done", part1, part2, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(part1) || !isDone(part2) || !strings.Contains(out, "Notice:") {
		t.Errorf("partial multi-key shipped (%d opened):\n%s", len(fg.created), out)
	}

	// 12. Safety: a held ship on a branch for heldA must NOT ship a different task
	// heldOther, and must NOT re-ship heldA once heldA is closed.
	heldA, heldOther := task("Held A"), task("Held Other")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldother")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Work with no key")
	holdNext.Store(true)
	e.wp("ship", heldA, "-m", "Hold A")
	holdNext.Store(false)
	out = e.wp("ship", heldOther, "-m", "Reviewed other")
	if len(fg.created) != 6 || !isDone(heldOther) {
		t.Errorf("held ship for %s shipped different task %s (%d opened):\n%s", heldA, heldOther, len(fg.created), out)
	}
	e.wp("ship", heldA, "-m", "Close A", "--no-ship")
	if out, code := e.run("ship", heldA, "-m", "Again"); len(fg.created) != 6 || !strings.Contains(out, "already Done") {
		t.Errorf("closed held ship re-shipped (%d opened, exit %d):\n%s", len(fg.created), code, out)
	}
}
