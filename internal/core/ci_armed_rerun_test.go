package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const serviceHealthFaultLog = "service [dragonfly]: container health check 61f07cc4 (docker.dragonflydb.io/dragonflydb/dragonfly:v2.0.2) is healthy\n" +
	"service [rabbitmq]: container health check 2f1d61c0a82d (rabbitmq:3.13-management-alpine) is not healthy\n"

const timeLimitFaultLog = "--- running tests\n" +
	`⚙️ [runner]: context deadline exceeded\nunable to copy "/var/run/act/workflow/SUMMARY.md" from container` + "\n"

// openArmedNoBabysit opens an own-repo PR that is armed with no active babysit
// (e.g., because the owner has no Claude runner registered).
func openArmedNoBabysit(t *testing.T, be *bsEnv, fp ForgePR) *PullRequest {
	t.Helper()
	be.pullHook("opened", fp)
	be.s.Wait()
	be.drain()
	pr := be.pr(fp.Number)
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM babysits WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_agent = '' WHERE id = ?`,
		be.s.nowMS(), be.admin.User.ID, pr.ID); err != nil {
		t.Fatal(err)
	}
	return be.pr(fp.Number)
}

// WP-2239: An armed, own-repo PR with no active babysit (no runner registered)
// still gets a bounded server-side flake re-run with zero LLM/runner jobs,
// files the flake bug when the re-run passes, and merges automatically.
func TestArmedNoBabysitFlakeRerunAndFilesFlake(t *testing.T) {
	be := newBabysitEnv(t)
	// Intentionally do NOT register any runner so enrollArmedBabysits cannot attach a babysit.
	pr := openArmedNoBabysit(t, be, bsPR)

	be.sg.sm.Lock()
	be.sg.logs["ci / go-race"] = flakyLog
	be.sg.sm.Unlock()

	be.checks(pr.HeadSHA, CommitCheck{Name: "ci / go-race", State: CheckFailed, Description: "Failing after 9m", URL: "https://ci.example.com/run/1"})
	if b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID); err != nil || b != nil {
		t.Fatalf("expected no babysit without runner, got %+v (err=%v)", b, err)
	}
	if len(be.jobs()) != 0 {
		t.Fatalf("expected zero LLM/runner jobs, got %v", be.jobs())
	}
	if len(be.retries()) != 1 || be.retries()[0] != pr.HeadSHA {
		t.Fatalf("expected 1 flake re-run on %s, got %v", pr.HeadSHA, be.retries())
	}

	// Sweeping before settle must not trigger a second re-run.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if len(be.retries()) != 1 {
		t.Fatalf("re-ran again before settle: %v", be.retries())
	}

	// Re-run passes after settle: CheckBabysits refreshes the head, files the
	// flake bug once, and auto-merges the armed PR.
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / go-race", State: CheckSuccess, Description: "Successful in 9m"})
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()

	bugs := be.flakeBugs()
	if len(bugs) != 1 {
		t.Fatalf("expected 1 filed flake bug, got %v", bugs)
	}
	for _, title := range bugs {
		if title != "Flaky in CI: TestAgentActivity" {
			t.Errorf("flake bug title = %q, want Flaky in CI: TestAgentActivity", title)
		}
	}
	if len(be.jobs()) != 0 {
		t.Fatalf("expected zero LLM/runner jobs after flake pass, got %v", be.jobs())
	}
	// A subsequent sweep must not duplicate the bug or re-run anything.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if len(be.flakeBugs()) != 1 || len(be.retries()) != 1 {
		t.Fatalf("unexpected extra bug or retry: bugs=%v retries=%v", be.flakeBugs(), be.retries())
	}
}

// WP-2239: A real (non-flaky) failure on an armed PR with no active babysit
// gets at most one flake re-run per head and never loops.
func TestArmedNoBabysitFlakeRerunFailsOnceOnly(t *testing.T) {
	be := newBabysitEnv(t)
	pr := openArmedNoBabysit(t, be, bsPR)

	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\n    export_test.go:12: got 1, want 2\nFAIL\tapp\n"
	be.sg.sm.Unlock()

	be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, Description: "Failing after 2m", URL: "https://ci.example.com/run/1"})
	if len(be.retries()) != 1 {
		t.Fatalf("expected 1 initial flake re-run, got %v", be.retries())
	}

	// Still failing after settle and multiple sweeps: must not re-run again.
	for range 3 {
		be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
	}
	if len(be.retries()) != 1 {
		t.Fatalf("real failure was re-run more than once: %v", be.retries())
	}
	if len(be.jobs()) != 0 || len(be.flakeBugs()) != 0 {
		t.Fatalf("unexpected jobs=%v bugs=%v", be.jobs(), be.flakeBugs())
	}
}

// WP-2239: Runner-fault re-runs on armed PRs without an active babysit respect
// host-wait and backoff and are strictly capped at 2 per head; a new head gets
// a fresh budget.
func TestArmedNoBabysitRunnerFaultCappedAtTwoPerHead(t *testing.T) {
	be := newBabysitEnv(t)
	pr := openArmedNoBabysit(t, be, bsPR)

	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = enospcLog
	be.sg.sm.Unlock()

	// First failure: unknown host waits faultRerunAfter before re-running.
	be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
	if len(be.retries()) != 0 {
		t.Fatalf("expected unknown host to wait faultRerunAfter before first re-run, got %v", be.retries())
	}

	// Attempt 1 after faultRerunAfter.
	be.setClock(be.clockNow().Add(faultRerunAfter))
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if len(be.retries()) != 1 {
		t.Fatalf("expected attempt 1 after faultRerunAfter, got %v", be.retries())
	}

	// Still failing: waits faultBackoff(1) (5m) before attempt 2.
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/2"})
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if len(be.retries()) != 1 {
		t.Fatalf("re-ran before faultBackoff(1): %v", be.retries())
	}

	// Attempt 2 after faultBackoff(1).
	be.setClock(be.clockNow().Add(faultBackoffBase))
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if len(be.retries()) != 2 {
		t.Fatalf("expected attempt 2 after faultBackoff(1), got %v", be.retries())
	}

	// Attempt 3 must be refused: per-head cap is 2.
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/3"})
	be.setClock(be.clockNow().Add(2 * time.Hour))
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if len(be.retries()) != 2 {
		t.Fatalf("exceeded per-head cap of 2: %v", be.retries())
	}
	if len(be.jobs()) != 0 {
		t.Fatalf("expected zero runner jobs, got %v", be.jobs())
	}

	// Pushing a new head SHA starts a fresh per-head budget.
	be.push("8888888bbbb")
	be.checks("8888888bbbb", CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/4"})
	be.setClock(be.clockNow().Add(faultRerunAfter))
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if r := be.retries(); len(r) != 3 || r[2] != "8888888bbbb" {
		t.Fatalf("new head did not get fresh re-run budget: %v", r)
	}
}

// WP-2239: Timeout-minutes (healthy fleet: 1 re-run) and cancelled-only checks
// (up to cancelledReruns = 2 after settle) are bounded on armed PRs without an
// active babysit.
func TestArmedNoBabysitTimeLimitAndCancelledCaps(t *testing.T) {
	t.Run("time_limit capped at 1 on healthy fleet", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := openArmedNoBabysit(t, be, bsPR)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = timeLimitFaultLog
		be.sg.sm.Unlock()

		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.setClock(be.clockNow().Add(faultRerunAfter))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 1 {
			t.Fatalf("expected 1 time_limit re-run, got %v", be.retries())
		}
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/2"})
		be.setClock(be.clockNow().Add(2 * time.Hour))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 1 {
			t.Fatalf("time_limit re-ran past healthy cap of 1: %v", be.retries())
		}
	})

	t.Run("cancelled-only capped at 2 after settle", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := openArmedNoBabysit(t, be, bsPR)

		be.checks(pr.HeadSHA, cancelledJob("ci / test"))
		if len(be.retries()) != 0 {
			t.Fatalf("re-ran cancelled check before settle: %v", be.retries())
		}

		for want := 1; want <= cancelledReruns; want++ {
			be.setClock(be.clockNow().Add(faultRerunSettle))
			be.s.CheckBabysits(be.ctx)
			be.s.Wait()
			if len(be.retries()) != want {
				t.Fatalf("attempt %d: retries = %v", want, be.retries())
			}
		}

		// 3rd attempt must be refused.
		be.setClock(be.clockNow().Add(faultRerunSettle))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != cancelledReruns {
			t.Fatalf("cancelled check exceeded cap of %d: %v", cancelledReruns, be.retries())
		}
	})
}

// WP-2239: Outside PRs (ADR11/ADR14), fork PRs, unknown-head-repo PRs,
// unarmed PRs, dep-age waits, and explicitly person-stopped babysits are never
// re-run by the no-babysit armed PR path.
func TestArmedNoBabysitGuardrailsExclusions(t *testing.T) {
	t.Run("skips fork PR", func(t *testing.T) {
		be := newBabysitEnv(t)
		fork := bsPR
		fork.Number, fork.HeadRef, fork.HeadRepo, fork.HeadSHA = 8, "fork-branch", "stranger/app", "8888888fork"
		pr := openArmedNoBabysit(t, be, fork)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = flakyLog
		be.sg.sm.Unlock()
		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 0 {
			t.Fatalf("fork PR was re-run: %v", be.retries())
		}
	})

	t.Run("skips outside PR", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := openArmedNoBabysit(t, be, bsPR)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET outside = 1 WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = flakyLog
		be.sg.sm.Unlock()
		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 0 {
			t.Fatalf("outside PR was re-run: %v", be.retries())
		}
	})

	t.Run("skips unknown head_repo (fail closed)", func(t *testing.T) {
		be := newBabysitEnv(t)
		fp := bsPR
		fp.Number, fp.HeadRepo, fp.HeadSHA = 9, "", "9999999unkn"
		pr := openArmedNoBabysit(t, be, fp)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_repo = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = flakyLog
		be.sg.sm.Unlock()
		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 0 {
			t.Fatalf("unknown head_repo PR was re-run: %v", be.retries())
		}
	})

	t.Run("skips unarmed PR", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := openArmedNoBabysit(t, be, bsPR)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = NULL WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = flakyLog
		be.sg.sm.Unlock()
		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 0 {
			t.Fatalf("unarmed PR was re-run: %v", be.retries())
		}
	})

	t.Run("never bypasses explicit person stop", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = ? WHERE id = ?`,
			be.s.nowMS(), be.admin.User.ID, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = flakyLog
		be.sg.sm.Unlock()
		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 0 {
			t.Fatalf("person-stopped babysit was bypassed: %v", be.retries())
		}
	})
}

