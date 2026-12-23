package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// WP-2152 Goal 1: When a PR's author (or armer) is a project editor/service
// account with 0 registered runners, babysitting falls back to an active
// project owner who has a registered runner. Editors who DO own a runner keep
// their own runner (even while temporarily offline).
func TestBabysitFallbackOwnerWhenAuthorHasNoRunners(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline() // admin (project owner) has an online Claude runner

	svc := be.user("claude", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, svc.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	eddie := be.user("eddie", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, eddie.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id, person_only) VALUES (?, 'eddie', ?, 1)`, be.f.ID, eddie.User.ID); err != nil {
		t.Fatal(err)
	}
	yes := true
	be.runner(eddie, "eddie-laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})

	// 1. Auto-babysit for PR authored by 0-runner user `claude` (armed with nil
	// armed_by, and also armed by `claude`) binds to admin's runner and runs.
	pr := be.open()
	for _, armedBy := range []any{nil, svc.User.ID} {
		if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM babysits WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = ? WHERE id = ?`, be.s.nowMS(), armedBy, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.maybeAutoMerge(be.ctx, pr.ID)
		be.s.Wait()
		b := be.babysit()
		if b == nil || b.ownerID != be.admin.User.ID {
			t.Fatalf("armedBy=%v: expected fallback owner %d, got %+v", armedBy, be.admin.User.ID, b)
		}
	}
	// Failing CI dispatches round 1 directly onto admin's runner.
	be.ci("7777777aaaa", CheckFailed)
	b := be.babysit()
	if b.State != BabysitWorking || len(be.jobs()) != 1 || b.Rounds[0].To != "runner" {
		t.Fatalf("expected round dispatched on fallback runner, got state=%q wait=%q jobs=%d rounds=%+v", b.State, b.Wait, len(be.jobs()), b.Rounds)
	}

	// 2. Editor `eddie` who DOES have a runner keeps ownership even when his
	// runner goes temporarily offline (does not steal onto admin's runner).
	be.setClock(be.clockNow().Add(2 * time.Minute)) // eddie's runner is now offline
	be.runnerOnline()                               // admin's runner stays online
	p8 := bsPR
	p8.Number, p8.Author, p8.HeadRef, p8.HeadSHA = 8, "eddie", "eddie-fix", "8888888eeee"
	be.pullHook("opened", p8)
	be.s.Wait()
	be.drain()
	pr8 := be.pr(8)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = NULL WHERE id = ?`, be.s.nowMS(), pr8.ID); err != nil {
		t.Fatal(err)
	}
	be.s.maybeAutoMerge(be.ctx, pr8.ID)
	be.s.Wait()
	b8, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr8.ID)
	if err != nil || b8 == nil || b8.ownerID != eddie.User.ID {
		t.Fatalf("eddie owns a runner, expected owner %d, got %+v (%v)", eddie.User.ID, b8, err)
	}

	// 3. When multiple project owners exist and the first has 0 runners,
	// projectFallbackRunnerOwner picks the owner who has an online runner.
	owner2 := be.user("owner2", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, owner2.User.Username, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM runners WHERE owner_id = ?`, be.admin.User.ID); err != nil {
		t.Fatal(err)
	}
	be.runner(owner2, "owner2-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	fb, err := be.s.projectFallbackRunnerOwner(be.ctx, be.p.ID, "claude")
	if err != nil || fb != owner2.User.ID {
		t.Fatalf("expected second owner %d with runner, got %d (%v)", owner2.User.ID, fb, err)
	}
}

