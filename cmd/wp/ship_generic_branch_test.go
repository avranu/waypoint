package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// On a generic branch like t3/<hash>, wp ship KEY must still ship when
// follow-up fix commits omit the issue key, when a pre-PR review already held
// the branch, or when this checkout holds the claim for KEY, instead of
// silently closing the open issue Done with no pull request (WP-2259). Safety
// invariants for closed tasks, unrelated branches, branches named for another
// task, mixed-task branches (including merged-in side branches), --no-ship,
// and multi-key partial matches stay intact.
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
	readHeld := func(branch string) *heldShipRecord {
		var st State
		_ = readJSON(filepath.Join(e.dir, "state.json"), &st)
		return st.HeldShips[heldShipKey(checkoutOf(dir), branch)]
	}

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

	// 3. Claimed task (no key argument on CLI) on t3/<hash> branch with follow-up commit.
	t3 := task("Claimed on generic branch")
	pushedBranch("t3/claim999", "Add widget ("+t3+")", "Address review feedback")
	e.wp("take", t3)
	out = e.wp("ship", "-m", "Ship claimed")
	if len(fg.created) != 3 || !inReview(t3) {
		t.Fatalf("claimed task on t3/<hash> didn't ship (%d opened):\n%s", len(fg.created), out)
	}
	if links := prLinks(out); !strings.Contains(links, t3) {
		t.Errorf("PR not linked to claimed task %s:\n%s", t3, links)
	}

	// 4. Held pre-PR review on t3/<hash> where NO commit subject names the key:
	// first wp ship pushes and gets held; agent commits & pushes fix without key;
	// second wp ship must still ship and open the PR, and clear the held record.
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
	if readHeld("t3/heldonly") == nil {
		t.Fatal("expected held ship record to be saved after held response")
	}
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix Audit #2772.1")
	sh(t, dir, "push", "-q")
	out = e.wp("ship", t4, "-m", "Final ship")
	if len(fg.created) != 4 || !inReview(t4) || isDone(t4) {
		t.Fatalf("held branch with no key in commits didn't ship (%d opened, done=%v):\n%s", len(fg.created), isDone(t4), out)
	}
	if links := prLinks(out); !strings.Contains(links, t4) {
		t.Errorf("PR not linked to %s:\n%s", t4, links)
	}
	if readHeld("t3/heldonly") != nil {
		t.Error("expected held ship record to be cleared once PR opened")
	}

	// 5. Claimed task in this checkout on t3/<hash> with NO key in any commit and
	// NO earlier held ship -> wp ship KEY still ships via checkout claim (3535.1),
	// including when wp take ran from a subdirectory (3544.1).
	tClaim := task("Claimed with unkeyed commits")
	pushedBranch("t3/claimunkeyed", "Implement change", "Fix Audit #1")
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(sub); err != nil {
		t.Fatal(err)
	}
	e.wp("take", tClaim)
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	out = e.wp("ship", tClaim, "-m", "Ship via claim")
	if len(fg.created) != 5 || !inReview(tClaim) || isDone(tClaim) {
		t.Fatalf("claimed task from subdir with unkeyed commits didn't ship (%d opened, done=%v):\n%s", len(fg.created), isDone(tClaim), out)
	}

	// 6. Multi-key ship on generic branch with follow-up fix commit omitting both keys.
	mk1, mk2 := task("Multi one"), task("Multi two")
	pushedBranch("t3/multikey", "First part ("+mk1+")", "Second part ("+mk2+")", "Fix Audit #2772.2")
	out = e.wp("ship", mk1, mk2, "-m", "Ship both")
	if len(fg.created) != 6 || !inReview(mk1) || !inReview(mk2) {
		t.Fatalf("multi-key with follow-up commit didn't ship (%d opened):\n%s", len(fg.created), out)
	}

	// 7. Safety (3535.2): a branch explicitly named for ANOTHER task with unkeyed
	// commits plus one commit naming this task must NOT be hijacked under this task.
	other := task("Other task")
	hijack := task("Attempted hijack")
	pushedBranch(strings.ToLower(other)+"-work", "Add parser", "Add tests", "Fix typo ("+hijack+")")
	out = e.wp("ship", hijack, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(hijack) || !strings.Contains(out, "wp pr open --issue "+hijack) {
		t.Errorf("branch named for %s was hijacked by %s (%d opened):\n%s", other, hijack, len(fg.created), out)
	}

	// 8. Safety: genuinely closed/merged task on generic branch with follow-up
	// commit must NOT re-ship.
	closedTask := task("Already closed")
	pushedBranch("t3/closed1", "The work ("+closedTask+")", "Fix audit")
	e.wp("ship", closedTask, "-m", "Done already", "--no-ship")
	if out, code := e.run("ship", closedTask, "-m", "Again"); len(fg.created) != 6 || !strings.Contains(out, "already Done") {
		t.Errorf("closed task re-shipped (%d opened, exit %d):\n%s", len(fg.created), code, out)
	}

	// 9. Safety: unrelated branch with commits naming a DIFFERENT task must NOT ship.
	unrelated := task("Unrelated review")
	pushedBranch("t3/unrelated", "Work for ("+other+")", "Fix typo")
	out = e.wp("ship", unrelated, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(unrelated) || !strings.Contains(out, "Notice:") {
		t.Errorf("unrelated branch shipped (%d opened, done=%v):\n%s", len(fg.created), isDone(unrelated), out)
	}

	// 10. Safety: mixed branch with a commit naming another task + a commit naming
	// this task must NOT ship.
	mixed := task("Mixed on generic branch")
	pushedBranch("t3/mixed", "Add parser ("+other+")", "Fix redirect ("+mixed+")")
	out = e.wp("ship", mixed, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(mixed) || !strings.Contains(out, "wp pr open --issue "+mixed) {
		t.Errorf("mixed branch shipped (%d opened):\n%s", len(fg.created), out)
	}

	// 11. Safety (3535.4): merging a side branch (--no-ff) whose commit names
	// another task must disqualify the branch from shipping under this task.
	mergedOther := task("Merged side branch with other task")
	pushedBranch("t3/mergedother", "My work ("+mergedOther+")")
	sh(t, dir, "checkout", "-q", "-b", "side-other", "main")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix redirect ("+other+")")
	sh(t, dir, "checkout", "-q", "t3/mergedother")
	sh(t, dir, "merge", "-q", "--no-ff", "-m", "Merge side-other", "side-other")
	sh(t, dir, "push", "-q")
	out = e.wp("ship", mergedOther, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(mergedOther) || !strings.Contains(out, "Notice:") {
		t.Errorf("branch with merged-in other-task commit shipped (%d opened):\n%s", len(fg.created), out)
	}

	// 12. Safety: --no-ship still finishes without shipping or printing Notice.
	noShip := task("Explicit no-ship")
	pushedBranch("t3/noship", "Implement ("+noShip+")", "Fix audit")
	out = e.wp("ship", noShip, "-m", "Not this task's", "--no-ship")
	if len(fg.created) != 6 || !isDone(noShip) || strings.Contains(out, "Notice:") {
		t.Errorf("--no-ship behaved unexpectedly (%d opened, done=%v):\n%s", len(fg.created), isDone(noShip), out)
	}

	// 13. Safety: multi-key partial match (only part1 named, part2 has no commit)
	// must NOT ship.
	part1, part2 := task("Partial one"), task("Partial two")
	pushedBranch("t3/partial", "Implement ("+part1+")", "Fix audit")
	out = e.wp("done", part1, part2, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(part1) || !isDone(part2) || !strings.Contains(out, "Notice:") {
		t.Errorf("partial multi-key shipped (%d opened):\n%s", len(fg.created), out)
	}

	// 14. Safety (3535.3): a held ship on a branch must NOT ship if a later pushed
	// commit explicitly names another task.
	heldMixed := task("Held then contaminated")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldmixed")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Initial work")
	holdNext.Store(true)
	e.wp("ship", heldMixed, "-m", "Hold it")
	holdNext.Store(false)
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Unrelated fix ("+other+")")
	sh(t, dir, "push", "-q")
	out = e.wp("ship", heldMixed, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(heldMixed) || !strings.Contains(out, "Notice:") {
		t.Errorf("held branch contaminated by %s shipped (%d opened):\n%s", other, len(fg.created), out)
	}

	// 15. Safety (3535.5): a branch held for two keys together must NOT ship when
	// only a subset of those keys is passed.
	hs1, hs2 := task("Held subset one"), task("Held subset two")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", "t3/heldsubset")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Shared work without keys")
	holdNext.Store(true)
	e.wp("ship", hs1, hs2, "-m", "Hold both")
	holdNext.Store(false)
	out = e.wp("ship", hs1, "-m", "Reviewed only one")
	if len(fg.created) != 6 || !isDone(hs1) || !strings.Contains(out, "Notice:") {
		t.Errorf("subset of multi-key held ship shipped (%d opened):\n%s", len(fg.created), out)
	}

	// 16. Safety: a held ship on a branch for heldA must NOT ship a different task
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

	// 17. Safety (3544.2): held review on a branch named for another task must
	// not bypass the strict rule when an unkeyed commit is pushed later.
	heldOtherBranch := task("Held on other task branch")
	sh(t, dir, "checkout", "-q", "main")
	sh(t, dir, "checkout", "-q", "-b", strings.ToLower(other)+"-held")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Fix ("+heldOtherBranch+")")
	holdNext.Store(true)
	e.wp("ship", heldOtherBranch, "-m", "Hold on other branch")
	holdNext.Store(false)
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "Add parser")
	sh(t, dir, "push", "-q")
	out = e.wp("ship", heldOtherBranch, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(heldOtherBranch) || !strings.Contains(out, "Notice:") {
		t.Errorf("held path hijacked another task's branch with unkeyed commit (%d opened):\n%s", len(fg.created), out)
	}

	// 18. Safety (3544.3, 3544.4): cross-project branch name and cross-project
	// commit key (real task in another project) must both be disqualified.
	otherProj, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("JobHunt"), Key: ptr("JH")})
	if err != nil {
		t.Fatal(err)
	}
	jhIssue, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: otherProj.Key, Title: "Foreign task"})
	if err != nil {
		t.Fatal(err)
	}
	crossBranch := task("Cross-project branch hijack")
	pushedBranch(strings.ToLower(jhIssue.Key)+"-work", "Add parser", "Fix typo ("+crossBranch+")")
	out = e.wp("ship", crossBranch, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(crossBranch) || !strings.Contains(out, "Notice:") {
		t.Errorf("cross-project branch %s-work was hijacked (%d opened):\n%s", jhIssue.Key, len(fg.created), out)
	}
	crossCommit := task("Cross-project commit mix")
	pushedBranch("t3/crossproj", "Fix "+jhIssue.Key+" crash", "Fix "+crossCommit+" thing")
	out = e.wp("ship", crossCommit, "-m", "Reviewed")
	if len(fg.created) != 6 || !isDone(crossCommit) || !strings.Contains(out, "Notice:") {
		t.Errorf("generic branch with foreign-project task %s shipped (%d opened):\n%s", jhIssue.Key, len(fg.created), out)
	}
}

