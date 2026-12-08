package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// collectBabysitWakeEvents subscribes to the Hub for admin and returns a
// function that drains all EvBabysit events carrying a non-empty woke_from.
func (be *bsEnv) watchWakeEvents() (drain func() []*Event, cleanup func()) {
	sub := be.s.Hub.Subscribe(be.admin.User.ID)
	drain = func() []*Event {
		var out []*Event
		for {
			select {
			case ev := <-sub.C:
				if ev.Kind == EvBabysit {
					if wf, _ := ev.Data["woke_from"].(string); wf != "" {
						out = append(out, ev)
					}
				}
			default:
				return out
			}
		}
	}
	return drain, func() { be.s.Hub.Unsubscribe(sub) }
}

// TestBabysitWaitKindClassificationAndPersistence verifies that setState /
// setStateKind populate structured wait_kind accurately across every wait
// category and enforce non-wakeable precedence over ambiguous text.
func TestBabysitWaitKindClassificationAndPersistence(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	be.start(pr)
	b := be.babysit()

	cases := []struct {
		name     string
		state    string
		wait     string
		wantKind string
	}{
		{"runner grace", BabysitWatching, runnerWaitPrefix + "Robin to come online to take the next round", WaitKindRunner},
		{"runner stranded", BabysitNeedsPerson, "round 1 needs a person (no live session): no runner of Robin is online", WaitKindRunner},
		{"audit hold", BabysitNeedsPerson, "audit #4 has 1 finding marked fixed by an agent without a verifying follow-up audit (4.1)", WaitKindAudit},
		{"audit waiting", BabysitWaitingReview, "waiting for audit #4 to finish", WaitKindAudit},
		{"cooldown verify", BabysitWatching, verifyAuditCooldownWait, WaitKindCooldown},
		{"cooldown limit", BabysitWatching, "Robin's usage limit stopped the last round, which doesn't count; the next goes after 17:00 UTC", WaitKindCooldown},
		{"person comments", BabysitNeedsPerson, "1 review comment waits for a person: c1", WaitKindPerson},
		{"person changes", BabysitNeedsPerson, "carol asked for changes", WaitKindPerson},
		{"person outside", BabysitNeedsPerson, "from outside; waiting for a person to approve it", WaitKindPerson},
		{"protected approval", BabysitNeedsPerson, "round 1's change to protected files (.github/ci.yml) waits for your approval: weakens check", WaitKindProtected},
		{"protected refusal", BabysitNeedsPerson, "round 1's fix changes protected files (.github/ci.yml), which a round may not push", WaitKindProtected},
		{"park question", BabysitNeedsPerson, parkWait + "Should we keep legacy behavior?", WaitKindPark},
		{"resting", BabysitResting, restWait + "CI broken; it tries again at 2026-12-09 00:00 UTC", WaitKindPark},
		{"review gate", BabysitNeedsPerson, "review gate: waiting for an approval", WaitKindReviewGate},
		{"working", BabysitWorking, "round 1: an agent is on it (job #1)", WaitKindNone},
		{"ready", BabysitReady, "ready for a person to merge", WaitKindNone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be.s.setState(be.ctx, b, pr, tc.state, tc.wait)
			got := be.babysit()
			if got.WaitKind != tc.wantKind {
				t.Fatalf("setState(%q, %q): wait_kind = %q, want %q", tc.state, tc.wait, got.WaitKind, tc.wantKind)
			}
			b = got
		})
	}

	// Defense in depth: even if a caller passes WaitKindRunner with protected/park/person text,
	// setStateKind refuses to classify forbidden text as a transient wakeable kind.
	for _, forbidden := range []struct {
		wait     string
		wantKind string
	}{
		{parkWait + "needs decision", WaitKindPark},
		{"review gate: blocked", WaitKindReviewGate},
		{"alice asked for changes", WaitKindPerson},
		{"round 1's change to protected files (.github/ci.yml) waits for your approval", WaitKindProtected},
	} {
		be.s.setStateKind(be.ctx, b, pr, BabysitNeedsPerson, WaitKindRunner, forbidden.wait)
		got := be.babysit()
		if got.WaitKind != forbidden.wantKind {
			t.Fatalf("defense-in-depth failed for %q: wait_kind = %q, want %q", forbidden.wait, got.WaitKind, forbidden.wantKind)
		}
		b = got
	}
}