// WP-1162 + WP-2239: When a PR's diff touches CI workflow/compose files and a
// CI service container fails its health check, never treat it as a runner fault
// or loop server-side re-runs (both without and with an active babysit).
// When the PR does NOT touch workflow/compose files, service health remains a
// runner fault with bounded retries.
func TestWP1162ServiceHealthGuardBlocksWorkflowEditLoop(t *testing.T) {
	t.Run("armed no-babysit PR touching workflow gets 0 reruns", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.diffs = map[string]string{
			bsPR.HeadSHA: "diff --git a/.forgejo/workflows/ci.yml b/.forgejo/workflows/ci.yml\n--- a/.forgejo/workflows/ci.yml\n+++ b/.forgejo/workflows/ci.yml\n@@ -1,2 +1,2 @@\n-    image: rabbitmq:3.13\n+    image: rabbitmq:broken\n",
		}
		pr := openArmedNoBabysit(t, be, bsPR)

		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = serviceHealthFaultLog
		be.sg.sm.Unlock()

		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.setClock(be.clockNow().Add(faultRerunAfter + faultRerunSettle))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()

		if len(be.retries()) != 0 {
			t.Fatalf("WP-1162 violation: workflow-editing PR with service fault was re-run: %v", be.retries())
		}
	})

	t.Run("armed no-babysit PR not touching workflow still gets bounded reruns", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.diffs = map[string]string{
			bsPR.HeadSHA: "diff --git a/internal/app/foo.go b/internal/app/foo.go\n--- a/internal/app/foo.go\n+++ b/internal/app/foo.go\n@@ -1 +1 @@\n-old\n+new\n",
		}
		pr := openArmedNoBabysit(t, be, bsPR)

		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = serviceHealthFaultLog
		be.sg.sm.Unlock()

		be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.setClock(be.clockNow().Add(faultRerunAfter))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 1 {
			t.Fatalf("non-workflow PR with service fault should get runner-fault rerun, got %v", be.retries())
		}
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/2"})
		be.setClock(be.clockNow().Add(faultBackoffBase))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 2 {
			t.Fatalf("expected 2nd bounded rerun, got %v", be.retries())
		}
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/3"})
		be.setClock(be.clockNow().Add(2 * time.Hour))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if len(be.retries()) != 2 {
			t.Fatalf("exceeded per-head cap of 2: %v", be.retries())
		}
	})

	t.Run("active babysit PR touching workflow does not loop as runner fault", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.diffs = map[string]string{
			bsPR.HeadSHA: "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n--- a/.github/workflows/ci.yml\n+++ b/.github/workflows/ci.yml\n@@ -1,2 +1,2 @@\n-    image: rabbitmq:3.13\n+    image: rabbitmq:broken\n",
		}
		pr := be.open()
		be.start(pr)

		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = serviceHealthFaultLog
		be.sg.sm.Unlock()

		be.ci(pr.HeadSHA, CheckFailed)
		b := be.babysit()
		if strings.Contains(b.Wait, "failed on the CI runner") {
			t.Fatalf("WP-1162 violation: workflow-editing PR stuck in runner-fault wait: %q", b.Wait)
		}
		if b.Round != 1 || len(be.jobs()) != 1 {
			t.Fatalf("expected babysit to escalate to round 1 instead of runner-fault looping: round=%d jobs=%v wait=%q", b.Round, be.jobs(), b.Wait)
		}
	})
}

