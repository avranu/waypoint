package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// watchBabysitEvents subscribes to the Hub for admin and returns a drain func
// that returns all EvBabysit events emitted since the last drain.
func (be *bsEnv) watchBabysitEvents() (drain func() []*Event, cleanup func()) {
	sub := be.s.Hub.Subscribe(be.admin.User.ID)
	drain = func() []*Event {
		var out []*Event
		for {
			select {
			case ev := <-sub.C:
				if ev.Kind == EvBabysit {
					out = append(out, ev)
				}
			default:
				return out
			}
		}
	}
	return drain, func() { be.s.Hub.Unsubscribe(sub) }
}

func wakeEventsOnly(evs []*Event) []*Event {
	var out []*Event
	for _, ev := range evs {
		if wf, _ := ev.Data["woke_from"].(string); wf != "" {
			out = append(out, ev)
		}
	}
	return out
}

// TestBabysitWaitKindClassificationAndPersistence verifies that setState /
// setStateKind populate structured wait_kind accurately across every wait
// category, persist wait_kind updates even when state and wait text are
// unchanged, and enforce non-wakeable precedence over forbidden text (WP-2238).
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
		{"audit verifying waiting", BabysitWatching, verifyAuditWaitingWait, WaitKindAudit},
		{"cooldown verify fallback", BabysitWatching, verifyAuditCooldownWait, WaitKindCooldown},
		{"cooldown verify quota WP-2337", BabysitWatching, "its follow-up audit ran out of model quota; Waypoint retries it at 15:00 UTC, try 1 of 4", WaitKindCooldown},
		{"cooldown limit", BabysitWatching, "Robin's usage limit stopped the last round, which doesn't count; the next goes after 17:00 UTC", WaitKindCooldown},
		{"person comments", BabysitNeedsPerson, "1 review comment waits for a person: c1", WaitKindPerson},
		{"person changes", BabysitNeedsPerson, "carol asked for changes", WaitKindPerson},
		{"person outside", BabysitNeedsPerson, "from outside; waiting for a person to approve it", WaitKindPerson},
		{"person merge refused", BabysitNeedsPerson, mergeFailedNote + "branch protection", WaitKindPerson},
		{"person draft", BabysitNeedsPerson, reasonDraft, WaitKindPerson},
		{"person drift stop", BabysitNeedsPerson, driftStopReason + "drifted", WaitKindPerson},
		{"person stack closed", BabysitNeedsPerson, stackClosedPrefix, WaitKindPerson},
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

	// Updating wait_kind while keeping identical state and wait text must persist.
	be.s.setStateKind(be.ctx, b, pr, BabysitWatching, WaitKindNone, "custom wait text")
	b = be.babysit()
	if b.WaitKind != WaitKindNone {
		t.Fatalf("expected empty wait_kind, got %q", b.WaitKind)
	}
	be.s.setStateKind(be.ctx, b, pr, BabysitWatching, WaitKindAudit, "custom wait text")
	b = be.babysit()
	if b.WaitKind != WaitKindAudit {
		t.Fatalf("expected updated wait_kind=%q on identical text, got %q", WaitKindAudit, b.WaitKind)
	}

	// Defense in depth: even if a caller passes WaitKindRunner with
	// protected/park/person/review_gate text, setStateKind refuses to classify
	// forbidden text as a transient wakeable kind.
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
// the Opus assessor (WP-2238).
func TestBabysitRunnerOnlineWake(t *testing.T) {
	t.Run("watching runner grace wakes immediately on stale-heartbeat poll resume", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		yes := true
		box := be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		// Advance past runnerOnlineFor without running CheckRunners so DB online=1
		// while last_seen_at is stale.
		be.setClock(be.clockNow().Add(2 * time.Minute))
		be.online, be.away = false, true
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitWatching || b.WaitKind != WaitKindRunner {
			t.Fatalf("expected watching+runner wait, got state=%q wait_kind=%q wait=%q", b.State, b.WaitKind, b.Wait)
		}
		if len(be.jobs()) != 0 {
			t.Fatalf("expected 0 jobs while runner offline, got %d", len(be.jobs()))
		}

		drain, cleanup := be.watchBabysitEvents()
		defer cleanup()

		// Runner resumes polling: must wake deterministically without CheckBabysits.
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: ptr(0.0)}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		b = be.babysit()
		if b.State != BabysitWorking || len(be.jobs()) != 1 || b.Rounds[0].To != "runner" {
			t.Fatalf("expected runner poll resume to wake and dispatch round, got state=%q wait_kind=%q wait=%q jobs=%d rounds=%+v",
				b.State, b.WaitKind, b.Wait, len(be.jobs()), b.Rounds)
		}
		if b.Rounds[0].Assessor || b.Rounds[0].Model == escalateModel {
			t.Fatalf("runner wake must dispatch base rung, not assessor/opus: %+v", b.Rounds[0])
		}
		evs := drain()
		wakes := wakeEventsOnly(evs)
		if len(wakes) != 1 || wakes[0].Data["woke_from"] != WaitKindRunner || wakes[0].New != BabysitWorking {
			t.Fatalf("expected 1 clean EvBabysit (watching->working, woke_from=runner), got wakes=%+v all=%+v", wakes, evs)
		}
	})

	t.Run("needs_person stranded handover wakes immediately when CLI signs in on poll", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		no, yes := false, true
		box := be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}}
		})
		// Automation-started babysit with no live session so it enters stranded
		// needs_person once grace expires.
		if _, err := be.s.startBabysit(be.ctx, SystemActor(), pr, be.admin.User.ID, 0, "", "automation", false, false); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.ci("7777777aaaa", CheckFailed)
		be.setClock(be.clockNow().Add(babysitRunnerGrace + time.Minute))
		// Keep runner online but still signed out so grace expires into needs_person.
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: ptr(0.0), CLIs: &[]RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || b.WaitKind != WaitKindRunner || len(b.Rounds) != 1 || !b.Rounds[0].Recoverable {
			t.Fatalf("expected needs_person+runner recoverable handover, got state=%q wait_kind=%q wait=%q rounds=%+v",
				b.State, b.WaitKind, b.Wait, b.Rounds)
		}

		drain, cleanup := be.watchBabysitEvents()
		defer cleanup()

		// Another signed-out poll must NOT wake or emit events.
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: ptr(0.0), CLIs: &[]RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if b = be.babysit(); b.State != BabysitNeedsPerson || len(be.jobs()) != 0 {
			t.Fatalf("signed-out runner must not wake babysit: state=%q jobs=%d", b.State, len(be.jobs()))
		}
		if evs := drain(); len(evs) != 0 {
			t.Fatalf("expected 0 EvBabysit for signed-out poll, got %+v", evs)
		}

		// Now CLI signs in on poll: wakes deterministically without CheckBabysits.
		be.setClock(be.clockNow().Add(5 * time.Second))
		if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: box.ID, Wait: ptr(0.0), CLIs: &[]RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		b = be.babysit()
		if b.State != BabysitWorking || len(be.jobs()) != 1 || len(b.Rounds) != 2 || b.Rounds[1].To != "runner" {
			t.Fatalf("expected CLI sign-in poll to wake and dispatch round 2, got state=%q wait_kind=%q jobs=%d rounds=%+v",
				b.State, b.WaitKind, len(be.jobs()), b.Rounds)
		}
		if b.Rounds[1].Assessor || b.Rounds[1].Model == escalateModel {
			t.Fatalf("recovered round must not escalate to assessor/opus: %+v", b.Rounds[1])
		}
		evs := drain()
		wakes := wakeEventsOnly(evs)
		if len(wakes) != 1 || wakes[0].Old != BabysitNeedsPerson || wakes[0].New != BabysitWorking || wakes[0].Data["woke_from"] != WaitKindRunner {
			t.Fatalf("expected 1 direct needs_person->working EvBabysit with woke_from=runner, got wakes=%+v all=%+v", wakes, evs)
		}
	})

	t.Run("runner online never races an active live session", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.start(pr) // has live session
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitNeedsPerson || b.WaitKind != WaitKindRunner || len(b.Rounds) != 1 {
			t.Fatalf("expected needs_person+runner handover to live session, got %+v", b)
		}
		// Runner comes online while session is still live: must NOT race it.
		be.runnerOnline()
		be.s.Wait()
		if b = be.babysit(); len(be.jobs()) != 0 || len(b.Rounds) != 1 || b.State != BabysitNeedsPerson {
			t.Fatalf("runner wake raced live session: state=%q jobs=%d rounds=%+v", b.State, len(be.jobs()), b.Rounds)
		}
	})
}