// TestBabysitRunnerOnlineWake verifies deterministic waking of WaitKindRunner
// waits (both watching-grace and needs_person stranded handovers) on runner
// poll resume and CLI sign-in, without waiting for periodic sweeps or calling
// the Opus assessor.
func TestBabysitRunnerOnlineWake(t *testing.T) {
	t.Run("watching runner grace wakes immediately on runner poll resume", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		yes := true
		box := be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		// Advance past runnerOnlineFor without running CheckRunners so DB online=1
		// while last_seen_at is stale (the real-world poll-resume path).
		be.online, be.away = false, true
		be.setClock(be.clockNow().Add(2 * time.Minute))
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitWatching || b.WaitKind != WaitKindRunner || len(be.jobs()) != 0 {
			t.Fatalf("expected watching WaitKindRunner before poll resume, got state=%q kind=%q wait=%q jobs=%d", b.State, b.WaitKind, b.Wait, len(be.jobs()))
		}

		drain, cleanup := be.watchWakeEvents()
		defer cleanup()

		// Runner resumes polling: must deterministically wake and dispatch round 1
		// WITHOUT calling be.step() or CheckBabysits().
		be.setClock(be.clockNow().Add(time.Minute))
		zero := 0.0
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: &zero}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()

		b = be.babysit()
		if b.State != BabysitWorking || len(b.Rounds) != 1 || b.Rounds[0].To != "runner" || len(be.jobs()) != 1 {
			t.Fatalf("expected immediate wake and round 1 dispatch on poll resume, got state=%q kind=%q wait=%q jobs=%d rounds=%+v",
				b.State, b.WaitKind, b.Wait, len(be.jobs()), b.Rounds)
		}
		if b.Rounds[0].Assessor {
			t.Fatalf("runner wake must dispatch normal round, not Opus assessor: %+v", b.Rounds[0])
		}
		wakes := drain()
		if len(wakes) != 1 || wakes[0].Data["woke_from"] != WaitKindRunner {
			t.Fatalf("expected 1 EvBabysit wake event from runner, got %d (%+v)", len(wakes), wakes)
		}
	})

	t.Run("needs_person stranded runner wait wakes on runner online and CLI sign-in", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		no := false
		box := be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}}
		})
		// Start without a live session (automation/armed PR) so handover is stranded.
		if _, err := be.s.startBabysit(be.ctx, SystemActor(), pr, be.admin.User.ID, 0, "", "automation", false, false); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.ci("7777777aaaa", CheckFailed)
		// Wait past runner grace so round 1 hands over to needs_person with WaitKindRunner.
		be.setClock(be.clockNow().Add(babysitRunnerGrace + time.Minute))
		zero := 0.0
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: &zero}); err != nil {
			t.Fatal(err)
		}
		be.step()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || b.WaitKind != WaitKindRunner || len(b.Rounds) != 1 {
			t.Fatalf("expected needs_person WaitKindRunner after grace, got state=%q kind=%q wait=%q rounds=%+v",
				b.State, b.WaitKind, b.Wait, b.Rounds)
		}

		// Polling while Claude is STILL signed out must NOT wake it.
		be.setClock(be.clockNow().Add(time.Minute))
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: &zero, CLIs: &[]RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if b = be.babysit(); b.State != BabysitNeedsPerson || len(be.jobs()) != 0 {
			t.Fatalf("signed-out runner poll must not wake babysit: state=%q jobs=%d", b.State, len(be.jobs()))
		}

		// Watchdog after 7h must NOT burn Opus assessor on WaitKindRunner.
		be.setClock(be.clockNow().Add(babysitStaleAfter + time.Hour))
		be.revive()
		if b = be.babysit(); len(b.Rounds) != 1 || len(be.jobs()) != 0 {
			t.Fatalf("watchdog must not spawn assessor on WaitKindRunner: rounds=%d jobs=%d", len(b.Rounds), len(be.jobs()))
		}

		drain, cleanup := be.watchWakeEvents()
		defer cleanup()

		// Runner polls with Claude signed in: deterministically wakes and dispatches round 2 at base rung!
		yes := true
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: &zero, CLIs: &[]RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()

		b = be.babysit()
		if b.State != BabysitWorking || len(b.Rounds) != 2 || b.Rounds[1].To != "runner" || len(be.jobs()) != 1 {
			t.Fatalf("expected deterministic wake on CLI sign-in, got state=%q kind=%q wait=%q jobs=%d rounds=%+v",
				b.State, b.WaitKind, b.Wait, len(be.jobs()), b.Rounds)
		}
		if b.Rounds[1].Assessor || b.Rounds[1].Model == escalateModel {
			t.Fatalf("recovered round must not escalate to assessor/opus: %+v", b.Rounds[1])
		}
		wakes := drain()
		if len(wakes) != 1 || wakes[0].Old != BabysitNeedsPerson || wakes[0].New != BabysitWatching || wakes[0].Data["woke_from"] != WaitKindRunner {
			t.Fatalf("expected 1 EvBabysit wake transition needs_person->watching, got %+v", wakes)
		}
	})
}

