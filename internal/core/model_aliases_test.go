package core

import (
	"strings"
	"testing"
)

// aliasesMoved sets when this server's opus and sonnet moved to 5.6: before
// every record the test makes, or after all of them.
func (e *env) aliasesMoved(beforeRecords bool) {
	e.t.Helper()
	at := int64(4102444800) // 2100: every record is older than the move
	if beforeRecords {
		at = 1
	}
	res, err := e.s.db.W.Exec(`UPDATE schema_migrations SET applied_at = ? WHERE name = '0402_claude_5_6_prices.sql'`, at)
	if err != nil {
		e.t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		e.t.Fatalf("moved %d migrations", n)
	}
}

func TestShortNameMeansTheModelOfWhenItWasRecorded(t *testing.T) {
	old := newRejectionEnv(t, "claude/sonnet")
	old.aliasesMoved(false)
	if err := old.reject(old.session("claude-sonnet-5-5", ""), 1, "a.go:1"); err != nil {
		t.Errorf("5.5 against a finding recorded while sonnet was 5.5: %v", err)
	}

	re := newRejectionEnv(t, "claude/sonnet")
	re.aliasesMoved(true)
	err := re.reject(re.session("claude-sonnet-5-5", ""), 1, "a.go:1")
	if err == nil || !strings.Contains(err.Error(), "sonnet 5.5 can't reject") {
		t.Fatalf("5.5 against a finding recorded while sonnet was 5.6: %v", err)
	}
	if err := re.reject(re.session("claude-sonnet-5-6", ""), 1, "a.go:1"); err != nil {
		t.Errorf("5.6 against it: %v", err)
	}
}

// A runner on an older claude CLI runs 5.5 when asked for "sonnet", and its
// session says so.
func TestShortNamedJobRejectsAsTheModelItsSessionRecorded(t *testing.T) {
	re := newRejectionEnv(t, "claude-sonnet-5-6")
	re.aliasesMoved(true)
	res, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'agent', '{"model":"sonnet","effort":"high"}', 60, 1000)`, re.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	job, _ := res.LastInsertId()
	ag := *re.admin
	ag.Agent, ag.RunnerJob = "claude", job
	ran := re.session("claude-sonnet-5-5", "")
	re.exec(`UPDATE agent_sessions SET runner_job = ? WHERE id = ?`, job, ran.Session)
	if err := re.reject(&ag, 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "sonnet 5.5 (high) can't reject") {
		t.Fatalf("err = %v", err)
	}
	re.exec(`UPDATE agent_sessions SET model = 'claude-sonnet-5-6' WHERE id = ?`, ran.Session)
	if err := re.reject(&ag, 1, "a.go:1"); err != nil {
		t.Errorf("a job whose session ran 5.6: %v", err)
	}
}

func TestShortNamedDismissalsCountAgainstTheModelOfTheirTime(t *testing.T) {
	for _, moved := range []bool{false, true} {
		re := newReviewEnv(t)
		re.aliasesMoved(moved)
		re.llm.answers[museModel] = loginFinding
		re.llm.answers[mimoModel] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"yes","line":0,"severity":"","claim":""}]}`
		run := re.review(t)
		var prID int64
		if err := re.s.db.R.QueryRow(`SELECT pr_id FROM bot_runs WHERE id = ?`, run.ID).Scan(&prID); err != nil {
			t.Fatal(err)
		}
		re.exec(`DELETE FROM bot_findings`)
		now := re.s.nowMS()
		for range 20 {
			re.exec(`INSERT INTO bot_findings(run_id, pr_id, path, line, severity, claim, model, state, placement, ordinal, created_at, updated_at, strategy, prompt_version, verify)
				VALUES (?, ?, 'x.go', 1, 'high', 'c', 'claude sonnet (runner)', ?, 'inline', 1, ?, ?, 'diff', 'v1', ?)`, run.ID, prID, FindingDismissed, now, now, VerifyTrusted)
		}
		re.s.trustSeeds = nil
		trust, err := re.s.reviewerTrust(re.ctx)
		if err != nil {
			t.Fatal(err)
		}
		distrusted, other := "claude-sonnet-5-5", "claude-sonnet-5-6"
		if moved {
			distrusted, other = other, distrusted
		}
		if trust.trusts(distrusted) || !trust.trusts(other) {
			t.Errorf("moved=%v: trusts(%s)=%v trusts(%s)=%v, want only the second", moved, distrusted, trust.trusts(distrusted), other, trust.trusts(other))
		}
	}
}

func TestAutopilotOffersBothClaudeCodeVersions(t *testing.T) {
	ae := newAgentEnv(t)
	opts, err := ae.s.AutopilotModelOptions(ae.ctx, ae.admin)
	if err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, o := range opts.T3 {
		offered[o.Value] = true
	}
	for _, v := range []string{"t3/claudeAgent/claude-opus-5-6", "t3/claudeAgent/claude-sonnet-5-6", "t3/claudeAgent/claude-opus-5-5", "t3/antigravity/claude-opus-5-5"} {
		if !offered[v] {
			t.Errorf("%s is not offered", v)
		}
	}
	if offered["t3/antigravity/claude-opus-5-6"] {
		t.Error("Antigravity has no 5.6")
	}
}
