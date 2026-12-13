package scout

import (
	"context"
	"path/filepath"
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

	// Retention kept only 3 bundles total.
	allList, err := store.List("", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(allList) != 3 {
		t.Fatalf("retention pruning: want 3 bundles, got %d", len(allList))
	}
	if allList[0].ID != lastID {
		t.Errorf("newest bundle = %s, want %s", allList[0].ID, lastID)
	}

	// Filtered by repoSlug returns only org/repoA bundles (2 of the 3 kept).
	filtered, err := store.List("org/repoA", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 2 {
		t.Errorf("filtered repoA list: want 2, got %d", len(filtered))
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
