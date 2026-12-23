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
	target := filepath.Join(dir, "upward.txt")
	if err := os.WriteFile(target, []byte("# test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !samePath(target, filepath.Join(dir, ".", "upward.txt")) {
		t.Error("cleaned path did not match")
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err == nil {
		if !samePath(target, link) {
			t.Error("symlink to target did not match")
		}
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
	conflict := "<<<<<<< HEAD\nagent>ci\n=======\nagent>code\n>>>>>>> branch\n"
	if err := os.WriteFile(up, []byte(conflict), 0o600); err != nil {
		t.Fatal(err)
	}
	// Plain -write-upward refuses an unparseable file so it cannot silently approve new pairs.
	if err := Run([]string{"-dir", fixtureDir, "-groups", groups, "-write-upward", "-upward", up}, io.Discard, io.Discard); err == nil {
		t.Fatalf("plain -write-upward silently overwrote conflicted upward.txt without -allow-new-upward")
	}
	if b, err := os.ReadFile(up); err != nil || string(b) != conflict {
		t.Fatalf("refused recovery modified conflicted file: %v %q", err, b)
	}
	// With -allow-new-upward, recovery warns and cleanly regenerates upward.txt.
	var stderr strings.Builder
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
}

func TestWriteUpwardRefusesSilentNewPairsByDefault(t *testing.T) {
	dir := t.TempDir()
	groups := filepath.Join(dir, "groups.txt")
	if err := os.WriteFile(groups, []byte(fixtureGroups), 0o600); err != nil {
		t.Fatal(err)
	}
	up := filepath.Join(dir, "upward.txt")
	// Existing baseline lacks pr>issues: plain -write-upward must refuse rather than silently approving it.
	if err := os.WriteFile(up, []byte("old>gone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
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
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.test/r\n\ngo 1.22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	coremapDir := filepath.Join(repo, "internal", "coremap")
	if err := os.MkdirAll(coremapDir, 0o700); err != nil {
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

	// From a subdirectory (internal/coremap), relative "upward.txt" and symlink must both be refused with a foreign -dir.
	t.Chdir(coremapDir)
	for _, target := range []string{"upward.txt", "./upward.txt", repoUpward, link} {
		if err := Run([]string{"-dir", absFixture, "-groups", groups, "-write-upward", "-upward", target}, io.Discard, io.Discard); err == nil {
			t.Errorf("from subdir, -write-upward -upward %q with foreign -dir was accepted", target)
		}
		if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
			t.Fatalf("after %q, repo upward.txt was modified: %v %q", target, err, b)
		}
	}

	// From repo root, symlink and relative spellings must also be refused with a foreign -dir.
	t.Chdir(repo)
	for _, target := range []string{defaultUpward, "./" + defaultUpward, repoUpward, link} {
		if err := Run([]string{"-dir", absFixture, "-groups", groups, "-write-upward", "-upward", target}, io.Discard, io.Discard); err == nil {
			t.Errorf("from repo root, -write-upward -upward %q with foreign -dir was accepted", target)
		}
		if b, err := os.ReadFile(repoUpward); err != nil || string(b) != sentinel {
			t.Fatalf("after %q, repo upward.txt was modified: %v %q", target, err, b)
		}
	}

	// A dangling symlink targeting a not-yet-created repo upward.txt must also be refused with a foreign -dir.
	if err := os.Remove(repoUpward); err != nil {
		t.Fatal(err)
	}
	if err := Run([]string{"-dir", absFixture, "-groups", groups, "-write-upward", "-upward", link}, io.Discard, io.Discard); err == nil {
		t.Errorf("dangling symlink %q targeting default upward.txt with foreign -dir was accepted", link)
	}
	if _, err := os.Stat(repoUpward); err == nil {
		t.Fatalf("dangling symlink wrote through to repo upward.txt")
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
func TestNoNewUpwardReferences(t *testing.T) {
	gf, err := os.Open("groups.txt")
	if err != nil {
		t.Fatal(err)
	}
	groups, err := ParseGroups(gf)
	_ = gf.Close()
	if err != nil {
		t.Fatal(err)
	}
	uf, err := os.Open("upward.txt")
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := ParseUpward(uf)
	_ = uf.Close()
	if err != nil {
		t.Fatalf("upward.txt: %v", err)
	}
	var log strings.Builder
	ld, err := Load("../core", groups, &log)
	if err != nil {
		t.Fatal(err)
	}
	a := Analyze(ld, groups)
	if err := checkComplete(a, true); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	found := a.UpwardPairs()
	t.Log(a.upwardCount(found))
	added, gone := CheckUpward(found, allowed)
	if added != "" {
		t.Error(added)
	}
	// A pair that is gone is not a failure: a change that removes the last
	// upward reference of a pair, or lands beside one that does, must not be
	// sent round CI again for it. make coremap-upward prunes the list.
	if gone != "" {
		t.Log(gone)
	}
}