// WP-2152 Goal 2: Runner unavailability messages clearly distinguish:
// 0 runners registered vs runner offline vs online runner with CLI signed out
// vs online runner without Claude Code installed.
func TestBabysitRunnerUnavailableDiagnostics(t *testing.T) {
	t.Run("zero runners registered", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitNeedsPerson || len(b.Rounds) != 1 {
			t.Fatalf("unexpected state: %+v", b)
		}
		if !strings.Contains(b.Rounds[0].Why, "is registered") || strings.Contains(b.Rounds[0].Why, "signed in") {
			t.Fatalf("want distinct 0-runners message, got %q", b.Rounds[0].Why)
		}
	})

	t.Run("runner offline", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.runnerOnline()
		be.online, be.away = false, true
		be.setClock(be.clockNow().Add(2 * time.Minute))
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "to come online") {
			t.Fatalf("want offline wait message, got state=%q wait=%q", b.State, b.Wait)
		}
		be.setClock(be.clockNow().Add(babysitRunnerGrace + time.Minute))
		be.step()
		b = be.babysit()
		if b.State != BabysitNeedsPerson || len(b.Rounds) != 1 {
			t.Fatalf("expected handover after grace, got %+v", b)
		}
		if !strings.Contains(b.Rounds[0].Why, "is online") || strings.Contains(b.Rounds[0].Why, "signed in") {
			t.Fatalf("want distinct offline message, got %q", b.Rounds[0].Why)
		}
	})

	t.Run("runner online CLI not signed in", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		no := false
		be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}}
		})
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "with Claude Code signed in") {
			t.Fatalf("want signed-in wait message, got state=%q wait=%q", b.State, b.Wait)
		}
		be.setClock(be.clockNow().Add(babysitRunnerGrace + time.Minute))
		be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}}
		})
		be.step()
		b = be.babysit()
		if b.State != BabysitNeedsPerson || len(b.Rounds) != 1 {
			t.Fatalf("expected handover after grace, got %+v", b)
		}
		if !strings.Contains(b.Rounds[0].Why, "has Claude Code signed in") {
			t.Fatalf("want distinct CLI-not-signed-in message, got %q", b.Rounds[0].Why)
		}
	})

	t.Run("runner online without claude installed", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{}
		})
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitNeedsPerson || len(b.Rounds) != 1 {
			t.Fatalf("expected immediate handover when no runner has claude installed, got %+v", b)
		}
		if !strings.Contains(b.Rounds[0].Why, "has Claude Code installed") {
			t.Fatalf("want distinct CLI-not-installed message, got %q", b.Rounds[0].Why)
		}
	})

	t.Run("mixed runners: online without claude and offline with claude", func(t *testing.T) {
		yes := true
		got := runnerUnavailableWhy("claude", "Robin", []*Runner{
			{Name: "online-plain", Online: true, CLIs: []RunnerCLI{}},
			{Name: "offline-claude", Online: false, CLIs: []RunnerCLI{{Name: "claude", SignedIn: &yes}}},
		})
		if !strings.Contains(got, "with Claude Code is online") {
			t.Fatalf("want offline-claude message, got %q", got)
		}
	})
}