// TestBabysitAuditSettledWake verifies deterministic waking of WaitKindAudit
// waits on EvCodeAudit transitions for that PR, ignoring other PRs and
// non-settling transitions, with zero oscillation when an audit leaves the PR
// held or retries are exhausted (WP-2238).
func TestBabysitAuditSettledWake(t *testing.T) {
	setupAuditWait := func(t *testing.T, prArmed bool) (*bsEnv, *PullRequest, int64) {
		t.Helper()
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.auditBox()
		be.auditOn()
		pr := be.open()
		if !prArmed {
			be.disarm(pr.Number)
		}
		be.start(pr)
		// Clear any auto-queued PR audit from open() so we control exact audit state.
		if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM code_audits WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		// Insert an earlier audit on head1 with a high finding marked fixed by an agent
		// BEFORE CI passes, so readiness evaluates the unverified-fix audit hold.
		now := be.s.nowMS()
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead1111', 'main', 'oldhead1111', ?, ?, ?, 'cursor/grok-4.7-high', ?, 'review-round:77', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, pr.Number, AuditDone, DefaultAuditInstructions, be.admin.User.ID, now-60000, now-50000)
		if err != nil {
			t.Fatal(err)
		}
		origID, _ := res.LastInsertId()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_by, decided_at)
			VALUES (?, 1, 'bug', 'a.go', 1, 'high', 'fix it', 'fixed', NULL, ?)`, origID, now-40000); err != nil {
			t.Fatal(err)
		}
		// Exhaust automatic verifying retries on current head so babysit parks in needs_person+audit.
		baseKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, ?, 'cursor/grok-4.7-high', ?, ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number, AuditFailed, DefaultAuditInstructions, baseKey, be.admin.User.ID, now-30000, now-20000); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= verifyAuditMaxRetries; i++ {
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
				VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, ?, 'cursor/grok-4.7-high', ?, ?, ?, '', ?, ?)`,
				be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number, AuditFailed, DefaultAuditInstructions, fmt.Sprintf("%s:verify-retry:%d", baseKey, i), be.admin.User.ID, now-15000+int64(i*1000), now-10000+int64(i*1000)); err != nil {
				t.Fatal(err)
			}
		}
		be.ci("7777777aaaa", CheckSuccess)
		be.step()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || b.WaitKind != WaitKindAudit {
			t.Fatalf("expected needs_person+audit wait, got state=%q wait_kind=%q wait=%q", b.State, b.WaitKind, b.Wait)
		}
		return be, pr, origID
	}

	t.Run("wakes deterministically when verifying audit settles clean", func(t *testing.T) {
		be, pr, _ := setupAuditWait(t, false)
		drain, cleanup := be.watchBabysitEvents()
		defer cleanup()

		// Non-settling transition (AuditRunning) must NOT wake.
		be.s.dispatch(be.ctx, SystemActor(), []*Event{{
			Kind: EvCodeAudit, ProjectID: be.p.ID, Old: AuditQueued, New: AuditRunning,
			Data: map[string]any{"audit": int64(999), "pr_id": pr.ID},
		}})
		be.s.Wait()
		if b := be.babysit(); b.State != BabysitNeedsPerson || b.WaitKind != WaitKindAudit {
			t.Fatalf("AuditRunning must not wake audit wait: %+v", b)
		}
		if evs := drain(); len(evs) != 0 {
			t.Fatalf("expected 0 EvBabysit for AuditRunning, got %+v", evs)
		}

		// AuditDone for a DIFFERENT PR must NOT wake PR #7.
		be.s.dispatch(be.ctx, SystemActor(), []*Event{{
			Kind: EvCodeAudit, ProjectID: be.p.ID, Old: AuditRunning, New: AuditDone,
			Data: map[string]any{"audit": int64(888), "pr_id": pr.ID + 999},
		}})
		be.s.Wait()
		if b := be.babysit(); b.State != BabysitNeedsPerson || b.WaitKind != WaitKindAudit {
			t.Fatalf("other PR's audit must not wake PR #7: %+v", b)
		}

		// Insert a qualifying clean verifying audit on the current head and emit EvCodeAudit(AuditDone).
		now := be.s.nowMS()
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, ?, 'cursor/grok-4.7-high', ?, 'pr-audit:manual-verify', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number, AuditDone, DefaultAuditInstructions, be.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		verifyID, _ := res.LastInsertId()
		be.s.dispatch(be.ctx, SystemActor(), []*Event{{
			Kind: EvCodeAudit, ProjectID: be.p.ID, Old: AuditRunning, New: AuditDone,
			Data: map[string]any{"audit": verifyID},
		}})
		be.s.Wait()
		b := be.babysit()
		if b.State != BabysitReady || b.WaitKind != WaitKindNone {
			t.Fatalf("expected audit settle to wake babysit into ready, got state=%q wait_kind=%q wait=%q", b.State, b.WaitKind, b.Wait)
		}
		if len(be.jobs()) != 0 {
			t.Fatalf("expected 0 assessor/runner jobs on clean verify wake, got %d", len(be.jobs()))
		}
		evs := drain()
		wakes := wakeEventsOnly(evs)
		if len(wakes) != 1 || wakes[0].Old != BabysitNeedsPerson || wakes[0].New != BabysitReady || wakes[0].Data["woke_from"] != WaitKindAudit {
			t.Fatalf("expected 1 direct needs_person->ready EvBabysit with woke_from=audit, got wakes=%+v all=%+v", wakes, evs)
		}
	})

	t.Run("no oscillation when AuditDone/findings leave PR held or retries are exhausted", func(t *testing.T) {
		be, pr, origID := setupAuditWait(t, false)
		drain, cleanup := be.watchBabysitEvents()
		defer cleanup()

		// Exhausted AuditFailed/AuditLimited must be suppressed with 0 EvBabysit.
		be.s.dispatch(be.ctx, SystemActor(), []*Event{{
			Kind: EvCodeAudit, ProjectID: be.p.ID, Old: AuditRunning, New: AuditFailed,
			Data: map[string]any{"audit": origID + 1, "pr_id": pr.ID},
		}})
		be.s.Wait()
		if evs := drain(); len(evs) != 0 {
			t.Fatalf("exhausted AuditFailed emitted spurious EvBabysit: %+v", evs)
		}

		// A weak-model AuditDone (does not qualify as verifier) or a findings
		// update on the original audit still leaves PR #7 in needs_person:
		// must NOT flip needs_person -> watching -> needs_person or emit EvBabysit!
		now := be.s.nowMS()
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, ?, 'claude/haiku', ?, 'pr-audit:weak', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number, AuditDone, DefaultAuditInstructions, be.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		weakID, _ := res.LastInsertId()
		be.s.dispatch(be.ctx, SystemActor(), []*Event{{
			Kind: EvCodeAudit, ProjectID: be.p.ID, Old: AuditRunning, New: AuditDone,
			Data: map[string]any{"audit": weakID},
		}})
		be.s.Wait()
		if b := be.babysit(); b.State != BabysitNeedsPerson || b.WaitKind != WaitKindAudit {
			t.Fatalf("weak audit should keep needs_person+audit, got state=%q wait_kind=%q wait=%q", b.State, b.WaitKind, b.Wait)
		}
		if evs := drain(); len(evs) != 0 {
			t.Fatalf("non-clearing AuditDone oscillated and emitted spurious EvBabysit: %+v", evs)
		}

		// Confirming the finding by a person and emitting Field="settled" on origID
		// STILL wakes and unblocks the PR cleanly.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audit_findings SET decided_by = ? WHERE audit_id = ?`, be.admin.User.ID, origID); err != nil {
			t.Fatal(err)
		}
		be.s.dispatch(be.ctx, SystemActor(), []*Event{{
			Kind: EvCodeAudit, ProjectID: be.p.ID, Field: "settled", Old: AuditDone, New: AuditDone,
			Data: map[string]any{"audit": origID},
		}})
		be.s.Wait()
		if b := be.babysit(); b.State != BabysitReady {
			t.Fatalf("settled event should wake babysit into ready, got state=%q wait=%q", b.State, b.Wait)
		}
		if wakes := wakeEventsOnly(drain()); len(wakes) != 1 || wakes[0].Data["woke_from"] != WaitKindAudit {
			t.Fatalf("expected 1 clean wake EvBabysit on settled, got %+v", wakes)
		}
	})
}

