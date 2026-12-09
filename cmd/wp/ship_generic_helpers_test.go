package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

	// branchNamesOtherTaskWith distinguishes technical tokens (isForeign=false)
	// from real cross-project tasks (isForeign=true).
	isForeign := func(k string) (bool, error) { return k == "JH-12", nil }
	if got, err := branchNamesOtherTaskWith("t3/fix-utf-8", []string{"WP-10"}, isForeign); err != nil || got {
		t.Errorf("t3/fix-utf-8 should be generic, got %v, %v", got, err)
	}
	if got, err := branchNamesOtherTaskWith("jh-12-work", []string{"WP-10"}, isForeign); err != nil || !got {
		t.Errorf("jh-12-work should be treated as another task's branch, got %v, %v", got, err)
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
				"/repo/wt-a/sub":  {Key: "WP-1", Checked: true, Top: "/repo/wt-a", Branch: "t3/work-a", ClaimedAt: now},
				"/repo/wt-a":      {Key: "WP-6", Checked: true, Top: "/repo/wt-a", Branch: "t3/work-b", ClaimedAt: now},
				"/repo/wt-b":      {Key: "WP-2", Also: []string{"WP-3"}, Checked: true, Top: "/repo/wt-b", Branch: "t3/multi", ClaimedAt: now},
				"/repo/wt-main":   {Key: "WP-5", Checked: true, Top: "/repo/wt-main", Branch: "main", ClaimedAt: now},
				"/repo/wt-legacy": {Key: "WP-7", Checked: true, Top: "/repo/wt-legacy", Branch: "", ClaimedAt: now},
				"/repo/wt-fresh":  {Key: "WP-8", Checked: true, Top: "/repo/wt-fresh", Branch: "t3/fresh", ClaimedAt: now.Add(-(6*24*time.Hour + 23*time.Hour))},
				"/repo/wt-stale":  {Key: "WP-4", Checked: true, Top: "/repo/wt-stale", Branch: "t3/stale", ClaimedAt: now.Add(-claimMaxAge - time.Minute)},
			},
		},
	}
	// Fresh claim just inside claimMaxAge (6d23h) still matches (3596.12).
	if !c.checkoutClaimsKeys("/repo/wt-fresh", "t3/fresh", []string{"WP-8"}) {
		t.Error("claim just inside 7-day window should still match")
	}
	// Exact match in same checkout + same branch (including subdir claim),
	// even when another directory in the same checkout holds a claim for another branch (3573.2).
	if !c.checkoutClaimsKeys("/repo/wt-a", "t3/work-a", []string{"WP-1"}) {
		t.Error("expected match for fresh subdir claim on same branch despite claim on another branch")
	}
	if !c.checkoutClaimsKeys("/repo/wt-a", "t3/work-b", []string{"WP-6"}) {
		t.Error("expected match for root claim on t3/work-b despite subdir claim on t3/work-a")
	}
	// Switched branch rejects leftover claim from another feature branch.
	if c.checkoutClaimsKeys("/repo/wt-a", "t3/other", []string{"WP-1"}) {
		t.Error("claim from t3/work-a must not match switched branch t3/other")
	}
	// Claim taken on default branch ("main") must not match an unrelated later branch.
	if c.checkoutClaimsKeys("/repo/wt-main", "t3/unrelated", []string{"WP-5"}) {
		t.Error("claim taken on main must not match a different branch")
	}
	// Legacy claim with empty Branch must not match arbitrary branches (3573.1).
	if c.checkoutClaimsKeys("/repo/wt-legacy", "t3/anything", []string{"WP-7"}) {
		t.Error("claim with empty Branch must not match later branches")
	}
	// Multi-key claim on the same branch matches exact set, rejects subset.
	if !c.checkoutClaimsKeys("/repo/wt-b", "t3/multi", []string{"WP-2", "WP-3"}) {
		t.Error("multi-key claim on same branch should match exact key set")
	}
	if c.checkoutClaimsKeys("/repo/wt-b", "t3/multi", []string{"WP-2"}) {
		t.Error("subset of multi-key claim must not match")
	}
	// Different worktree must not match.
	if c.checkoutClaimsKeys("/repo/wt-c", "t3/work-a", []string{"WP-1"}) {
		t.Error("claim in wt-a must not match wt-c")
	}
	// Stale claim (> claimMaxAge) must not match.
	if c.checkoutClaimsKeys("/repo/wt-stale", "t3/stale", []string{"WP-4"}) {
		t.Error("stale claim (>7d) must not match")
	}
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

func TestRememberClaimDoesNotCarryOldBranchKeys(t *testing.T) {
	root := tempRepo(t)
	gitDo(t, "checkout", "-q", "-b", "t3/branch-one")
	c := &cli{dir: t.TempDir()}
	c.rememberClaim("WP-1")
	gitDo(t, "checkout", "-q", "-b", "t3/branch-two")
	c.rememberClaim("WP-2")
	_, cl := c.state.claimFor(root)
	if cl == nil || cl.Branch != "t3/branch-two" || !slices.Equal(cl.keys(), []string{"WP-2"}) {
		t.Fatalf("claim after branch switch = %+v, want only WP-2 on t3/branch-two", cl)
	}
}
