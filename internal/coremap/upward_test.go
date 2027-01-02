package coremap

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUpwardPairsOnFixture(t *testing.T) {
	a, _ := fixture(t)
	pairs := a.UpwardPairs()
	if keys := sortedKeys(pairs); !slices.Equal(keys, []string{"pr>issues"}) {
		t.Fatalf("pairs %v, want [pr>issues] (references to kernel and within a group never count)", keys)
	}
	if n := len(pairs["pr>issues"]); n != 3 {
		t.Errorf("pr>issues has %d refs, want 3", n)
	}
	if n := a.AllPairs(); n < 2 {
		t.Errorf("AllPairs %d", n)
	}
}

func TestUpwardFileRoundTrip(t *testing.T) {
	a, _ := fixture(t)
	var b strings.Builder
	if err := WriteUpward(&b, a.UpwardPairs()); err != nil {
		t.Fatal(err)
	}
	got, err := ParseUpward(strings.NewReader(b.String()))
	if err != nil || len(got) != 1 || !got["pr>issues"] {
		t.Errorf("round trip: %v %v\n%s", err, got, b.String())
	}
	got, err = ParseUpward(strings.NewReader("# c\n\n b>a  # tail\na>b\n"))
	if err != nil || !got["b>a"] || !got["a>b"] || len(got) != 2 {
		t.Errorf("parse: %v %v", err, got)
	}
	for _, bad := range []string{"ab", ">b", "a>", "a > b", "a>b>c"} {
		if _, err := ParseUpward(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseUpward(%q) succeeded", bad)
		}
	}
}

func TestCheckUpwardOnFixture(t *testing.T) {
	a, _ := fixture(t)
	found := a.UpwardPairs()

	if added, gone := CheckUpward(found, map[string]bool{"pr>issues": true}); added != "" || gone != "" {
		t.Errorf("matching baseline: %q %q", added, gone)
	}

	added, gone := CheckUpward(found, map[string]bool{})
	if gone != "" {
		t.Errorf("gone %q", gone)
	}
	for _, want := range []string{
		"1 new upward group pair(s)", "pr>issues: 3 reference(s)",
		"internal/core/pr_open.go:15 Service.CloseIssue", "internal/core/pr_open.go:16 notify",
		"kernel", "emit an event", "groups.txt",
		`make coremap CORE_ARGS="-edge 'pr>issues'"`,
	} {
		if !strings.Contains(added, want) {
			t.Errorf("added message lacks %q:\n%s", want, added)
		}
	}

	added, gone = CheckUpward(found, map[string]bool{"pr>issues": true, "z>a": true, "y>a": true})
	if added != "" || !strings.Contains(gone, "2 pair(s)") || !strings.Contains(gone, "y>a, z>a") || !strings.Contains(gone, "make coremap-upward") {
		t.Errorf("stale: %q %q", added, gone)
	}
}

func TestCheckUpwardCapsTheList(t *testing.T) {
	var refs []Ref
	for i := 1; i <= 13; i++ {
		refs = append(refs, Ref{File: "a.go", Line: i, Symbol: "S"})
	}
	added, _ := CheckUpward(map[string][]Ref{"a>b": refs}, nil)
	if !strings.Contains(added, "a.go:10 S") || strings.Contains(added, "a.go:11 S") || !strings.Contains(added, "... and 3 more") {
		t.Errorf("cap:\n%s", added)
	}
}

