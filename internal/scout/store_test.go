package scout

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestScoutStoreAtomicIDsAndCollisionFreeSliceNames(t *testing.T) {
	store := NewStore(t.TempDir())
	fixed := time.Date(2026, 12, 13, 20, 30, 0, 0, time.UTC)

	const n = 20
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id, _, err := store.CreateBundleDir(fixed)
			if err != nil {
				t.Errorf("CreateBundleDir[%d]: %v", idx, err)
				return
			}
			ids[idx] = id
		}(i)
	}
	wg.Wait()

	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			t.Fatalf("duplicate or empty bundle id %q in %v", id, ids)
		}
		seen[id] = true
	}

	// Collision-free slice filenames for ambiguous separator pairs.
	f1 := SliceFilename(0, "a__b", "c")
	f2 := SliceFilename(0, "a", "b__c")
	if f1 == f2 {
		t.Errorf("slice filenames collided: %q == %q", f1, f2)
	}
}

func TestScoutStoreSaveLoadListPruneAndStalenessCheck(t *testing.T) {
	storeDir := t.TempDir()
	store := NewStore(storeDir)
	store.MaxBundles = 3

	repoA := initTestGitRepo(t)
	writeTestFile(t, repoA, "target.go", "package p\nfunc CriticalCheck(v int) bool { return v > 100 }\n")

	// Save 5 bundles across two repo slugs to verify retention pruning and repo filtering.
	baseTime := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var lastID string
	for i := 0; i < 5; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		id, dir, err := store.CreateBundleDir(ts)
		if err != nil {
			t.Fatal(err)
		}
		slug := "org/repoA"
		if i == 3 {
			slug = "org/repoB"
		}
		qc := VerifyEvidence(repoA, Evidence{
			Path:      "target.go",
			StartLine: 2,
			EndLine:   2,
			Quote:     "func CriticalCheck(v int) bool { return v > 100 }",
		})
		if qc.Status != QuoteVerified {
			t.Fatalf("setup quote failed: %+v", qc)
		}
		wt := ComputeWorktreeState(context.Background(), repoA, "main")
		b := &Bundle{
			Meta: BundleMeta{
				ID:              id,
				CreatedAt:       ts,
				RepoSlug:        slug,
				RepoRoot:        repoA,
				BaseRef:         "main",
				HeadSHA:         wt.HeadSHA,
				Dirty:           wt.Dirty,
				DirtyHash:       wt.DirtyHash,
				CitedFileHashes: map[string]string{"target.go": qc.FileSHA256},
			},
			Slices: []SliceResult{{
				SliceID:          "s1",
				Model:            "claude/haiku",
				Status:           StatusOK,
				OriginalVerdict:  VerdictClean,
				EffectiveVerdict: VerdictClean,
				CheckedChecks:    []QuoteCheck{qc},
			}},
		}
		if err := store.SaveSlice(dir, 0, b.Slices[0]); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveBundle(dir, b); err != nil {
			t.Fatal(err)
		}
		lastID = id
	}

	// Retention is per-repo: 3 kept for org/repoA + 1 kept for org/repoB = 4 total.
	allList, err := store.List("", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(allList) != 4 {
		t.Fatalf("per-repo retention pruning: want 4 bundles (3 repoA + 1 repoB), got %d", len(allList))
	}
	if allList[0].ID != lastID {
		t.Errorf("newest bundle = %s, want %s", allList[0].ID, lastID)
	}

	// Filtered by repoSlug returns 3 org/repoA bundles and 1 org/repoB bundle.
	filtered, err := store.List("org/repoA", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 3 {
		t.Errorf("filtered repoA list: want 3, got %d", len(filtered))
	}
	filteredB, err := store.List("org/repoB", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(filteredB) != 1 {
		t.Errorf("filtered repoB list: want 1, got %d", len(filteredB))
	}

	// Load bundle + report + CheckBundle when fresh.
	loaded, err := store.LoadBundle(lastID)
	if err != nil {
		t.Fatal(err)
	}
	repText, err := store.LoadReport(lastID)
	if err != nil || repText == "" {
		t.Fatalf("LoadReport failed: %v", err)
	}
	fresh, err := CheckBundle(context.Background(), loaded)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Stale || fresh.ReverifiedQuotes != 1 || len(fresh.BrokenQuotes) != 0 {
		t.Errorf("expected fresh bundle, got %+v", fresh)
	}

	// Mutate cited file -> CheckBundle reports stale with changed file AND broken quote.
	writeTestFile(t, repoA, "target.go", "package p\nfunc RenamedFunction(v int) bool { return v > 200 }\n")
	stale, err := CheckBundle(context.Background(), loaded)
	if err != nil {
		t.Fatal(err)
	}
	if !stale.Stale || len(stale.ChangedFiles) != 1 || len(stale.BrokenQuotes) != 1 {
		t.Errorf("expected stale bundle with 1 changed file and 1 broken quote, got %+v", stale)
	}

	// Path traversal in LoadBundle rejected.
	if _, err := store.LoadBundle("../escape"); err == nil {
		t.Errorf("expected traversal bundle id to be rejected")
	}
	_ = filepath.Join(storeDir, lastID)
}

func TestScoutStorePruneScopedPerRepoAndPreservesNonBundleDirs(t *testing.T) {
	storeDir := t.TempDir()
	store := NewStore(storeDir)
	store.MaxBundles = 2

	// Create a non-bundle user directory inside WP_SCOUT_DIR (must NEVER be deleted).
	nonBundleDir := filepath.Join(storeDir, "00000000-user-notes")
	if err := os.MkdirAll(nonBundleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(nonBundleDir, "important.txt")
	if err := os.WriteFile(userFile, []byte("do not delete"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseTime := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	// Save 2 older bundles in org/repoB.
	var repoBIDs []string
	for i := 0; i < 2; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		id, dir, err := store.CreateBundleDir(ts)
		if err != nil {
			t.Fatal(err)
		}
		b := &Bundle{Meta: BundleMeta{ID: id, CreatedAt: ts, RepoSlug: "org/repoB"}}
		if err := store.SaveBundle(dir, b); err != nil {
			t.Fatal(err)
		}
		repoBIDs = append(repoBIDs, id)
	}

	// Save 5 newer bundles in org/repoA -> should prune ONLY repoA down to 2, never repoB or nonBundleDir.
	for i := 0; i < 5; i++ {
		ts := baseTime.Add(time.Duration(10+i) * time.Minute)
		id, dir, err := store.CreateBundleDir(ts)
		if err != nil {
			t.Fatal(err)
		}
		b := &Bundle{Meta: BundleMeta{ID: id, CreatedAt: ts, RepoSlug: "org/repoA"}}
		if err := store.SaveBundle(dir, b); err != nil {
			t.Fatal(err)
		}
	}

	// Repo B's 2 bundles MUST still exist.
	listB, err := store.List("org/repoB", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(listB) != 2 {
		t.Fatalf("saving >MaxBundles in repoA deleted repoB bundles: got %d, want 2 (orig=%v)", len(listB), repoBIDs)
	}

	// Repo A pruned to 2.
	listA, err := store.List("org/repoA", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(listA) != 2 {
		t.Fatalf("repoA should be pruned to 2, got %d", len(listA))
	}

	// Non-bundle directory and its file MUST still exist untouched.
	if data, err := os.ReadFile(userFile); err != nil || string(data) != "do not delete" {
		t.Fatalf("non-bundle directory was deleted or modified by Prune: err=%v data=%q", err, string(data))
	}
}

func TestScoutStoreHardKillRecovery(t *testing.T) {
	store := NewStore(t.TempDir())
	ts := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	id, dir, err := store.CreateBundleDir(ts)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate runner writing initial partial bundle.json before Stage 1, saving 2 slices, then receiving SIGKILL.
	initBundle := &Bundle{
		Meta: BundleMeta{
			ID:        id,
			CreatedAt: ts,
			RepoSlug:  "org/repo",
			RepoRoot:  "/tmp/repo",
			Models:    []string{"claude/haiku"},
			Partial:   true,
		},
		Manifest: Manifest{
			Goal:   "hard kill recovery",
			Slices: []Slice{{ID: "s1", Question: "q1"}, {ID: "s2", Question: "q2"}},
		},
	}
	if err := store.SaveInitialBundle(dir, initBundle); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSlice(dir, 0, SliceResult{
		SliceID:          "s1",
		Model:            "claude/haiku",
		Status:           StatusOK,
		OriginalVerdict:  VerdictClean,
		EffectiveVerdict: VerdictClean,
		Output:           &LeafOutput{Verdict: VerdictClean, Summary: "slice 1 done"},
		Usage:            TokenUsage{Input: 500, Output: 100, CostUSD: 0.01},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSlice(dir, 1, SliceResult{
		SliceID: "s2",
		Model:   "claude/haiku",
		Status:  StatusError,
		Error:   "boom",
		Usage:   TokenUsage{Input: 200, Output: 50, CostUSD: 0.005},
	}); err != nil {
		t.Fatal(err)
	}

	// List discovers the partial bundle.
	metas, err := store.List("org/repo", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) != 1 || metas[0].ID != id || !metas[0].Partial {
		t.Fatalf("List did not discover hard-killed partial bundle: %+v", metas)
	}

	// LoadBundle hydrates slices/*.json in order and sums usage.
	loaded, err := store.LoadBundle(id)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Meta.Partial || len(loaded.Slices) != 2 {
		t.Fatalf("LoadBundle did not recover slices: partial=%v slices=%d", loaded.Meta.Partial, len(loaded.Slices))
	}
	if loaded.Slices[0].SliceID != "s1" || loaded.Slices[1].SliceID != "s2" {
		t.Errorf("hydrated slice order wrong: %q, %q", loaded.Slices[0].SliceID, loaded.Slices[1].SliceID)
	}
	if loaded.Meta.TotalUsage.Input != 700 || loaded.Meta.TotalUsage.CostUSD < 0.014 {
		t.Errorf("hydrated TotalUsage wrong: %+v", loaded.Meta.TotalUsage)
	}

	// LoadReport renders from hydrated bundle when report.md does not exist.
	rep, err := store.LoadReport(id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rep, "(PARTIAL)") || !strings.Contains(rep, "RAN: 2") {
		t.Errorf("recovered report missing partial/ran info:\n%s", rep)
	}
}

func TestScoutCheckBundleHeadDirtyAndDeletedFile(t *testing.T) {
	repo := initTestGitRepo(t)
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	writeTestFile(t, repo, "cited.go", "package p\nfunc CitedStableFunc(x int) int { return x + 1 }\n")
	runGit("add", "cited.go")
	runGit("commit", "-q", "-m", "add cited")

	qc := VerifyEvidence(repo, Evidence{
		Path:      "cited.go",
		StartLine: 2,
		EndLine:   2,
		Quote:     "func CitedStableFunc(x int) int { return x + 1 }",
	})
	if qc.Status != QuoteVerified {
		t.Fatalf("setup quote failed: %+v", qc)
	}
	ctx := context.Background()
	wt := ComputeWorktreeState(ctx, repo, "main")
	b := &Bundle{
		Meta: BundleMeta{
			ID:              "b1",
			RepoRoot:        repo,
			BaseRef:         "main",
			HeadSHA:         wt.HeadSHA,
			Dirty:           wt.Dirty,
			DirtyHash:       wt.DirtyHash,
			CitedFileHashes: map[string]string{"cited.go": qc.FileSHA256},
		},
		Slices: []SliceResult{{
			SliceID:       "s1",
			Model:         "claude/haiku",
			Status:        StatusOK,
			CheckedChecks: []QuoteCheck{qc},
		}},
	}

	// 0. A bundle whose worktree hash could not be computed is never fresh.
	unknown := *b
	unknown.Meta.DirtyHash = ""
	repUnknown, err := CheckBundle(ctx, &unknown)
	if err != nil {
		t.Fatal(err)
	}
	if !repUnknown.Stale || !repUnknown.WorktreeUnknown {
		t.Errorf("bundle without a worktree hash should be stale (worktree unknown), got %+v", repUnknown)
	}
	repFresh, err := CheckBundle(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if repFresh.Stale || repFresh.WorktreeUnknown {
		t.Errorf("unchanged checkout should be fresh, got %+v", repFresh)
	}

	// 1. DirtyChanged-only (untracked unrelated file).
	writeTestFile(t, repo, "unrelated_untracked.txt", "scratch\n")
	repDirty, err := CheckBundle(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if !repDirty.Stale || repDirty.HeadChanged || !repDirty.DirtyChanged || len(repDirty.ChangedFiles) != 0 || len(repDirty.BrokenQuotes) != 0 {
		t.Errorf("expected DirtyChanged-only stale report, got %+v", repDirty)
	}

	// 2. HeadChanged-only (commit the unrelated file so worktree is clean again, matching DirtyHash of clean state).
	runGit("add", "unrelated_untracked.txt")
	runGit("commit", "-q", "-m", "unrelated commit")
	repHead, err := CheckBundle(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if !repHead.Stale || !repHead.HeadChanged || repHead.DirtyChanged || len(repHead.ChangedFiles) != 0 || len(repHead.BrokenQuotes) != 0 {
		t.Errorf("expected HeadChanged-only stale report, got %+v", repHead)
	}

	// 3. Deleted cited file -> ChangedFiles missing + BrokenQuotes missing_file.
	if err := os.Remove(filepath.Join(repo, "cited.go")); err != nil {
		t.Fatal(err)
	}
	repDel, err := CheckBundle(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if !repDel.Stale || len(repDel.ChangedFiles) != 1 || repDel.ChangedFiles[0].Status != "missing" {
		t.Errorf("expected deleted cited file to report status=missing, got %+v", repDel.ChangedFiles)
	}
	if len(repDel.BrokenQuotes) != 1 || repDel.BrokenQuotes[0].Check.Status != QuoteMissingFile {
		t.Errorf("expected broken quote with missing_file, got %+v", repDel.BrokenQuotes)
	}
}

func TestScoutStorePruneKeepsRecentPartialBundles(t *testing.T) {
	store := NewStore(t.TempDir())
	store.MaxBundles = 1
	now := time.Now().UTC()
	var ids []string
	for i, partial := range []bool{true, false} {
		ts := now.Add(time.Duration(i-2) * time.Minute)
		id, dir, err := store.CreateBundleDir(ts)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		b := &Bundle{Meta: BundleMeta{ID: id, CreatedAt: ts, RepoSlug: "org/r", Partial: partial}}
		if err := store.SaveBundle(dir, b); err != nil {
			t.Fatal(err)
		}
	}
	store.Prune(ids[1], "org/r")
	if _, err := os.Stat(filepath.Join(store.Root, ids[0])); err != nil {
		t.Errorf("in-flight partial bundle was pruned: %v", err)
	}
}
