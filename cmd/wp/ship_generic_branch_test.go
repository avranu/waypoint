package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// On a generic branch like t3/<hash>, wp ship KEY must still ship when
// follow-up fix commits omit the issue key, when a pre-PR review already held
// the branch, or when this checkout holds a fresh claim for KEY on that
// branch, instead of silently closing the open issue Done with no pull request
// (WP-2259). Safety invariants for closed tasks, unrelated branches, branches
// named for another task, mixed-task branches (including merged-in side
// branches), --no-ship, switched-branch claims, and multi-key partial matches
// stay intact.
//
// This test uses only public wp CLI commands so it compiles and reproduces the
// failure behaviorally against pre-fix code.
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
	wp := func(args ...string) string {
		t.Helper()
		out, code := e.run(args...)
		if code != 0 {
			t.Errorf("wp %v failed (exit %d):\n%s", args, code, out)
		}
		return out
	}
	prNum := func(out string) int {
		t.Helper()
		m := regexp.MustCompile(`waypoint#(\d+)|(?m)^PR (\d+)\b`).FindStringSubmatch(out)
		if m == nil {
			t.Errorf("no pull request in:\n%s", out)
			return 0
		}
		n, _ := strconv.Atoi(m[1] + m[2])
		return n
	}
	prLinks := func(out string) string {
		t.Helper()
		n := prNum(out)
		if n == 0 {
			return ""
		}
		return wp("pr", "show", strconv.Itoa(n))
	}
	statusOf := func(key string) string {
		t.Helper()
		var d struct {
			Status struct {
				Name string `json:"name"`
			} `json:"status"`
		}
		raw := wp("show", key, "--json")
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatalf("wp show %s --json: %v\n%s", key, err, raw)
		}
		return d.Status.Name
	}
	inReview := func(key string) bool { return statusOf(key) == "In Review" }
	isDone := func(key string) bool { return statusOf(key) == "Done" }
	openedSince := func(before int) int { return len(fg.created) - before }
	hasHeldEntry := func(branch string) bool {
		var st struct {
			HeldShips map[string]any `json:"held_ships"`
		}
		if err := readJSON(filepath.Join(e.dir, "state.json"), &st); err != nil {
			// Unreadable state proves neither held nor cleared.
			t.Errorf("reading state.json for %s's held record: %v", branch, err)
			return false
		}
		for k := range st.HeldShips {
			if strings.HasSuffix(k, "\x00"+branch) {
				return true
			}
		}
		return false
	}

	// 1. Core WP-2259 bug: t3/<hash> branch with pushed commit naming KEY +
	// pushed follow-up fix commit omitting KEY, no PR yet -> must ship, not Done.
	before := len(fg.created)
	t1 := task("Generic branch follow-up fix")
	pushedBranch("t3/5d7325cd", "Implement feature ("+t1+")", "Fix Audit #2772.1")
	out := wp("ship", t1, "-m", "Ship after review")
	if openedSince(before) != 1 || !inReview(t1) || isDone(t1) {
		t.Errorf("t3/<hash> with follow-up commit didn't ship (+%d opened, done=%v):\n%s", openedSince(before), isDone(t1), out)
	} else if links := prLinks(out); links != "" && !strings.Contains(links, t1) {
		t.Errorf("PR not linked to %s:\n%s", t1, links)
	}

	// 2. Follow-up commit with dash-number technical tokens
	// (UTF-8, HTTP-2, SHA-256, non-0) must not be mistaken for another task key.
	before = len(fg.created)
	t2 := task("Technical tokens in follow-up")
	pushedBranch("t3/tech-tokens", "Add encoder ("+t2+")", "Fix UTF-8 and SHA-256 edge case for HTTP-2 non-0 exit")
	out = wp("ship", t2, "-m", "Ship it")
	if openedSince(before) != 1 || !inReview(t2) {
		t.Errorf("technical dash-number tokens blocked ship (+%d opened):\n%s", openedSince(before), out)
	}

	// 3. Claimed task (no key argument on CLI) on t3/<hash> branch with follow-up commit.
	before = len(fg.created)
	t3 := task("Claimed on generic branch")
	pushedBranch("t3/claim999", "Add widget ("+t3+")", "Address review feedback")
	wp("take", t3)
	out = wp("ship", "-m", "Ship claimed")
	if openedSince(before) != 1 || !inReview(t3) {
		t.Errorf("claimed task on t3/<hash> didn't ship (+%d opened):\n%s", openedSince(before), out)
	} else if links := prLinks(out); links != "" && !strings.Contains(links, t3) {
		t.Errorf("PR not linked to claimed task %s:\n%s", t3, links)
	}

	// 4. Held pre-PR review on t3/<hash> where NO commit subject names the key:
	// first wp ship pushes and gets held; agent commits & pushes fix without key;
	// second wp ship must still ship and open the PR, and clear the held record.
	before = len(fg.created)
	t4 := task("Held pre-PR review without key in commits")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldonly")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Implement change without key")
	holdNext.Store(true)
	out = wp("ship", t4, "-m", "First ship")
	holdNext.Store(false)
	if !strings.Contains(out, "Waypoint reviews") || openedSince(before) != 0 {
		t.Errorf("first ship wasn't held (+%d opened):\n%s", openedSince(before), out)
	}
	if !hasHeldEntry("t3/heldonly") {
		t.Error("expected held ship record to be saved after held response")
	}
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix Audit #2772.1")
	sh(t, dir, "push", "-q")
	out = wp("ship", t4, "-m", "Final ship")
	if openedSince(before) != 1 || !inReview(t4) || isDone(t4) {
		t.Errorf("held branch with no key in commits didn't ship (+%d opened, done=%v):\n%s", openedSince(before), isDone(t4), out)
	} else if links := prLinks(out); links != "" && !strings.Contains(links, t4) {
		t.Errorf("PR not linked to %s:\n%s", t4, links)
	}
	if hasHeldEntry("t3/heldonly") {
		t.Error("expected held ship record to be cleared once PR opened")
	}

	// 5. Claimed task in this checkout on t3/<hash> with NO key in any commit and
	// NO earlier held ship -> wp ship KEY still ships via checkout claim,
	// including when wp take ran from a subdirectory.
	before = len(fg.created)
	tClaim := task("Claimed with unkeyed commits")
	pushedBranch("t3/claimunkeyed", "Implement change", "Fix Audit #1")
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Run("take-in-subdir", func(t *testing.T) {
		t.Chdir(sub)
		if out, code := e.run("take", tClaim); code != 0 {
			t.Errorf("wp take %s in subdir failed (exit %d):\n%s", tClaim, code, out)
		}
	})
	out = wp("ship", tClaim, "-m", "Ship via claim")
	if openedSince(before) != 1 || !inReview(tClaim) || isDone(tClaim) {
		t.Errorf("claimed task from subdir with unkeyed commits didn't ship (+%d opened, done=%v):\n%s", openedSince(before), isDone(tClaim), out)
	}

	// 6. Multi-key ship on generic branch with follow-up fix commit omitting both keys.
	before = len(fg.created)
	mk1, mk2 := task("Multi one"), task("Multi two")
	pushedBranch("t3/multikey", "First part ("+mk1+")", "Second part ("+mk2+")", "Fix Audit #2772.2")
	out = wp("ship", mk1, mk2, "-m", "Ship both")
	if openedSince(before) != 1 || !inReview(mk1) || !inReview(mk2) {
		t.Errorf("multi-key with follow-up commit didn't ship (+%d opened):\n%s", openedSince(before), out)
	}

	// 7. Safety: a branch explicitly named for ANOTHER task with unkeyed commits
	// plus one commit naming this task must NOT be hijacked under this task.
	other := task("Other task")
	before = len(fg.created)
	hijack := task("Attempted hijack")
	pushedBranch(strings.ToLower(other)+"-work", "Add parser", "Add tests", "Fix typo ("+hijack+")")
	out = wp("ship", hijack, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(hijack) || !strings.Contains(out, "wp pr open --issue "+hijack) {
		t.Errorf("branch named for %s was hijacked by %s (+%d opened):\n%s", other, hijack, openedSince(before), out)
	}

	// 8. Safety: a claim taken on one branch must NOT ship an unrelated branch
	// switched to later, nor a branch named for another task, nor a branch with
	// a commit naming another task.
	before = len(fg.created)
	switched := task("Claimed on branch A, switched to B")
	pushedBranch("t3/branch-a", "Work A")
	wp("take", switched)
	pushedBranch("t3/branch-b", "Squashed old work")
	out = wp("ship", switched, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(switched) || !strings.Contains(out, "Notice:") {
		t.Errorf("switched-branch claim shipped unrelated branch (+%d opened):\n%s", openedSince(before), out)
	}

	before = len(fg.created)
	claimOtherBranch := task("Claimed on other task's branch")
	pushedBranch(strings.ToLower(other)+"-claimed", "Other unkeyed work")
	wp("take", claimOtherBranch)
	out = wp("ship", claimOtherBranch, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(claimOtherBranch) || !strings.Contains(out, "Notice:") {
		t.Errorf("claim on another task's branch shipped (+%d opened):\n%s", openedSince(before), out)
	}

	before = len(fg.created)
	claimOtherCommit := task("Claimed with foreign commit")
	pushedBranch("t3/claim-foreign", "Fix ("+other+")")
	wp("take", claimOtherCommit)
	out = wp("ship", claimOtherCommit, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(claimOtherCommit) || !strings.Contains(out, "Notice:") {
		t.Errorf("claim with foreign-task commit shipped (+%d opened):\n%s", openedSince(before), out)
	}

	// 9. Safety: genuinely closed/merged task on generic branch with follow-up
	// commit must NOT re-ship.
	before = len(fg.created)
	closedTask := task("Already closed")
	pushedBranch("t3/closed1", "The work ("+closedTask+")", "Fix audit")
	wp("ship", closedTask, "-m", "Done already", "--no-ship")
	if out, code := e.run("ship", closedTask, "-m", "Again"); openedSince(before) != 0 || !strings.Contains(out, "already Done") {
		t.Errorf("closed task re-shipped (+%d opened, exit %d):\n%s", openedSince(before), code, out)
	}

	// 10. Safety: unrelated branch with commits naming a DIFFERENT task must NOT ship.
	before = len(fg.created)
	unrelated := task("Unrelated review")
	pushedBranch("t3/unrelated", "Work for ("+other+")", "Fix typo")
	out = wp("ship", unrelated, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(unrelated) || !strings.Contains(out, "Notice:") {
		t.Errorf("unrelated branch shipped (+%d opened, done=%v):\n%s", openedSince(before), isDone(unrelated), out)
	}

	// 11. Safety: mixed branch with a commit naming another task + a commit naming
	// this task must NOT ship.
	before = len(fg.created)
	mixed := task("Mixed on generic branch")
	pushedBranch("t3/mixed", "Add parser ("+other+")", "Fix redirect ("+mixed+")")
	out = wp("ship", mixed, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(mixed) || !strings.Contains(out, "wp pr open --issue "+mixed) {
		t.Errorf("mixed branch shipped (+%d opened):\n%s", openedSince(before), out)
	}

	// 12. Safety: merging an unpushed side branch (--no-ff) whose commit names
	// another task must disqualify the branch from shipping under this task.
	before = len(fg.created)
	mergedOther := task("Merged side branch with other task")
	pushedBranch("t3/mergedother", "My work ("+mergedOther+")")
	sh(t, dir, "checkout", "-q", "-b", "side-other", "main")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix redirect ("+other+")")
	sh(t, dir, "checkout", "-q", "t3/mergedother")
	sh(t, dir, "merge", "-q", "--no-ff", "-m", "Merge side-other", "side-other")
	sh(t, dir, "push", "-q")
	out = wp("ship", mergedOther, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(mergedOther) || !strings.Contains(out, "Notice:") {
		t.Errorf("branch with merged-in other-task commit shipped (+%d opened):\n%s", openedSince(before), out)
	}

	// 13. Safety: --no-ship still finishes without shipping or printing Notice.
	before = len(fg.created)
	noShip := task("Explicit no-ship")
	pushedBranch("t3/noship", "Implement ("+noShip+")", "Fix audit")
	out = wp("ship", noShip, "-m", "Not this task's", "--no-ship")
	if openedSince(before) != 0 || !isDone(noShip) || strings.Contains(out, "Notice:") {
		t.Errorf("--no-ship behaved unexpectedly (+%d opened, done=%v):\n%s", openedSince(before), isDone(noShip), out)
	}

	// 14. Safety: multi-key partial match (only part1 named, part2 has no commit)
	// must NOT ship.
	before = len(fg.created)
	part1, part2 := task("Partial one"), task("Partial two")
	pushedBranch("t3/partial", "Implement ("+part1+")", "Fix audit")
	out = wp("done", part1, part2, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(part1) || !isDone(part2) || !strings.Contains(out, "Notice:") {
		t.Errorf("partial multi-key shipped (+%d opened):\n%s", openedSince(before), out)
	}

	// 15. Safety: a held ship on a branch must NOT ship if a later pushed commit
	// explicitly names another task.
	before = len(fg.created)
	heldMixed := task("Held then contaminated")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldmixed")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Initial work")
	holdNext.Store(true)
	wp("ship", heldMixed, "-m", "Hold it")
	holdNext.Store(false)
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Unrelated fix ("+other+")")
	sh(t, dir, "push", "-q")
	out = wp("ship", heldMixed, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(heldMixed) || !strings.Contains(out, "Notice:") {
		t.Errorf("held branch contaminated by %s shipped (+%d opened):\n%s", other, openedSince(before), out)
	}

	// 16. Safety: a branch held for two keys together must NOT ship when only a
	// subset of those keys is passed.
	before = len(fg.created)
	hs1, hs2 := task("Held subset one"), task("Held subset two")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldsubset")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Shared work without keys")
	holdNext.Store(true)
	wp("ship", hs1, hs2, "-m", "Hold both")
	holdNext.Store(false)
	out = wp("ship", hs1, "-m", "Reviewed only one")
	if openedSince(before) != 0 || !isDone(hs1) || !strings.Contains(out, "Notice:") {
		t.Errorf("subset of multi-key held ship shipped (+%d opened):\n%s", openedSince(before), out)
	}

	// 17. Safety: a held ship on a branch for heldA must NOT ship a different
	// task heldOther, and must NOT re-ship heldA once heldA is closed.
	before = len(fg.created)
	heldA, heldOther := task("Held A"), task("Held Other")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldother")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Work with no key")
	holdNext.Store(true)
	wp("ship", heldA, "-m", "Hold A")
	holdNext.Store(false)
	out = wp("ship", heldOther, "-m", "Reviewed other")
	if openedSince(before) != 0 || !isDone(heldOther) {
		t.Errorf("held ship for %s shipped different task %s (+%d opened):\n%s", heldA, heldOther, openedSince(before), out)
	}
	wp("ship", heldA, "-m", "Close A", "--no-ship")
	if out, code := e.run("ship", heldA, "-m", "Again"); openedSince(before) != 0 || !strings.Contains(out, "already Done") {
		t.Errorf("closed held ship re-shipped (+%d opened, exit %d):\n%s", openedSince(before), code, out)
	}

	// 18. Safety: held review on a branch named for another task must not bypass
	// the strict rule when an unkeyed commit is pushed later.
	before = len(fg.created)
	heldOtherBranch := task("Held on other task branch")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", strings.ToLower(other)+"-held")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix ("+heldOtherBranch+")")
	holdNext.Store(true)
	wp("ship", heldOtherBranch, "-m", "Hold on other branch")
	holdNext.Store(false)
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Add parser")
	sh(t, dir, "push", "-q")
	out = wp("ship", heldOtherBranch, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(heldOtherBranch) || !strings.Contains(out, "Notice:") {
		t.Errorf("held path hijacked another task's branch with unkeyed commit (+%d opened):\n%s", openedSince(before), out)
	}

	// 19. Safety: cross-project branch name and cross-project commit key (real
	// task in another project) must both be disqualified.
	otherProj, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("JobHunt"), Key: ptr("JH")})
	if err != nil {
		t.Fatal(err)
	}
	jhIssue, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: otherProj.Key, Title: "Foreign task"})
	if err != nil {
		t.Fatal(err)
	}
	before = len(fg.created)
	crossBranch := task("Cross-project branch hijack")
	pushedBranch(strings.ToLower(jhIssue.Key)+"-work", "Add parser", "Fix typo ("+crossBranch+")")
	out = wp("ship", crossBranch, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(crossBranch) || !strings.Contains(out, "Notice:") {
		t.Errorf("cross-project branch %s-work was hijacked (+%d opened):\n%s", jhIssue.Key, openedSince(before), out)
	}
	before = len(fg.created)
	crossCommit := task("Cross-project commit mix")
	pushedBranch("t3/crossproj", "Fix "+jhIssue.Key+" crash", "Fix "+crossCommit+" thing")
	out = wp("ship", crossCommit, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(crossCommit) || !strings.Contains(out, "Notice:") {
		t.Errorf("generic branch with foreign-project task %s shipped (+%d opened):\n%s", jhIssue.Key, openedSince(before), out)
	}

	// 20. Safety: detached HEAD with pushed commits beyond base emits a Notice
	// instead of closing silently.
	before = len(fg.created)
	detached := task("Detached HEAD notice")
	pushedBranch("t3/detached-src", "Work ("+detached+")")
	sh(t, dir, "checkout", "-q", "--detach", "HEAD")
	out = wp("ship", detached, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(detached) || !strings.Contains(out, "detached HEAD") {
		t.Errorf("detached HEAD closed without notice (+%d opened):\n%s", openedSince(before), out)
	}

	// 21. Safety: closed-task guard on the claimed path (3596.11) and stacked
	// child branch ignoring its pushed parent's commits (3596.10).
	before = len(fg.created)
	closedClaim := task("Closed claimed task")
	pushedBranch("t3/closedclaim", "Unkeyed work")
	wp("take", closedClaim)
	if _, err := e.svc.UpdateIssue(ctx, me, closedClaim, core.IssuePatch{Status: ptr("Done")}); err != nil {
		t.Fatal(err)
	}
	if out, code := e.run("ship", closedClaim, "-m", "Again"); openedSince(before) != 0 || !strings.Contains(out, "already Done") {
		t.Errorf("closed claimed task re-shipped (+%d opened, exit %d):\n%s", openedSince(before), code, out)
	}

	before = len(fg.created)
	stackedChild := task("Stacked child on generic branch")
	pushedBranch("t3/stack-parent", "Parent work ("+other+")")
	sh(t, dir, "checkout", "-q", "-b", "t3/stack-child")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Child work ("+stackedChild+")")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix Audit #1")
	sh(t, dir, "push", "-q", "-u", "origin", "t3/stack-child")
	out = wp("ship", stackedChild, "-m", "Ship stacked child")
	if openedSince(before) != 1 || !inReview(stackedChild) {
		t.Errorf("stacked child on generic branch didn't ship (+%d opened):\n%s", openedSince(before), out)
	}

	// 22. Safety (3609.1 / 3620.1 / 3596.4): a PUSHED --no-ff merged side branch
	// naming another task must still disqualify the branch — both when forked
	// from main and when forked from one of this branch's own commits — while a
	// stacked parent with an open PR updated via --no-ff merge remains excluded
	// and ships cleanly.
	before = len(fg.created)
	pushedSideTask := task("Pushed side branch merge")
	pushedBranch("t3/pushed-side", "Side task work ("+other+")")
	pushedBranch("t3/merged-pushed-side", "My work ("+pushedSideTask+")")
	sh(t, dir, "merge", "-q", "--no-ff", "-m", "Merge origin/t3/pushed-side", "origin/t3/pushed-side")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix Audit #1")
	sh(t, dir, "push", "-q")
	out = wp("ship", pushedSideTask, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(pushedSideTask) || !strings.Contains(out, "Notice:") {
		t.Errorf("pushed --no-ff merged side branch naming %s was hidden (+%d opened):\n%s", other, openedSince(before), out)
	}

	before = len(fg.created)
	forkedSideTask := task("Pushed side branch forked from own commit")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/forked-host")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Implement base")
	sh(t, dir, "checkout", "-q", "-b", "t3/side-from-host")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Side work ("+other+")")
	sh(t, dir, "push", "-q", "-u", "origin", "t3/side-from-host")
	sh(t, dir, "checkout", "-q", "t3/forked-host")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix ("+forkedSideTask+")")
	sh(t, dir, "merge", "-q", "--no-ff", "-m", "Merge origin/t3/side-from-host", "origin/t3/side-from-host")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix audit")
	sh(t, dir, "push", "-q", "-u", "origin", "t3/forked-host")
	out = wp("ship", forkedSideTask, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(forkedSideTask) || !strings.Contains(out, "Notice:") {
		t.Errorf("side branch forked from own commit and merged --no-ff naming %s was hidden (+%d opened):\n%s", other, openedSince(before), out)
	}

	stackedParentTask := task("Stacked parent with open PR")
	stackedMergedParent := task("Stacked child with --no-ff parent update")
	pushedBranch("t3/stack-p2", "Parent v1 ("+stackedParentTask+")")
	wp("ship", stackedParentTask, "-m", "Open parent PR")
	sh(t, dir, "checkout", "-q", "-b", "t3/stack-c2")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Child work ("+stackedMergedParent+")")
	sh(t, dir, "checkout", "-q", "t3/stack-p2")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Parent v2 ("+stackedParentTask+")")
	sh(t, dir, "push", "-q")
	sh(t, dir, "checkout", "-q", "t3/stack-c2")
	sh(t, dir, "merge", "-q", "--no-ff", "-m", "Merge updated parent", "origin/t3/stack-p2")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix Audit #2")
	sh(t, dir, "push", "-q", "-u", "origin", "t3/stack-c2")
	before = len(fg.created)
	out = wp("ship", stackedMergedParent, "-m", "Ship stacked child after parent merge")
	if openedSince(before) != 1 || !inReview(stackedMergedParent) {
		t.Errorf("stacked child after --no-ff parent update didn't ship (+%d opened):\n%s", openedSince(before), out)
	}

	// 23. Safety (3609.2 / 3596.5): a branch named for a task the server answers
	// 404 for must stay strict so an unkeyed commit cannot ship it under another
	// task. SEC-42 doesn't exist here; the server answers a task in a project the
	// caller has no role in with the same 404, so the CLI can't tell the two
	// apart and this covers both. (A RoleNone project can't be set up in this
	// test: its user is an admin.)
	before = len(fg.created)
	hiddenForeignBranch := task("Invisible foreign branch guard")
	pushedBranch("sec-42-work", "Add parser", "Fix typo ("+hiddenForeignBranch+")")
	out = wp("ship", hiddenForeignBranch, "-m", "Reviewed")
	if openedSince(before) != 0 || !isDone(hiddenForeignBranch) || !strings.Contains(out, "Notice:") {
		t.Errorf("invisible foreign-project branch sec-42-work was hijacked (+%d opened):\n%s", openedSince(before), out)
	}

	// 24. Safety (3609.3 / 3596.7): a squash-merged generic branch whose task
	// stays open must NOT open a duplicate PR, while adding a new commit on top
	// of the merged head_sha still ships.
	autos, err := e.svc.ListAutomations(ctx, me, p.Key)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	for _, a := range autos {
		if a.Rule.Trigger.Event == "pr_merged" {
			if _, err := e.svc.UpdateAutomation(ctx, me, a.ID, core.AutomationInput{Enabled: &off}); err != nil {
				t.Fatal(err)
			}
		}
	}
	tSquash := task("Squash-merged generic branch")
	pushedBranch("t3/squashed", "Implement ("+tSquash+")", "Fix typo")
	before = len(fg.created)
	out = wp("ship", tSquash, "-m", "First ship")
	squashPR := prNum(out)
	if openedSince(before) != 1 || squashPR == 0 {
		t.Errorf("initial ship of t3/squashed failed (+%d opened, pr=%d):\n%s", openedSince(before), squashPR, out)
	}
	headSHA, err := localGit("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	headSHA = strings.TrimSpace(headSHA)
	payload, _ := json.Marshal(map[string]any{
		"action":     "closed",
		"repository": map[string]any{"full_name": "robin/waypoint"},
		"pull_request": map[string]any{
			"number":   squashPR,
			"title":    "Squash-merged generic branch",
			"state":    "closed",
			"merged":   true,
			"html_url": base + "/robin/waypoint/pulls/" + strconv.Itoa(squashPR),
			"user":     map[string]string{"login": "robin"},
			"head":     map[string]string{"ref": "t3/squashed", "sha": headSHA},
			"base":     map[string]string{"ref": "main"},
		},
	})
	secret, err := e.svc.ForgeSecret(ctx, me, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	wh := http.Header{}
	wh.Set("X-Forgejo-Event", "pull_request")
	wh.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if err := e.svc.HandleForgeWebhook(ctx, f.ID, wh, payload); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if isDone(tSquash) {
		t.Errorf("expected %s to remain open after pr_merged automation disabled", tSquash)
	}
	before = len(fg.created)
	out = wp("ship", tSquash, "-m", "Already squash-merged")
	if openedSince(before) != 0 || !isDone(tSquash) {
		t.Errorf("squash-merged generic branch re-opened a duplicate PR (+%d opened, done=%v):\n%s", openedSince(before), isDone(tSquash), out)
	}
	// Adding a brand-new commit on top of the merged head_sha still ships.
	if _, err := e.svc.UpdateIssue(ctx, me, tSquash, core.IssuePatch{Status: ptr("In Progress")}); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Follow-up after squash ("+tSquash+")")
	sh(t, dir, "push", "-q")
	before = len(fg.created)
	out = wp("ship", tSquash, "-m", "Follow-up")
	if openedSince(before) != 1 {
		t.Errorf("new commit after squash-merge didn't ship (+%d opened):\n%s", openedSince(before), out)
	}
	// Rebased/amended history not descending from the merged head_sha also still ships (3620.2).
	tRebased := task("Rebased after squash-merge")
	pushedBranch("t3/squashed-rebased", "Implement ("+tRebased+")", "Fix typo")
	before = len(fg.created)
	out = wp("ship", tRebased, "-m", "Initial ship")
	rebasedPR := prNum(out)
	if openedSince(before) != 1 || rebasedPR == 0 {
		t.Errorf("initial ship of t3/squashed-rebased failed (+%d opened, pr=%d):\n%s", openedSince(before), rebasedPR, out)
	}
	oldHeadSHA, err := localGit("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	oldHeadSHA = strings.TrimSpace(oldHeadSHA)
	payload2, _ := json.Marshal(map[string]any{
		"action":     "closed",
		"repository": map[string]any{"full_name": "robin/waypoint"},
		"pull_request": map[string]any{
			"number":   rebasedPR,
			"title":    "Rebased after squash-merge",
			"state":    "closed",
			"merged":   true,
			"html_url": base + "/robin/waypoint/pulls/" + strconv.Itoa(rebasedPR),
			"user":     map[string]string{"login": "robin"},
			"head":     map[string]string{"ref": "t3/squashed-rebased", "sha": oldHeadSHA},
			"base":     map[string]string{"ref": "main"},
		},
	})
	mac2 := hmac.New(sha256.New, []byte(secret))
	mac2.Write(payload2)
	wh2 := http.Header{}
	wh2.Set("X-Forgejo-Event", "pull_request")
	wh2.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac2.Sum(nil)))
	if err := e.svc.HandleForgeWebhook(ctx, f.ID, wh2, payload2); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	sh(t, dir, "reset", "-q", "--hard", "main")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Rebased rework ("+tRebased+")")
	sh(t, dir, "push", "-q", "--force", "origin", "t3/squashed-rebased")
	before = len(fg.created)
	out = wp("ship", tRebased, "-m", "Ship rebased work")
	if openedSince(before) != 1 || isDone(tRebased) {
		t.Errorf("rebased history not descending from merged head_sha failed to ship (+%d opened, done=%v):\n%s", openedSince(before), isDone(tRebased), out)
	}

	// 25. Safety (3609.4 / 3596.1a): taking A then B on the same generic branch
	// with pushed unkeyed commits must fail closed while A is still open (not
	// silently close B Done without a PR), and ship B cleanly once A is closed.
	sameA, sameB := task("Same-branch carry A"), task("Same-branch carry B")
	pushedBranch("t3/same-carry", "Unkeyed implementation")
	wp("take", sameA)
	wp("take", sameB)
	before = len(fg.created)
	if out, code := e.run("ship", sameB, "-m", "Ship B"); code == 0 || openedSince(before) != 0 || isDone(sameB) || !strings.Contains(out, "open claims") {
		t.Errorf("same-branch multi-claim with open %s should fail closed (exit %d, +%d opened, done=%v):\n%s", sameA, code, openedSince(before), isDone(sameB), out)
	}
	if _, err := e.svc.UpdateIssue(ctx, me, sameA, core.IssuePatch{Status: ptr("Done")}); err != nil {
		t.Fatal(err)
	}
	before = len(fg.created)
	out = wp("ship", sameB, "-m", "Ship B after A done")
	if openedSince(before) != 1 || !inReview(sameB) || isDone(sameB) {
		t.Errorf("same-branch carry should ship %s once %s is closed (+%d opened, done=%v):\n%s", sameB, sameA, openedSince(before), isDone(sameB), out)
	}
}