// TestBabysitAuditSettledWake verifies that a babysit parked in needs_person
// with WaitKindAudit wakes deterministically when EvCodeAudit settles for that
// PR, ignores audits on other PRs or non-settling transitions, and clears the
// hold without calling the Opus assessor.
func TestBabysitAuditSettledWake(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// First audit finds a high-severity defect.
	be.endAudit(box, "done", [2]string{"high", "Missing auth check"})
	firstID := be.auditID()

	// Push fix head, mark finding fixed as an agent, report green CI.
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("8888888bbbb")
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed in 8888888",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)

	// Verifying audit #2 is queued for PR #7; park babysit in needs_person with WaitKindAudit
	// (simulating the stuck audit hold state before audit #2 finishes).
	secondID := be.auditID()
	if secondID <= firstID {
		t.Fatalf("expected verifying follow-up audit queued, first=%d latest=%d", firstID, secondID)
	}
	b := be.babysit()
	be.s.setStateKind(be.ctx, b, be.pr(7), BabysitNeedsPerson, WaitKindAudit,
		fmt.Sprintf("audit #%d has 1 finding marked fixed by an agent without a verifying follow-up audit (%d.1)", firstID, firstID))
	if got := be.babysit(); got.State != BabysitNeedsPerson || got.WaitKind != WaitKindAudit {
		t.Fatalf("setup failed: state=%q kind=%q", got.State, got.WaitKind)
	}

	drain, cleanup := be.watchWakeEvents()
	defer cleanup()

	// 1. An audit settling on a DIFFERENT PR must NOT wake PR #7.
	p8 := bsPR
	p8.Number, p8.Author, p8.HeadRef, p8.HeadSHA = 8, be.admin.User.Username, "other-pr", "9999999cccc"
	be.pullHook("opened", p8)
	be.s.Wait()
	be.drain()
	otherPR := be.pr(8)
	var otherAuditID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM code_audits WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, otherPR.ID).Scan(&otherAuditID); err != nil {
		t.Fatalf("expected audit on PR #8: %v", err)
	}
	be.s.onBabysitEvent(be.ctx, &Event{Kind: EvCodeAudit, Old: AuditRunning, New: AuditDone, Data: map[string]any{"audit": otherAuditID, "pr_id": otherPR.ID}})
	be.s.Wait()
	if got := be.babysit(); got.State != BabysitNeedsPerson || got.WaitKind != WaitKindAudit {
		t.Fatalf("audit on another PR woke PR #7: state=%q kind=%q", got.State, got.WaitKind)
	}
	if wakes := drain(); len(wakes) != 0 {
		t.Fatalf("unexpected wake event from other PR audit: %+v", wakes)
	}

	// 2. Non-settling EvCodeAudit (queued -> running) on PR #7 must NOT wake needs_person.
	be.s.onBabysitEvent(be.ctx, &Event{Kind: EvCodeAudit, Old: AuditQueued, New: AuditRunning, Data: map[string]any{"audit": secondID, "pr_id": pr.ID}})
	be.s.Wait()
	if wakes := drain(); len(wakes) != 0 {
		t.Fatalf("non-settling audit event woke babysit: %+v", wakes)
	}

	// 3. Re-put PR #7 in needs_person WaitKindAudit (in case nudge stepped it) and finish audit #2 cleanly.
	b = be.babysit()
	be.s.setStateKind(be.ctx, b, be.pr(7), BabysitNeedsPerson, WaitKindAudit,
		fmt.Sprintf("audit #%d has 1 finding marked fixed by an agent without a verifying follow-up audit (%d.1)", firstID, firstID))
	drain()

	// Finish verifying audit #2 via runner job -> emits EvCodeAudit(AuditDone) -> deterministically wakes PR #7!
	be.endAudit(box, "done")
	be.s.Wait()

	wakes := drain()
	if len(wakes) != 1 || wakes[0].Old != BabysitNeedsPerson || wakes[0].New != BabysitWatching || wakes[0].Data["woke_from"] != WaitKindAudit {
		t.Fatalf("expected 1 EvBabysit wake transition from audit, got %d (%+v)", len(wakes), wakes)
	}
	if got := be.babysit(); got.State == BabysitNeedsPerson {
		t.Fatalf("PR #7 remained in needs_person after verifying audit settled: state=%q kind=%q wait=%q", got.State, got.WaitKind, got.Wait)
	}
	if len(be.jobs()) != 0 {
		t.Fatalf("audit-settled wake must not spawn an Opus assessor round: jobs=%v", be.jobs())
	}
}

