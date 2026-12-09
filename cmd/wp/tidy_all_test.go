package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// runTidyWP invokes wp's CLI entrypoint directly without spinning up a full
// SQLite/API test server, returning stdout, stderr, and exit code.
func runTidyWP(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	return out.String(), errb.String(), code
}

func mustTidyWP(t *testing.T, args ...string) string {
	t.Helper()
	out, errb, code := runTidyWP(t, args...)
	if code != 0 {
		t.Fatalf("wp %s exited %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, out, errb)
	}
	return out
}

// newTidyRepoAt creates a clone at repoDir backed by a bare origin at originDir,
// with main pushed and origin/HEAD set to main.
func newTidyRepoAt(t *testing.T, repoDir, originDir string) *tidyFixture {
	t.Helper()
	for _, d := range []string{filepath.Dir(repoDir), filepath.Dir(originDir)} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	tgit(t, filepath.Dir(originDir), "init", "-q", "--bare", "-b", "main", originDir)
	tgit(t, filepath.Dir(repoDir), "clone", "-q", originDir, repoDir)
	tgit(t, repoDir, "checkout", "-q", "-b", "main")
	tcommit(t, repoDir, "base")
	tgit(t, repoDir, "push", "-q", "-u", "origin", "main")
	tgit(t, repoDir, "remote", "set-head", "origin", "main")
	return &tidyFixture{repo: tidyReal(repoDir), origin: tidyReal(originDir)}
}

func useLaterTidyClock(t *testing.T) {
	t.Helper()
	old := tidyNow
	tidyNow = later
	t.Cleanup(func() { tidyNow = old })
}

func TestTidyAllDiscoverAndDeduplicate(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	cacheHome := filepath.Join(base, "cache")
	origins := filepath.Join(base, "origins")
	for _, d := range []string{home, cacheHome, origins} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))

	// repoA under allowed project root, also symlinked, also has two T3 worktrees
	// and entries in state.Tidy/Claims/Kit.
	projects := filepath.Join(home, "projects")
	repoA := newTidyRepoAt(t, filepath.Join(projects, "alpha"), filepath.Join(origins, "alpha.git"))
	tgit(t, repoA.repo, "branch", "wt1", "main")
	tgit(t, repoA.repo, "branch", "wt2", "main")
	t3Alpha := filepath.Join(home, ".t3", "worktrees", "alpha")
	if err := os.MkdirAll(t3Alpha, 0o750); err != nil {
		t.Fatal(err)
	}
	wtA1 := filepath.Join(t3Alpha, "t3-1")
	wtA2 := filepath.Join(t3Alpha, "t3-2")
	tgit(t, repoA.repo, "worktree", "add", "-q", wtA1, "wt1")
	tgit(t, repoA.repo, "worktree", "add", "-q", wtA2, "wt2")
	if err := os.Symlink(repoA.repo, filepath.Join(projects, "alpha-link")); err != nil {
		t.Fatal(err)
	}

	// Pure bare repo directly inside projects: isBareGitDir passes it to addPath
	// which skips pure bare mirrors without walking objects/.
	bareInProjects := filepath.Join(projects, "mirror.git")
	tgit(t, projects, "init", "-q", "--bare", "-b", "main", bareInProjects)

	// Bare repo WITH a live non-bare linked worktree inside projects: must be
	// discovered with Bare: true and ScanDir == bare repo.
	bareWithWT := filepath.Join(projects, "bare-app.git")
	tgit(t, projects, "clone", "-q", "--bare", repoA.origin, bareWithWT)
	bareWTPath := filepath.Join(base, "bare-app-wt")
	tgit(t, bareWithWT, "worktree", "add", "-q", bareWTPath, "-b", "bwt", "main")

	// repoB outside allowed roots, discovered only via ~/.t3/worktrees/beta/t3-1.
	repoB := newTidyRepoAt(t, filepath.Join(home, "outside", "beta"), filepath.Join(origins, "beta.git"))
	tgit(t, repoB.repo, "branch", "b1", "main")
	t3Beta := filepath.Join(home, ".t3", "worktrees", "beta")
	if err := os.MkdirAll(t3Beta, 0o750); err != nil {
		t.Fatal(err)
	}
	tgit(t, repoB.repo, "worktree", "add", "-q", filepath.Join(t3Beta, "t3-1"), "b1")

	// Orphaned worktree gitfile under ~/.t3/worktrees pointing to a deleted repo.
	orphan := filepath.Join(home, ".t3", "worktrees", "gone", "t3-orphan")
	if err := os.MkdirAll(orphan, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, ".git"), []byte("gitdir: /nonexistent/repo/.git/worktrees/t3-orphan\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// repoC discovered only via state.Tidy.
	repoC := newTidyRepoAt(t, filepath.Join(home, "standalone", "gamma"), filepath.Join(origins, "gamma.git"))
	// repoD recorded in state, under the temp dir and outside HOME: still swept.
	repoD := newTidyRepoAt(t, filepath.Join(base, "elsewhere", "delta"), filepath.Join(origins, "delta.git"))

	// Hidden harness dir ~/.claude and third-party tool dir ~/.oh-my-zsh and
	// ~/Downloads: must NOT be walked even when ~/.claude or ~ is allowed.
	for _, hidden := range []string{
		filepath.Join(home, ".claude", "plugins", "cache", "temp_git_123"),
		filepath.Join(home, ".oh-my-zsh"),
		filepath.Join(home, "Downloads", "downloaded-repo"),
	} {
		if err := os.MkdirAll(hidden, 0o750); err != nil {
			t.Fatal(err)
		}
		tgit(t, hidden, "init", "-q", "-b", "main")
	}

	// Waypoint runner cache repo in state.Tidy: must be skipped.
	runnerCacheRepo := filepath.Join(cacheHome, "waypoint", "runner", "org", "cached")
	newTidyRepoAt(t, runnerCacheRepo, filepath.Join(origins, "cached.git"))

	t.Setenv("WAYPOINT_RUNNER_ALLOW", strings.Join([]string{projects, filepath.Join(home, ".claude")}, string(os.PathListSeparator)))

	c := &cli{
		state: State{
			Tidy: map[string]*tidyCache{
				filepath.Join(repoA.repo, ".git"):      {At: time.Now(), Removable: 1},
				filepath.Join(repoC.repo, ".git"):      {At: time.Now(), Removable: 0},
				filepath.Join(repoD.repo, ".git"):      {At: time.Now(), Removable: 0},
				filepath.Join(runnerCacheRepo, ".git"): {At: time.Now(), Removable: 0},
				"/nonexistent/deleted/.git":            {At: time.Now(), Removable: 0},
			},
			Claims: map[string]*claim{
				wtA1: {Key: "WP-1", Top: wtA1},
			},
			Kit: map[string]*kitCheckout{
				wtA2: {Commit: "abc"},
			},
		},
	}

	got, _ := tidyDiscoverRepos(context.Background(), c, wtA1, nil)
	byRoot := map[string]tidyDiscoveredRepo{}
	var roots []string
	for _, r := range got {
		roots = append(roots, r.Root)
		byRoot[r.Root] = r
	}
	want := []string{repoB.repo, repoA.repo, tidyReal(bareWithWT), repoC.repo, repoD.repo}
	slices.Sort(want)
	if !slices.Equal(roots, want) {
		t.Fatalf("discovered repos =\n  %v\nwant:\n  %v", roots, want)
	}
	if a := byRoot[repoA.repo]; a.Bare || a.ScanDir != repoA.repo || a.CommonDir != filepath.Join(repoA.repo, ".git") {
		t.Errorf("repoA entry = %+v", a)
	}
	if b := byRoot[tidyReal(bareWithWT)]; !b.Bare || b.ScanDir != tidyReal(bareWithWT) || b.InfoDir != tidyReal(bareWTPath) {
		t.Errorf("bareWithWT entry = %+v", b)
	}

	// When WAYPOINT_RUNNER_ALLOW is "~", hidden dot-dirs (.oh-my-zsh, .claude)
	// and ~/Downloads must still be skipped.
	t.Setenv("WAYPOINT_RUNNER_ALLOW", "~")
	gotHome, _ := tidyDiscoverRepos(context.Background(), &cli{}, "", nil)
	var homeRoots []string
	for _, r := range gotHome {
		homeRoots = append(homeRoots, r.Root)
		if strings.Contains(r.Root, ".oh-my-zsh") || strings.Contains(r.Root, ".claude") || strings.Contains(r.Root, "Downloads") {
			t.Errorf("walking ~ leaked non-project repo: %s", r.Root)
		}
	}
	for _, want := range []string{repoA.repo, repoB.repo, repoC.repo} {
		if !slices.Contains(homeRoots, want) {
			t.Errorf("walking ~ missed %s: got %v", want, homeRoots)
		}
	}
}

