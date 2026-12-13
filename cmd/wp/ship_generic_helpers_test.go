package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
		{"ÉWP-10", nil},
		{"WP-10é", nil},
		{"ſp-10", nil},
		{"\u212aP-10", nil},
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
		got, err := namesOtherKeyWith(tc.subject, tc.keys, tc.branch, nil)
		if err != nil || got != tc.want {
			t.Errorf("namesOtherKeyWith(%q, %v, %q, nil) = %v, %v; want %v", tc.subject, tc.keys, tc.branch, got, err, tc.want)
		}
	}

	if !sameKeySet([]string{"WP-1", "wp-2"}, []string{"WP-2", "WP-1", "wp-1"}) {
		t.Error("sameKeySet should ignore order, case, and duplicates")
	}
	if sameKeySet([]string{"WP-1", "WP-2"}, []string{"WP-1"}) {
		t.Error("sameKeySet must reject a strict subset")
	}

	if got := namesKey("Ébar-12 cleanup", "BAR-12"); got {
		t.Error("namesKey should reject non-ASCII letter prefix Ébar-12")
	}
	if got := namesKey("WP-10é cleanup", "WP-10"); got {
		t.Error("namesKey should reject non-ASCII letter suffix WP-10é")
	}
	if got := namesKey("\u212aP-10: fix", "KP-10"); got {
		t.Error("namesKey should reject Kelvin sign U+212A matching K")
	}
	if got := namesKey("wp-608b", "WP-608"); !got {
		t.Error("namesKey should preserve ASCII letter suffix wp-608b")
	}
	if got := namesKey("wp-608ui", "WP-608"); !got {
		t.Error("namesKey should preserve ASCII letter suffix wp-608ui")
	}
	if got := namesKey("Fix (WP-10)", "WP-10"); !got {
		t.Error("namesKey should match bounded (WP-10)")
	}

	// branchNamesOtherTask treats any key-shaped token outside keys as strict,
	// including invisible foreign-project branches (404), while generic branches
	// without foreign keys stay generic.
	if branchNamesOtherTask("t3/5d7325cd", []string{"WP-10"}) {
		t.Error("t3/5d7325cd should be generic")
	}
	if branchNamesOtherTask("wp-10-work", []string{"WP-10"}) {
		t.Error("wp-10-work names WP-10 itself, not another task")
	}
	if !branchNamesOtherTask("jh-12-work", []string{"WP-10"}) {
		t.Error("jh-12-work should be treated as another task's branch")
	}
	if !branchNamesOtherTask("sec-42-work", []string{"WP-10"}) {
		t.Error("sec-42-work (invisible foreign project) should be treated as another task's branch")
	}
}

func TestIsRealTaskResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/issues/JH-12":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"key":"JH-12"}`))
		case "/api/v1/issues/UTF-8":
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		case "/api/v1/issues/NO-PERM":
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		default:
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := &cli{cfg: Config{Server: srv.URL, Token: "tok"}}
	if got, err := c.isRealTask("JH-12"); err != nil || !got {
		t.Errorf("200 -> got %v, %v; want true, nil", got, err)
	}
	if got, err := c.isRealTask("UTF-8"); err != nil || got {
		t.Errorf("404 -> got %v, %v; want false, nil", got, err)
	}
	if _, err := c.isRealTask("NO-PERM"); err == nil {
		t.Error("403 should fail closed with error, got nil")
	}
	if _, err := c.isRealTask("ERR-1"); err == nil {
		t.Error("500 should fail closed with error, got nil")
	}
}

