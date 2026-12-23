package core

import (
	"fmt"
	"strings"
	"testing"
)

// storedVerdict is every column a rejection leaves on a finding.
func storedVerdict(re *rejectionEnv, audit int64, n int) string {
	re.t.Helper()
	var v string
	if err := re.s.db.R.QueryRow(`SELECT concat_ws('|', state, note, evidence, coalesce(decided_by, '-'), coalesce(decided_agent, ''),
			coalesce(decided_at, '-'), decided_model, decided_effort, decided_strength)
		FROM code_audit_findings WHERE audit_id = ? AND ordinal = ?`, audit, n).Scan(&v); err != nil {
		re.t.Fatal(err)
	}
	return v
}

func (re *rejectionEnv) mark(actor *Actor, n int, state, note, evidence string) error {
	_, err := re.s.MarkAuditFindings(re.ctx, actor, MarkFindings{IDs: []string{re.id(n)}, State: state, Note: note, Evidence: evidence})
	return err
}

// leaves runs mark and checks it left finding n as it was, refused with
// refusal in the error, or accepted when refusal is "".
func leaves(re *rejectionEnv, n int, refusal string, mark func() error) {
	re.t.Helper()
	// So a rewrite can't keep decided_at by landing in the same millisecond.
	re.exec(`UPDATE code_audit_findings SET decided_at = decided_at - 1000 WHERE audit_id = ? AND ordinal = ?`, re.audit, n)
	before := storedVerdict(re, re.audit, n)
	err := mark()
	switch {
	case refusal == "" && err != nil:
		re.t.Errorf("finding %d: %v", n, err)
	case refusal != "" && (err == nil || !strings.Contains(err.Error(), refusal)):
		re.t.Errorf("finding %d: err = %v, want %q", n, err, refusal)
	}
	if after := storedVerdict(re, re.audit, n); after != before {
		re.t.Errorf("finding %d changed:\n before %s\n after  %s", n, before, after)
	}
}

func TestAgentMarkLeavesAPersonsRejection(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	if err := re.mark(re.admin, 1, "rejected", "intended", "a.go:1"); err != nil {
		t.Fatal(err)
	}
	opus := re.session("claude-opus-5-5", "high")
	check := func() {
		t.Helper()
		leaves(re, 1, "rejected by a person", func() error { return re.mark(opus, 1, "rejected", "other", "a.go:2") })
		for _, state := range []string{"open", "confirmed", "fixed"} {
			leaves(re, 1, "rejected by a person", func() error { return re.mark(opus, 1, state, "", "") })
		}
		leaves(re, 1, "", func() error { return re.mark(opus, 1, "rejected", "intended", "") })
	}
	check()
	// What deleting the user leaves (ON DELETE SET NULL).
	re.exec(`UPDATE code_audit_findings SET decided_by = NULL WHERE audit_id = ?`, re.audit)
	check()
	// A person still changes their own.
	if err := re.mark(re.admin, 1, "open", "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestWeakerAgentLeavesAStrongersRejection(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1"); err != nil {
		t.Fatal(err)
	}
	sonnet := re.session("claude-sonnet-5-5", "high")
	leaves(re, 1, "at least as strong", func() error { return re.reject(sonnet, 1, "a.go:2") })
	// Reopening first is no way round.
	for _, state := range []string{"open", "confirmed", "fixed"} {
		leaves(re, 1, "at least as strong", func() error { return re.mark(sonnet, 1, state, "", "") })
	}
	// The same rejection again writes nothing, even from a model too weak to
	// reject the finding at all.
	leaves(re, 1, "", func() error { return re.reject(re.session("claude-haiku-5-5", ""), 1, "a.go:1") })
	// One as strong corrects it.
	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:3"); err != nil {
		t.Fatal(err)
	}
	if f := re.finding(1); f.Evidence != "a.go:3" {
		t.Errorf("evidence = %q", f.Evidence)
	}
}

