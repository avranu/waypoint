package scout

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScoutVerifyEvidenceQuotesAndEdgeCases(t *testing.T) {
	root := t.TempDir()
	sample := strings.Join([]string{
		"package demo",
		"",
		"// ValidateToken verifies the signature and expiry.",
		"func ValidateToken(tok string) error {",
		"    if tok == \"\" {",
		"        return nil",
		"    }",
		"    if err := checkSignature(tok, defaultKey); err != nil {",
		"        return err",
		"    }",
		"    /* check expiry",
		"     * against server clock */",
		"    return checkExpiry(tok, nowUTC())",
		"}",
	}, "\n") + "\n"
	writeTestFile(t, root, "pkg/auth.go", sample)

	// 1. Exact quote match.
	qc := VerifyEvidence(root, Evidence{
		Path:      "pkg/auth.go",
		StartLine: 8,
		EndLine:   8,
		Quote:     `if err := checkSignature(tok, defaultKey); err != nil {`,
	})
	if qc.Status != QuoteVerified || qc.MatchedStart != 8 || qc.FileSHA256 == "" {
		t.Fatalf("exact match failed: %+v", qc)
	}

	// 2. ±2 line tolerance passes (+2 and -2), ±3 fails.
	for _, line := range []int{6, 10} {
		qc := VerifyEvidence(root, Evidence{
			Path:      "pkg/auth.go",
			StartLine: line,
			EndLine:   line,
			Quote:     `checkSignature(tok, defaultKey)`,
		})
		if qc.Status != QuoteVerified {
			t.Errorf("line %d (±2 tolerance) want verified, got %+v", line, qc)
		}
	}
	if qc := VerifyEvidence(root, Evidence{
		Path:      "pkg/auth.go",
		StartLine: 5,
		EndLine:   5,
		Quote:     `checkSignature(tok, defaultKey)`,
	}); qc.Status != QuoteMismatch {
		t.Errorf("±3 lines should fail with quote_mismatch, got %+v", qc)
	}

	// 3. Whitespace normalization, comment stripping, and "..." / "…" elisions.
	qc = VerifyEvidence(root, Evidence{
		Path:      "pkg/auth.go",
		StartLine: 3,
		EndLine:   4,
		Quote:     "ValidateToken   verifies ... func ValidateToken(tok string)",
	})
	if qc.Status != QuoteVerified {
		t.Errorf("comment+whitespace+elision quote failed: %+v", qc)
	}
	qc = VerifyEvidence(root, Evidence{
		Path:      "pkg/auth.go",
		StartLine: 11,
		EndLine:   13,
		Quote:     "check expiry … return checkExpiry(tok, nowUTC())",
	})
	if qc.Status != QuoteVerified {
		t.Errorf("block-comment + unicode ellipsis quote failed: %+v", qc)
	}

	// 4. Generic / boilerplate quotes rejected.
	for _, generic := range []string{"}", "{", "return nil", "return err", "if err != nil {", "else {", "tok == \"\""} {
		qc := VerifyEvidence(root, Evidence{
			Path:      "pkg/auth.go",
			StartLine: 4,
			EndLine:   14,
			Quote:     generic,
		})
		if qc.Status != QuoteGeneric {
			t.Errorf("generic quote %q got %s, want %s", generic, qc.Status, QuoteGeneric)
		}
	}

	// 5. Empty quote.
	if qc := VerifyEvidence(root, Evidence{Path: "pkg/auth.go", StartLine: 1, EndLine: 2, Quote: "   \t\n"}); qc.Status != QuoteEmpty {
		t.Errorf("empty quote got %s, want %s", qc.Status, QuoteEmpty)
	}

	// 6. Invalid line ranges.
	for _, tc := range []struct{ s, e int }{{0, 1}, {5, 4}, {1, 99}} {
		qc := VerifyEvidence(root, Evidence{Path: "pkg/auth.go", StartLine: tc.s, EndLine: tc.e, Quote: "func ValidateToken(tok string)"})
		if qc.Status != QuoteLineOutOfRange {
			t.Errorf("range %d-%d got %s, want %s", tc.s, tc.e, qc.Status, QuoteLineOutOfRange)
		}
	}

	// 7. >64KB single line file verifies (no bufio.Scanner token limit).
	longLine := "var hugePayload = \"" + strings.Repeat("a", 120*1024) + "\" // sentinel_marker_end"
	writeTestFile(t, root, "pkg/huge.go", "package demo\n"+longLine+"\n")
	qc = VerifyEvidence(root, Evidence{
		Path:      "pkg/huge.go",
		StartLine: 2,
		EndLine:   2,
		Quote:     "sentinel_marker_end",
	})
	if qc.Status != QuoteVerified {
		t.Errorf(">64KB line verification failed: %+v", qc)
	}

	// 8. Missing file.
	if qc := VerifyEvidence(root, Evidence{Path: "pkg/missing.go", StartLine: 1, EndLine: 1, Quote: "func MissingThingHere()"}); qc.Status != QuoteMissingFile {
		t.Errorf("missing file got %s, want %s", qc.Status, QuoteMissingFile)
	}

	// 9. Elided boilerplate ("if ... err ... nil ... return") rejected as quote_generic.
	if qc := VerifyEvidence(root, Evidence{
		Path:      "pkg/auth.go",
		StartLine: 8,
		EndLine:   9,
		Quote:     "if ... err ... nil ... return",
	}); qc.Status != QuoteGeneric {
		t.Errorf("elided boilerplate quote got %s, want %s", qc.Status, QuoteGeneric)
	}

	// 10. 11 vs 12 significant rune boundary.
	writeTestFile(t, root, "pkg/bound.go", "package demo\nvar twelveRunesX = 1\n")
	// "twelveRune" = 10, "twelveRunes" = 11 -> quote_generic
	if qc := VerifyEvidence(root, Evidence{
		Path:      "pkg/bound.go",
		StartLine: 2,
		EndLine:   2,
		Quote:     "twelveRunes",
	}); qc.Status != QuoteGeneric {
		t.Errorf("11 significant runes got %s, want %s", qc.Status, QuoteGeneric)
	}
	// "twelveRunesX" = 12 -> verified
	if qc := VerifyEvidence(root, Evidence{
		Path:      "pkg/bound.go",
		StartLine: 2,
		EndLine:   2,
		Quote:     "twelveRunesX",
	}); qc.Status != QuoteVerified {
		t.Errorf("12 significant runes got %s, want %s", qc.Status, QuoteVerified)
	}
}