func TestWriteBaseline(t *testing.T) {
	a, _ := fixture(t)
	path := filepath.Join(t.TempDir(), "upward.txt")
	var log strings.Builder
	if err := os.WriteFile(path, []byte("old>gone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeBaseline(path, a, true, false, true, &log); err == nil {
		t.Error("wrote the baseline under another order")
	}
	if err := writeBaseline(path, a, false, true, true, &log); err == nil {
		t.Error("wrote the baseline while fixture has unplaced group extra")
	}
	a.ld.TypeErrors = 1
	if err := writeBaseline(path, a, false, false, true, &log); err == nil {
		t.Error("wrote the baseline from an incomplete map")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "old>gone\n" {
		t.Errorf("a refused write changed the file: %q %v", b, err)
	}
	a.ld.TypeErrors = 0
	if err := writeBaseline(path, a, false, false, false, &log); err == nil {
		t.Error("wrote a new pair without allowNew")
	}
	if err := writeBaseline(path, a, false, false, true, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "added pr>issues, which was not listed") || !strings.Contains(log.String(), "1 upward pairs (3 references) of") {
		t.Errorf("the new pair isn't named:\n%s", log.String())
	}
	log.Reset()
	if err := writeBaseline(path, a, false, false, false, &log); err != nil || strings.Contains(log.String(), "added") {
		t.Errorf("a rewrite with nothing new: %v\n%s", err, log.String())
	}
}

func TestSamePathCanonicalizesSpellings(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "upward.txt")
	if err := os.WriteFile(target, []byte("# test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !samePath(target, filepath.Join(dir, ".", "upward.txt")) {
		t.Error("cleaned path did not match")
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if !samePath(target, link) {
		t.Error("symlink to target did not match")
	}
	// Relative dangling symlink resolves against the symlink's parent directory,
	// even when accessed through a symlinked ancestor directory.
	missingTarget := filepath.Join(dir, "missing.txt")
	relLink := filepath.Join(sub, "rel-link.txt")
	if err := os.Symlink(filepath.Join("..", "missing.txt"), relLink); err != nil {
		t.Fatal(err)
	}
	if !samePath(missingTarget, relLink) {
		t.Errorf("relative dangling symlink %q did not match %q", relLink, missingTarget)
	}
	aliasParent := t.TempDir()
	subAlias := filepath.Join(aliasParent, "sub-alias")
	if err := os.Symlink(sub, subAlias); err != nil {
		t.Fatal(err)
	}
	throughAlias := filepath.Join(subAlias, "rel-link.txt")
	if !samePath(missingTarget, throughAlias) {
		t.Errorf("relative dangling symlink via symlinked parent %q did not match %q", throughAlias, missingTarget)
	}
	// A ".." immediately after a symlink component resolves against the symlink
	// target's parent (POSIX semantics), not lexically against the symlink name.
	sep := string(os.PathSeparator)
	dotDotExisting := subAlias + sep + ".." + sep + "upward.txt"
	if !samePath(target, dotDotExisting) {
		t.Errorf("symlink/.. existing path %q did not match %q", dotDotExisting, target)
	}
	if samePath(filepath.Join(aliasParent, "upward.txt"), dotDotExisting) {
		t.Errorf("symlink/.. %q collapsed lexically against symlink name", dotDotExisting)
	}
	dotDotMissing := subAlias + sep + ".." + sep + "missing.txt"
	if !samePath(missingTarget, dotDotMissing) {
		t.Errorf("symlink/.. missing path %q did not match %q", dotDotMissing, missingTarget)
	}
	// Relative spelling with ".." after a symlink (both from aliasParent and with cwd inside the symlink).
	t.Chdir(aliasParent)
	relDotDot := "sub-alias" + sep + ".." + sep + "upward.txt"
	if !samePath(target, relDotDot) {
		t.Errorf("relative symlink/.. %q did not match %q", relDotDot, target)
	}
	t.Chdir(subAlias)
	if !samePath(target, ".."+sep+"upward.txt") {
		t.Errorf("relative ../upward.txt from symlinked cwd did not match %q", target)
	}
	// Symlink cycles terminate cleanly rather than looping forever.
	loopA := filepath.Join(dir, "loop-a.txt")
	loopB := filepath.Join(dir, "loop-b.txt")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	if samePath(target, loopA) {
		t.Error("symlink cycle falsely matched target")
	}
	if samePath(target, filepath.Join(dir, "other.txt")) {
		t.Error("different files matched")
	}
}

func TestWriteUpwardRecoversFromMergeConflict(t *testing.T) {
	dir := t.TempDir()
	groups := filepath.Join(dir, "groups.txt")
	if err := os.WriteFile(groups, []byte(fixtureGroups), 0o600); err != nil {
		t.Fatal(err)
	}
	up := filepath.Join(dir, "upward.txt")

	// 1. Conflicted baseline that already lists every current pair (pr>issues):
	// plain -write-upward must still refuse on the parse error rather than
	// falling through to lenient parsing and silently overwriting the conflict.
	conflictWithCurrent := "<<<<<<< HEAD\npr>issues\n=======\nagent>code\n>>>>>>> branch\n"
	if err := os.WriteFile(up, []byte(conflictWithCurrent), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-upward", up}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "could not be parsed") {
		t.Fatalf("plain -write-upward on conflicted file containing all current pairs: got %v, want parse-error refusal", err)
	}
	if b, err := os.ReadFile(up); err != nil || string(b) != conflictWithCurrent {
		t.Fatalf("refused recovery modified conflicted file: %v %q", err, b)
	}
	// With -allow-new-upward, recovery warns, regenerates cleanly, and does not
	// claim pr>issues was newly added since it was present in one conflict side.
	var stderr strings.Builder
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-allow-new-upward", "-upward", up}, io.Discard, &stderr); err != nil {
		t.Fatalf("Run -allow-new-upward failed on conflicted upward.txt with current pair: %v", err)
	}
	if b, err := os.ReadFile(up); err != nil || !strings.Contains(string(b), "\npr>issues\n") || strings.Contains(string(b), "<<<<<<<") {
		t.Errorf("conflicted file was not cleanly regenerated: %v\n%s", err, b)
	}
	if !strings.Contains(stderr.String(), "warning") {
		t.Errorf("expected warning on stderr when recovering unparseable upward.txt, got:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "added pr>issues") {
		t.Errorf("stderr falsely reported already-listed pr>issues as newly added:\n%s", stderr.String())
	}

	// 2. Conflicted baseline missing a current pair: -allow-new-upward warns,
	// names pairs absent from both conflict sides, and regenerates upward.txt.
	conflictMissing := "<<<<<<< HEAD\nagent>ci\n=======\nagent>code\n>>>>>>> branch\n"
	if err := os.WriteFile(up, []byte(conflictMissing), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-allow-new-upward", "-upward", up}, io.Discard, &stderr); err != nil {
		t.Fatalf("Run -allow-new-upward failed on conflicted upward.txt: %v", err)
	}
	b, err := os.ReadFile(up)
	if err != nil || !strings.Contains(string(b), "\npr>issues\n") || strings.Contains(string(b), "<<<<<<<") {
		t.Errorf("conflicted file was not cleanly regenerated: %v\n%s", err, b)
	}
	if !strings.Contains(stderr.String(), "warning") {
		t.Errorf("expected warning on stderr when recovering unparseable upward.txt, got:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "added pr>issues") {
		t.Errorf("expected stderr to name newly approved pair pr>issues during conflict recovery, got:\n%s", stderr.String())
	}
}

func TestWriteUpwardRefusesSilentNewPairsByDefault(t *testing.T) {
	dir := t.TempDir()
	groups := filepath.Join(dir, "groups.txt")
	if err := os.WriteFile(groups, []byte(fixtureGroups), 0o600); err != nil {
		t.Fatal(err)
	}
	// Missing baseline with upward pairs: plain -write-upward must refuse rather than silently approving every pair.
	missingUp := filepath.Join(dir, "missing-upward.txt")
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-upward", missingUp}, io.Discard, io.Discard); err == nil {
		t.Fatalf("plain -write-upward silently created missing baseline with unlisted pair pr>issues")
	}
	if _, err := os.Stat(missingUp); err == nil {
		t.Fatalf("refused -write-upward created missing file")
	}
	var stderr strings.Builder
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-allow-new-upward", "-upward", missingUp}, io.Discard, &stderr); err != nil {
		t.Fatalf("-write-upward -allow-new-upward failed on missing baseline: %v", err)
	}
	if !strings.Contains(stderr.String(), "added pr>issues") {
		t.Errorf("creating missing baseline with -allow-new-upward did not log added pair:\n%s", stderr.String())
	}

	up := filepath.Join(dir, "upward.txt")
	// Existing baseline lacks pr>issues: plain -write-upward must refuse rather than silently approving it.
	if err := os.WriteFile(up, []byte("old>gone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-upward", up}, io.Discard, &stderr); err == nil {
		t.Fatalf("plain -write-upward silently added unlisted pair pr>issues")
	}
	if b, err := os.ReadFile(up); err != nil || string(b) != "old>gone\n" {
		t.Errorf("refused -write-upward modified file: %v %q", err, b)
	}
	// With -allow-new-upward, adding unlisted pairs succeeds and names them on stderr.
	stderr.Reset()
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-allow-new-upward", "-upward", up}, io.Discard, &stderr); err != nil {
		t.Fatalf("-write-upward -allow-new-upward failed: %v", err)
	}
	if b, err := os.ReadFile(up); err != nil || !strings.Contains(string(b), "\npr>issues\n") {
		t.Errorf("-allow-new-upward did not write pair: %v\n%s", err, b)
	}
	if !strings.Contains(stderr.String(), "added pr>issues") {
		t.Errorf("-allow-new-upward did not log added pair:\n%s", stderr.String())
	}
	// When only pruning stale pairs (pr>issues already listed), plain -write-upward succeeds.
	if err := os.WriteFile(up, []byte("old>gone\npr>issues\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-upward", up}, io.Discard, &stderr); err != nil {
		t.Fatalf("plain -write-upward failed when only dropping stale pair: %v", err)
	}
	if b, err := os.ReadFile(up); err != nil || strings.Contains(string(b), "old>gone") || !strings.Contains(string(b), "\npr>issues\n") {
		t.Errorf("pruned baseline wrong: %v\n%s", err, b)
	}
}

func TestWriteUpwardProtectsRepoBaselineFromSubdirAndSymlink(t *testing.T) {
	absFixture, err := filepath.Abs(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.test/r\n\ngo 1.22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	coreDir := filepath.Join(repo, "internal", "core")
	coremapDir := filepath.Join(repo, "internal", "coremap")
	nestedMod := filepath.Join(repo, "tools", "nested")
	for _, d := range []string{coreDir, coremapDir, nestedMod} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(nestedMod, "go.mod"), []byte("module example.test/nested\n\ngo 1.22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := "sentinel>pair\n"
	repoUpward := filepath.Join(coremapDir, "upward.txt")
	if err := os.WriteFile(repoUpward, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	groups := filepath.Join(repo, "tmp-groups.txt")
	if err := os.WriteFile(groups, []byte(fixtureGroups), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(repo, "upward-link.txt")
	if err := os.Symlink(repoUpward, link); err != nil {
		t.Fatal(err)
	}

	assertGuardRefuses := func(label string, args ...string) {
		t.Helper()
		// Pass -allow-new-upward so refusal must come from run.go's baseline guard, not writeBaseline's new-pair check.
		err := Run(append([]string{"-write-upward", "-allow-new-upward"}, args...), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "name another -upward") {
			t.Errorf("%s: got %v, want default-baseline guard refusal", label, err)
		}
	}

	// From a subdirectory (internal/coremap), relative "upward.txt" and symlink must both be refused with a foreign -dir.
	t.Chdir(coremapDir)
	for _, target := range []string{"upward.txt", "./upward.txt", repoUpward, link} {
		assertGuardRefuses("subdir foreign -dir "+target, "-dir", absFixture, "-groups", groups, "-upward", target)
		if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
			t.Fatalf("after %q, repo upward.txt was modified: %v %q", target, err, b)
		}
	}
	// Matching -dir (default internal/core) with foreign -groups must also trigger the guard.
	assertGuardRefuses("subdir foreign -groups", "-dir", coreDir, "-groups", groups, "-upward", "upward.txt")

	// From repo root, symlink and relative spellings must also be refused with a foreign -dir or foreign -groups.
	t.Chdir(repo)
	for _, target := range []string{defaultUpward, "./" + defaultUpward, repoUpward, link} {
		assertGuardRefuses("root foreign -dir "+target, "-dir", absFixture, "-groups", groups, "-upward", target)
		if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
			t.Fatalf("after %q, repo upward.txt was modified: %v %q", target, err, b)
		}
	}
	assertGuardRefuses("root foreign -groups", "-dir", defaultDir, "-groups", groups, "-upward", defaultUpward)

	// From a nested go.mod inside the git repo, targeting repoUpward with foreign -dir must still be refused.
	t.Chdir(nestedMod)
	assertGuardRefuses("nested go.mod foreign -dir", "-dir", absFixture, "-groups", groups, "-upward", repoUpward)

	// From outside any git/go.mod tree, targeting repoUpward with foreign -dir must still be refused.
	outside := t.TempDir()
	linkSub := filepath.Join(outside, "sub")
	if err := os.MkdirAll(linkSub, 0o700); err != nil {
		t.Fatal(err)
	}
	internalLink := filepath.Join(linkSub, "link")
	if err := os.Symlink(filepath.Join(repo, "internal"), internalLink); err != nil {
		t.Fatal(err)
	}
	sep := string(os.PathSeparator)
	dotDotUpward := internalLink + sep + ".." + sep + defaultUpward
	relDotDotUpward := "sub" + sep + "link" + sep + ".." + sep + defaultUpward
	t.Chdir(outside)
	assertGuardRefuses("outside-repo foreign -dir", "-dir", absFixture, "-groups", groups, "-upward", repoUpward)
	assertGuardRefuses("outside-repo symlink", "-dir", absFixture, "-groups", groups, "-upward", link)
	assertGuardRefuses("outside-repo symlink/.. abs", "-dir", absFixture, "-groups", groups, "-upward", dotDotUpward)
	assertGuardRefuses("outside-repo symlink/.. rel", "-dir", absFixture, "-groups", groups, "-upward", relDotDotUpward)
	if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
		t.Fatalf("symlink/.. write modified repo upward.txt: %v %q", err, b)
	}

	// A dangling symlink or symlink/.. targeting a not-yet-created repo upward.txt must also be refused with a foreign -dir.
	t.Chdir(repo)
	if err := os.Remove(repoUpward); err != nil {
		t.Fatal(err)
	}
	assertGuardRefuses("dangling symlink", "-dir", absFixture, "-groups", groups, "-upward", link)
	assertGuardRefuses("dangling symlink/..", "-dir", absFixture, "-groups", groups, "-upward", dotDotUpward)
	if _, err := os.Stat(repoUpward); err == nil {
		t.Fatalf("dangling symlink wrote through to repo upward.txt")
	}
}

func TestWriteUpwardThroughRunRefusesUnplacedAndBrokenPackage(t *testing.T) {
	// 1. Default baseline write refuses an unplaced file in internal/core through Run.
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.test/r\n\ngo 1.22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	coreDir := filepath.Join(repo, "internal", "core")
	coremapDir := filepath.Join(repo, "internal", "coremap")
	for _, d := range []string{coreDir, coremapDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(coreDir, "core.go"), []byte("package core\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coreDir, "zebra.go"), []byte("package core\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coremapDir, "groups.txt"), []byte("kernel: core.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := "old>pair\n"
	repoUpward := filepath.Join(coremapDir, "upward.txt")
	if err := os.WriteFile(repoUpward, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	if err := Run([]string{"-write-upward", "-allow-new-upward"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "zebra") {
		t.Errorf("Run -write-upward on unplaced file: got %v, want unplaced refusal", err)
	}
	if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
		t.Errorf("refused unplaced write modified upward.txt: %v %q", err, b)
	}
	// Spelling the committed baseline through symlink/.. must still enforce requirePlaced.
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(repo, "internal"), linkDir); err != nil {
		t.Fatal(err)
	}
	dotDotUpward := linkDir + string(os.PathSeparator) + ".." + string(os.PathSeparator) + defaultUpward
	if err := Run([]string{"-write-upward", "-allow-new-upward", "-upward", dotDotUpward}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "zebra") {
		t.Errorf("Run -write-upward via symlink/.. on unplaced file: got %v, want unplaced refusal", err)
	}
	if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
		t.Errorf("refused symlink/.. unplaced write modified upward.txt: %v %q", err, b)
	}

	// 2. Broken package (compile/type error) fails through Run and leaves upward.txt untouched.
	broken := module(t, map[string]string{
		"a.go":      "package m\nfunc broken() { undefinedSym() }\n",
		"groups.in": "kernel: a.go\n",
	})
	brokenUp := filepath.Join(broken, "upward.txt")
	if err := os.WriteFile(brokenUp, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run([]string{"-dir", broken, "-groups", filepath.Join(broken, "groups.in"), "-write-upward", "-allow-new-upward", "-upward", brokenUp}, io.Discard, io.Discard); err == nil {
		t.Error("Run -write-upward succeeded on broken package")
	}
	if b, err := os.ReadFile(brokenUp); err != nil || string(b) != sentinel {
		t.Errorf("refused broken-package write modified upward.txt: %v %q", err, b)
	}
}

// TestIgnoredNonTestFilesGuard proves through the public coremap API that
// build-tagged non-test .go files skipped by linux/amd64 CGO_ENABLED=0 (such as
// darwin-only or cgo-only files) are surfaced in Loaded.IgnoredNonTestFiles and
// rejected by CheckIgnoredNonTestFiles and committed upward.txt regeneration,
// while build-tagged *_test.go files (such as race_on_test.go) are cleanly
// allowed (WP-1964).
func TestIgnoredNonTestFilesGuard(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.test/r\n\ngo 1.22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	coreDir := filepath.Join(repo, "internal", "core")
	coremapDir := filepath.Join(repo, "internal", "coremap")
	for _, d := range []string{coreDir, coremapDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(coreDir, "core.go"), []byte("package core\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	darwinPath := filepath.Join(coreDir, "platform_darwin.go")
	if err := os.WriteFile(darwinPath, []byte("//go:build darwin\n\npackage core\n\nfunc darwinOnly() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cgoPath := filepath.Join(coreDir, "cgo_helper.go")
	if err := os.WriteFile(cgoPath, []byte("//go:build cgo\n\npackage core\n\nfunc cgoOnly() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raceTestPath := filepath.Join(coreDir, "race_on_test.go")
	if err := os.WriteFile(raceTestPath, []byte("//go:build race\n\npackage core\n\nimport \"testing\"\n\nfunc TestRace(t *testing.T) {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	groupsText := "kernel: core.go platform_darwin.go cgo_helper.go\n"
	if err := os.WriteFile(filepath.Join(coremapDir, "groups.txt"), []byte(groupsText), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := "old>pair\n"
	repoUpward := filepath.Join(coremapDir, "upward.txt")
	if err := os.WriteFile(repoUpward, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}

	g, err := ParseGroups(strings.NewReader(groupsText))
	if err != nil {
		t.Fatal(err)
	}
	ld, err := Load(coreDir, g, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"core.go"}; !slices.Equal(ld.Files, want) {
		t.Errorf("Files = %v, want %v", ld.Files, want)
	}
	if want := []string{"cgo_helper.go", "platform_darwin.go"}; !slices.Equal(ld.IgnoredNonTestFiles, want) {
		t.Fatalf("IgnoredNonTestFiles = %v, want %v", ld.IgnoredNonTestFiles, want)
	}
	err = CheckIgnoredNonTestFiles(ld.IgnoredNonTestFiles)
	if err == nil {
		t.Fatal("CheckIgnoredNonTestFiles returned nil for ignored darwin/cgo non-test files")
	}
	for _, want := range []string{"cgo_helper.go", "platform_darwin.go", "linux/amd64", "CGO_ENABLED=0", "internal/core/<domain>"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("CheckIgnoredNonTestFiles error %q lacks %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "race_on_test.go") {
		t.Errorf("CheckIgnoredNonTestFiles error should not name ignored test file: %q", err.Error())
	}

	// Committed upward.txt regeneration through Run refuses ignored non-test
	// files and leaves upward.txt untouched.
	t.Chdir(repo)
	if err := Run([]string{"-write-upward", "-allow-new-upward"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "platform_darwin.go") {
		t.Errorf("Run -write-upward with ignored non-test files: got %v, want refusal naming platform_darwin.go", err)
	}
	if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
		t.Errorf("refused write modified upward.txt: %v %q", err, b)
	}

	// Removing the non-test build-tagged files while keeping race_on_test.go
	// must pass Load, CheckIgnoredNonTestFiles, and Run -write-upward cleanly.
	for _, p := range []string{darwinPath, cgoPath} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	ld, err = Load(coreDir, g, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(ld.IgnoredNonTestFiles) != 0 {
		t.Errorf("IgnoredNonTestFiles with only race_on_test.go = %v, want empty", ld.IgnoredNonTestFiles)
	}
	if err := CheckIgnoredNonTestFiles(ld.IgnoredNonTestFiles); err != nil {
		t.Errorf("CheckIgnoredNonTestFiles with only race_on_test.go: %v", err)
	}
	if err := Run([]string{"-write-upward", "-allow-new-upward"}, io.Discard, io.Discard); err != nil {
		t.Errorf("Run -write-upward with only race_on_test.go failed: %v", err)
	}
}

// TestNoNewUpwardReferences loads the real internal/core (about as long as
// `make coremap`) and holds its upward group pairs to upward.txt (WP-1925,
// WP-ADR151 section 6): a pair not listed fails with its references; a
// listed pair that is gone is only logged, as is the count of pairs and
// references. It checks pairs, not the count of references on a pair, so an
// existing edge can grow without touching the list. Up is decided by the line
// order of groups.txt; groups in one cycle are not special: whichever of the
// two directions the order makes upward is listed, the other is down.
// References to the kernel group and within a group never count.
//
// Only non-test files are mapped: cross-domain integration *_test.go files
// stay in internal/core until their domain extracts (WP-ADR151 section 5), so
// *_test.go files (including build-tagged test files like race_on_test.go) are
// intentionally excluded from upward.txt. Non-test .go files skipped by the
// linux/amd64 CGO_ENABLED=0 build constraints fail checkComplete so
// build-tagged non-linux/cgo production files cannot hide upward references
// (WP-1964).
func TestNoNewUpwardReferences(t *testing.T) {
	root, ok := repoRootFrom(".")
	if !ok {
		t.Fatal("could not locate repository root")
	}
	gf, err := os.Open(filepath.Join(root, defaultGroups))
	if err != nil {
		t.Fatal(err)
	}
	groups, err := ParseGroups(gf)
	_ = gf.Close()
	if err != nil {
		t.Fatal(err)
	}
	uf, err := os.Open(filepath.Join(root, defaultUpward))
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := ParseUpward(uf)
	_ = uf.Close()
	if err != nil {
		t.Fatalf("upward.txt: %v", err)
	}
	var log strings.Builder
	ld, err := Load(filepath.Join(root, defaultDir), groups, &log)
	if err != nil {
		t.Fatal(err)
	}
	a := Analyze(ld, groups)
	if err := checkComplete(a, true); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	found := a.UpwardPairs()
	added, gone := CheckUpward(found, allowed)
	// Report failures before informational logs so short summaries (wp testsum)
	// keep the offending pairs and references at the top.
	if added != "" {
		t.Error(added)
	}
	t.Log(a.upwardCount(found))
	// A pair that is gone is not a failure: a change that removes the last
	// upward reference of a pair, or lands beside one that does, must not be
	// sent round CI again for it. make coremap-upward prunes the list.
	if gone != "" {
		t.Log(gone)
	}
}