// WP-2152: StartBabysit honors explicit person editor opt-in for an in-repo,
// non-outside PR authored by a service/bot account (e.g. `claude` without
// pr.Agent), honors configured forge agent accounts for agent opt-in, and fails
// loudly up front on forks, outside PRs, mirror copies, and unapproved
// non-member PRs started by an agent.
func TestBabysitEditorOptInAndUpFrontGate(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	// Make `claude` a non-agent, non-member forge mapping here so PR #9 tests
	// explicit opt-in refusal before step 3 registers `svcbot` as an agent account.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE forge_people SET user_id = ?, person_only = 1 WHERE forge_id = ? AND login = 'claude' COLLATE NOCASE`, be.admin.User.ID, be.f.ID); err != nil {
		t.Fatal(err)
	}

	// PR #9: in-repo PR authored by Forgejo service account `claude` with NO
	// pr.Agent trailer (like waypoint#691), and `claude` is NOT in project_members.
	p9 := ForgePR{
		Number: 9, Title: "Parallel blocks", Author: "claude", Body: "Adds parallel blocks.",
		HeadRef: "wp-parallel", HeadRepo: "me/app", HeadSHA: "9999999aaaa", State: "open",
	}
	be.pullHook("opened", p9)
	be.s.Wait()
	be.drain()
	pr9 := be.pr(9)
	if pr9.Agent != "" {
		t.Fatalf("expected empty pr.Agent, got %q", pr9.Agent)
	}

	// 1. Agents — including MCP, AgentEnv (WAYPOINT_AGENT=none), and Session
	// callers with empty Agent — must NOT bypass person-direct opt-in on a
	// non-member PR; all fail loudly up front.
	mcpActor := *be.admin
	mcpActor.MCP = true
	envActor := *be.admin
	envActor.AgentEnv = "claude-code"
	sessActor := *be.admin
	sessActor.Session = be.agent.Session
	for name, a := range map[string]*Actor{
		"named agent": be.agent,
		"mcp":         &mcpActor,
		"agent_env":   &envActor,
		"session":     &sessActor,
	} {
		if _, err := be.s.StartBabysit(be.ctx, a, pr9.ID, BabysitInput{Via: "cli"}); !IsInvalid(err) || !strings.Contains(err.Error(), "isn't a member") {
			t.Fatalf("%s: expected up-front gate refusal for non-member PR, got %v", name, err)
		}
	}

	// 2. A human project editor (`admin`) explicitly running `wp pr babysit 9`
	// opts in and round 1 dispatches on admin's runner (not rejected by runnerGate).
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr9.ID, BabysitInput{Via: "cli"}); err != nil {
		t.Fatalf("human editor opt-in failed: %v", err)
	}
	be.s.Wait()
	be.sg.setChecks("9999999aaaa", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr9.ID, false)
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.runnerOnline()
	be.s.babysitStep(be.ctx, pr9.ID, false)
	be.s.Wait()
	b9, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr9.ID)
	if err != nil || b9.State != BabysitWorking || len(b9.Rounds) != 1 || b9.Rounds[0].To != "runner" {
		t.Fatalf("expected round 1 dispatched after human editor opt-in, got state=%q wait=%q rounds=%+v (%v)", b9.State, b9.Wait, b9.Rounds, err)
	}

	// 3. When an admin registers `svcbot` as a forge agent account (user_id NULL),
	// an agent running `wp pr babysit` on its in-repo PR succeeds and dispatches.
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO forge_people(forge_id, login, user_id, person_only) VALUES (?, 'svcbot', NULL, 0)`, be.f.ID); err != nil {
		t.Fatal(err)
	}
	p10 := ForgePR{
		Number: 10, Title: "Service bot PR", Author: "svcbot", Body: "Automated fix.",
		HeadRef: "svcbot-fix", HeadRepo: "me/app", HeadSHA: "1010101aaaa", State: "open",
	}
	be.pullHook("opened", p10)
	be.s.Wait()
	be.drain()
	pr10 := be.pr(10)
	if _, err := be.s.StartBabysit(be.ctx, be.agent, pr10.ID, BabysitInput{Via: "cli"}); err != nil {
		t.Fatalf("agent start on configured forge agent account failed: %v", err)
	}
	be.s.Wait()
	be.sg.setChecks("1010101aaaa", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr10.ID, false)
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.runnerOnline()
	be.s.babysitStep(be.ctx, pr10.ID, false)
	be.s.Wait()
	b10, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr10.ID)
	if err != nil || b10.State != BabysitWorking || len(b10.Rounds) != 1 || b10.Rounds[0].To != "runner" {
		t.Fatalf("expected round 1 on configured forge agent account PR, got %+v (%v)", b10, err)
	}

	// 4. Mirror account PRs (even in forge_people with user_id NULL) are refused
	// up front for BOTH agents AND person-direct editor opt-in (D14).
	// A headerless mirror PR is held as outside (WP-2705), so agents cannot even
	// see it (ErrNotFound) and people get the outside-PR refusal; a mirrored PR
	// with a mapped-human header is visible but still refused up front (D14).
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id, person_only) VALUES (?, 'mirror', NULL, 0)`, be.f.ID); err != nil {
		t.Fatal(err)
	}
	p11 := ForgePR{
		Number: 11, Title: "Mirrored PR", Author: "mirror", Body: "Mirrored.",
		HeadRef: "mirror-pr", HeadRepo: "me/app", HeadSHA: "1111111bbbb", State: "open",
	}
	be.pullHook("opened", p11)
	be.s.Wait()
	be.drain()
	pr11 := be.pr(11)
	if !pr11.Outside {
		t.Fatalf("expected headerless mirror PR #11 to be outside")
	}
	if _, err := be.s.StartBabysit(be.ctx, be.agent, pr11.ID, BabysitInput{Via: "cli"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected headerless outside mirror PR agent start to be hidden (ErrNotFound), got %v", err)
	}
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr11.ID, BabysitInput{Via: "cli"}); !IsInvalid(err) {
		t.Fatalf("expected mirror PR person-direct opt-in to fail up front (D14), got %v", err)
	}
	p11Mapped := ForgePR{
		Number: 110, Title: "Mirrored PR from mapped human", Author: "mirror",
		Body:    "_Opened on GitHub by **me** as [#110](https://github.com/me/app/pull/110)._\n\nMirrored.",
		HeadRef: "mirror-pr-mapped", HeadRepo: "me/app", HeadSHA: "1101101bbbb", State: "open",
	}
	be.pullHook("opened", p11Mapped)
	be.s.Wait()
	be.drain()
	pr11Mapped := be.pr(110)
	if pr11Mapped.Outside {
		t.Fatalf("expected mapped-human mirrored PR #110 not to be outside")
	}
	if _, err := be.s.StartBabysit(be.ctx, be.agent, pr11Mapped.ID, BabysitInput{Via: "cli"}); !IsInvalid(err) {
		t.Fatalf("expected mapped-human mirror PR agent start to fail up front (D14), got %v", err)
	}
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr11Mapped.ID, BabysitInput{Via: "cli"}); !IsInvalid(err) {
		t.Fatalf("expected mapped-human mirror PR person-direct opt-in to fail up front (D14), got %v", err)
	}

	// 5. Fork PRs ALWAYS fail loudly up front, even for a human editor.
	p12 := ForgePR{
		Number: 12, Title: "Fork PR", Author: "robin", Body: "From fork.",
		HeadRef: "fork-branch", HeadRepo: "stranger/app", HeadSHA: "1212121aaaa", State: "open",
	}
	be.pullHook("opened", p12)
	be.s.Wait()
	be.drain()
	pr12 := be.pr(12)
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr12.ID, BabysitInput{Via: "cli"}); !IsInvalid(err) || !strings.Contains(err.Error(), "fork") {
		t.Fatalf("expected fork PR to fail up front, got %v", err)
	}

	// 6. Outside PRs fail loudly up front.
	p13 := ForgePR{
		Number: 13, Title: "Outside PR", Author: "mallory", Body: "Untrusted.",
		HeadRef: "outside-branch", HeadRepo: "me/app", HeadSHA: "1313131aaaa", State: "open",
	}
	be.pullHook("opened", p13)
	be.s.Wait()
	be.drain()
	pr13 := be.pr(13)
	if !pr13.Outside {
		t.Fatalf("expected pr13.Outside=true")
	}
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr13.ID, BabysitInput{Via: "cli"}); !IsInvalid(err) || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("expected outside PR to fail up front, got %v", err)
	}
}