// WP-2239: If an armed PR gets a server-side flake re-run while no runner is
// registered, and a runner later comes online and enrollArmedBabysits attaches
// a babysit on the same head, the babysit adopts the in-flight flake re-run
// and does not trigger a duplicate flake re-run.
func TestArmedNoBabysitHandoffToBabysitHonorsPerHeadCap(t *testing.T) {
	be := newBabysitEnv(t)
	author := be.user("claude", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, author.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	pr := openArmedNoBabysit(t, be, bsPR)

	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = flakyLog
	be.sg.sm.Unlock()

	// No runner yet -> server-side no-babysit flake re-run #1.
	be.checks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
	if len(be.retries()) != 1 {
		t.Fatalf("expected 1 no-babysit flake re-run, got %v", be.retries())
	}

	// Runner registers; CheckBabysits attaches a babysit on the same head.
	be.runnerOnline()
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	b := be.babysit()
	if !b.Active {
		t.Fatalf("expected babysit to attach once runner online: %+v", b)
	}
	if len(be.retries()) != 1 {
		t.Fatalf("babysit triggered duplicate flake re-run after handoff: %v", be.retries())
	}
	// After settle, still failing -> babysit proceeds to round 1 without a 2nd flake re-run.
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: fmt.Sprintf("https://ci.example.com/run/%d", 2)})
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.runnerOnline()
	be.step()
	if len(be.retries()) != 1 {
		t.Fatalf("babysit re-ran flake a second time after settle: %v", be.retries())
	}
	if b := be.babysit(); b.Round != 1 || len(be.jobs()) != 1 {
		t.Fatalf("expected round 1 after adopted flake re-run failed, got round=%d jobs=%v wait=%q", b.Round, be.jobs(), b.Wait)
	}
}