// TestBabysitCooldownExpiryWake verifies WaitKindCooldown waits (usage limit,
// failed verifying-audit retry, and WP-2337 quota-limited verifying-audit
// retry) never wake early and wake deterministically on expiry (WP-2238).
func TestBabysitCooldownExpiryWake(t *testing.T) {
	t.Run("usage limit cooldown wakes on expiry, not before", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		if len(jobs) != 1 {
			t.Fatalf("expected 1 round job, got %d", len(jobs))
		}
		// Finish job with a Claude usage-limit error so uncountLimitedRound sets limitedUntil.
		be.failWith(jobs[0], "claude reported an error: You've hit your usage limit")
		b := be.babysit()
		if b.State != BabysitWatching || b.WaitKind != WaitKindCooldown || b.limitedUntil <= be.s.nowMS() {
			t.Fatalf("expected watching+cooldown with limitedUntil, got state=%q wait_kind=%q wait=%q limitedUntil=%d",
				b.State, b.WaitKind, b.Wait, b.limitedUntil)
		}

		drain, cleanup := be.watchBabysitEvents()
		defer cleanup()

		// Before expiry: wakeExpiredCooldowns must NOT wake.
		be.setClock(be.clockNow().Add(limitRetry / 2))
		be.runnerOnline()
		be.s.wakeExpiredCooldowns(be.ctx)
		be.s.Wait()
		if len(be.jobs()) != 1 || len(drain()) != 0 {
			t.Fatalf("woke before usage-limit cooldown expired: jobs=%d", len(be.jobs()))
		}

		// At expiry: wakes deterministically and dispatches next round.
		be.setClock(msTime(b.limitedUntil).Add(time.Second))
		be.runnerOnline()
		be.s.reviveStaleBabysits(be.ctx)
		be.s.Wait()
		b = be.babysit()
		if b.State != BabysitWorking || len(be.jobs()) != 2 {
			t.Fatalf("expected cooldown expiry wake to dispatch round, got state=%q wait_kind=%q jobs=%d", b.State, b.WaitKind, len(be.jobs()))
		}
		if wakes := wakeEventsOnly(drain()); len(wakes) != 1 || wakes[0].Data["woke_from"] != WaitKindCooldown {
			t.Fatalf("expected 1 EvBabysit with woke_from=cooldown, got %+v", wakes)
		}
	})

	t.Run("failed and quota-limited verifying audit cooldowns respect their own timers (WP-2337)", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			auditStatus string
			waitDur     time.Duration
			earlyDur    time.Duration
		}{
			{"failed audit retry cooldown", AuditFailed, verifyAuditRetryCooldown, verifyAuditRetryCooldown / 2},
			{"quota-limited audit retry cooldown", AuditLimited, verifyLimitedRetryAfter, verifyAuditRetryCooldown + time.Minute},
		} {
			t.Run(tc.name, func(t *testing.T) {
				be := newBabysitEnv(t)
				be.runnerOnline()
				be.auditBox()
				be.auditOn()
				pr := be.openMine()
				be.disarm(pr.Number)
				be.start(pr)
				if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM code_audits WHERE pr_id = ?`, pr.ID); err != nil {
					t.Fatal(err)
				}
				now := be.s.nowMS()
				// Prior audit with agent-fixed high finding on an older head.
				res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
					VALUES (?, ?, ?, 'pr', 'oldhead1111', 'main', 'oldhead1111', ?, ?, ?, 'cursor/grok-4.7-high', ?, 'review-round:78', ?, '', ?, ?)`,
					be.p.ID, pr.ForgeID, pr.Repo, pr.ID, pr.Number, AuditDone, DefaultAuditInstructions, be.admin.User.ID, now-60000, now-50000)
				if err != nil {
					t.Fatal(err)
				}
				origID, _ := res.LastInsertId()
				if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_by, decided_at)
					VALUES (?, 1, 'bug', 'a.go', 1, 'high', 'fix it', 'fixed', NULL, ?)`, origID, now-40000); err != nil {
					t.Fatal(err)
				}
				// Canonical audit on current head failed/limited right now -> cooling down.
				baseKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
				if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
					VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, ?, 'cursor/grok-4.7-high', ?, ?, ?, '', ?, ?)`,
					be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number, tc.auditStatus, DefaultAuditInstructions, baseKey, be.admin.User.ID, now-1000, now); err != nil {
					t.Fatal(err)
				}
				be.ci("7777777aaaa", CheckSuccess)
				be.step()
				b := be.babysit()
				if b.State != BabysitWatching || b.WaitKind != WaitKindCooldown {
					t.Fatalf("expected watching+cooldown, got state=%q wait_kind=%q wait=%q", b.State, b.WaitKind, b.Wait)
				}

				// Before timer expires (for limited, even past fast verifyAuditRetryCooldown): must NOT expire.
				be.setClock(be.clockNow().Add(tc.earlyDur))
				if key, expired := be.s.cooldownExpiryKey(be.ctx, b, pr); expired {
					t.Fatalf("cooldown expired early after %s: key=%q", tc.earlyDur, key)
				}

				// Past timer: must report expired with a deterministic eventKey.
				be.setClock(msTime(now).Add(tc.waitDur + time.Minute))
				key, expired := be.s.cooldownExpiryKey(be.ctx, b, pr)
				if !expired || !strings.HasPrefix(key, "cooldown:verify:") {
					t.Fatalf("expected cooldown expiry after %s, got expired=%v key=%q", tc.waitDur, expired, key)
				}
			})
		}
	})
}