// TestBabysitCooldownExpiryWake verifies that WaitKindCooldown (usage limit
// backoff and verifying audit retry cooldown) does not wake early and wakes
// deterministically once the cooldown expires.
func TestBabysitCooldownExpiryWake(t *testing.T) {
	t.Run("usage limit cooldown wakes on expiry", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected round 1 job, got %+v", b)
		}
		msg := "claude reported an error: You've hit your weekly limit · resets 5pm (UTC)"
		reset, ok := limitResetIn(msg, be.clockNow())
		if !ok {
			t.Fatal("failed to parse reset time")
		}
		be.failWith(b.JobID, msg)
		b = be.babysit()
		if b.State != BabysitWatching || b.WaitKind != WaitKindCooldown {
			t.Fatalf("expected watching WaitKindCooldown after usage limit, got state=%q kind=%q wait=%q", b.State, b.WaitKind, b.Wait)
		}

		drain, cleanup := be.watchWakeEvents()
		defer cleanup()

		// Before expiry: wakeExpiredCooldowns must NOT wake.
		be.setClock(reset.Add(-time.Minute))
		be.runnerOnline()
		be.s.wakeExpiredCooldowns(be.ctx)
		be.s.Wait()
		if wakes := drain(); len(wakes) != 0 {
			t.Fatalf("woke cooldown before expiry: %+v", wakes)
		}
		if len(be.jobs()) != 1 {
			t.Fatalf("dispatched round before cooldown expiry: jobs=%d", len(be.jobs()))
		}

		// After expiry: wakeExpiredCooldowns wakes deterministically and dispatches the retry round.
		be.setClock(reset.Add(time.Minute))
		be.runnerOnline()
		be.s.wakeExpiredCooldowns(be.ctx)
		be.s.Wait()
		wakes := drain()
		if len(wakes) != 1 || wakes[0].Data["woke_from"] != WaitKindCooldown {
			t.Fatalf("expected 1 cooldown wake event, got %d (%+v)", len(wakes), wakes)
		}
		if b = be.babysit(); b.State != BabysitWorking || len(be.jobs()) != 2 {
			t.Fatalf("expected round dispatched after cooldown expiry, got state=%q jobs=%d", b.State, len(be.jobs()))
		}
	})

	t.Run("verifying audit retry cooldown wakes on expiry", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		box := be.auditBox()
		be.auditOn()
		pr := be.openMine()
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.start(be.pr(7))

		be.endAudit(box, "done", [2]string{"high", "Carried bug"})
		firstID := be.auditID()
		be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:77' WHERE id = %d`, firstID))
		be.setClock(be.clockNow().Add(time.Minute))
		be.pushMine("8888888bbbb")
		agentActor := *be.admin
		agentActor.Agent = "anthropic/sonnet"
		if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
			IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed",
		}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.ci("8888888bbbb", CheckSuccess)
		secondID := be.auditID()
		be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, secondID))
		be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditLimited, be.s.nowMS(), secondID))
		be.step()

		b := be.babysit()
		if b.State != BabysitWatching || b.WaitKind != WaitKindCooldown {
			t.Fatalf("expected watching WaitKindCooldown during verify retry cooldown, got state=%q kind=%q wait=%q", b.State, b.WaitKind, b.Wait)
		}

		drain, cleanup := be.watchWakeEvents()
		defer cleanup()

		// Before cooldown expires: no wake, no retry audit.
		be.setClock(be.clockNow().Add(verifyAuditRetryCooldown - time.Minute))
		be.s.reviveStaleBabysits(be.ctx)
		be.s.Wait()
		if wakes := drain(); len(wakes) != 0 || len(be.audits()) != 2 {
			t.Fatalf("woke verify cooldown early: wakes=%d audits=%v", len(wakes), be.audits())
		}

		// After cooldown expires: reviveStaleBabysits wakes deterministically and queues retry audit #3.
		be.setClock(be.clockNow().Add(2 * time.Minute))
		be.s.reviveStaleBabysits(be.ctx)
		be.s.Wait()
		if wakes := drain(); len(wakes) != 1 || wakes[0].Data["woke_from"] != WaitKindCooldown {
			t.Fatalf("expected 1 verify-cooldown wake event, got %d (%+v)", len(wakes), wakes)
		}
		if got := be.audits(); len(got) != 3 {
			t.Fatalf("expected verifying retry audit #3 after cooldown wake, got %v", got)
		}
	})
}