func TestScoutPathConfinementAndSymlinkEscape(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "repo")
	outside := filepath.Join(parent, "secret.txt")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("super_secret_token_value = 123456\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "inside.go", "const safeInsideValue = \"ok_inside_repo\"\n")

	// Traversal & absolute path rejected.
	for _, p := range []string{"../secret.txt", outside, "/etc/passwd"} {
		qc := VerifyEvidence(root, Evidence{Path: p, StartLine: 1, EndLine: 1, Quote: "super_secret_token_value"})
		if qc.Status != QuotePathEscape {
			t.Errorf("path %q got %s, want %s", p, qc.Status, QuotePathEscape)
		}
	}

	if runtime.GOOS != "windows" {
		// Symlink escaping checkout rejected.
		if err := os.Symlink(outside, filepath.Join(root, "escape.txt")); err != nil {
			t.Fatal(err)
		}
		if qc := VerifyEvidence(root, Evidence{Path: "escape.txt", StartLine: 1, EndLine: 1, Quote: "super_secret_token_value"}); qc.Status != QuotePathEscape {
			t.Errorf("escaping symlink got %s, want %s", qc.Status, QuotePathEscape)
		}
		// Dangling symlink pointing outside rejected as path_escape.
		if err := os.Symlink(filepath.Join(parent, "nonexistent.txt"), filepath.Join(root, "dangling.txt")); err != nil {
			t.Fatal(err)
		}
		if qc := VerifyEvidence(root, Evidence{Path: "dangling.txt", StartLine: 1, EndLine: 1, Quote: "super_secret_token_value"}); qc.Status != QuotePathEscape {
			t.Errorf("dangling outside symlink got %s, want %s", qc.Status, QuotePathEscape)
		}
		// Internal symlink staying inside root is allowed.
		if err := os.Symlink(filepath.Join(root, "inside.go"), filepath.Join(root, "alias.go")); err != nil {
			t.Fatal(err)
		}
		if qc := VerifyEvidence(root, Evidence{Path: "alias.go", StartLine: 1, EndLine: 1, Quote: `safeInsideValue = "ok_inside_repo"`}); qc.Status != QuoteVerified {
			t.Errorf("in-repo symlink should verify, got %+v", qc)
		}
		// Escaping directory symlink (linkdir/secret.txt) rejected as path_escape.
		outsideDir := filepath.Join(parent, "extdir")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("super_secret_token_value = 999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(root, "linkdir")); err != nil {
			t.Fatal(err)
		}
		if qc := VerifyEvidence(root, Evidence{Path: "linkdir/secret.txt", StartLine: 1, EndLine: 1, Quote: "super_secret_token_value"}); qc.Status != QuotePathEscape {
			t.Errorf("escaping directory symlink got %s, want %s", qc.Status, QuotePathEscape)
		}
	}
}