// WP-2152 Goal 3: Never silently strand a babysit on a dead/settled session.
// Surface clearly as needs_person (not watching), notify the project owner when
// the babysit owner has 0 runners, avoid looping dead session rounds in the
// watchdog, and automatically recover onto an eligible project runner as soon
// as one becomes available (at base rung, not falsely escalated).
func TestBabysitDeadSessionRecoveryAndTakeover(t *testing.T) {
	t.Run("automatic recovery from dead session onto project runner", func(t *testing.T) {
		be := newBabysitEnv(t)
		svc := be.user("claude", false)
		if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, svc.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		// Start auto-babysit owned by `claude` (0 runners, no session) while
		// admin also has 0 runners yet.
		if _, err := be.s.startBabysit(be.ctx, SystemActor(), pr, svc.User.ID, 0, "", "automation", false, false); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitNeedsPerson || len(b.Rounds) != 1 || b.Rounds[0].To != "session" {
			t.Fatalf("expected needs_person handover with 0 runners, got %+v", b)
		}
		if !strings.Contains(b.Wait, "no live session") || !strings.Contains(b.Wait, "is registered") {
			t.Fatalf("expected clear no-live-session + 0-runners wait, got %q", b.Wait)
		}
		// Project owner (admin) must also be notified since `claude` has 0 runners.
		if !be.notified("wp pr todo 7") {
			t.Fatalf("expected project owner to be notified when 0-runner babysit owner is stranded")
		}

		// Subsequent step with no runner still keeps needs_person (never silently watching)
		// and does not append extra rounds.
		be.step()
		b = be.babysit()
		if b.State != BabysitNeedsPerson || len(b.Rounds) != 1 || !strings.Contains(b.Wait, "no live session") {
			t.Fatalf("stranded step drifted: state=%q wait=%q rounds=%d", b.State, b.Wait, len(b.Rounds))
		}

		// Watchdog after 7 hours must NOT append another useless dead "session" round.
		be.setClock(be.clockNow().Add(babysitStaleAfter + time.Hour))
		be.s.reviveStaleBabysits(be.ctx)
		be.s.Wait()
		b = be.babysit()
		if len(b.Rounds) != 1 {
			t.Fatalf("watchdog looped dead session rounds: got %d rounds (%+v)", len(b.Rounds), b.Rounds)
		}

		// Now project owner brings a runner online: the very next step recovers
		// ownership onto admin and dispatches round 2 at base rung (not opus!).
		be.runnerOnline()
		be.step()
		b = be.babysit()
		if b.ownerID != be.admin.User.ID {
			t.Fatalf("expected owner recovered to admin %d, got %d", be.admin.User.ID, b.ownerID)
		}
		if b.State != BabysitWorking || len(b.Rounds) != 2 || b.Rounds[1].To != "runner" || len(be.jobs()) != 1 {
			t.Fatalf("expected automatic recovery onto runner, got state=%q wait=%q jobs=%d rounds=%+v", b.State, b.Wait, len(be.jobs()), b.Rounds)
		}
		if b.Rounds[1].Strong || b.Rounds[1].Assessor {
			t.Fatalf("recovered round should not be falsely escalated: %+v", b.Rounds[1])
		}
	})

	t.Run("stale session recovers onto newly online runner without racing live session", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.start(pr) // has live session
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.State != BabysitNeedsPerson || len(b.Rounds) != 1 || b.Rounds[0].To != "session" {
			t.Fatalf("expected initial handover to session, got %+v", b)
		}
		// At 35 minutes of silence (e.g. long test run), session is still within
		// babysitSessionStaleAfter: neither step() nor repeat StartBabysit races it.
		be.setClock(be.clockNow().Add(35 * time.Minute))
		be.runnerOnline()
		be.step()
		if b = be.babysit(); len(b.Rounds) != 1 || len(be.jobs()) != 0 {
			t.Fatalf("must not race live session at 35m silence: jobs=%d rounds=%+v", len(be.jobs()), b.Rounds)
		}
		// Once silent past babysitSessionStaleAfter (2h), step() recovers onto
		// the online runner and cancels the superseded queued handover message.
		be.setClock(be.clockNow().Add(babysitSessionStaleAfter))
		be.runnerOnline()
		be.step()
		b = be.babysit()
		if b.State != BabysitWorking || len(b.Rounds) != 2 || b.Rounds[1].To != "runner" || len(be.jobs()) != 1 {
			t.Fatalf("expected stale session handover to recover onto online runner, got state=%q wait=%q rounds=%+v", b.State, b.Wait, b.Rounds)
		}
		var queuedHandover int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM session_messages WHERE session_id = ? AND state = 'queued' AND step_key LIKE 'babysit:%:handed@1'`, be.agent.Session).Scan(&queuedHandover); err != nil || queuedHandover != 0 {
			t.Fatalf("expected superseded handover message cancelled, got %d (%v)", queuedHandover, err)
		}
	})

	t.Run("explicit StartBabysit takeover from 0-runner owner clears session wedge", func(t *testing.T) {
		be := newBabysitEnv(t)
		svc := be.user("claude", false)
		if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, svc.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		// Simulate pre-existing babysit owned by `claude`, stuck in watching with
		// round 1 handed to "session" (the exact stuck state from WP-2152).
		roundsJSON, _ := json.Marshal([]BabysitRound{{
			N: 1, SHA: pr.HeadSHA, To: "session", Why: "no runner of Claude is online with Claude Code signed in",
		}})
		if _, err := be.s.startBabysit(be.ctx, SystemActor(), pr, svc.User.ID, 0, "", "automation", false, false); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		b := be.babysit()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ?, round = 1, round_sha = ?, rounds = ? WHERE id = ?`,
			BabysitWatching, "round 1 went to a session (...) and nothing new has come on 7777777", pr.HeadSHA, string(roundsJSON), b.ID); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckFailed})
		be.poll()

		// Editor (admin) brings runner online and runs `wp pr babysit 7`.
		be.runnerOnline()
		resumed, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "cli"})
		if err != nil {
			t.Fatalf("StartBabysit takeover failed: %v", err)
		}
		if resumed.ownerID != be.admin.User.ID {
			t.Fatalf("expected takeover owner %d, got %d", be.admin.User.ID, resumed.ownerID)
		}
		be.s.Wait()
		// Flake rerun settles on the resumed babysit, then round 2 dispatches.
		be.setClock(be.clockNow().Add(faultRerunSettle))
		be.runnerOnline()
		be.step()
		b = be.babysit()
		if b.State != BabysitWorking || len(be.jobs()) != 1 || len(b.Rounds) != 2 || b.Rounds[1].To != "runner" {
			t.Fatalf("expected takeover to dispatch round 2 on admin's runner, got state=%q wait=%q jobs=%d rounds=%+v", b.State, b.Wait, len(be.jobs()), b.Rounds)
		}
	})

	t.Run("user-defined automation stays pinned to saver", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline() // admin has online runner
		bob := be.user("bob", false)
		if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, bob.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		a := &Automation{ID: 99, ProjectID: be.p.ID, Name: "Bob's babysit rule", savedBy: bob.User.ID}
		actor := &Actor{User: bob.User, Automation: a.ref()}
		b, err := be.s.StartBabysit(be.ctx, actor, pr.ID, BabysitInput{Via: "automation"})
		if err != nil || b.ownerID != bob.User.ID {
			t.Fatalf("expected automation owned by bob %d, got %+v (%v)", bob.User.ID, b, err)
		}
		be.ci("7777777aaaa", CheckFailed)
		b = be.babysit()
		if b.ownerID != bob.User.ID || len(be.jobs()) != 0 {
			t.Fatalf("user-defined automation must not steal admin's runner: owner=%d jobs=%d", b.ownerID, len(be.jobs()))
		}
		// Even if admin calls StartBabysit while bob's automation babysit is in
		// needs_person, the D17 automation pin is preserved.
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "cli"}); err != nil {
			t.Fatalf("StartBabysit on existing automation babysit: %v", err)
		}
		be.s.Wait()
		if b = be.babysit(); b.ownerID != bob.User.ID {
			t.Fatalf("StartBabysit must not re-home a user-defined automation babysit: owner=%d, want bob %d", b.ownerID, bob.User.ID)
		}
	})
}