// TestBabysitWakeOncePerEventAndLoopPrevention verifies both:
//  1. At most one wake per underlying event (replaying an event is a no-op).
//  2. Park/wake oscillation loops are blocked (WP-1013, WP-2057): if a woken
//     needs_person babysit re-enters needs_person on the same (head, round, kind)
//     without making progress, further wake events do not oscillate it until
//     a new commit arrives or a person manually resumes it.
func TestBabysitWakeOncePerEventAndLoopPrevention(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	if _, err := be.s.startBabysit(be.ctx, SystemActor(), pr, be.admin.User.ID, 0, "", "automation", false, false); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	// Seed a needs_person WaitKindAudit babysit on head 7777777aaaa.
	b := be.babysit()
	be.s.setStateKind(be.ctx, b, pr, BabysitNeedsPerson, WaitKindAudit,
		"audit #1 has 1 finding marked fixed by an agent without a verifying follow-up audit (1.1)")

	drain, cleanup := be.watchWakeEvents()
	defer cleanup()

	// 1. First wake for audit #99 succeeds once.
	unlock := be.s.babysitLocks.lock(pr.ID)
	woke1 := be.s.wakeBabysitLocked(be.ctx, be.babysit(), pr, WaitKindAudit, "audit:7777777aaaa:0:99", "audit:99:done", "woken: audit #99 done")
	unlock()
	if !woke1 {
		t.Fatal("first wake should succeed")
	}
	if wakes := drain(); len(wakes) != 1 {
		t.Fatalf("expected 1 wake event, got %d", len(wakes))
	}

	// Simulate the babysit re-entering needs_person WaitKindAudit on the SAME
	// head and round with NO progress (e.g., audit hold still applies).
	b = be.babysit()
	be.s.setStateKind(be.ctx, b, pr, BabysitNeedsPerson, WaitKindAudit,
		"audit #1 has 1 finding marked fixed by an agent without a verifying follow-up audit (1.1)")

	// 2. Replaying the exact same event key MUST NOT wake again.
	unlock = be.s.babysitLocks.lock(pr.ID)
	wokeReplay := be.s.wakeBabysitLocked(be.ctx, be.babysit(), pr, WaitKindAudit, "audit:7777777aaaa:0:99", "audit:99:done", "woken: audit #99 done")
	unlock()
	if wokeReplay {
		t.Fatal("replayed event must not wake babysit a second time")
	}

	// 3. Even a DIFFERENT event key on the same progress fingerprint (e.g.
	// "settled" arriving right after "done" when the PR re-parked with zero
	// progress) MUST NOT cause a park/wake oscillation loop.
	unlock = be.s.babysitLocks.lock(pr.ID)
	wokeOscillate := be.s.wakeBabysitLocked(be.ctx, be.babysit(), pr, WaitKindAudit, "audit:7777777aaaa:0:99", "audit:99:settled", "woken: audit #99 settled")
	unlock()
	if wokeOscillate {
		t.Fatal("oscillation loop guard must block repeated needs_person wakes with zero progress")
	}
	if wakes := drain(); len(wakes) != 0 {
		t.Fatalf("expected 0 extra wake events on replay/oscillation, got %d", len(wakes))
	}

	// 4. Same check for runner oscillation: wake -> re-park on same (head, round)
	// -> second runner-online event with new timestamp must NOT oscillate.
	b = be.babysit()
	be.s.setStateKind(be.ctx, b, pr, BabysitNeedsPerson, WaitKindRunner,
		"round 0 needs a person (no live session): no runner of Robin is online")
	unlock = be.s.babysitLocks.lock(pr.ID)
	wokeRunner1 := be.s.wakeBabysitLocked(be.ctx, be.babysit(), pr, WaitKindRunner, "runner:7777777aaaa:0", "runner:1:1000", "woken: runner online")
	unlock()
	if !wokeRunner1 {
		t.Fatal("first runner wake should succeed")
	}
	drain()

	b = be.babysit()
	be.s.setStateKind(be.ctx, b, pr, BabysitNeedsPerson, WaitKindRunner,
		"round 0 needs a person (no live session): no runner of Robin is online")
	unlock = be.s.babysitLocks.lock(pr.ID)
	wokeRunner2 := be.s.wakeBabysitLocked(be.ctx, be.babysit(), pr, WaitKindRunner, "runner:7777777aaaa:0", "runner:1:2000", "woken: runner online")
	unlock()
	if wokeRunner2 {
		t.Fatal("runner flap oscillation loop must be blocked when round/head did not advance")
	}
	if wakes := drain(); len(wakes) != 0 {
		t.Fatalf("expected 0 wake events on runner oscillation, got %d", len(wakes))
	}

	// 5. After manual resume (StartBabysit), wake_event is cleared so future
	// transient waits can wake cleanly again.
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	b = be.babysit()
	be.s.setStateKind(be.ctx, b, pr, BabysitNeedsPerson, WaitKindRunner,
		"round 0 needs a person (no live session): no runner of Robin is online")
	unlock = be.s.babysitLocks.lock(pr.ID)
	wokeAfterResume := be.s.wakeBabysitLocked(be.ctx, be.babysit(), pr, WaitKindRunner, "runner:7777777aaaa:0", "runner:1:3000", "woken: runner online")
	unlock()
	if !wokeAfterResume {
		t.Fatal("expected wake to succeed after manual StartBabysit cleared wake_event")
	}
}