// TestBabysitWakeOncePerEventAndLoopPrevention verifies that each underlying
// event wakes at most once, park/wake oscillation on unchanged (head_sha,
// round) is blocked with zero spurious EvBabysit, and manual resume or a new
// push resets the wake_event guard (WP-1013, WP-2057, WP-2238).
func TestBabysitWakeOncePerEventAndLoopPrevention(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	if _, err := be.s.startBabysit(be.ctx, SystemActor(), pr, be.admin.User.ID, 0, "", "automation", false, false); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("7777777aaaa", CheckFailed)
	b := be.babysit()
	if b.State != BabysitNeedsPerson || b.WaitKind != WaitKindRunner {
		t.Fatalf("expected needs_person+runner, got state=%q wait_kind=%q", b.State, b.WaitKind)
	}

	drain, cleanup := be.watchBabysitEvents()
	defer cleanup()

	// 1. First wake on unchanged head/round with runner still unavailable:
	// wakeAndStepLocked stamps wake_event and calls babysitStepHeld, which keeps
	// needs_person without emitting any spurious EvBabysit oscillation.
	progressFP := fmt.Sprintf("runner:%s:%d", strings.ToLower(pr.HeadSHA), b.Round)
	unlock := be.s.babysitLocks.lock(pr.ID)
	ok1 := be.s.wakeAndStepLocked(be.ctx, b, pr, WaitKindRunner, progressFP, "runner:1:100", false)
	unlock()
	if !ok1 {
		t.Fatalf("expected first wake attempt to record and step")
	}
	if evs := drain(); len(evs) != 0 {
		t.Fatalf("non-advancing wake emitted spurious EvBabysit: %+v", evs)
	}

	// 2. Replaying the exact same eventKey is a no-op.
	b = be.babysit()
	unlock = be.s.babysitLocks.lock(pr.ID)
	okReplay := be.s.wakeAndStepLocked(be.ctx, b, pr, WaitKindRunner, progressFP, "runner:1:100", false)
	unlock()
	if okReplay {
		t.Fatalf("expected duplicate eventKey replay to be rejected")
	}

	// 3. A DIFFERENT eventKey on the SAME (head_sha, round) while still in
	// needs_person is ALSO blocked by the oscillation guard (progressFP match).
	unlock = be.s.babysitLocks.lock(pr.ID)
	okOsc := be.s.wakeAndStepLocked(be.ctx, b, pr, WaitKindRunner, progressFP, "runner:1:200", false)
	unlock()
	if okOsc {
		t.Fatalf("expected second wake on unchanged needs_person progressFP to be blocked")
	}

	// 4. Manual resume clears wake_event so a future wake can run cleanly.
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if b = be.babysit(); b.wakeEvent != "" {
		t.Fatalf("manual resume did not clear wake_event: %q", b.wakeEvent)
	}
}