// A round whose runner gate can't be read (the forge didn't answer) says why
// while it retries, shares one grace with a runner wait, and hands over once
// babysitRunnerGrace has passed instead of watching forever.
func TestBabysitGateRetryWaitHandsOverAfterGrace(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	be.start(pr)
	b := be.babysit()
	why := "Waypoint couldn't read the pull request from its forge to check who wrote it"

	wait := be.s.gateRetryWait(b, why)
	if !isRunnerWait(wait) || !strings.Contains(wait, why) {
		t.Fatalf("gate retry wait = %q, want a runner wait naming %q", wait, why)
	}
	be.s.setState(be.ctx, b, pr, BabysitWatching, wait)
	since := b.WaitSince

	be.setClock(be.clockNow().Add(babysitRunnerGrace / 2))
	if w := be.s.gateRetryWait(b, why); w != wait {
		t.Fatalf("within grace: wait = %q, want %q", w, wait)
	}
	// Switching to waiting on a runner keeps the clock: the grace is shared.
	be.s.setState(be.ctx, b, pr, BabysitWatching, be.s.runnerWaitFor(b, nil, "claude"))
	if !b.WaitSince.Equal(since) {
		t.Fatalf("wait since moved from %v to %v between runner waits", since, b.WaitSince)
	}
	be.s.setState(be.ctx, b, pr, BabysitWatching, wait)

	be.setClock(be.clockNow().Add(babysitRunnerGrace/2 + time.Minute))
	if w := be.s.gateRetryWait(b, why); w != "" {
		t.Fatalf("after grace: wait = %q, want a handover", w)
	}
	if w := be.s.runnerWaitFor(b, nil, "claude"); w != "" {
		t.Fatalf("after grace: runner wait = %q, want a handover", w)
	}
}