// Discovery says what it passed over instead of dropping it silently: the
// runner's cache clone a job worktree belongs to, an allowed folder that is
// gone, a repository below the depth limit, a folder it couldn't read.
func TestTidyAllDiscoveryNotesWhatItPassesOver(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	cacheHome := filepath.Join(base, "cache")
	origins := filepath.Join(base, "origins")
	for _, d := range []string{home, cacheHome, origins} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))

	// A runner job worktree of the runner's bare cache clone, with a sibling
	// job's worktree the sweep must leave to the runner.
	cache := filepath.Join(cacheHome, "waypoint", "runner", "forge", "o", "r.git")
	src := newTidyRepoAt(t, filepath.Join(base, "src"), filepath.Join(origins, "r.git"))
	tgit(t, base, "clone", "-q", "--bare", src.origin, cache)
	job := filepath.Join(cacheHome, "waypoint", "runner", "work", "job1")
	tgit(t, cache, "worktree", "add", "-q", job, "-b", "job1", "main")
	tgit(t, cache, "worktree", "add", "-q", filepath.Join(cacheHome, "waypoint", "runner", "work", "job2"), "-b", "job2", "main")

	projects := filepath.Join(home, "projects")
	atLimit := newTidyRepoAt(t, filepath.Join(projects, "a", "b", "c", "atlimit"), filepath.Join(origins, "atlimit.git"))
	deep := newTidyRepoAt(t, filepath.Join(projects, "a", "b", "c", "d", "deep"), filepath.Join(origins, "deep.git"))
	inDist := newTidyRepoAt(t, filepath.Join(projects, "dist", "shipped"), filepath.Join(origins, "shipped.git"))
	locked := filepath.Join(projects, "locked")
	if err := os.MkdirAll(locked, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) }) // #nosec G302 -- restoring a test folder
	_, statErr := os.ReadDir(locked)
	canRead := statErr == nil // root reads anything

	gone := filepath.Join(base, "gone")
	t.Setenv("WAYPOINT_RUNNER_ALLOW", strings.Join([]string{projects, gone}, string(os.PathListSeparator)))
	got, notes := tidyDiscoverRepos(context.Background(), &cli{}, job, nil)
	var roots []string
	for _, r := range got {
		roots = append(roots, r.Root)
	}
	want := []string{atLimit.repo, inDist.repo}
	slices.Sort(want)
	if !slices.Equal(roots, want) {
		t.Errorf("discovered repos =\n  %v\nwant:\n  %v", roots, want)
	}
	all := strings.Join(notes, "\n")
	for _, n := range []string{
		"skipped " + tidyReal(cache) + ": it is a clone in Waypoint's runner cache",
		"skipped the runner's allowed folder " + gone + ": no such folder",
		"skipped " + deep.repo + ": it is more than 4 folders below " + projects,
	} {
		if !strings.Contains(all, n) {
			t.Errorf("notes lack %q:\n%s", n, all)
		}
	}
	if !canRead && !strings.Contains(all, "couldn't read 1 folder below "+projects+", so any repository in it wasn't swept ("+locked) {
		t.Errorf("notes lack the unreadable folder:\n%s", all)
	}

	// Without WAYPOINT_RUNNER_ALLOW the runner's configured folders are walked;
	// with it, they aren't.
	t.Setenv("WAYPOINT_RUNNER_ALLOW", "")
	other := newTidyRepoAt(t, filepath.Join(base, "other", "o1"), filepath.Join(origins, "o1.git"))
	c := &cli{state: State{Runner: &runnerInstalled{Allow: []string{filepath.Join(base, "other")}}}}
	got, _ = tidyDiscoverRepos(context.Background(), c, "", nil)
	if len(got) != 1 || got[0].Root != other.repo {
		t.Errorf("with Runner.Allow, discovered %+v, want only %s", got, other.repo)
	}
	t.Setenv("WAYPOINT_RUNNER_ALLOW", projects)
	got, _ = tidyDiscoverRepos(context.Background(), c, "", nil)
	if slices.ContainsFunc(got, func(r tidyDiscoveredRepo) bool { return r.Root == other.repo }) {
		t.Errorf("WAYPOINT_RUNNER_ALLOW didn't override Runner.Allow: %+v", got)
	}
}