func TestCheckoutClaimsKeysGuards(t *testing.T) {
	now := time.Now().UTC()
	c := &cli{
		state: State{
			Claims: map[string]*claim{
				"/repo/wt-a/sub":  {Key: "WP-1", Checked: true, Top: "/repo/wt-a", ClaimedAt: now, Taken: takes("t3/work-a", now, "WP-1")},
				"/repo/wt-a":      {Key: "WP-6", Checked: true, Top: "/repo/wt-a", ClaimedAt: now, Taken: takes("t3/work-b", now, "WP-6")},
				"/repo/wt-b":      {Key: "WP-2", Also: []string{"WP-3"}, Checked: true, Top: "/repo/wt-b", ClaimedAt: now, Taken: takes("t3/multi", now, "WP-2", "WP-3")},
				"/repo/wt-main":   {Key: "WP-5", Checked: true, Top: "/repo/wt-main", ClaimedAt: now, Taken: takes("main", now, "WP-5")},
				"/repo/wt-legacy": {Key: "WP-7", Checked: true, Top: "/repo/wt-legacy", ClaimedAt: now},
				"/repo/wt-fresh":  {Key: "WP-8", Checked: true, Top: "/repo/wt-fresh", ClaimedAt: now.Add(-(6*24*time.Hour + 23*time.Hour)), Taken: takes("t3/fresh", now.Add(-(6*24*time.Hour + 23*time.Hour)), "WP-8")},
				"/repo/wt-stale":  {Key: "WP-4", Checked: true, Top: "/repo/wt-stale", ClaimedAt: now.Add(-claimMaxAge - time.Minute), Taken: takes("t3/stale", now.Add(-claimMaxAge-time.Minute), "WP-4")},
			},
		},
	}
	// Fresh claim just inside claimMaxAge (6d23h) still matches (3596.12).
	if ok, err := c.checkoutClaimsKeys("/repo/wt-fresh", "t3/fresh", "", []string{"WP-8"}); err != nil || !ok {
		t.Errorf("claim just inside 7-day window should still match, got %v, %v", ok, err)
	}
	// Exact match in same checkout + same branch (including subdir claim),
	// even when another directory in the same checkout holds a claim for another branch (3573.2).
	if ok, err := c.checkoutClaimsKeys("/repo/wt-a", "t3/work-a", "", []string{"WP-1"}); err != nil || !ok {
		t.Errorf("expected match for fresh subdir claim on same branch despite claim on another branch, got %v, %v", ok, err)
	}
	if ok, err := c.checkoutClaimsKeys("/repo/wt-a", "t3/work-b", "", []string{"WP-6"}); err != nil || !ok {
		t.Errorf("expected match for root claim on t3/work-b despite subdir claim on t3/work-a, got %v, %v", ok, err)
	}
	// Switched branch rejects leftover claim from another feature branch.
	if ok, err := c.checkoutClaimsKeys("/repo/wt-a", "t3/other", "", []string{"WP-1"}); err != nil || ok {
		t.Errorf("claim from t3/work-a must not match switched branch t3/other, got %v, %v", ok, err)
	}
	// Claim taken on default branch ("main") must not match an unrelated later branch.
	if ok, err := c.checkoutClaimsKeys("/repo/wt-main", "t3/unrelated", "", []string{"WP-5"}); err != nil || ok {
		t.Errorf("claim taken on main must not match a different branch, got %v, %v", ok, err)
	}
	// Legacy claim with no take recorded must not match arbitrary branches (3573.1).
	if ok, err := c.checkoutClaimsKeys("/repo/wt-legacy", "t3/anything", "", []string{"WP-7"}); err != nil || ok {
		t.Errorf("claim with empty Branch must not match later branches, got %v, %v", ok, err)
	}
	// Multi-key claim on the same branch matches exact set, fails closed on overlapping subset (3609.4),
	// and ignores unrelated non-overlapping keys.
	if ok, err := c.checkoutClaimsKeys("/repo/wt-b", "t3/multi", "", []string{"WP-2", "WP-3"}); err != nil || !ok {
		t.Errorf("multi-key claim on same branch should match exact key set, got %v, %v", ok, err)
	}
	if ok, err := c.checkoutClaimsKeys("/repo/wt-b", "t3/multi", "", []string{"WP-2"}); err == nil || ok {
		t.Errorf("overlapping subset of multi-key open claim should fail closed, got %v, %v", ok, err)
	}
	if ok, err := c.checkoutClaimsKeys("/repo/wt-b", "t3/multi", "", []string{"WP-99"}); err != nil || ok {
		t.Errorf("non-overlapping key should return false, nil; got %v, %v", ok, err)
	}
	// Different worktree must not match.
	if ok, err := c.checkoutClaimsKeys("/repo/wt-c", "t3/work-a", "", []string{"WP-1"}); err != nil || ok {
		t.Errorf("claim in wt-a must not match wt-c, got %v, %v", ok, err)
	}
	// Stale claim (> claimMaxAge) must not match.
	if ok, err := c.checkoutClaimsKeys("/repo/wt-stale", "t3/stale", "", []string{"WP-4"}); err != nil || ok {
		t.Errorf("stale claim (>7d) must not match, got %v, %v", ok, err)
	}

	// Server-backed active-claim filtering: closed extra key is dropped so WP-2
	// matches cleanly; open extra key fails closed; 500 fails closed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/issues/WP-DONE":
			_, _ = w.Write([]byte(`{"key":"WP-DONE","status":{"category":"done"}}`))
		case "/api/v1/issues/WP-OPEN":
			_, _ = w.Write([]byte(`{"key":"WP-OPEN","status":{"category":"in_progress"}}`))
		default:
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	cs := &cli{
		cfg: Config{Server: srv.URL, Token: "tok"},
		state: State{Claims: map[string]*claim{
			"/repo/wt-done": {Key: "WP-2", Also: []string{"WP-DONE"}, Checked: true, Top: "/repo/wt-done", ClaimedAt: now, Taken: takes("t3/a", now, "WP-2", "WP-DONE")},
			"/repo/wt-open": {Key: "WP-2", Also: []string{"WP-OPEN"}, Checked: true, Top: "/repo/wt-open", ClaimedAt: now, Taken: takes("t3/a", now, "WP-2", "WP-OPEN")},
			"/repo/wt-err":  {Key: "WP-2", Also: []string{"WP-ERR"}, Checked: true, Top: "/repo/wt-err", ClaimedAt: now, Taken: takes("t3/a", now, "WP-2", "WP-ERR")},
		}},
	}
	if ok, err := cs.checkoutClaimsKeys("/repo/wt-done", "t3/a", "", []string{"WP-2"}); err != nil || !ok {
		t.Errorf("closed extra claim should be dropped so WP-2 matches, got %v, %v", ok, err)
	}
	if ok, err := cs.checkoutClaimsKeys("/repo/wt-open", "t3/a", "", []string{"WP-2"}); err == nil || ok {
		t.Errorf("open extra claim should fail closed, got %v, %v", ok, err)
	}
	if ok, err := cs.checkoutClaimsKeys("/repo/wt-err", "t3/a", "", []string{"WP-2"}); err == nil || ok {
		t.Errorf("500 checking extra claim should fail closed, got %v, %v", ok, err)
	}
}