// A person's opt-in is stamped on an existing babysit only when its runner is
// the one their request resolves to: a refused takeover must not leave the
// stamp, or the gate would hand a non-member's pull request to the current
// owner's runner on someone else's say-so (audit 2720.2).
func TestBabysitOptInNotStampedOnOthersRunner(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline() // admin owns a Claude runner
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE forge_people SET user_id = ?, person_only = 1 WHERE forge_id = ? AND login = 'claude' COLLATE NOCASE`, be.admin.User.ID, be.f.ID); err != nil {
		t.Fatal(err)
	}

	eve := be.user("eve", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, eve.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	yes := true
	be.runner(eve, "eve-laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})

	// In-repo PR by `claude`, who isn't a project member, with no agent trailer.
	p := ForgePR{
		Number: 20, Title: "Non-member PR", Author: "claude", Body: "A change.",
		HeadRef: "nm-branch", HeadRepo: "me/app", HeadSHA: "2020202aaaa", State: "open",
	}
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	pr := be.pr(20)
	if pr.Agent != "" || pr.Outside {
		t.Fatalf("expected an in-repo, non-agent, inside PR, got agent=%q outside=%v", pr.Agent, pr.Outside)
	}
	// admin's babysit, started without a person's opt-in (an agent's start).
	now := be.s.nowMS()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, state, max_rounds, max_repeats, model, owner_id, started_by, started_agent, started_via, session_id,
		head_sha, wait, created_at, updated_at, wait_at, notify_end, blocking) VALUES (?,?,?,?,'',?,NULL,'agent','cli',NULL,?,'watching',?,?,?,0,0)`,
		pr.ID, BabysitWatching, babysitMaxRounds, babysitMaxRepeats, be.admin.User.ID, pr.HeadSHA, now, now, now); err != nil {
		t.Fatal(err)
	}

	// eve opts in; the takeover is refused (admin has runners, the babysit is
	// working normally), so her opt-in can't cover admin's runner.
	if _, err := be.s.StartBabysit(be.ctx, eve, pr.ID, BabysitInput{Via: "cli"}); !IsInvalid(err) || !strings.Contains(err.Error(), "isn't a member") {
		t.Fatalf("expected the gate to refuse eve's opt-in on admin's runner, got %v", err)
	}
	b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.ownerID != be.admin.User.ID || b.StartedBy != "" || b.Agent == "" {
		t.Fatalf("expected admin's babysit untouched, got owner=%d started_by=%q agent=%q", b.ownerID, b.StartedBy, b.Agent)
	}

	// Straight to startBabysitOpts (past StartBabysit's gate): still no stamp.
	if _, err := be.s.startBabysitOpts(be.ctx, eve, pr, eve.User.ID, 0, "", "cli", false, false, true); err != nil {
		t.Fatal(err)
	}
	if b, err = be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID); err != nil {
		t.Fatal(err)
	}
	if b.ownerID != be.admin.User.ID || b.StartedBy != "" {
		t.Fatalf("expected no opt-in stamp on admin's babysit, got owner=%d started_by=%q", b.ownerID, b.StartedBy)
	}
	if why, _ := be.s.babysitGateFor(be.ctx, b, pr); why == "" {
		t.Fatal("expected the gate to keep refusing a non-member's PR on admin's runner")
	}
}