func TestOwnRoundLeavesAWeighedRejection(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	issue, err := re.s.CreateIssue(re.ctx, re.admin, IssueInput{Project: re.p.Key, Title: "Export the board"})
	if err != nil {
		t.Fatal(err)
	}
	own := re.session("claude-haiku-5-5", "high")
	// The audit becomes that of a review round started for this session.
	res, err := re.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, session_id, created_at, updated_at)
		SELECT id, 'review', ?, 0, 0 FROM issues WHERE title = ?`, own.Session, issue.Title)
	if err != nil {
		t.Fatal(err)
	}
	round, _ := res.LastInsertId()
	re.exec(`UPDATE code_audits SET request_key = ? WHERE id = ?`, fmt.Sprintf("review-round:%d", round), re.audit)
	mark := func(n int, note, evidence string) error { return re.mark(own, n, "rejected", note, evidence) }

	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1"); err != nil {
		t.Fatal(err)
	}
	leaves(re, 1, "was weighed", func() error { return mark(1, "own", "a.go:9") })

	// Its own unweighed one it can correct, but not strip of its evidence.
	if err := mark(2, "first", ""); err != nil {
		t.Fatal(err)
	}
	if err := mark(2, "corrected", "b.go:2"); err != nil {
		t.Fatal(err)
	}
	leaves(re, 2, "--evidence", func() error { return mark(2, "without evidence", "") })
	if f := re.finding(2); f.Note != "corrected" || f.Evidence != "b.go:2" {
		t.Errorf("finding = %+v", f)
	}
}

func TestMarkKeepsALinkedSiblingsRejection(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	re.prHook("opened", ForgePR{Number: 8, Title: "Import the board", HeadRef: "import", HeadSHA: "def4567abc", HeadRepo: "me/app", Author: re.admin.User.Username})
	a, err := re.s.RequestAudit(re.ctx, re.admin, AuditInput{PRID: re.pr(8).ID, Via: "web"})
	if err != nil {
		t.Fatal(err)
	}
	re.work()
	claim := re.take()
	re.finish(claim.ID, "done", auditResult("Read it.",
		map[string]any{"title": "One", "path": "a.go", "line": 1, "severity": "P1", "problem": "x"},
		map[string]any{"title": "Two", "path": "b.go", "line": 2, "severity": "P1", "problem": "y"},
	), "")
	re.work()
	re.exec(`UPDATE code_audits SET model = 'claude/sonnet' WHERE id = ?`, a.ID)
	for n := 1; n <= 2; n++ {
		re.exec(`INSERT INTO code_audit_finding_links(canonical_finding_id, sibling_finding_id, canonical_audit_id, sibling_audit_id, family, created_at)
			SELECT c.id, s.id, c.audit_id, s.audit_id, 'grok', 0 FROM code_audit_findings c, code_audit_findings s
			WHERE c.audit_id = ? AND c.ordinal = ? AND s.audit_id = ? AND s.ordinal = ?`, re.audit, n, a.ID, n)
	}
	// Siblings rejected on their own, as before they were linked.
	re.exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'its own', evidence = 's.go:1', decided_agent = 'claude', decided_at = 5,
		decided_model = 'claude-opus-5-5', decided_strength = 'at_least: opus' WHERE audit_id = ? AND ordinal = 1`, a.ID)
	re.exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'a person''s', decided_at = 5 WHERE audit_id = ? AND ordinal = 2`, a.ID)

	first, second := storedVerdict(re, a.ID, 1), storedVerdict(re, a.ID, 2)
	sonnet := re.session("claude-sonnet-5-5", "high")
	for n := 1; n <= 2; n++ {
		if err := re.reject(sonnet, n, "a.go:1"); err != nil {
			t.Fatal(err)
		}
		if f := re.finding(n); f.State != "rejected" || f.Evidence != "a.go:1" {
			t.Errorf("named finding %d = %+v", n, f)
		}
	}
	// A verdict the agent may not change doesn't refuse the mark of the other.
	if err := re.mark(sonnet, 1, "open", "", ""); err != nil {
		t.Fatal(err)
	}
	if got := storedVerdict(re, a.ID, 1); got != first {
		t.Errorf("stronger agent's sibling: %s, want %s", got, first)
	}
	if got := storedVerdict(re, a.ID, 2); got != second {
		t.Errorf("person's sibling: %s, want %s", got, second)
	}
}

// A rejection on record spends no verifier call to be made again.
func TestIdenticalRejectionSpendsNoVerifierCall(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"a.go:4 acquires mu.Lock()"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)
	calls := func() int {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.bodies)
	}
	haiku := re.session("claude-haiku-5-5", "high")
	if err := re.reject(haiku, 1, "a.go:4"); err != nil {
		t.Fatal(err)
	}
	leaves(re, 1, "", func() error { return re.reject(haiku, 1, "a.go:4") })
	if got := calls(); got != 1 {
		t.Errorf("verifier calls = %d, want 1", got)
	}
}

// WP-2669 (Audit #5725.1): own-round, babysit, legacy unweighed, and
// cross-family verified agent rejections cannot be overwritten, reopened,
// confirmed, or marked fixed by a weaker or unranked external agent.
func TestOwnRoundBabysitAndLegacyRejectionsStandAgainstExternalAgents(t *testing.T) {
	t.Run("own_round_session_rejection", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		issue, err := re.s.CreateIssue(re.ctx, re.admin, IssueInput{Project: re.p.Key, Title: "Review round"})
		if err != nil {
			t.Fatal(err)
		}
		ownHaiku := re.session("claude-haiku-5-5", "high")
		res, err := re.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, session_id, created_at, updated_at)
			SELECT id, 'review', ?, 0, 0 FROM issues WHERE title = ?`, ownHaiku.Session, issue.Title)
		if err != nil {
			t.Fatal(err)
		}
		round, _ := res.LastInsertId()
		re.exec(`UPDATE code_audits SET request_key = ? WHERE id = ?`, fmt.Sprintf("review-round:%d", round), re.audit)

		if err := re.mark(ownHaiku, 1, "rejected", "round rationale", "a.go:1"); err != nil {
			t.Fatalf("own-round reject: %v", err)
		}
		if f := re.finding(1); f.DecidedModel != "claude-haiku-5-5" || f.DecidedStrength != "" {
			t.Fatalf("own-round stored model=%q strength=%q, want claude-haiku-5-5 / empty", f.DecidedModel, f.DecidedStrength)
		}

		// A different Haiku session (not the round's own) is weaker than the
		// sonnet finder, so it cannot overwrite, reopen, confirm, or fix the
		// own-round rejection.
		otherHaiku := re.session("claude-haiku-5-5", "high")
		leaves(re, 1, "leave it out", func() error { return re.mark(otherHaiku, 1, "rejected", "clobber", "a.go:2") })
		for _, state := range []string{"open", "confirmed", "fixed"} {
			leaves(re, 1, "leave it out", func() error { return re.mark(otherHaiku, 1, state, "", "") })
		}

		// Identical re-rejection stays a no-op without error.
		leaves(re, 1, "", func() error { return re.mark(otherHaiku, 1, "rejected", "round rationale", "a.go:1") })

		// An external agent at least as strong as both the rejecter and finder
		// can still override with evidence.
		sonnet := re.session("claude-sonnet-5-5", "high")
		if err := re.mark(sonnet, 1, "rejected", "verified stronger", "a.go:3"); err != nil {
			t.Fatalf("sonnet override: %v", err)
		}
		if f := re.finding(1); f.Note != "verified stronger" || f.Evidence != "a.go:3" || f.DecidedStrength == "" {
			t.Fatalf("after sonnet override: %+v", f)
		}
	})

	t.Run("babysit_job_rejection", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		res, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'agent', '{"model":"claude-sonnet-5-5","effort":"high"}', 60, 0)`, re.admin.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		job, _ := res.LastInsertId()
		if res, err := re.s.db.W.Exec(`UPDATE babysits SET job_id = ?, ended_at = NULL WHERE pr_id = ?`, job, re.pr(7).ID); err != nil {
			t.Fatal(err)
		} else if n, _ := res.RowsAffected(); n == 0 {
			re.exec(`INSERT INTO babysits(pr_id, job_id, owner_id, created_at, updated_at) VALUES (?, ?, ?, 0, 0)`, re.pr(7).ID, job, re.admin.User.ID)
		}
		babysitter := *re.admin
		babysitter.Agent, babysitter.RunnerJob = "claude", job

		if err := re.mark(&babysitter, 1, "rejected", "babysit rationale", ""); err != nil {
			t.Fatalf("babysit reject: %v", err)
		}
		if f := re.finding(1); f.DecidedModel != "claude-sonnet-5-5" || f.DecidedStrength != "" {
			t.Fatalf("babysit stored model=%q strength=%q", f.DecidedModel, f.DecidedStrength)
		}

		// External weaker session cannot overwrite, reopen, confirm, or fix it.
		haiku := re.session("claude-haiku-5-5", "high")
		leaves(re, 1, "at least as strong", func() error { return re.mark(haiku, 1, "rejected", "clobber", "a.go:2") })
		for _, state := range []string{"open", "confirmed", "fixed"} {
			leaves(re, 1, "at least as strong", func() error { return re.mark(haiku, 1, state, "", "") })
		}

		// Even a later weaker babysit job on the same PR cannot clobber the
		// stronger babysit job's rejection.
		res2, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'agent', '{"model":"claude-haiku-5-5","effort":"high"}', 60, 0)`, re.admin.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		job2, _ := res2.LastInsertId()
		re.exec(`UPDATE babysits SET job_id = ? WHERE pr_id = ?`, job2, re.pr(7).ID)
		weakerBabysitter := *re.admin
		weakerBabysitter.Agent, weakerBabysitter.RunnerJob = "claude", job2
		leaves(re, 1, "at least as strong", func() error { return re.mark(&weakerBabysitter, 1, "open", "", "") })
	})

	t.Run("legacy_unmodelled_agent_rejection", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		re.exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'legacy reason', evidence = 'a.go:1',
			decided_agent = 'claude', decided_at = 5, decided_model = '', decided_effort = '', decided_strength = ''
			WHERE audit_id = ? AND ordinal = 1`, re.audit)

		haiku := re.session("claude-haiku-5-5", "high")
		opus := re.session("claude-opus-5-5", "high")
		// Even an active babysit job (rejectsOwnRound == true) cannot undo a
		// legacy agent rejection whose model was not recorded (5747.1).
		res, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'agent', '{"model":"claude-haiku-5-5","effort":"high"}', 60, 0)`, re.admin.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		job, _ := res.LastInsertId()
		if res, err := re.s.db.W.Exec(`UPDATE babysits SET job_id = ?, ended_at = NULL WHERE pr_id = ?`, job, re.pr(7).ID); err != nil {
			t.Fatal(err)
		} else if n, _ := res.RowsAffected(); n == 0 {
			re.exec(`INSERT INTO babysits(pr_id, job_id, owner_id, created_at, updated_at) VALUES (?, ?, ?, 0, 0)`, re.pr(7).ID, job, re.admin.User.ID)
		}
		babysitHaiku := *re.admin
		babysitHaiku.Agent, babysitHaiku.RunnerJob = "claude", job
		for _, ag := range []*Actor{haiku, opus, &babysitHaiku} {
			leaves(re, 1, "model wasn't recorded", func() error { return re.mark(ag, 1, "rejected", "new", "a.go:2") })
			for _, state := range []string{"open", "confirmed", "fixed"} {
				leaves(re, 1, "model wasn't recorded", func() error { return re.mark(ag, 1, state, "", "") })
			}
		}
		// Identical re-rejection stays a no-op, and a person can still change it.
		leaves(re, 1, "", func() error { return re.mark(haiku, 1, "rejected", "legacy reason", "a.go:1") })
		if err := re.mark(re.admin, 1, "open", "", ""); err != nil {
			t.Fatalf("person reopening legacy rejection: %v", err)
		}
	})

	t.Run("cross_family_verified_rejection", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
		g := &fakeGateway{
			answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"a.go:4 acquires mu.Lock()"}`,
			served: "gemini-4-neon",
		}
		configureRejectionGateway(t, re, g)

		haiku := re.session("claude-haiku-5-5", "high")
		if err := re.reject(haiku, 1, "a.go:4"); err != nil {
			t.Fatal(err)
		}
		// Sonnet (Tier 2) is weaker than the gemini-4-neon (Tier 3) cross-family
		// verifier even though it is stronger than the proposing haiku session.
		sonnet := re.session("claude-sonnet-5-5", "high")
		leaves(re, 1, "at least as strong", func() error { return re.mark(sonnet, 1, "open", "", "") })
		leaves(re, 1, "at least as strong", func() error { return re.mark(sonnet, 1, "rejected", "other", "a.go:5") })
		// Opus (Tier 3) is at least as strong as gemini-4-neon and can reopen it.
		if err := re.mark(re.session("claude-opus-5-5", "high"), 1, "open", "", ""); err != nil {
			t.Fatalf("opus reopening cross-family verified rejection: %v", err)
		}
	})

	t.Run("unmodelled_own_round_session_updates_its_own_unweighed_rejection", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		issue, err := re.s.CreateIssue(re.ctx, re.admin, IssueInput{Project: re.p.Key, Title: "Unmodelled round"})
		if err != nil {
			t.Fatal(err)
		}
		ownUnmodelled := re.session("", "")
		res, err := re.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, session_id, created_at, updated_at)
			SELECT id, 'review', ?, 0, 0 FROM issues WHERE title = ?`, ownUnmodelled.Session, issue.Title)
		if err != nil {
			t.Fatal(err)
		}
		round, _ := res.LastInsertId()
		re.exec(`UPDATE code_audits SET request_key = ? WHERE id = ?`, fmt.Sprintf("review-round:%d", round), re.audit)

		if err := re.mark(ownUnmodelled, 1, "rejected", "initial", "a.go:1"); err != nil {
			t.Fatalf("unmodelled own-round reject: %v", err)
		}
		// Another unmodelled external session cannot touch it.
		otherUnmodelled := re.session("", "")
		leaves(re, 1, "model wasn't recorded", func() error { return re.mark(otherUnmodelled, 1, "open", "", "") })
		// The round's own unmodelled session cannot strip evidence, but can
		// reopen or mark its own unweighed rejection fixed.
		leaves(re, 1, "--evidence", func() error { return re.mark(ownUnmodelled, 1, "rejected", "no evidence", "") })
		if err := re.mark(ownUnmodelled, 1, "open", "recheck", ""); err != nil {
			t.Fatalf("unmodelled own-round reopen: %v", err)
		}
		if err := re.mark(ownUnmodelled, 1, "rejected", "re-rejected", ""); err != nil {
			t.Fatalf("unmodelled own-round re-reject: %v", err)
		}
		if err := re.mark(ownUnmodelled, 1, "fixed", "fixed now", ""); err != nil {
			t.Fatalf("unmodelled own-round fix: %v", err)
		}
	})
}
