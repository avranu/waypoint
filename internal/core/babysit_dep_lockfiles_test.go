package core

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const renovatePyprojectDiff = `diff --git a/pyproject.toml b/pyproject.toml
--- a/pyproject.toml
+++ b/pyproject.toml
@@ -1,3 +1,3 @@
 [project]
-dependencies = ["httpx==0.27.0"]
+dependencies = ["httpx==0.28.0"]
`

const renovateWebPkgDiff = `diff --git a/web/package.json b/web/package.json
--- a/web/package.json
+++ b/web/package.json
@@ -1,3 +1,3 @@
 {
-  "dependencies": {"lodash": "4.17.20"}
+  "dependencies": {"lodash": "4.17.21"}
 }
`

const renovateWorkspaceDiff = `diff --git a/services/api/pyproject.toml b/services/api/pyproject.toml
--- a/services/api/pyproject.toml
+++ b/services/api/pyproject.toml
@@ -1,2 +1,2 @@
-dependencies = ["pydantic==2.9.0"]
+dependencies = ["pydantic==2.10.0"]
diff --git a/uv.lock b/uv.lock
--- a/uv.lock
+++ b/uv.lock
@@ -1 +1 @@
-version = 1
+version = 2
`

// WP-2219: On dependency-update branches (renovate/*, dependabot/*) whose PR
// already modifies the matching manifest file, babysitting exempts ONLY the
// matching lockfile(s) while keeping CI config, secrets, and unrelated
// lockfiles protected. Non-dependency branches and PRs without matching
// manifests keep all lockfiles protected.
func TestDepUpdateBabysitExemptsMatchingLockfiles(t *testing.T) {
	t.Run("renovate pyproject exempts uv.lock only", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		be.runnerOnline()
		fp := bsPR
		fp.HeadRef = "renovate/release/v_0_9_0-all"
		fp.Title = "Update Python dependencies"
		be.diffs = map[string]string{"7777777aaaa": renovatePyprojectDiff}
		be.pullHook("opened", fp)
		be.s.Wait()
		be.drain()
		pr := be.pr(7)
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET files_sha = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		if len(jobs) != 1 {
			t.Fatalf("jobs = %v, want 1", jobs)
		}
		in := be.jobInput(jobs[0])
		if got := protectedTouched(in.ProtectPaths, []string{"uv.lock"}); len(got) != 0 {
			t.Errorf("uv.lock should be exempted on renovate pyproject PR, still protected: %v", got)
		}
		mustStayProtected := []string{".github/workflows/ci.yml", ".forgejo/workflows/ci.yml", ".env", "package-lock.json", "other/uv.lock", "go.sum", "Cargo.lock"}
		if got := protectedTouched(in.ProtectPaths, mustStayProtected); !slices.Equal(got, mustStayProtected) {
			t.Errorf("non-matching protected files = %v, want all of %v", got, mustStayProtected)
		}
		if !strings.Contains(in.Prompt, "uv.lock") || !strings.Contains(in.Prompt, "uv lock --check") {
			t.Errorf("prompt should explain allowed lockfile regeneration and verification:\n%s", in.Prompt)
		}
	})

	t.Run("dependabot web/package.json exempts web lockfiles only", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		be.runnerOnline()
		fp := bsPR
		fp.HeadRef = "dependabot/npm_and_yarn/web/lodash-4.17.21"
		be.diffs = map[string]string{"7777777aaaa": renovateWebPkgDiff}
		be.pullHook("opened", fp)
		be.s.Wait()
		be.drain()
		pr := be.pr(7)
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET files_sha = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		in := be.jobInput(be.jobs()[0])
		if got := protectedTouched(in.ProtectPaths, []string{"web/package-lock.json", "web/pnpm-lock.yaml"}); len(got) != 0 {
			t.Errorf("web lockfiles should be exempted: %v", got)
		}
		if got := protectedTouched(in.ProtectPaths, []string{"package-lock.json", "pnpm-lock.yaml", "uv.lock"}); len(got) != 3 {
			t.Errorf("root lockfiles must stay protected: %v", got)
		}
	})

	t.Run("workspace manifest with touched root lockfile exempts both", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		be.runnerOnline()
		fp := bsPR
		fp.HeadRef = "renovate/pydantic-2.x"
		be.diffs = map[string]string{"7777777aaaa": renovateWorkspaceDiff}
		be.pullHook("opened", fp)
		be.s.Wait()
		be.drain()
		pr := be.pr(7)
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET files_sha = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		in := be.jobInput(be.jobs()[0])
		if got := protectedTouched(in.ProtectPaths, []string{"services/api/uv.lock", "uv.lock"}); len(got) != 0 {
			t.Errorf("workspace uv.lock should be exempted: %v", got)
		}
	})

	t.Run("go.mod and Cargo.toml manifests and negative security cases", func(t *testing.T) {
		// go.mod + Cargo.toml on renovate branch
		pr := &PullRequest{HeadRef: "renovate/all", filesKnown: true, files: []string{"go.mod", "crates/core/Cargo.toml"}}
		globs, exempt := babysitProtectPaths(pr)
		if !slices.Contains(exempt, "go.sum") || !slices.Contains(exempt, "crates/core/Cargo.lock") {
			t.Fatalf("exempt = %v, want go.sum and crates/core/Cargo.lock", exempt)
		}
		if got := protectedTouched(globs, []string{"go.sum", "crates/core/Cargo.lock"}); len(got) != 0 {
			t.Errorf("go.sum / Cargo.lock still protected: %v", got)
		}

		// Non-dependency branch touching pyproject.toml: NEVER exempted.
		feat := &PullRequest{HeadRef: "feat/upgrade-deps", filesKnown: true, files: []string{"pyproject.toml", "uv.lock"}}
		if got := depUpdateExemptLockfiles(feat); len(got) != 0 {
			t.Errorf("non-dependency branch exempted lockfiles: %v", got)
		}

		// Renovate branch NOT modifying matching manifest: NEVER exempted.
		noManifest := &PullRequest{HeadRef: "renovate/docker-alpine", filesKnown: true, files: []string{"Dockerfile"}}
		if got := depUpdateExemptLockfiles(noManifest); len(got) != 0 {
			t.Errorf("renovate PR without manifest exempted lockfiles: %v", got)
		}

		// Security: manifest inside .github/ or secrets/ NEVER exempts anything.
		sneaky := &PullRequest{HeadRef: "renovate/sneaky", filesKnown: true, files: []string{".github/package.json", "secrets/pyproject.toml"}}
		if got := depUpdateExemptLockfiles(sneaky); len(got) != 0 {
			t.Errorf("protected-dir manifests must never be exempted: %v", got)
		}

		// Outside PR: NEVER exempted.
		outside := &PullRequest{HeadRef: "renovate/foo", Outside: true, filesKnown: true, files: []string{"pyproject.toml"}}
		if got := depUpdateExemptLockfiles(outside); len(got) != 0 {
			t.Errorf("outside PR must never be exempted: %v", got)
		}
	})
}