func TestKeyTokenHelpers(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"Fix (WP-10)", []string{"WP-10"}},
		{"WP-10/WP-20 WP-30", []string{"WP-10", "WP-20", "WP-30"}},
		{"fix-wp-6080-and-wp-608", []string{"WP-6080", "WP-608"}},
		{"xwp-10", []string{"XWP-10"}},
		{"1WP-10", nil},
		{"WP-10a", nil},
		{"t3/5d7325cd", nil},
		{"Fix WP-ADR151", nil},
		{"Fix UTF-8 and SHA-256 non-0", []string{"UTF-8", "SHA-256", "NON-0"}},
	} {
		if got := extractKeys(tc.text); !slices.Equal(got, tc.want) {
			t.Errorf("extractKeys(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}

	for _, tc := range []struct {
		key, want string
	}{
		{"WP-2259", "WP"},
		{"wp-10", "WP"},
		{"P2-9", "P2"},
		{"WP10", "WP"},
	} {
		if got := keyPrefix(tc.key); got != tc.want {
			t.Errorf("keyPrefix(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}

	for _, tc := range []struct {
		subject string
		keys    []string
		branch  string
		want    bool
	}{
		{"Fix Audit #2772.1", []string{"WP-10"}, "t3/5d7325cd", false},
		{"Fix UTF-8 and HTTP-2 non-0", []string{"WP-10"}, "t3/5d7325cd", false},
		{"Fix WP-20", []string{"WP-10"}, "t3/5d7325cd", true},
		{"Fix wp-20", []string{"WP-10"}, "t3/5d7325cd", true},
		{"Fix WP-10a", []string{"WP-10"}, "t3/5d7325cd", false},
		{"Fix XWP-20", []string{"WP-10"}, "t3/5d7325cd", false},
		{"Fix WP-1000", []string{"WP-100"}, "t3/5d7325cd", true},
		{"Fix APP-5", []string{"WP-10"}, "app-5-work", true},
		{"Fix WP-10 and WP-20", []string{"WP-10", "WP-20"}, "t3/5d7325cd", false},
	} {
		if got := namesOtherKey(tc.subject, tc.keys, tc.branch); got != tc.want {
			t.Errorf("namesOtherKey(%q, %v, %q) = %v, want %v", tc.subject, tc.keys, tc.branch, got, tc.want)
		}
	}

	if !sameKeySet([]string{"WP-1", "wp-2"}, []string{"WP-2", "WP-1", "wp-1"}) {
		t.Error("sameKeySet should ignore order, case, and duplicates")
	}
	if sameKeySet([]string{"WP-1", "WP-2"}, []string{"WP-1"}) {
		t.Error("sameKeySet must reject a strict subset")
	}
}

func TestHeldShipLifecycleScopingAndExpiry(t *testing.T) {
	c := &cli{}
	c.noteHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1", "WP-2"})

	if !c.hasHeldShip("/repo/wt-a", "t3/shared", []string{"WP-2", "wp-1"}) {
		t.Fatal("expected exact key-set match in same checkout")
	}
	// Checkout scoping (3535.8): another checkout with the same branch name must not match.
	if c.hasHeldShip("/repo/wt-b", "t3/shared", []string{"WP-1", "WP-2"}) {
		t.Fatal("held record leaked across checkouts")
	}
	// Subset check (3535.5): subset of keys must not match.
	if c.hasHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1"}) {
		t.Fatal("held record matched a strict subset of keys")
	}
	// Expiry & pruning at heldShipFor boundary (3535.7, 3535.24).
	k := heldShipKey("/repo/wt-a", "t3/shared")
	c.state.HeldShips[k].At = time.Now().Add(-heldShipFor - time.Minute)
	if c.hasHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1", "WP-2"}) {
		t.Fatal("expired held record still matched")
	}
	pruneShipEnds(&c.state, time.Now())
	if c.state.HeldShips[k] != nil {
		t.Fatal("pruneShipEnds did not remove expired held record")
	}
	// Clearing an active held record removes it.
	c.noteHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1"})
	c.clearHeldShip("/repo/wt-a", "t3/shared")
	if c.hasHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1"}) {
		t.Fatal("clearHeldShip did not remove held record")
	}
	// Write failure logs a warning on stderr instead of failing silently (3544.5).
	badDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(badDir, "state.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	var errBuf strings.Builder
	cErr := &cli{dir: badDir, err: &errBuf}
	cErr.noteHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1"})
	if !strings.Contains(errBuf.String(), "Warning: couldn't remember held ship") {
		t.Errorf("expected warning on state write error, got %q", errBuf.String())
	}
}