// takes records keys as taken on branch at at.
func takes(branch string, at time.Time, keys ...string) map[string]claimTake {
	m := map[string]claimTake{}
	for _, k := range keys {
		m[strings.ToUpper(k)] = claimTake{Branch: branch, At: at}
	}
	return m
}

func TestHeldShipLifecycleScopingAndExpiry(t *testing.T) {
	c := &cli{}
	c.noteHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1", "WP-2"})

	if !c.hasHeldShip("/repo/wt-a", "t3/shared", []string{"WP-2", "wp-1"}) {
		t.Fatal("expected exact key-set match in same checkout")
	}
	// Checkout scoping: another checkout with the same branch name must not match.
	if c.hasHeldShip("/repo/wt-b", "t3/shared", []string{"WP-1", "WP-2"}) {
		t.Fatal("held record leaked across checkouts")
	}
	// Subset check: subset of keys must not match.
	if c.hasHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1"}) {
		t.Fatal("held record matched a strict subset of keys")
	}
	// Pin 7-day boundary: just inside 7 days still matches; just past 7 days expires and prunes.
	k := heldShipKey("/repo/wt-a", "t3/shared")
	c.state.HeldShips[k].At = time.Now().Add(-(6*24*time.Hour + 23*time.Hour))
	if !c.hasHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1", "WP-2"}) {
		t.Fatal("record inside 7-day window should still match")
	}
	c.state.HeldShips[k].At = time.Now().Add(-(7*24*time.Hour + time.Minute))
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
	// Write failure logs a warning on stderr for both noteHeldShip and clearHeldShip.
	badDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(badDir, "state.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	var errBuf bytes.Buffer
	cErr := &cli{dir: badDir, err: &errBuf}
	cErr.noteHeldShip("/repo/wt-a", "t3/shared", []string{"WP-1"})
	if !strings.Contains(errBuf.String(), "Warning: couldn't remember held ship") {
		t.Errorf("expected warning on noteHeldShip error, got %q", errBuf.String())
	}
	errBuf.Reset()
	cErr.state.HeldShips = map[string]*heldShipRecord{k: {Keys: []string{"WP-1"}, At: time.Now()}}
	cErr.clearHeldShip("/repo/wt-a", "t3/shared")
	if !strings.Contains(errBuf.String(), "Warning: couldn't clear held ship") {
		t.Errorf("expected warning on clearHeldShip error, got %q", errBuf.String())
	}
}