func TestTidyAllDryRunAndApply(t *testing.T) {
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	projects := filepath.Join(home, "projects")
	origins := filepath.Join(base, "origins")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{home, projects, origins, outside} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	alpha := newTidyRepoAt(t, filepath.Join(projects, "alpha"), filepath.Join(origins, "alpha.git"))
	alpha.merge(t, "done-br")
	alpha.merge(t, "done-wt")
	wtAlphaDone := filepath.Join(home, ".t3", "worktrees", "alpha", "t3-done")
	if err := os.MkdirAll(filepath.Dir(wtAlphaDone), 0o750); err != nil {
		t.Fatal(err)
	}
	tgit(t, alpha.repo, "worktree", "add", "-q", wtAlphaDone, "done-wt")

	alpha.merge(t, "dirty-wt")
	wtAlphaDirty := filepath.Join(home, ".t3", "worktrees", "alpha", "t3-dirty")
	tgit(t, alpha.repo, "worktree", "add", "-q", wtAlphaDirty, "dirty-wt")
	if err := os.WriteFile(filepath.Join(wtAlphaDirty, "untracked.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	alpha.merge(t, "locked-wt")
	wtAlphaLocked := filepath.Join(home, ".t3", "worktrees", "alpha", "t3-locked")
	tgit(t, alpha.repo, "worktree", "add", "-q", wtAlphaLocked, "locked-wt")
	tgit(t, alpha.repo, "worktree", "lock", wtAlphaLocked)

	tgit(t, alpha.repo, "checkout", "-q", "-b", "wip", "main")
	tcommit(t, alpha.repo, "wip.txt")
	tgit(t, alpha.repo, "checkout", "-q", "main")

	beta := newTidyRepoAt(t, filepath.Join(projects, "beta"), filepath.Join(origins, "beta.git"))
	beta.merge(t, "beta-wt-done")
	wtBetaDone := filepath.Join(home, ".t3", "worktrees", "beta", "t3-done")
	if err := os.MkdirAll(filepath.Dir(wtBetaDone), 0o750); err != nil {
		t.Fatal(err)
	}
	tgit(t, beta.repo, "worktree", "add", "-q", wtBetaDone, "beta-wt-done")
	sqTip := beta.squash(t, "sq-beta")

	// Second independent clone of beta's origin to exercise slug-keyed prCache.
	betaClone2 := filepath.Join(projects, "beta-second")
	tgit(t, projects, "clone", "-q", beta.origin, betaClone2)
	tgit(t, betaClone2, "remote", "set-head", "origin", "main")

	var betaPullHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/pulls":
			if strings.Contains(r.URL.Query().Get("repo"), "beta") {
				betaPullHits.Add(1)
				b, _ := json.Marshal(map[string]any{"pulls": []tidyPR{{Number: 42, HeadRef: "sq-beta", HeadSHA: sqTip, State: "merged"}}})
				_, _ = w.Write(b)
				return
			}
			_, _ = w.Write([]byte(`{"pulls":[]}`))
		case "/api/v1/stages/active":
			_, _ = w.Write([]byte(`{"worktrees":[]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("WAYPOINT_RUNNER_ALLOW", projects)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	// Run from a directory outside any git repo.
	t.Chdir(outside)

	// 1. Dry-run text output.
	out := mustTidyWP(t, "tidy", "--all")
	for _, want := range []string{alpha.repo, beta.repo, betaClone2, "done-br", "t3-done", "sq-beta", "Total across 3 repositories", "4 removable", "wp tidy --all --apply"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run missing %q:\n%s", want, out)
		}
	}
	if hits := betaPullHits.Load(); hits != 1 {
		t.Errorf("beta /api/v1/pulls queried %d times across 2 clones of same slug, want 1 (prCache)", hits)
	}
	// Nothing removed on dry-run.
	for _, p := range []string{wtAlphaDone, wtAlphaDirty, wtAlphaLocked, wtBetaDone} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("dry-run removed %s: %v", p, err)
		}
	}
	for repo, brs := range map[string][]string{alpha.repo: {"done-br", "done-wt"}, beta.repo: {"beta-wt-done", "sq-beta"}} {
		have := "\n" + tgit(t, repo, "branch", "--format=%(refname:short)") + "\n"
		for _, b := range brs {
			if !strings.Contains(have, "\n"+b+"\n") {
				t.Errorf("dry-run deleted branch %s in %s:%s", b, repo, have)
			}
		}
	}

	// 2. Dry-run JSON output.
	var dryJSON tidyAllReport
	if err := json.Unmarshal([]byte(mustTidyWP(t, "tidy", "--all", "--json")), &dryJSON); err != nil {
		t.Fatalf("dry-run json: %v", err)
	}
	if dryJSON.Applied || dryJSON.Totals.Repos != 3 || dryJSON.Totals.Errors != 0 || dryJSON.Totals.Counts[tidyRemovable] != 4 {
		t.Fatalf("unexpected dry-run json totals: %+v", dryJSON.Totals)
	}

	// 3. Apply sweep.
	applyOut := mustTidyWP(t, "tidy", "--all", "--apply")
	for _, want := range []string{"Total across 3 repositories", "4 removed"} {
		if !strings.Contains(applyOut, want) {
			t.Errorf("apply missing %q:\n%s", want, applyOut)
		}
	}
	if strings.Contains(applyOut, "Remove the removable ones:") {
		t.Errorf("apply still printed dry-run hint:\n%s", applyOut)
	}

	// Removable worktrees and branches are gone.
	for _, p := range []string{wtAlphaDone, wtBetaDone} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("worktree %s survived --all --apply", p)
		}
	}
	alphaBranches := "\n" + tgit(t, alpha.repo, "branch", "--format=%(refname:short)") + "\n"
	for _, gone := range []string{"done-br", "done-wt"} {
		if strings.Contains(alphaBranches, "\n"+gone+"\n") {
			t.Errorf("alpha branch %s survived --apply:%s", gone, alphaBranches)
		}
	}
	for _, kept := range []string{"main", "wip", "dirty-wt", "locked-wt"} {
		if !strings.Contains(alphaBranches, "\n"+kept+"\n") {
			t.Errorf("alpha branch %s was deleted:%s", kept, alphaBranches)
		}
	}
	for _, p := range []string{wtAlphaDirty, wtAlphaLocked} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("kept worktree %s was removed: %v", p, err)
		}
	}
	betaBranches := "\n" + tgit(t, beta.repo, "branch", "--format=%(refname:short)") + "\n"
	for _, gone := range []string{"beta-wt-done", "sq-beta"} {
		if strings.Contains(betaBranches, "\n"+gone+"\n") {
			t.Errorf("beta branch %s survived --apply:%s", gone, betaBranches)
		}
	}
	if !strings.Contains(betaBranches, "\nmain\n") {
		t.Errorf("beta main was deleted:%s", betaBranches)
	}

	// A second sweep finds nothing left to remove and leaves the kept alone.
	again := mustTidyWP(t, "tidy", "--all", "--apply")
	if !strings.Contains(again, "Total across 3 repositories: 0 removed") {
		t.Errorf("second --all --apply:\n%s", again)
	}
	for _, p := range []string{wtAlphaDirty, wtAlphaLocked} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("second sweep removed kept worktree %s: %v", p, err)
		}
	}
	if b := "\n" + tgit(t, alpha.repo, "branch", "--format=%(refname:short)") + "\n"; b != alphaBranches {
		t.Errorf("second sweep changed alpha's branches:%s\nwas:%s", b, alphaBranches)
	}

	// 4. Not logged in emits one sweep-level note (not repeated per repo),
	// keeping clean repos as compact 1-liners.
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	unauthOut := mustTidyWP(t, "tidy", "--all")
	if got := strings.Count(unauthOut, "not logged in to Waypoint"); got != 1 {
		t.Errorf("expected 1 sweep-level not-logged-in note, got %d:\n%s", got, unauthOut)
	}
}

func TestTidyAllProtectsCurrentWorktree(t *testing.T) {
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(base, "projects")
	origins := filepath.Join(base, "origins")

	alpha := newTidyRepoAt(t, filepath.Join(projects, "alpha"), filepath.Join(origins, "alpha.git"))
	alpha.merge(t, "shared-name")
	alpha.merge(t, "other-wt")
	wtHere := filepath.Join(base, "wts", "alpha-here")
	wtOther := filepath.Join(base, "wts", "alpha-other")
	tgit(t, alpha.repo, "worktree", "add", "-q", wtHere, "shared-name")
	tgit(t, alpha.repo, "worktree", "add", "-q", wtOther, "other-wt")

	beta := newTidyRepoAt(t, filepath.Join(projects, "beta"), filepath.Join(origins, "beta.git"))
	// Same branch name as caller's current branch in alpha, but in beta!
	beta.merge(t, "shared-name")
	beta.merge(t, "beta-wt")
	wtBeta := filepath.Join(base, "wts", "beta-wt")
	tgit(t, beta.repo, "worktree", "add", "-q", wtBeta, "beta-wt")

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	// Stand inside alpha's merged linked worktree.
	t.Chdir(wtHere)

	// 1. Dry-run JSON: verify protection reasons.
	var dry tidyAllReport
	if err := json.Unmarshal([]byte(mustTidyWP(t, "tidy", "--all", "--json", projects)), &dry); err != nil {
		t.Fatalf("json: %v", err)
	}
	findRep := func(root string) *tidyReport {
		for _, r := range dry.Repos {
			if r.Root == root {
				return r.Report
			}
		}
		t.Fatalf("missing report for %s", root)
		return nil
	}
	alphaRep := findRep(alpha.repo)
	betaRep := findRep(beta.repo)
	wantVerdict(t, alphaRep.row(t, "worktree", "alpha-here"), tidyProtected, "you are in")
	wantVerdict(t, alphaRep.row(t, "worktree", "alpha"), tidyProtected, "main checkout")
	wantVerdict(t, alphaRep.row(t, "worktree", "alpha-other"), tidyRemovable, "merged")
	wantVerdict(t, betaRep.row(t, "worktree", "beta"), tidyProtected, "main checkout")
	wantVerdict(t, betaRep.row(t, "branch", "shared-name"), tidyRemovable, "merged")
	wantVerdict(t, betaRep.row(t, "worktree", "beta-wt"), tidyRemovable, "merged")

	// 2. --branches-only from inside wtHere protects alpha's shared-name as
	// "the branch you are on" while beta's shared-name remains removable.
	var brDry tidyAllReport
	if err := json.Unmarshal([]byte(mustTidyWP(t, "tidy", "--all", "--branches-only", "--json", projects)), &brDry); err != nil {
		t.Fatalf("branches-only json: %v", err)
	}
	for _, r := range brDry.Repos {
		switch r.Root {
		case alpha.repo:
			wantVerdict(t, r.Report.row(t, "branch", "shared-name"), tidyProtected, "branch you are on")
		case beta.repo:
			wantVerdict(t, r.Report.row(t, "branch", "shared-name"), tidyRemovable, "merged")
		}
	}

	// 3. Standing inside a nested/ignored git repo within wtHere STILL protects
	// wtHere via hereCwd!
	if err := os.WriteFile(filepath.Join(alpha.repo, ".git", "info", "exclude"), []byte("nested/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(wtHere, "nested")
	if err := os.MkdirAll(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	tgit(t, nested, "init", "-q", "-b", "main")
	t.Chdir(nested)
	var nestedDry tidyAllReport
	if err := json.Unmarshal([]byte(mustTidyWP(t, "tidy", "--all", "--json", projects)), &nestedDry); err != nil {
		t.Fatalf("nested json: %v", err)
	}
	for _, r := range nestedDry.Repos {
		if r.Root == alpha.repo {
			wantVerdict(t, r.Report.row(t, "worktree", "alpha-here"), tidyProtected, "you are in")
		}
	}

	// 4. Detached HEAD inside wtHere STILL protects wtHere.
	t.Chdir(wtHere)
	tgit(t, wtHere, "checkout", "-q", "--detach", "HEAD")
	var detDry tidyAllReport
	if err := json.Unmarshal([]byte(mustTidyWP(t, "tidy", "--all", "--json", projects)), &detDry); err != nil {
		t.Fatalf("detached json: %v", err)
	}
	for _, r := range detDry.Repos {
		if r.Root == alpha.repo {
			wantVerdict(t, r.Report.row(t, "worktree", "alpha-here"), tidyProtected, "you are in")
		}
	}
	tgit(t, wtHere, "checkout", "-q", "shared-name")

	// 5. Apply from wtHere: wtHere MUST survive; wtOther, wtBeta, and beta's
	// shared-name MUST go.
	mustTidyWP(t, "tidy", "--all", "--apply", projects)
	if _, err := os.Stat(wtHere); err != nil {
		t.Fatalf("current worktree was removed: %v", err)
	}
	if _, err := os.Stat(wtOther); err == nil {
		t.Errorf("wtOther survived --apply")
	}
	if _, err := os.Stat(wtBeta); err == nil {
		t.Errorf("wtBeta survived --apply")
	}
	if strings.Contains("\n"+tgit(t, beta.repo, "branch", "--format=%(refname:short)")+"\n", "\nshared-name\n") {
		t.Errorf("beta's shared-name branch was wrongly protected by alpha's current branch")
	}
}

func TestTidyAllContinuesOnRepoErrors(t *testing.T) {
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(base, "projects")
	origins := filepath.Join(base, "origins")

	good1 := newTidyRepoAt(t, filepath.Join(projects, "a-good1"), filepath.Join(origins, "good1.git"))
	good1.merge(t, "done1")

	// Repo with no default branch (orphan "weird", no origin/HEAD, no main/master/trunk).
	noDef := filepath.Join(projects, "b-nodefault")
	if err := os.MkdirAll(noDef, 0o750); err != nil {
		t.Fatal(err)
	}
	tgit(t, noDef, "init", "-q", "-b", "weird")
	tcommit(t, noDef, "file.txt")

	// Corrupt .git directory.
	corrupt := filepath.Join(projects, "c-corrupt")
	if err := os.MkdirAll(filepath.Join(corrupt, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, ".git", "HEAD"), []byte("not a valid head\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	good2 := newTidyRepoAt(t, filepath.Join(projects, "d-good2"), filepath.Join(origins, "good2.git"))
	good2.merge(t, "done2")
	wt2 := filepath.Join(base, "wt-good2")
	tgit(t, good2.repo, "worktree", "add", "-q", wt2, "done2")

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Chdir(base)

	// Dry-run JSON: exits non-zero because of per-repo errors, while emitting
	// valid JSON on stdout with all 4 repos accounted for.
	jsOut, jsErr, jsCode := runTidyWP(t, "tidy", "--all", "--json", projects)
	if jsCode != 1 {
		t.Fatalf("dry-run json exit code = %d, want 1 (stderr: %s)", jsCode, jsErr)
	}
	var js tidyAllReport
	if err := json.Unmarshal([]byte(jsOut), &js); err != nil {
		t.Fatalf("invalid json on partial failure: %v\nstdout:\n%s", err, jsOut)
	}
	if js.Totals.Repos != 4 || js.Totals.Errors != 2 || js.Totals.Counts[tidyRemovable] != 2 {
		t.Fatalf("unexpected totals: %+v", js.Totals)
	}

	// Apply sweep: continues past errors, cleans both good1 and good2, exits 1.
	out, _, code := runTidyWP(t, "tidy", "--all", "--apply", projects)
	if code != 1 {
		t.Fatalf("apply exit code = %d, want 1", code)
	}
	for _, want := range []string{"b-nodefault", "c-corrupt", "error:", "2 removed", "2 errors"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains("\n"+tgit(t, good1.repo, "branch", "--format=%(refname:short)")+"\n", "\ndone1\n") {
		t.Errorf("good1 done1 survived --apply")
	}
	if _, err := os.Stat(wt2); err == nil {
		t.Errorf("good2 worktree survived --apply")
	}

	// Cancelled context in tidyScan must return an error, never a clean 0-removable report.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tidyScan(cctx, good1.repo, nil, tidyOpts{worktrees: true, branches: true, now: later()}); err == nil {
		t.Errorf("tidyScan with cancelled context returned nil error")
	}

	// Cancelled context in tidyApply must stop cleanly before touching rows
	// and never falsely mark prunable rows as "pruned".
	good1.merge(t, "kept-on-cancel")
	repCancel := scanTidy(t, good1.repo, nil, later())
	repCancel.Rows = append(repCancel.Rows, &tidyRow{Kind: "worktree", Path: filepath.Join(base, "gone-wt"), Verdict: tidyRemovable, prunable: true})
	tidyApply(cctx, good1.repo, repCancel, tidyOpts{worktrees: true, branches: true})
	for _, r := range repCancel.Rows {
		if r.Verdict == tidyRemovable && !strings.HasPrefix(r.Action, "kept:") {
			t.Errorf("cancelled tidyApply set %s Action=%q, want kept:...", r.name(), r.Action)
		}
	}
	if !strings.Contains("\n"+tgit(t, good1.repo, "branch", "--format=%(refname:short)")+"\n", "\nkept-on-cancel\n") {
		t.Errorf("cancelled tidyApply deleted branch kept-on-cancel")
	}
}

// Mirror-style bare repos (+refs/heads/*:refs/heads/*) must skip fetch --prune
// so unpushed local branches are never deleted before scanning.
func TestTidyAllBareMirrorSafety(t *testing.T) {
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(base, "projects")
	origins := filepath.Join(base, "origins")
	seed := newTidyRepoAt(t, filepath.Join(base, "seed"), filepath.Join(origins, "app.git"))
	seed.merge(t, "merged-wt")

	if err := os.MkdirAll(projects, 0o750); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(projects, "app.git")
	tgit(t, projects, "clone", "-q", "--bare", seed.origin, bare)
	// Configure mirror-style refspec.
	tgit(t, bare, "config", "remote.origin.fetch", "+refs/heads/*:refs/heads/*")
	// Add a local-only unpushed branch and a merged linked worktree.
	wtLocal := filepath.Join(base, "wt-localonly")
	tgit(t, bare, "worktree", "add", "-q", wtLocal, "-b", "localonly", "main")
	tcommit(t, wtLocal, "unpushed.txt")
	wtMerged := filepath.Join(base, "wt-merged")
	tgit(t, bare, "worktree", "add", "-q", wtMerged, "merged-wt")

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Chdir(base)

	out := mustTidyWP(t, "tidy", "--all", "--apply", projects)
	if !strings.Contains(out, "skipped fetch --prune") {
		t.Errorf("expected skipped fetch --prune note:\n%s", out)
	}
	// Unpushed localonly branch and worktree MUST survive!
	branches := "\n" + tgit(t, bare, "branch", "--format=%(refname:short)") + "\n"
	if !strings.Contains(branches, "\nlocalonly\n") {
		t.Fatalf("unpushed localonly branch was deleted in bare mirror repo:%s", branches)
	}
	if _, err := os.Stat(wtLocal); err != nil {
		t.Errorf("unpushed worktree %s was removed: %v", wtLocal, err)
	}
	// Merged worktree and its branch MUST be cleaned.
	if _, err := os.Stat(wtMerged); err == nil {
		t.Errorf("merged worktree survived --apply")
	}
	if strings.Contains(branches, "\nmerged-wt\n") {
		t.Errorf("merged-wt branch survived --apply:%s", branches)
	}

	// Single-repo `wp tidy --apply` must apply the exact same mirror-refspec
	// fetch guard so unpushed local branches are never pruned.
	single := newTidyRepoAt(t, filepath.Join(base, "single-mirror"), filepath.Join(origins, "single-mirror.git"))
	tgit(t, single.repo, "config", "remote.origin.fetch", "+refs/heads/*:refs/heads/*")
	tgit(t, single.repo, "checkout", "-q", "-b", "single-localonly", "main")
	tcommit(t, single.repo, "local.txt")
	tgit(t, single.repo, "checkout", "-q", "main")
	t.Chdir(single.repo)
	singleOut := mustTidyWP(t, "tidy", "--apply")
	if !strings.Contains(singleOut, "skipped fetch --prune") {
		t.Errorf("single-repo mirror apply missing skipped fetch note:\n%s", singleOut)
	}
	if !strings.Contains("\n"+tgit(t, single.repo, "branch", "--format=%(refname:short)")+"\n", "\nsingle-localonly\n") {
		t.Errorf("single-repo wp tidy --apply pruned unpushed branch on mirror refspec")
	}
}

// A project clone named like a build folder ("target") or a ~/.t3/worktrees
// project folder named "dist" is still discovered, while non-repo build folders
// are still skipped.
func TestTidyAllBuildNamedRepos(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	projects := filepath.Join(home, "projects")
	origins := filepath.Join(base, "origins")
	for _, d := range []string{home, projects, origins} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("WAYPOINT_RUNNER_ALLOW", projects)

	// Project clone literally named "target".
	targetRepo := newTidyRepoAt(t, filepath.Join(projects, "target"), filepath.Join(origins, "target.git"))
	// Non-repo build folder "vendor" containing a nested git repo must be skipped.
	nonRepoVendor := filepath.Join(projects, "vendor", "dep")
	newTidyRepoAt(t, nonRepoVendor, filepath.Join(origins, "dep.git"))
	// Project named "dist" discovered via ~/.t3/worktrees/dist/t3-1.
	distRepo := newTidyRepoAt(t, filepath.Join(home, "other", "dist"), filepath.Join(origins, "dist.git"))
	tgit(t, distRepo.repo, "branch", "d1", "main")
	t3Dist := filepath.Join(home, ".t3", "worktrees", "dist")
	if err := os.MkdirAll(t3Dist, 0o750); err != nil {
		t.Fatal(err)
	}
	tgit(t, distRepo.repo, "worktree", "add", "-q", filepath.Join(t3Dist, "t3-1"), "d1")

	got, _ := tidyDiscoverRepos(context.Background(), &cli{}, "", nil)
	var roots []string
	for _, r := range got {
		roots = append(roots, r.Root)
	}
	want := []string{distRepo.repo, targetRepo.repo}
	slices.Sort(want)
	if !slices.Equal(roots, want) {
		t.Fatalf("discovered = %v, want %v", roots, want)
	}
}

// A repo whose main checkout is gone (--separate-git-dir) uses commonDir as
// ScanDir so tidyApply never deletes its own ScanDir mid-apply.
func TestTidyAllMissingMainCheckout(t *testing.T) {
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	origin := filepath.Join(base, "origin.git")
	sepGit := filepath.Join(base, "sep.git")
	mainDir := filepath.Join(base, "main-checkout")
	for _, d := range []string{home, filepath.Dir(origin)} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	tgit(t, base, "init", "-q", "--bare", "-b", "main", origin)
	tgit(t, base, "clone", "-q", "--separate-git-dir="+sepGit, origin, mainDir)
	tgit(t, mainDir, "checkout", "-q", "-b", "main")
	tcommit(t, mainDir, "base")
	tgit(t, mainDir, "push", "-q", "-u", "origin", "main")
	tgit(t, mainDir, "remote", "set-head", "origin", "main")
	tgit(t, mainDir, "checkout", "-q", "-b", "done-wt", "main")
	tcommit(t, mainDir, "done.txt")
	tgit(t, mainDir, "push", "-q", "origin", "done-wt")
	tgit(t, mainDir, "checkout", "-q", "main")
	tgit(t, mainDir, "merge", "-q", "--no-ff", "-m", "merge done-wt", "done-wt")
	tgit(t, mainDir, "push", "-q", "origin", "main")

	wtDir := filepath.Join(home, ".t3", "worktrees", "sep", "t3-done")
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o750); err != nil {
		t.Fatal(err)
	}
	tgit(t, mainDir, "worktree", "add", "-q", wtDir, "done-wt")

	// Remove the main checkout directory while keeping sep.git and wtDir.
	if err := os.RemoveAll(mainDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("WAYPOINT_RUNNER_ALLOW", "")
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Chdir(base)

	discovered, _ := tidyDiscoverRepos(context.Background(), &cli{}, "", nil)
	if len(discovered) != 1 || discovered[0].ScanDir != tidyReal(sepGit) {
		t.Fatalf("discovered = %+v, want ScanDir=%s", discovered, tidyReal(sepGit))
	}

	mustTidyWP(t, "tidy", "--all", "--apply")
	if _, err := os.Stat(wtDir); err == nil {
		t.Errorf("wtDir survived --apply")
	}
	if strings.Contains("\n"+tgit(t, sepGit, "branch", "--format=%(refname:short)")+"\n", "\ndone-wt\n") {
		t.Errorf("done-wt branch survived --apply (ScanDir was likely self-deleted)")
	}
}

// A branch/worktree touched AFTER now (e.g. created concurrently while earlier
// repos fetched) must be kept as active, never treated as -1 ("no reflog").
func TestTidyAllNegativeTouchedAgoSafety(t *testing.T) {
	f := newTidyFixture(t)
	f.merge(t, "brand-new")
	wt := f.worktree(t, "wt-brand-new", "brand-new")

	// Scan with `now` 10 minutes BEFORE the commits/reflog entries were written.
	past := time.Now().Add(-10 * time.Minute)
	rep := scanTidy(t, f.repo, nil, past)
	wantVerdict(t, rep.row(t, "worktree", "wt-brand-new"), tidyKeep, "active: moved 0 min ago")
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree missing: %v", err)
	}
}

func TestTidyAllExplicitDirScopeAndFlags(t *testing.T) {
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	code := filepath.Join(home, "code")
	origins := filepath.Join(base, "origins")
	emptyDir := filepath.Join(base, "empty")
	for _, d := range []string{origins, emptyDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// Put a dotfiles repo at home/.git before creating subdirectories inside home:
	// passing explicit ~/code MUST NOT escape upward and sweep home!
	dotfiles := newTidyRepoAt(t, home, filepath.Join(origins, "dotfiles.git"))
	dotfiles.merge(t, "dot-done")
	if err := os.MkdirAll(code, 0o750); err != nil {
		t.Fatal(err)
	}

	repo := newTidyRepoAt(t, filepath.Join(code, "app"), filepath.Join(origins, "app.git"))
	repo.merge(t, "br-only")
	repo.merge(t, "wt-only")
	wt := filepath.Join(base, "wt-app")
	tgit(t, repo.repo, "worktree", "add", "-q", wt, "wt-only")

	// Register repo in fake ~/.claude/projects so claudeWorkRoots fallback finds it
	// when WAYPOINT_RUNNER_ALLOW is unset (or contains only hidden/missing dirs).
	claude := filepath.Join(home, ".claude")
	projDir := filepath.Join(claude, "projects", "-fake-app")
	if err := os.MkdirAll(projDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "s.jsonl"), []byte(`{"cwd":`+jsonQuote(repo.repo)+`}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plainFile := filepath.Join(base, "afile.txt")
	if err := os.WriteFile(plainFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("WAYPOINT_RUNNER_ALLOW", "")
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Chdir(emptyDir)

	// Invalid flag combinations and bad explicit DIRs (missing, file, root /).
	for _, bad := range [][]string{
		{"tidy", "--all", "--explain", "main"},
		{"tidy", "--all", "--remote"},
		{"tidy", "--all", "--worktrees-only", "--branches-only"},
		{"tidy", "--all", filepath.Join(base, "does-not-exist")},
		{"tidy", "--all", plainFile},
		{"tidy", "--all", string(filepath.Separator)},
	} {
		if out, errb, code := runTidyWP(t, bad...); code == 0 {
			t.Errorf("%v accepted: %s%s", bad, out, errb)
		}
	}

	// Empty explicit dir reports cleanly.
	if out := mustTidyWP(t, "tidy", "--all", emptyDir); !strings.Contains(out, "No local git repositories found.") {
		t.Errorf("empty dir output: %s", out)
	}

	// Explicit ~/code expands ~, does NOT escape upward to home/.git dotfiles,
	// and preserves explicit dir + --worktrees-only in the dry-run hint!
	tildeOut := mustTidyWP(t, "tidy", "--all", "--worktrees-only", "~/code")
	if strings.Contains(tildeOut, "dot-done") || strings.Contains(tildeOut, home+":") {
		t.Errorf("explicit ~/code escaped upward into dotfiles repo:\n%s", tildeOut)
	}
	if !strings.Contains(tildeOut, "wp tidy --all --apply --worktrees-only ~/code") {
		t.Errorf("dry-run hint lost flags/dir:\n%s", tildeOut)
	}

	// Fallback via claudeWorkRoots triggers even when WAYPOINT_RUNNER_ALLOW only
	// names a hidden/skipped dir (~/.claude); -v includes protected rows.
	t.Setenv("WAYPOINT_RUNNER_ALLOW", claude)
	out := mustTidyWP(t, "tidy", "--all", "-v")
	for _, want := range []string{repo.repo, "PROTECTED", "REMOVABLE", "Total across 1 repository"} {
		if !strings.Contains(out, want) {
			t.Errorf("fallback -v missing %q:\n%s", want, out)
		}
	}

	// --worktrees-only --apply removes worktree, leaves its branch and standalone branch.
	mustTidyWP(t, "tidy", "--all", "--worktrees-only", "--apply", code)
	if _, err := os.Stat(wt); err == nil {
		t.Errorf("worktree survived --worktrees-only --apply")
	}
	branches := "\n" + tgit(t, repo.repo, "branch", "--format=%(refname:short)") + "\n"
	for _, kept := range []string{"wt-only", "br-only"} {
		if !strings.Contains(branches, "\n"+kept+"\n") {
			t.Errorf("--worktrees-only deleted branch %s", kept)
		}
	}

	// --branches-only --apply deletes both now-unattached merged branches.
	mustTidyWP(t, "tidy", "--all", "--branches-only", "--apply", code)
	branches = "\n" + tgit(t, repo.repo, "branch", "--format=%(refname:short)") + "\n"
	for _, gone := range []string{"wt-only", "br-only"} {
		if strings.Contains(branches, "\n"+gone+"\n") {
			t.Errorf("--branches-only left branch %s", gone)
		}
	}
	// Dotfiles repo was never touched.
	if !strings.Contains("\n"+tgit(t, dotfiles.repo, "branch", "--format=%(refname:short)")+"\n", "\ndot-done\n") {
		t.Errorf("dotfiles repo outside explicit dir was modified")
	}
}

func TestFastGitCommonDir(t *testing.T) {
	f := newTidyFixture(t)
	f.merge(t, "b1")
	wt := f.worktree(t, "wt-b1", "b1")
	want := tidyPathKey(filepath.Join(f.repo, ".git"))

	if got := fastGitCommonDir(f.repo); got != want {
		t.Errorf("regular repo: got %q, want %q", got, want)
	}
	if got := fastGitCommonDir(wt); got != want {
		t.Errorf("linked worktree: got %q, want %q", got, want)
	}

	// Relative gitdir: must return "" so caller falls back to git rev-parse.
	relDir := filepath.Join(t.TempDir(), "rel")
	if err := os.MkdirAll(relDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relDir, ".git"), []byte("gitdir: ../foo/.git/worktrees/rel\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fastGitCommonDir(relDir); got != "" {
		t.Errorf("relative gitdir: got %q, want empty", got)
	}

	// Submodule gitdir (modules/, not worktrees/): must return "".
	subDir := filepath.Join(t.TempDir(), "sub")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, ".git"), []byte("gitdir: "+filepath.Join(f.repo, ".git", "modules", "sub")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fastGitCommonDir(subDir); got != "" {
		t.Errorf("submodule gitdir: got %q, want empty", got)
	}

	// Fake worktree gitdir missing commondir file: must return "".
	fakeDir := filepath.Join(t.TempDir(), "fake")
	fakeAdmin := filepath.Join(t.TempDir(), "x", "worktrees", "fake")
	for _, d := range []string{fakeDir, fakeAdmin} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(fakeDir, ".git"), []byte("gitdir: "+fakeAdmin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fastGitCommonDir(fakeDir); got != "" {
		t.Errorf("missing commondir: got %q, want empty", got)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// A git command tidyApply stops waiting for (its deadline passed) must never
// be killed: a `git worktree remove` cut off mid-run leaves a half-deleted
// checkout. tidyApply returns at the deadline, reports the row, starts nothing
// more in the repository, and the removal still finishes on its own.
func TestTidyApplyNeverKillsInFlightRemove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as git")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	f := newTidyFixture(t)
	f.merge(t, "done-a")
	f.merge(t, "done-b")
	wtA := f.worktree(t, "wt-a", "done-a")
	wtB := f.worktree(t, "wt-b", "done-b")
	rep := scanTidy(t, f.repo, nil, later())
	if rep.row(t, "worktree", "wt-a").Verdict != tidyRemovable || rep.row(t, "worktree", "wt-b").Verdict != tidyRemovable {
		t.Fatalf("fixture worktrees not removable: %+v", rep.Rows)
	}

	// A git whose `worktree remove` takes 2s, much longer than the deadline.
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = -C ] && [ \"$3\" = worktree ] && [ \"$4\" = remove ]; then sleep 2; fi\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- test helper script must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	tidyApply(ctx, f.repo, rep, tidyOpts{worktrees: true, branches: true})
	if el := time.Since(start); el > 1500*time.Millisecond {
		t.Errorf("tidyApply took %s past its 300ms deadline: it waited on the in-flight removal", el)
	}

	var stalledPath string
	for _, r := range rep.Rows {
		if r.Verdict != tidyRemovable {
			continue
		}
		switch {
		case strings.HasPrefix(r.Action, "failed: git worktree: ") && strings.Contains(r.Action, "still running"):
			if stalledPath != "" {
				t.Errorf("two removals started after the first stalled: %+v", rep.Rows)
			}
			stalledPath = r.Path
		case strings.HasPrefix(r.Action, "kept: "):
		default:
			t.Errorf("%s Action=%q, want kept after the stall", r.name(), r.Action)
		}
	}
	if stalledPath != wtA && stalledPath != wtB {
		t.Fatalf("no row reported the in-flight removal: %+v", rep.Rows)
	}
	other := map[string]string{wtA: wtB, wtB: wtA}[stalledPath]

	// The removal goes on and completes: nothing is left half-deleted.
	deadline := time.Now().Add(15 * time.Second)
	for {
		list := tgit(t, f.repo, "worktree", "list", "--porcelain")
		_, statErr := os.Stat(stalledPath)
		if os.IsNotExist(statErr) && !strings.Contains(list, stalledPath) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("in-flight removal of %s never finished (killed?): stat=%v\n%s", stalledPath, statErr, list)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("worktree %s was removed after the stall: %v", other, err)
	}
}

// When removing a worktree whose stale lock tidyApply took off fails, the lock
// is put back; that relock is waited for only until the caller's deadline,
// like every other git in tidyApply, and is never killed, so it still lands.
func TestTidyApplyRelockKeepsTheDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as git")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	f := newTidyFixture(t)
	f.merge(t, "done-a")
	wt := f.worktree(t, "wt-a", "done-a")
	reason := "claude session s1 (pid 999999999 host " + lockHost() + ")"
	tgit(t, f.repo, "worktree", "lock", "--reason", reason, wt)
	rep := scanTidy(t, f.repo, nil, later())
	row := rep.row(t, "worktree", "wt-a")
	if row.Verdict != tidyRemovable || row.staleLock != reason {
		t.Fatalf("fixture worktree not removable with a stale lock: %+v", row)
	}

	// A git whose `worktree remove` fails at once and whose `worktree lock`
	// takes 2s, much longer than the deadline.
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = -C ] && [ \"$3\" = worktree ] && [ \"$4\" = remove ]; then echo 'fatal: busy' >&2; exit 1; fi\n" +
		"if [ \"$1\" = -C ] && [ \"$3\" = worktree ] && [ \"$4\" = lock ]; then sleep 2; fi\n" +
		"exec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- test helper script must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	start := time.Now()
	tidyApply(ctx, f.repo, rep, tidyOpts{worktrees: true, branches: true})
	if el := time.Since(start); el > 1800*time.Millisecond {
		t.Errorf("tidyApply took %s past its 700ms deadline: it waited on the relock", el)
	}
	if !strings.HasPrefix(row.Action, "failed: git worktree: fatal: busy") {
		t.Errorf("Action = %q, want the removal's failure", row.Action)
	}

	// The relock goes on and puts the lock back.
	deadline := time.Now().Add(15 * time.Second)
	for {
		list := tgit(t, f.repo, "worktree", "list", "--porcelain")
		if strings.Contains(list, "locked "+reason) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the lock on %s was never put back (relock killed?):\n%s", wt, list)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Past the deadline tidyApply starts no git command: a row it reaches then is
// kept, not removed and not counted as failed.
func TestTidyApplyStartsNothingPastTheDeadline(t *testing.T) {
	f := newTidyFixture(t)
	f.merge(t, "done-a")
	wt := f.worktree(t, "wt-a", "done-a")
	rep := scanTidy(t, f.repo, nil, later())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tidyApply(ctx, f.repo, rep, tidyOpts{worktrees: true, branches: true})
	for _, r := range rep.Rows {
		if r.Verdict == tidyRemovable && !strings.HasPrefix(r.Action, "kept: ") {
			t.Errorf("%s Action=%q, want kept", r.name(), r.Action)
		}
	}
	if _, err := os.Stat(wt); err != nil {
		t.Errorf("worktree removed past the deadline: %v", err)
	}
	if _, failed, kept := tidyApplyOutcome(rep); failed != 0 || kept == 0 {
		t.Errorf("failed=%d kept=%d, want 0 failed and the rows kept", failed, kept)
	}
}

// With explicit DIRs, a linked worktree inside them must not pull in its
// repository when that repository's main checkout is elsewhere: sweeping it
// would remove worktrees and branches outside the folders given.
func TestTidyAllExplicitDirSkipsRepoOutside(t *testing.T) {
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := newTidyRepoAt(t, filepath.Join(base, "a", "R"), filepath.Join(base, "origins", "R.git"))
	r.merge(t, "merged")
	merged := filepath.Join(base, "a", "wt-merged")
	tgit(t, r.repo, "worktree", "add", "-q", merged, "merged")
	scratch := filepath.Join(base, "b")
	if err := os.MkdirAll(scratch, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(scratch, "link")
	tgit(t, r.repo, "worktree", "add", "-q", "-b", "link", link, "main")

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Chdir(base)

	out := mustTidyWP(t, "tidy", "--all", "--apply", scratch)
	if _, err := os.Stat(merged); err != nil {
		t.Errorf("worktree outside %s was removed: %v\n%s", scratch, err, out)
	}
	if !strings.Contains(out, "skipped "+r.repo) || !strings.Contains(out, "pass "+r.repo+" to sweep it") {
		t.Errorf("no note naming the skipped repository:\n%s", out)
	}

	// Naming the repository's checkout sweeps it.
	mustTidyWP(t, "tidy", "--all", "--apply", filepath.Join(base, "a"))
	if _, err := os.Stat(merged); err == nil {
		t.Errorf("worktree survived a sweep of its own repository's folder")
	}
}

// Removable rows --apply left in place must show in the summary, not vanish
// into "0 removable".
func TestTidyAllApplySummaryCountsKept(t *testing.T) {
	rep := &tidyReport{Counts: map[string]int{tidyRemovable: 3}, Default: "main", Rows: []*tidyRow{
		{Kind: "branch", Branch: "a", Verdict: tidyRemovable, Action: "kept: the branch moved since the scan"},
		{Kind: "branch", Branch: "b", Verdict: tidyRemovable, Action: "kept: context deadline exceeded"},
		{Kind: "branch", Branch: "c", Verdict: tidyRemovable, Action: "deleted"},
	}}
	rr := &tidyAllRepoReport{Root: "/r", Report: rep}
	rr.Removed, rr.Failed, rr.Kept = tidyApplyOutcome(rep)
	if rr.Removed != 1 || rr.Failed != 0 || rr.Kept != 2 {
		t.Fatalf("outcome = %d removed, %d failed, %d kept; want 1, 0, 2", rr.Removed, rr.Failed, rr.Kept)
	}
	res := &tidyAllReport{Applied: true, Repos: []*tidyAllRepoReport{rr}, Totals: tidyAllTotals{Repos: 1, Counts: rep.Counts, Removed: 1, Kept: 2}}
	out := tidyAllText(res, false, "")
	for _, want := range []string{"1 removed, 2 removable left in place (default branch: main)", "Total across 1 repository: 1 removed, 2 removable left in place"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
}

// A sweep whose apply deadline passes while a removal is still running says
// so for that repository and exits 1; the removal goes on and completes.
func TestTidyAllApplyDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as git")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	useLaterTidyClock(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(base, "projects")
	r := newTidyRepoAt(t, filepath.Join(projects, "slow"), filepath.Join(base, "origins", "slow.git"))
	r.merge(t, "done")
	wt := filepath.Join(projects, "slow-wt")
	tgit(t, r.repo, "worktree", "add", "-q", wt, "done")

	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = -C ] && [ \"$3\" = worktree ] && [ \"$4\" = remove ]; then sleep 2; fi\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- test helper script must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Chdir(base)
	old := tidyAllApplyTimeout
	tidyAllApplyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { tidyAllApplyTimeout = old })

	out, errb, code := runTidyWP(t, "tidy", "--all", "--apply", projects)
	if code != 1 {
		t.Errorf("exit %d, want 1\n%s%s", code, out, errb)
	}
	for _, want := range []string{"error: apply timed out", "still running; left to finish on its own", "1 failed", "1 error"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(wt); os.IsNotExist(err) && !strings.Contains(tgit(t, r.repo, "worktree", "list"), wt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the in-flight removal of %s never finished", wt)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