const renovatePyprojectLockDiff = renovatePyprojectDiff + `diff --git a/uv.lock b/uv.lock
--- a/uv.lock
+++ b/uv.lock
@@ -1 +1 @@
-httpx 0.27.0
+httpx 0.28.0
`

// WP-2219, reviews c8366, c8377, c8378, WP-ADR169: a matching lockfile on a
// dependency-update PR is held only when the runner couldn't verify it, and
// its exemption grants it nothing in judgeHeld. Every held lockfile goes
// through the non-Claude verifier unless its package manager's check failed
// (or the round deleted it), which is always declined without asking a model
// or a person, so the next round fixes the lockfile cleanly.
func TestHeldLockfileOnDepUpdatePRIsJudged(t *testing.T) {
	for _, tc := range []struct {
		name      string
		diff      string
		failed    bool
		answer    string
		wantState string
		wantReqs  int
	}{
		{name: "own_unchecked_clean_lands", diff: renovatePyprojectLockDiff, answer: heldSays(heldAllow, false, true, true, "checked"), wantState: heldApplying},
		{name: "own_unchecked_weakening_declines", diff: renovatePyprojectLockDiff, answer: heldSays(heldReject, true, true, true, "weakens"), wantState: heldDeclined},
		{name: "not_own_unchecked_in_scope_lands", diff: renovatePyprojectDiff, answer: heldSays(heldAllow, false, true, true, "in scope"), wantState: heldApplying},
		{name: "not_own_unchecked_out_of_scope_declines", diff: renovatePyprojectDiff, answer: heldSays(heldReject, false, false, true, "out of scope"), wantState: heldDeclined},
		{name: "own_check_failed_declines", diff: renovatePyprojectLockDiff, failed: true, answer: heldSays(heldAllow, false, true, true, "checked"), wantState: heldDeclined},
		{name: "not_own_check_failed_declines", diff: renovatePyprojectDiff, failed: true, answer: heldSays(heldAllow, false, true, true, "checked"), wantState: heldDeclined},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnvOn(t, "forgejo")
			be.runnerOnline()
			fp := bsPR
			fp.HeadRef = "renovate/release/v_0_9_0-all"
			be.diffs = map[string]string{"7777777aaaa": tc.diff}
			be.pullHook("opened", fp)
			be.s.Wait()
			be.drain()
			pr := be.pr(7)
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET files_sha = '' WHERE id = ?`, pr.ID); err != nil {
				t.Fatal(err)
			}
			be.start(pr)
			be.ci("7777777aaaa", CheckFailed)
			jobs := be.jobs()
			if len(jobs) != 1 {
				t.Fatalf("jobs = %v", jobs)
			}
			if in := be.jobInput(jobs[0]); !slices.Contains(in.ProtectPaths, "!uv.lock") {
				t.Fatalf("the round doesn't exempt uv.lock: %v", in.ProtectPaths)
			}
			be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = tc.answer
			res := map[string]any{"pushed": true, "commits": []string{"abc"}, "commit": "abc1234", "answer": "Done.", "diff": "+x\n",
				"held_patch": "diff --git a/uv.lock b/uv.lock\n--- a/uv.lock\n+++ b/uv.lock\n@@ -1 +1 @@\n-httpx 0.27.0\n+httpx 0.28.1\n", "held_files": []string{"uv.lock"},
				"unverified_lockfiles": []string{"uv.lock"}}
			if tc.failed {
				res["failed_lockfiles"] = map[string]string{"uv.lock": "lockfile check failed for uv.lock (uv lock --check): The lockfile needs to be updated"}
			}
			raw, _ := json.Marshal(res)
			if err := be.s.write(be.ctx, SystemActor(), func(tx *tx) error { return tx.finishRunnerJob(be.ctx, jobs[0], "done", nil, raw, "") }); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			be.s.Wait()
			h := be.heldOf()
			if h == nil || h.State != tc.wantState || be.heldRequests() != tc.wantReqs {
				t.Fatalf("held = %+v, requests = %d, want state %q and %d requests", h, be.heldRequests(), tc.wantState, tc.wantReqs)
			}
			if tc.wantState == heldApplying && h.Job <= 0 {
				t.Fatalf("expected applying job, got %+v", h)
			}
			if tc.failed {
				if !strings.Contains(h.Why, "package manager's check didn't pass for uv.lock") {
					t.Errorf("why = %q, want the failed check", h.Why)
				}
				if len(be.heldJobs()) != 0 {
					t.Errorf("failed lockfile must never enqueue a push job: %v", be.heldJobs())
				}
			}
		})
	}
}