func TestScoutLazyCleanDetector(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package a\nfunc HandleAuthCheck(user string) bool { return user != \"\" }\n")

	// Lazy CLEAN with empty checked[] -> downgraded to UNVERIFIED, OriginalVerdict preserved.
	lazy := SliceResult{
		SliceID: "s1",
		Status:  StatusOK,
		Output: &LeafOutput{
			Verdict: VerdictClean,
			Summary: "looks fine",
			Checked: []Evidence{},
		},
	}
	ApplyLazyCleanCheck(&lazy, root, nil)
	if lazy.OriginalVerdict != VerdictClean || lazy.EffectiveVerdict != VerdictUnverified {
		t.Fatalf("lazy clean verdicts: orig=%s eff=%s", lazy.OriginalVerdict, lazy.EffectiveVerdict)
	}
	if len(lazy.Flags) == 0 || lazy.Flags[0] != "lazy_clean_no_verified_inspection" {
		t.Errorf("lazy clean flags = %v", lazy.Flags)
	}

	// CLEAN with only generic/mismatched checked[] -> still downgraded.
	genericClean := SliceResult{
		SliceID: "s2",
		Status:  StatusOK,
		Output: &LeafOutput{
			Verdict: VerdictClean,
			Summary: "checked",
			Checked: []Evidence{{Path: "a.go", StartLine: 2, EndLine: 2, Quote: "return"}},
		},
	}
	ApplyLazyCleanCheck(&genericClean, root, nil)
	if genericClean.EffectiveVerdict != VerdictUnverified {
		t.Errorf("generic checked[] should downgrade CLEAN, got %s", genericClean.EffectiveVerdict)
	}

	// CLEAN with verified non-generic checked[] -> stays CLEAN.
	goodClean := SliceResult{
		SliceID: "s3",
		Status:  StatusOK,
		Output: &LeafOutput{
			Verdict: VerdictClean,
			Summary: "verified auth check",
			Checked: []Evidence{{Path: "a.go", StartLine: 2, EndLine: 2, Quote: `func HandleAuthCheck(user string) bool`}},
		},
	}
	ApplyLazyCleanCheck(&goodClean, root, nil)
	if goodClean.EffectiveVerdict != VerdictClean || len(goodClean.Flags) != 0 {
		t.Errorf("valid CLEAN should stay CLEAN: eff=%s flags=%v", goodClean.EffectiveVerdict, goodClean.Flags)
	}
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	writeTestFile(t, dir, "touched.go", "package p\n\nfunc line3() {}\nfunc line4() {}\nfunc line5() {}\nfunc line6() {}\nfunc line7() {}\nfunc line8() {}\n")
	writeTestFile(t, dir, "old.go", "package p\nfunc preExistingFunction() int { return 42 }\n")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "initial")
	return dir
}