// TestBabysitNeverAutoWakesHumanProtectedParkedOrReviewGate is the hard safety
// regression suite proving that person, park, resting, review_gate, asked for
// changes, and protected waits (including SQL-tampered wait_kind and 6h
// watchdog sweeps) are NEVER auto-woken (WP-ADR138, WP-ADR169, WP-2238).
func TestBabysitNeverAutoWakesHumanProtectedParkedOrReviewGate(t *testing.T) {
	cases := []struct {
		name           string
		state          string
		wait           string
		tamperWaitKind string // optional direct SQL tamper to test defense in depth
		withHeldAsked  bool
		withAuditHold  bool
	}{
		{"person review comments", BabysitNeedsPerson, "1 review comment waits for a person: c1", "", false, false},
		{"person asked for changes", BabysitNeedsPerson, "carol asked for changes", "", false, false},
		{"person outside PR", BabysitNeedsPerson, "from outside; waiting for a person to approve it", "", false, false},
		{"person merge refused", BabysitNeedsPerson, mergeFailedNote + "required status check missing", "", false, false},
		{"person draft", BabysitNeedsPerson, reasonDraft, "", false, false},
		{"person drift stop", BabysitNeedsPerson, driftStopReason + "exceeded scope", "", false, false},
		{"person stack closed", BabysitNeedsPerson, stackClosedPrefix + " (#1)", "", false, false},
		{"person waiting", BabysitNeedsPerson, "waiting for a person to confirm", "", false, false},
		{"park question", BabysitNeedsPerson, parkWait + "should we change the API?", "", false, false},
		{"resting out of merge line", BabysitResting, restWait + "waiting for dep-age gate", "", false, false},
		{"review gate", BabysitNeedsPerson, "review gate: waiting for an approval", "", false, false},
		{"protected refusal", BabysitNeedsPerson, "round 1's fix changes protected files (.github/ci.yml), which a round may not push", "", false, false},
		{"protected heldAsked", BabysitNeedsPerson, "round 1's change to protected files (.github/ci.yml) waits for your approval: weakens check", "", true, false},
		{"tampered park wait_kind=runner", BabysitNeedsPerson, parkWait + "should we proceed?", WaitKindRunner, false, false},
		{"tampered protected wait_kind=audit", BabysitNeedsPerson, "round 1's change to protected files (.github/ci.yml) waits for your approval: weakens check", WaitKindAudit, false, false},
		{"tampered review_gate wait_kind=cooldown", BabysitNeedsPerson, "review gate: audit #3 found something", WaitKindCooldown, false, false},
		{"tampered asked_for_changes wait_kind=runner", BabysitNeedsPerson, "bob asked for changes", WaitKindRunner, false, false},
		{"unverified-fix audit in 6h watchdog", BabysitNeedsPerson, "audit #5 has 1 finding marked fixed by an agent without a verifying follow-up audit (5.1)", "", false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			pr := be.open()
			be.start(pr)
			b := be.babysit()
			if tc.withHeldAsked {
				b.Rounds = []BabysitRound{{
					N: 1, SHA: pr.HeadSHA, To: "runner",
					Held: &HeldEdit{Files: []string{".github/ci.yml"}, State: heldAsked, Why: "weakens check"},
				}}
				be.s.saveRounds(be.ctx, b)
			}
			be.s.setState(be.ctx, b, pr, tc.state, tc.wait)
			if tc.tamperWaitKind != "" {
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET wait_kind = ? WHERE id = ?`, tc.tamperWaitKind, b.ID); err != nil {
					t.Fatal(err)
				}
			}

			drain, cleanup := be.watchBabysitEvents()
			defer cleanup()

			// 1. Direct wakeAndStepLocked must reject EVERY transient kind for non-wakeable waits.
			if !tc.withAuditHold {
				b = be.babysit()
				unlock := be.s.babysitLocks.lock(pr.ID)
				for _, kind := range []string{WaitKindRunner, WaitKindAudit, WaitKindCooldown} {
					if be.s.wakeAndStepLocked(be.ctx, b, pr, kind, "fp", "ev:"+kind, false) {
						unlock()
						t.Fatalf("wakeAndStepLocked unexpectedly woke %s as %s", tc.name, kind)
					}
				}
				unlock()
			}

			// 2. Runner-online wake must NOT wake it.
			be.s.wakeRunnerBabysits(be.ctx, be.admin.User.ID, 1, "runner:1:999")
			be.s.Wait()

			// 3. Audit wake must NOT wake non-audit waits.
			if !tc.withAuditHold {
				if handled := be.s.wakeAuditBabysit(be.ctx, pr.ID, 777, AuditDone); handled {
					t.Fatalf("wakeAuditBabysit unexpectedly claimed %s", tc.name)
				}
			}

			// 4. Cooldown sweep must NOT wake it.
			be.s.wakeExpiredCooldowns(be.ctx)
			be.s.Wait()

			// 5. 6h watchdog must NOT launch any assessor/runner job on it.
			// (For person comments without a stored comment row, askAboutPersonComments is a no-op too.)
			be.rested(babysitStaleAfter + time.Hour)
			be.s.reviveStaleBabysits(be.ctx)
			be.s.Wait()

			if len(be.jobs()) != 0 {
				t.Fatalf("%s launched %d job(s) unexpectedly", tc.name, len(be.jobs()))
			}
			if wakes := wakeEventsOnly(drain()); len(wakes) != 0 {
				t.Fatalf("%s emitted unexpected wake EvBabysit: %+v", tc.name, wakes)
			}
			after := be.babysit()
			if after.State != tc.state {
				t.Fatalf("%s changed state from %q to %q (wait=%q)", tc.name, tc.state, after.State, after.Wait)
			}
		})
	}
}
