package pipeline

import (
	"testing"
)

// WP-2455 (Change 4a): lockfiles (.lock, .lockb, go.work, go.work.sum,
// Package.resolved) classify as config_only (DomainConfigOps, 0 OtherFiles) and
// are skipped by ScanDiffHygiene; snapshot files (.snap) classify as tests_only;
// unknown files still classify as "other" -> DiffMixed.
func TestLockfileAndSnapshotClassification(t *testing.T) {
	t.Run("lockfile changes classify as DiffConfigOnly with DomainConfigOps and zero OtherFiles", func(t *testing.T) {
		for name, paths := range map[string][]string{
			"Cargo.lock alone":         {"Cargo.lock"},
			"Cargo.toml + Cargo.lock":  {"Cargo.toml", "Cargo.lock"},
			"package.json + yarn.lock": {"package.json", "yarn.lock"},
			"pyproject.toml + uv.lock": {"pyproject.toml", "uv.lock"},
			"bun.lockb":                {"bun.lockb"},
			"Package.resolved":         {"Package.resolved"},
			"go.work + go.work.sum":    {"go.work", "go.work.sum"},
		} {
			t.Run(name, func(t *testing.T) {
				prof := ClassifyDiff(paths, "", "", nil)
				if prof.DiffType != DiffConfigOnly {
					t.Errorf("DiffType = %q, want %q (other=%v config=%v)", prof.DiffType, DiffConfigOnly, prof.OtherFiles, prof.ConfigFiles)
				}
				if !prof.HasDomain(DomainConfigOps) {
					t.Errorf("Domains = %v, want %q", prof.Domains, DomainConfigOps)
				}
				if len(prof.OtherFiles) != 0 {
					t.Errorf("OtherFiles = %v, want empty", prof.OtherFiles)
				}
			})
		}
	})

	t.Run("code + lockfile classifies as DiffMixed with zero OtherFiles", func(t *testing.T) {
		prof := ClassifyDiff([]string{"src/main.rs", "Cargo.lock"}, "", "", nil)
		if prof.DiffType != DiffMixed {
			t.Errorf("DiffType = %q, want %q", prof.DiffType, DiffMixed)
		}
		if len(prof.OtherFiles) != 0 {
			t.Errorf("OtherFiles = %v, want empty", prof.OtherFiles)
		}
		if len(prof.CodeFiles) != 1 || prof.CodeFiles[0] != "src/main.rs" {
			t.Errorf("CodeFiles = %v, want [src/main.rs]", prof.CodeFiles)
		}
		if len(prof.ConfigFiles) != 1 || prof.ConfigFiles[0] != "Cargo.lock" {
			t.Errorf("ConfigFiles = %v, want [Cargo.lock]", prof.ConfigFiles)
		}
	})

	t.Run("ScanDiffHygiene skips .lock diffs", func(t *testing.T) {
		diff := "diff --git a/Cargo.lock b/Cargo.lock\n" +
			"--- a/Cargo.lock\n+++ b/Cargo.lock\n" +
			"@@ -1,2 +1,5 @@\n" +
			" version = 3\n" +
			"+# TO" + "DO generated lockfile comment\n" +
			"+name = \"panic(\\\"not " + "implemented\\\")\"\n" +
			"+console." + "log(\"debug\")\n"
		if got := ScanDiffHygiene(diff); len(got) != 0 {
			t.Errorf("ScanDiffHygiene on Cargo.lock = %+v, want 0 findings", got)
		}
	})

	t.Run("lockfiles only tag DomainConfigOps and never trigger non-ops path domains", func(t *testing.T) {
		for _, p := range []string{
			"Cargo.lock",
			"lock.lock",
			"concurrency.lock",
			"auth.lock",
			"package-lock.json",
			"yarn.lock",
			"Package.resolved",
			"go.work.sum",
		} {
			t.Run(p, func(t *testing.T) {
				prof := ClassifyDiff([]string{p}, "", "", nil)
				if prof.DiffType != DiffConfigOnly {
					t.Errorf("DiffType = %q, want %q", prof.DiffType, DiffConfigOnly)
				}
				if len(prof.Domains) != 1 || prof.Domains[0] != DomainConfigOps {
					t.Errorf("Domains = %v, want only [%s]", prof.Domains, DomainConfigOps)
				}
			})
		}
	})

	t.Run("lockfile-only DiffProfile gates code/test checks via AppliesToDiff", func(t *testing.T) {
		prof := ClassifyDiff([]string{"Cargo.lock"}, "", "", nil)
		if prof.DiffType != DiffConfigOnly {
			t.Fatalf("DiffType = %q, want %q", prof.DiffType, DiffConfigOnly)
		}
		applied := make(map[string]bool)
		for _, meta := range KnownChecks() {
			applied[meta.ID] = meta.AppliesToDiff(prof.DiffType)
		}
		for _, skipped := range []string{"tests", "efficacy", "design", "transcript_quality"} {
			if applied[skipped] {
				t.Errorf("check %q should be skipped for lockfile-only (%s) diff", skipped, prof.DiffType)
			}
		}
		for _, kept := range []string{"quality", "regressions", "security"} {
			if !applied[kept] {
				t.Errorf("check %q should still apply to lockfile-only (%s) diff", kept, prof.DiffType)
			}
		}
	})

	t.Run("snapshot file outside test dir classifies as DiffTestsOnly", func(t *testing.T) {
		prof := ClassifyDiff([]string{"web/Button.snap"}, "", "", nil)
		if prof.DiffType != DiffTestsOnly {
			t.Errorf("DiffType = %q, want %q (tests=%v other=%v)", prof.DiffType, DiffTestsOnly, prof.TestFiles, prof.OtherFiles)
		}
		if len(prof.OtherFiles) != 0 {
			t.Errorf("OtherFiles = %v, want empty", prof.OtherFiles)
		}
	})

	t.Run("unknown files still classify as other -> DiffMixed", func(t *testing.T) {
		for _, p := range []string{"proto/api.proto", "AGENTS.md"} {
			prof := ClassifyDiff([]string{p}, "", "", nil)
			if prof.DiffType != DiffMixed {
				t.Errorf("%s: DiffType = %q, want %q", p, prof.DiffType, DiffMixed)
			}
			if len(prof.OtherFiles) != 1 || prof.OtherFiles[0] != p {
				t.Errorf("%s: OtherFiles = %v, want [%s]", p, prof.OtherFiles, p)
			}
		}
	})
}