func TestScoutDiffScopeAndDirtyHash(t *testing.T) {
	dir := initTestGitRepo(t)
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// Branch off main, commit a change on line 6 of touched.go, plus add an untracked file.
	runGit("checkout", "-q", "-b", "feat")
	writeTestFile(t, dir, "touched.go", "package p\n\nfunc line3() {}\nfunc line4() {}\nfunc line5() {}\nfunc line6Changed() { println(\"changed\") }\nfunc line7() {}\nfunc line8() {}\n")
	runGit("add", "touched.go")
	runGit("commit", "-q", "-m", "feat change")

	// Also make an unstaged tracked edit on line 8 and add an untracked file.
	writeTestFile(t, dir, "touched.go", "package p\n\nfunc line3() {}\nfunc line4() {}\nfunc line5() {}\nfunc line6Changed() { println(\"changed\") }\nfunc line7() {}\nfunc line8Unstaged() {}\n")
	writeTestFile(t, dir, "brand_new.go", "package p\nfunc brandNewUntrackedFunction() {}\n")

	ctx := context.Background()
	ds, err := LoadDiffScope(ctx, dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !ds.ScopeKnown {
		t.Fatalf("expected ScopeKnown=true for valid base main")
	}
	if got := ds.Tag("touched.go", 6, 6); got != DiffInHunk {
		t.Errorf("committed changed line 6 = %s, want %s", got, DiffInHunk)
	}
	if got := ds.Tag("touched.go", 8, 8); got != DiffInHunk {
		t.Errorf("unstaged changed line 8 = %s, want %s", got, DiffInHunk)
	}
	if got := ds.Tag("touched.go", 3, 3); got != DiffInTouchedFile {
		t.Errorf("unchanged line 3 in touched.go = %s, want %s", got, DiffInTouchedFile)
	}
	if got := ds.Tag("old.go", 2, 2); got != DiffPreExisting {
		t.Errorf("untouched old.go = %s, want %s", got, DiffPreExisting)
	}
	if got := ds.Tag("brand_new.go", 2, 2); got != DiffInHunk {
		t.Errorf("untracked brand_new.go = %s, want %s", got, DiffInHunk)
	}

	// Invalid base MUST fail closed to unknown (never falsely pre_existing).
	badDS, err := LoadDiffScope(ctx, dir, "nonexistent-ref-xyz")
	if err != nil {
		t.Fatal(err)
	}
	if badDS.ScopeKnown {
		t.Errorf("invalid base should have ScopeKnown=false")
	}
	if got := badDS.Tag("old.go", 2, 2); got != DiffUnknown {
		t.Errorf("invalid base tag = %s, want %s", got, DiffUnknown)
	}

	// Dirty hash changes when untracked file changes.
	st1 := ComputeWorktreeState(ctx, dir, "main")
	if !st1.Dirty || st1.DirtyHash == "" || st1.HeadSHA == "" {
		t.Fatalf("unexpected worktree state: %+v", st1)
	}
	writeTestFile(t, dir, "brand_new.go", "package p\nfunc brandNewUntrackedFunctionV2() {}\n")
	st2 := ComputeWorktreeState(ctx, dir, "main")
	if st1.DirtyHash == st2.DirtyHash {
		t.Errorf("dirty hash did not change when untracked file content changed")
	}
}

func TestScoutDetectConflictsNonChainingAndCrossModel(t *testing.T) {
	// 1. Same-slice cross-model disagreement (even when lazy-CLEAN downgraded to UNVERIFIED).
	slices := []SliceResult{
		{
			SliceID:          "auth",
			Model:            "claude/haiku",
			Status:           StatusOK,
			OriginalVerdict:  VerdictFinding,
			EffectiveVerdict: VerdictFinding,
		},
		{
			SliceID:          "auth",
			Model:            "opencode/deepseek-v4.1-flash-free",
			Status:           StatusOK,
			OriginalVerdict:  VerdictClean,
			EffectiveVerdict: VerdictUnverified, // lazy-CLEAN downgraded
		},
		// Cross-slice CLEAN at lines 10-12 (overlaps finding at 14-16 within ±5)
		{
			SliceID:          "clean-near",
			Model:            "claude/haiku",
			Status:           StatusOK,
			OriginalVerdict:  VerdictClean,
			EffectiveVerdict: VerdictClean,
			CheckedChecks: []QuoteCheck{
				{Evidence: Evidence{Path: "srv.go"}, Status: QuoteVerified, MatchedStart: 10, MatchedEnd: 12},
			},
		},
		// Cross-slice CLEAN at lines 24-26 (does NOT overlap finding at 14-16 even if an intermediate citation existed at 19-20)
		{
			SliceID:          "clean-far",
			Model:            "claude/haiku",
			Status:           StatusOK,
			OriginalVerdict:  VerdictClean,
			EffectiveVerdict: VerdictClean,
			CheckedChecks: []QuoteCheck{
				{Evidence: Evidence{Path: "srv.go"}, Status: QuoteVerified, MatchedStart: 24, MatchedEnd: 26},
			},
		},
		// Intermediate CLEAN at 18-19 that touches both 14-16 and 24-26 individually, proving no transitive chaining to clean-far.
		{
			SliceID:          "finding-slice",
			Model:            "claude/haiku",
			Status:           StatusOK,
			OriginalVerdict:  VerdictFinding,
			EffectiveVerdict: VerdictFinding,
		},
	}
	claims := []ClaimRecord{
		{
			ID:               "C1",
			SliceID:          "finding-slice",
			Model:            "claude/haiku",
			Statement:        "missing guard",
			EvidenceVerified: true,
			Checks: []QuoteCheck{
				{Evidence: Evidence{Path: "srv.go"}, Status: QuoteVerified, MatchedStart: 14, MatchedEnd: 16},
			},
		},
	}

	conflicts := DetectConflicts(slices, claims)
	if len(conflicts) != 2 {
		t.Fatalf("want 2 conflicts (1 same-slice + 1 near overlap, no far chaining), got %d: %+v", len(conflicts), conflicts)
	}
	if conflicts[0].Kind != "same_slice_disagreement" || conflicts[0].SliceIDs[0] != "auth" {
		t.Errorf("conflict[0] = %+v", conflicts[0])
	}
	if conflicts[1].Kind != "overlapping_lines_disagreement" || conflicts[1].SliceIDs[1] != "clean-near" {
		t.Errorf("conflict[1] = %+v", conflicts[1])
	}
}

func TestScoutDiffScopeGitConfigsAndPlusPlusContent(t *testing.T) {
	dir := initTestGitRepo(t)
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// Enable diff.mnemonicPrefix alone first (testing w/i/c prefixes without noprefix).
	runGit("config", "diff.mnemonicPrefix", "true")

	runGit("checkout", "-q", "-b", "feat-cfg")
	// Add a line starting with "++ " in hunk 1 and also edit hunk 2 in the same file, plus delete a line in old.go.
	writeTestFile(t, dir, "touched.go", strings.Join([]string{
		"package p",
		"",
		"++ foo",
		"func line3() {}",
		"func line4() {}",
		"func line5() {}",
		"func line6() {}",
		"func line7() {}",
		"func line8Changed() {}",
	}, "\n")+"\n")
	// Deletion-only hunk (+1,0) in old.go.
	writeTestFile(t, dir, "old.go", "package p\n")

	ctx := context.Background()
	dsMnemonic, err := LoadDiffScope(ctx, dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !dsMnemonic.ScopeKnown || dsMnemonic.Tag("touched.go", 3, 3) != DiffInHunk || dsMnemonic.Tag("touched.go", 9, 9) != DiffInHunk {
		t.Fatalf("mnemonicPrefix=true alone failed: %+v", dsMnemonic)
	}

	// Now also enable diff.noprefix=true.
	runGit("config", "diff.noprefix", "true")

	ds, err := LoadDiffScope(ctx, dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !ds.ScopeKnown {
		t.Fatalf("expected ScopeKnown=true")
	}
	if got := ds.Tag("touched.go", 3, 3); got != DiffInHunk {
		t.Errorf("hunk 1 (added ++ foo) = %s, want %s (hunks=%v)", got, DiffInHunk, ds.Hunks)
	}
	if got := ds.Tag("touched.go", 9, 9); got != DiffInHunk {
		t.Errorf("hunk 2 after added ++ foo = %s, want %s (hunks=%v)", got, DiffInHunk, ds.Hunks)
	}
	if ds.TouchedFiles["foo"] {
		t.Errorf("added line '++ foo' was misparsed as file header 'foo' in TouchedFiles")
	}
	// Deletion-only hunk (+1,0) tags line 1 in old.go as in_diff_hunk.
	if got := ds.Tag("old.go", 1, 1); got != DiffInHunk {
		t.Errorf("deletion-only hunk in old.go line 1 = %s, want %s (hunks=%v)", got, DiffInHunk, ds.Hunks)
	}

	// Empty base auto-detects "main".
	dsAuto, err := LoadDiffScope(ctx, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if !dsAuto.ScopeKnown || dsAuto.BaseRef != "main" {
		t.Errorf("empty base should auto-detect main, got ScopeKnown=%v BaseRef=%q", dsAuto.ScopeKnown, dsAuto.BaseRef)
	}

	// Non-repo root fails closed to ScopeKnown=false and DiffUnknown.
	nonRepo := t.TempDir()
	dsNonRepo, err := LoadDiffScope(ctx, nonRepo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if dsNonRepo.ScopeKnown {
		t.Errorf("non-repo root should have ScopeKnown=false")
	}
	if got := dsNonRepo.Tag("anything.go", 1, 1); got != DiffUnknown {
		t.Errorf("non-repo tag = %s, want %s", got, DiffUnknown)
	}
}

func TestScoutOverlapProximityBoundariesAndDifferentFile(t *testing.T) {
	// Finding at lines 20-20 in a.go:
	// - CLEAN at 25-25 in a.go (distance 5) -> MUST overlap
	// - CLEAN at 26-26 in a.go (distance 6) -> MUST NOT overlap
	// - CLEAN at 20-20 in b.go (different file) -> MUST NOT overlap
	slices := []SliceResult{
		{SliceID: "find", Model: "claude/haiku", Status: StatusOK, OriginalVerdict: VerdictFinding, EffectiveVerdict: VerdictFinding},
		{
			SliceID: "clean-5", Model: "claude/haiku", Status: StatusOK, OriginalVerdict: VerdictClean, EffectiveVerdict: VerdictClean,
			CheckedChecks: []QuoteCheck{{Evidence: Evidence{Path: "a.go"}, Status: QuoteVerified, MatchedStart: 25, MatchedEnd: 25}},
		},
		{
			SliceID: "clean-6", Model: "claude/haiku", Status: StatusOK, OriginalVerdict: VerdictClean, EffectiveVerdict: VerdictClean,
			CheckedChecks: []QuoteCheck{{Evidence: Evidence{Path: "a.go"}, Status: QuoteVerified, MatchedStart: 26, MatchedEnd: 26}},
		},
		{
			SliceID: "clean-other-file", Model: "claude/haiku", Status: StatusOK, OriginalVerdict: VerdictClean, EffectiveVerdict: VerdictClean,
			CheckedChecks: []QuoteCheck{{Evidence: Evidence{Path: "b.go"}, Status: QuoteVerified, MatchedStart: 20, MatchedEnd: 20}},
		},
	}
	claims := []ClaimRecord{{
		ID: "C1", SliceID: "find", SliceVerdict: VerdictFinding, Model: "claude/haiku", Statement: "bug", EvidenceVerified: true,
		Checks: []QuoteCheck{{Evidence: Evidence{Path: "a.go"}, Status: QuoteVerified, MatchedStart: 20, MatchedEnd: 20}},
	}}
	conflicts := DetectConflicts(slices, claims)
	if len(conflicts) != 1 || conflicts[0].SliceIDs[1] != "clean-5" {
		t.Fatalf("want exactly 1 conflict (distance 5 on same file), got %+v", conflicts)
	}
}

func TestScoutDiffHeaderPathsAndFailClosedParse(t *testing.T) {
	cases := []struct {
		line        string
		path        string
		devNull, ok bool
	}{
		{"+++ b/plain.go", "plain.go", false, true},
		{"+++ b/with space.go\t", "with space.go", false, true},
		{"+++ b/b/nested.go", "b/nested.go", false, true},
		{`+++ "b/tab\there.go"`, "tab\there.go", false, true},
		{`+++ "b/caf\303\251.go"`, "café.go", false, true},
		{"+++ /dev/null", "", true, true},
		{`+++ "b/broken`, "", false, false},
		{"+++ c/odd.go", "", false, false},
	}
	for _, tc := range cases {
		p, dn, ok := diffHeaderPath(tc.line)
		if p != tc.path || dn != tc.devNull || ok != tc.ok {
			t.Errorf("diffHeaderPath(%q) = %q,%v,%v want %q,%v,%v", tc.line, p, dn, ok, tc.path, tc.devNull, tc.ok)
		}
	}

	ds := &DiffScope{Hunks: map[string][]LineRange{}, TouchedFiles: map[string]bool{}, Untracked: map[string]bool{}}
	if parseUnifiedDiff([]byte("diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ garbage @@\n"), ds) {
		t.Error("unreadable hunk header should fail the parse")
	}
	ds = &DiffScope{Hunks: map[string][]LineRange{}, TouchedFiles: map[string]bool{}, Untracked: map[string]bool{}}
	if !parseUnifiedDiff([]byte("diff --git a/x b/x\n--- a/x\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-a\n-b\n"), ds) {
		t.Error("deleted file diff should parse")
	}
}

func TestScoutLoadDiffScopeQuotedPathAndCorruptIndex(t *testing.T) {
	dir := initTestGitRepo(t)
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("checkout", "-q", "-b", "feat")
	name := "tab\tname.go"
	writeTestFile(t, dir, name, "package p\nfunc quotedPathFunction() {}\n")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "quoted")

	ctx := context.Background()
	ds, err := LoadDiffScope(ctx, dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !ds.ScopeKnown {
		t.Fatal("expected ScopeKnown with a C-quoted path in the diff")
	}
	if got := ds.Tag(name, 2, 2); got != DiffInHunk {
		t.Errorf("quoted path line 2 = %s, want %s", got, DiffInHunk)
	}

	// A broken repository (unreadable index) reports Unknown, not clean.
	if err := os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := ComputeWorktreeState(ctx, dir, "main")
	if !st.Unknown || st.DirtyHash != "" {
		t.Errorf("corrupt index should give Unknown with no hash, got %+v", st)
	}
}

func TestScoutNormalizeKeepsDerefAndDirectives(t *testing.T) {
	for in, want := range map[string]string{
		"*ptr = computeValue(x)": "*ptr = computeValue(x)",
		"#include <stdio.h>":     "#include <stdio.h>",
		" * block comment text":  "block comment text",
		"# python comment":       "python comment",
		"// go comment":          "go comment",
		"/* c comment */":        "c comment",
	} {
		if got := normalizeCodeLine(in); got != want {
			t.Errorf("normalizeCodeLine(%q) = %q, want %q", in, got, want)
		}
	}
	dir := t.TempDir()
	writeTestFile(t, dir, "p.go", "package p\n\nfunc f(ptr *int) {\n\tptr = computeValueFromInputs(x)\n}\n")
	qc := VerifyEvidence(dir, Evidence{Path: "p.go", StartLine: 4, EndLine: 4, Quote: "*ptr = computeValueFromInputs(x)"})
	if qc.Status == QuoteVerified {
		t.Errorf("a quoted dereference must not verify against a line without one: %+v", qc)
	}
}

func TestScoutConflictsKeepEachFindingAndCleanModel(t *testing.T) {
	ok := func(id, model, verdict string, checks ...QuoteCheck) SliceResult {
		return SliceResult{SliceID: id, Model: model, Status: StatusOK, OriginalVerdict: verdict, EffectiveVerdict: verdict, CheckedChecks: checks}
	}
	span := func(path string, a, b int) QuoteCheck {
		return QuoteCheck{Status: QuoteVerified, Evidence: Evidence{Path: path}, MatchedStart: a, MatchedEnd: b}
	}
	slices := []SliceResult{
		ok("find", "claude/haiku", VerdictFinding),
		ok("clean", "claude/haiku", VerdictClean, span("a.go", 10, 12)),
		ok("clean", "opencode/opencode/x", VerdictClean, span("a.go", 10, 12)),
	}
	claims := []ClaimRecord{
		{ID: "C1", SliceID: "find", Model: "claude/haiku", SliceVerdict: VerdictFinding, EvidenceVerified: true, Checks: []QuoteCheck{span("a.go", 11, 11)}},
		{ID: "C2", SliceID: "find", Model: "claude/haiku", SliceVerdict: VerdictFinding, EvidenceVerified: true, Checks: []QuoteCheck{span("a.go", 12, 12)}},
	}
	n := 0
	for _, c := range DetectConflicts(slices, claims) {
		if c.Kind == "overlapping_lines_disagreement" {
			n++
		}
	}
	if n != 4 {
		t.Errorf("want 4 overlapping conflicts (2 findings x 2 CLEAN models), got %d", n)
	}
}

func TestScoutWithinRootDanglingChainEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "gone")
	if err := os.Symlink(outside, filepath.Join(root, "hop2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("hop2", filepath.Join(root, "hop1")); err != nil {
		t.Fatal(err)
	}
	if _, err := withinRoot(root, "hop1"); err != errPathEscape {
		t.Errorf("dangling chain leaving root: got %v, want errPathEscape", err)
	}
	if err := os.Symlink("missing-inside", filepath.Join(root, "inner")); err != nil {
		t.Fatal(err)
	}
	if _, err := withinRoot(root, "inner"); !os.IsNotExist(err) {
		t.Errorf("dangling link inside root: got %v, want not-exist", err)
	}
}