func TestWaitHeldShipEndedClearsHeldRecord(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"outcome":"ended","text":"Shipped.","pull":{"repo":"me/app","number":41,"url":"https://git.example.com/me/app/pulls/41","state":"open"}}`))
	}))
	defer srv.Close()

	tempRepo(t)
	top := cwdCheckout()
	if top == "" {
		t.Fatal("tempRepo did not enter a git checkout")
	}
	var out bytes.Buffer
	c := &cli{
		cfg: Config{Server: srv.URL, Token: "tok"},
		out: &out,
		err: &out,
	}
	branch := "t3/wait-clear"
	c.noteHeldShip(top, branch, []string{"WP-9"})
	if !c.hasHeldShip(top, branch, []string{"WP-9"}) {
		t.Fatal("held record not saved")
	}
	so := shipOpts{noWait: new(bool), deadline: time.Now().Add(time.Minute)}
	o := &openedPR{Held: "held", branch: branch}
	if _, _, done, err := c.waitHeldShip(heldFlags(), so, o, []byte(`{}`), "WP-9", ""); err != nil || !done {
		t.Fatalf("waitHeldShip = done=%v err=%v", done, err)
	}
	if c.hasHeldShip(top, branch, []string{"WP-9"}) {
		t.Fatal("waitHeldShip ended-with-pull did not clear held record")
	}
}

func TestShipWorkWaitReopenClearsHeldRecord(t *testing.T) {
	branch := "t3/reopen-clear"
	var sawHeldDuringWait bool
	checkHeld := func(w http.ResponseWriter) {
		cMid, _ := newCLI(new(bytes.Buffer), new(bytes.Buffer))
		sawHeldDuringWait = cMid.hasHeldShip(cwdCheckout(), branch, []string{"WP-9"})
		say(map[string]any{"outcome": "pull", "text": "Waypoint shipped it: PR 5", "pull": map[string]any{"number": 5}})(w)
	}
	c, _, _ := waitEnv(t, waitingAnswer(), checkHeld)
	held := &openedPR{Held: "HELD-TEXT", HeldNeedsAgent: new(bool), branch: branch}
	opened := &openedPR{Pull: &prDetail{Number: 5, Repo: "a/b", URL: "https://git.example/a/b/pulls/5"}, branch: branch}
	if _, err := shipWorkHeld(t, c, held, opened); err != nil {
		t.Fatal(err)
	}
	if !sawHeldDuringWait {
		t.Fatal("precondition failed: held record was not saved before post-wait reopen")
	}
	c2, _ := newCLI(new(bytes.Buffer), new(bytes.Buffer))
	if c2.hasHeldShip(cwdCheckout(), branch, []string{"WP-9"}) {
		t.Fatal("shipWork post-wait reopen did not clear held record")
	}
}

func TestShipWorkFindingsKeepsHeldRecord(t *testing.T) {
	c, _, _ := waitEnv(t, waitingAnswer(), say(map[string]any{"outcome": "findings", "text": "Audit: 1 finding"}))
	branch := "t3/findings-keep"
	held := &openedPR{Held: "HELD-TEXT", HeldNeedsAgent: new(bool), branch: branch}
	if _, err := shipWorkHeld(t, c, held); err != nil {
		t.Fatal(err)
	}
	c2, _ := newCLI(new(bytes.Buffer), new(bytes.Buffer))
	if !c2.hasHeldShip(cwdCheckout(), branch, []string{"WP-9"}) {
		t.Fatal("held record was cleared on findings outcome instead of surviving")
	}
}

// A task taken on one branch stays claimed after a take on another (wp done
// without a KEY still finds it), but owns only its own branch (3676.2).
func TestRememberClaimKeepsEarlierTasksOnTheirBranch(t *testing.T) {
	root := tempRepo(t)
	gitDo(t, "checkout", "-q", "-b", "t3/branch-one")
	c := &cli{dir: t.TempDir()}
	c.rememberClaim("WP-1")
	gitDo(t, "checkout", "-q", "-b", "t3/branch-two")
	c.rememberClaim("WP-2")
	_, cl := c.state.claimFor(root)
	if cl == nil || !slices.Equal(cl.keys(), []string{"WP-2", "WP-1"}) {
		t.Fatalf("claim after branch switch = %+v, want WP-2 and WP-1", cl)
	}
	if t1, ok := cl.takenOf("WP-1"); !ok || t1.Branch != "t3/branch-one" {
		t.Errorf("WP-1 taken on %+v, want t3/branch-one", t1)
	}
	if t2, ok := cl.takenOf("wp-2"); !ok || t2.Branch != "t3/branch-two" {
		t.Errorf("WP-2 taken on %+v, want t3/branch-two", t2)
	}
	gitDo(t, "commit", "-q", "--allow-empty", "-m", "Unkeyed work")
	if ok, err := c.checkoutClaimsKeys(cl.Top, "t3/branch-two", "main", []string{"WP-2"}); err != nil || !ok {
		t.Errorf("WP-2 should own t3/branch-two without WP-1 taken on t3/branch-one, got %v, %v", ok, err)
	}
	if ok, err := c.checkoutClaimsKeys(cl.Top, "t3/branch-two", "main", []string{"WP-1"}); err != nil || ok {
		t.Errorf("WP-1 taken on t3/branch-one must not own t3/branch-two, got %v, %v", ok, err)
	}
	c.forgetClaim("WP-2")
	if _, cl := c.state.claimFor(root); cl == nil || !slices.Equal(cl.keys(), []string{"WP-1"}) {
		t.Fatalf("claim after finishing WP-2 = %+v, want WP-1", cl)
	} else if t1, ok := cl.takenOf("WP-1"); !ok || t1.Branch != "t3/branch-one" {
		t.Errorf("WP-1 lost its take after WP-2 finished: %+v", t1)
	}
}

// wp take on main, then git switch -c and commit: the task owns the branch
// made after it was taken, but not a branch whose commits came before the
// take (3676.1). Another wp's take after this one loaded state counts too
// (3677.5).
func TestClaimOnBaseOwnsBranchMadeAfterIt(t *testing.T) {
	root := tempRepo(t)
	gitDo(t, "checkout", "-q", "-b", "t3/older")
	t.Setenv("GIT_COMMITTER_DATE", time.Now().Add(-time.Hour).Format(time.RFC3339))
	gitDo(t, "commit", "-q", "--allow-empty", "-m", "Older unkeyed work")
	_ = os.Unsetenv("GIT_COMMITTER_DATE")
	gitDo(t, "checkout", "-q", "main")
	dir := t.TempDir()
	ship := &cli{dir: dir}
	ship.state = ship.loadState()
	taker := &cli{dir: dir}
	taker.rememberClaim("WP-5")
	_, cl := taker.state.claimFor(root)
	if cl == nil {
		t.Fatal("no claim recorded")
	}
	if tk, ok := cl.takenOf("WP-5"); !ok || tk.Branch != "main" {
		t.Fatalf("WP-5 taken on %+v, want main", tk)
	}
	gitDo(t, "switch", "-q", "-c", "t3/x")
	gitDo(t, "commit", "-q", "--allow-empty", "-m", "Implement change")
	if ok, err := ship.checkoutClaimsKeys(cl.Top, "t3/x", "main", []string{"WP-5"}); err != nil || !ok {
		t.Errorf("task taken on main should own t3/x made after the take, got %v, %v", ok, err)
	}
	if ok, err := ship.checkoutClaimsKeys(cl.Top, "t3/x", "origin/main", []string{"WP-5"}); err != nil || ok {
		t.Errorf("origin/main..HEAD can't be read here, so nothing owns t3/x; got %v, %v", ok, err)
	}
	gitDo(t, "checkout", "-q", "t3/older")
	if ok, err := ship.checkoutClaimsKeys(cl.Top, "t3/older", "main", []string{"WP-5"}); err != nil || ok {
		t.Errorf("task taken on main must not own t3/older whose commits came first, got %v, %v", ok, err)
	}
}

// The branch's pull-request lookups ask for this repo's branch by name, fail
// closed when they can't tell, and take a merged pull request with no head
// recorded as no proof (3677.1-4, c9377).
func TestBranchPullLookupsFailClosed(t *testing.T) {
	tempRepo(t)
	head := gitDo(t, "rev-parse", "HEAD")
	var mode atomic.Value
	mode.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v1/pulls" || q.Get("repo") != "me/app" || q.Get("head") != "work" {
			http.Error(w, `{"error":"unexpected query"}`, http.StatusBadRequest)
			return
		}
		switch mode.Load().(string) {
		case "nohead":
			_, _ = w.Write([]byte(`{"pulls":[{"repo":"me/app","head_ref":"work","head_sha":""}]}`))
		case "head":
			_, _ = w.Write([]byte(`{"pulls":[{"repo":"me/app","head_ref":"work","head_sha":"` + head + `"}]}`))
		case "other-repo":
			_, _ = w.Write([]byte(`{"pulls":[{"repo":"me/other","head_ref":"work","head_sha":"` + head + `"}]}`))
		case "full":
			var b strings.Builder
			b.WriteString(`{"pulls":[`)
			for i := range prMaxList {
				if i > 0 {
					b.WriteString(",")
				}
				b.WriteString(`{"repo":"me/app","head_ref":"elsewhere"}`)
			}
			b.WriteString(`]}`)
			_, _ = w.Write([]byte(b.String()))
		case "bad":
			_, _ = w.Write([]byte(`not json`))
		default:
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	c := &cli{cfg: Config{Server: srv.URL, Token: "tok"}}
	f := prOpenFlags{repo: ptr("me/app")}

	mode.Store("nohead")
	if merged, err := c.prMergedFrom(f, "work"); err != nil || merged {
		t.Errorf("merged PR with no head_sha must not count as this HEAD merged, got %v, %v", merged, err)
	}
	mode.Store("head")
	if merged, err := c.prMergedFrom(f, "work"); err != nil || !merged {
		t.Errorf("merged PR at HEAD should count, got %v, %v", merged, err)
	}
	if open, err := c.prOpenFrom(f, "work"); err != nil || !open {
		t.Errorf("listed PR from work should be open, got %v, %v", open, err)
	}
	mode.Store("other-repo")
	if merged, err := c.prMergedFrom(f, "work"); err != nil || merged {
		t.Errorf("another repo's branch must not count, got %v, %v", merged, err)
	}
	for _, m := range []string{"full", "bad", "500"} {
		mode.Store(m)
		if _, err := c.prOpenFrom(f, "work"); err == nil {
			t.Errorf("%s: open lookup should fail closed", m)
		}
		if _, err := c.prMergedFrom(f, "work"); err == nil {
			t.Errorf("%s: merged lookup should fail closed", m)
		}
	}
}

// A checkout with no remote and no --repo can't tell its repo, so its branch's
// pull requests are looked up in any repo for the one question where a wrong
// yes is safe (is one open: the commits then go to wp pr open), and never for
// the one where it isn't (was one merged: the task would finish with its
// commits left behind). A plain wp ship of an unkeyed branch there still
// neither fails nor ships (3831.1); a same-named branch merged in another repo,
// even at a descendant of this HEAD (a fork, mirror or second clone), doesn't
// make this checkout's commits look merged (3914.1); and a full list of open
// pull requests from the branch answers "open" rather than failing (3914.2).
func TestCodeToShipWithNoRemote(t *testing.T) {
	tempRepo(t)
	t.Setenv("WAYPOINT_PROJECT", "")
	gitDo(t, "checkout", "-q", "-b", "feature")
	gitDo(t, "commit", "-q", "--allow-empty", "-m", "Tidy up")
	head := gitDo(t, "rev-parse", "HEAD")
	gitDo(t, "commit", "-q", "--allow-empty", "-m", "Later work elsewhere")
	descendant := gitDo(t, "rev-parse", "HEAD")
	gitDo(t, "reset", "-q", "--hard", head)
	var mode atomic.Value
	mode.Store("")
	var mergedAsked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path == "/api/v1/issues/WP-1" {
			_, _ = w.Write([]byte(`{"key":"WP-1","status":{"category":"in_progress"}}`))
			return
		}
		if r.URL.Path != "/api/v1/pulls" || q.Has("repo") || q.Get("head") != "feature" {
			http.Error(w, `{"error":"unexpected query"}`, http.StatusBadRequest)
			return
		}
		if q.Get("state") == "merged" {
			mergedAsked.Store(true)
		}
		m := mode.Load().(string)
		switch {
		case m == "open" && q.Get("state") == "open":
			_, _ = w.Write([]byte(`{"pulls":[{"repo":"me/app","head_ref":"feature"}]}`))
		case m == "open-full" && q.Get("state") == "open":
			rows := make([]string, prMaxList)
			for i := range rows {
				rows[i] = `{"repo":"me/fork` + strconv.Itoa(i) + `","head_ref":"feature"}`
			}
			_, _ = w.Write([]byte(`{"pulls":[` + strings.Join(rows, ",") + `]}`))
		case m == "merged-descendant" && q.Get("state") == "merged":
			_, _ = w.Write([]byte(`{"pulls":[{"repo":"me/other","head_ref":"feature","head_sha":"` + descendant + `"}]}`))
		case m == "merged-here" && q.Get("state") == "merged":
			_, _ = w.Write([]byte(`{"pulls":[{"repo":"me/other","head_ref":"feature","head_sha":"` + head + `"}]}`))
		default:
			_, _ = w.Write([]byte(`{"pulls":[]}`))
		}
	}))
	defer srv.Close()
	c := &cli{cfg: Config{Server: srv.URL, Token: "tok"}}
	f := prOpenFlags{repo: ptr(""), base: ptr("main")}

	if ship, err := c.codeToShip(f, []string{"WP-1"}); err != nil || ship {
		t.Errorf("no remote, no pull request: want nothing to ship and no error, got %v, %v", ship, err)
	}
	mode.Store("open")
	if ship, err := c.codeToShip(f, []string{"WP-1"}); err != nil || !ship {
		t.Errorf("no remote, open pull request from the branch: want it shipped, got %v, %v", ship, err)
	}
	mode.Store("open-full")
	if open, err := c.prOpenFrom(f, "feature"); err != nil || !open {
		t.Errorf("no remote, a full list of open pull requests from the branch: want open, got %v, %v", open, err)
	}
	for _, m := range []string{"merged-here", "merged-descendant"} {
		mode.Store(m)
		mergedAsked.Store(false)
		if merged, err := c.prMergedFrom(f, "feature"); err != nil || merged {
			t.Errorf("%s: no remote, so no merge is this checkout's: want not merged, got %v, %v", m, merged, err)
		}
		if mergedAsked.Load() {
			t.Errorf("%s: no remote, so merged pull requests shouldn't be asked for in any repo", m)
		}
	}

	// The audit's case end to end: a commit naming the task, the task open,
	// and another repo's same-named branch merged at a descendant of HEAD.
	gitDo(t, "commit", "-q", "--allow-empty", "-m", "Fix it (WP-1)")
	head = gitDo(t, "rev-parse", "HEAD")
	gitDo(t, "commit", "-q", "--allow-empty", "-m", "Later work elsewhere")
	descendant = gitDo(t, "rev-parse", "HEAD")
	gitDo(t, "reset", "-q", "--hard", head)
	mode.Store("merged-descendant")
	if ship, err := c.codeToShip(f, []string{"WP-1"}); err != nil || !ship {
		t.Errorf("no remote, task's commits, another repo's merge: want them shipped, got %v, %v", ship, err)
	}
}