// TestBabysitNeverAutoWakesHumanProtectedParkedOrReviewGate enforces the hard
// safety invariant (WP-ADR138, WP-ADR169, WP-2238): person, park, review_gate,
// asked-for-changes, and protected-file waits are NEVER auto-woken by runner
// online events, audit settled events, cooldown expiry sweeps, or the watchdog
// — including defense-in-depth if wait_kind is tampered in the database.
func TestBabysitNeverAutoWakesHumanProtectedParkedOrReviewGate(t *testing.T) {
	cases := []struct {
		name           string
		state          string
		waitKind       string
		wait           string
		tamperKind     string // optional DB tamper to prove defense-in-depth
		setupProtected bool
	}{
		{"person review comments", BabysitNeedsPerson, WaitKindPerson, "1 review comment waits for a person: c1", "", false},
		{"person asked for changes", BabysitNeedsPerson, WaitKindPerson, "carol asked for changes", "", false},
		{"person outside PR", BabysitNeedsPerson, WaitKindPerson, "from outside; waiting for a person to approve it", "", false},
		{"person missing CI run", BabysitNeedsPerson, WaitKindPerson, noCIRunWait + "7777777 in 1h", "", false},
		{"person merge refused", BabysitNeedsPerson, WaitKindPerson, mergeFailedNote + "branch protection", "", false},
		{"park assessor question", BabysitNeedsPerson, WaitKindPark, parkWait + "Should we drop v1?", "", false},
		{"park waiting on request", BabysitNeedsPerson, WaitKindPark, parkWait + "R-12, asked already", "", false},
		{"park resting", BabysitResting, WaitKindPark, restWait + "external CI outage; it tries again at 2026-12-09 00:00 UTC", "", false},
		{"review gate", BabysitNeedsPerson, WaitKindReviewGate, "review gate: 1 approval required", "", false},
		{"protected handoff", BabysitNeedsPerson, WaitKindProtected, "round 1's fix changes protected files (.github/ci.yml), which a round may not push", "", false},
		{"protected held approval", BabysitNeedsPerson, WaitKindProtected, "round 1's change to protected files (.github/ci.yml) waits for your approval: weakens CI", "", true},
		{"defense-in-depth tampered park", BabysitNeedsPerson, WaitKindPark, parkWait + "Should we drop v1?", WaitKindRunner, false},
		{"defense-in-depth tampered review_gate", BabysitNeedsPerson, WaitKindReviewGate, "review gate: blocked", WaitKindAudit, false},
		{"defense-in-depth tampered asked for changes", BabysitNeedsPerson, WaitKindPerson, "bob asked for changes", WaitKindCooldown, false},
		{"defense-in-depth tampered protected", BabysitNeedsPerson, WaitKindProtected, "round 1's change to protected files (.github/ci.yml) waits for your approval", WaitKindRunner, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			yes := true
			box := be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			})
			pr := be.open()
			if _, err := be.s.startBabysit(be.ctx, SystemActor(), pr, be.admin.User.ID, 0, "", "automation", false, false); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			b := be.babysit()
			be.s.setStateKind(be.ctx, b, pr, tc.state, tc.waitKind, tc.wait)
			if tc.setupProtected {
				// Also attach an active heldAsked edit on this head (ADR138/ADR169).
				be.exec(`UPDATE babysits SET rounds = '[{"n":1,"sha":"7777777aaaa","to":"runner","held":{"files":[".github/ci.yml"],"patch":"diff","state":"asked","why":"weakens CI","request":99}}]' WHERE id = ` + itoa64(b.ID))
			}
			// Set an already-expired limited_until so cooldown sweeps would try to
			// wake if wait_kind/guardrails were broken.
			be.exec(fmt.Sprintf(`UPDATE babysits SET limited_until = %d WHERE id = %d`, be.s.nowMS()-60_000, b.ID))
			if tc.tamperKind != "" {
				be.exec(fmt.Sprintf(`UPDATE babysits SET wait_kind = '%s' WHERE id = %d`, tc.tamperKind, b.ID))
			}

			drain, cleanup := be.watchWakeEvents()
			defer cleanup()

			// 1. Fire runner-online event + runner poll resume.
			be.s.onBabysitEvent(be.ctx, &Event{
				Kind:   EvRunnerStatus,
				UserID: be.admin.User.ID,
				At:     be.clockNow(),
				Data:   map[string]any{"runner": box.ID, "name": box.Name, "owner": be.admin.User.ID, "online": true},
			})
			be.s.Wait()

			// 2. Fire EvCodeAudit settled for this PR.
			be.s.wakeAuditBabysit(be.ctx, pr.ID, 42, AuditDone)

			// 3. Run cooldown expiry sweep.
			be.s.wakeExpiredCooldowns(be.ctx)

			// 4. Directly attempt wakeBabysitLocked for every transient kind.
			unlock := be.s.babysitLocks.lock(pr.ID)
			for _, kind := range []string{WaitKindRunner, WaitKindAudit, WaitKindCooldown} {
				if be.s.wakeBabysitLocked(be.ctx, be.babysit(), pr, kind, kind+":7777777aaaa:0", kind+":direct:1", "woken") {
					t.Fatalf("wakeBabysitLocked(%q) unlawfully woke %s", kind, tc.name)
				}
			}
			unlock()

			if wakes := drain(); len(wakes) != 0 {
				t.Fatalf("unlawfully emitted %d wake event(s) for %s: %+v", len(wakes), tc.name, wakes)
			}
			after := be.babysit()
			if after.State != tc.state {
				t.Fatalf("state changed for %s: got %q, want %q (wait=%q)", tc.name, after.State, tc.state, after.Wait)
			}
			if len(be.jobs()) != 0 {
				t.Fatalf("jobs spawned for %s: %v", tc.name, be.jobs())
			}

			// 5. Watchdog after 7h must also leave non-comment person/park/protected/review_gate alone
			// without spawning an agent round.
			if !strings.Contains(tc.wait, personCommentsWait) {
				be.rested(babysitStaleAfter + time.Hour)
				be.revive()
				if len(be.jobs()) != 0 {
					t.Fatalf("watchdog spawned a round for %s: jobs=%v", tc.name, be.jobs())
				}
			}
		})
	}
}
