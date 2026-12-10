package core

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestQuotaSkipOnlyPassLaunchesNoCouncilSibling: a pass let through a quota
// pause only to skip (c9416) reaches settleCouncilSiblings as well as the
// direct launches in planReview. There it launches no sibling (no floor retry,
// no deferred family), and the families it would have launched keep the
// council waiting instead of settling without them (audit 3960.2). Out of
// skip-only, the same call launches the family.
func TestQuotaSkipOnlyPassLaunchesNoCouncilSibling(t *testing.T) {
	a, box := auditAPEnv(t)
	gw := &taskLLM{LLM: a.s.LLM, tasks: map[string]*gatewayTask{}}
	a.s.LLM = gw
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{BaseURL: "https://openllms.test", APIKey: "k", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	// One gateway slot besides the primary's: gemini takes it, claude waits.
	on := true
	maxGW := 2
	fams := []string{"grok", "gemini", "claude"}
	stakes := []string{"high", "elevated"}
	if _, err := a.s.SavePipeline(a.ctx, a.admin, a.p.Key, "", pipeline.SaveOverrideInput{
		Overrides: pipeline.ConfigOverride{MultiModel: &pipeline.MultiModelOverride{
			Enabled: &on, Families: &fams, TriggerStakes: &stakes, MaxConcurrentGateway: &maxGW,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High-risk auth change", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 12, "abc123")
	a.stopWith("Shipped #12.")
	st := a.step()
	roundID := st.reviewID.Int64
	if _, err := a.s.db.W.Exec(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
		VALUES (?, ?, ?, 'acme/app', 'abc123', 'floor:sensitive_path', 'review', '{"files":2,"added":25,"sensitive":["internal/auth/login.go"]}', 0)`,
		roundID, first.ID, a.p.ID); err != nil {
		t.Fatal(err)
	}
	a.tick(61 * time.Second)
	a.s.Wait()

	siblings := func() []string {
		t.Helper()
		rows, err := a.s.db.R.Query(`SELECT target_family FROM code_audits WHERE request_key LIKE ? ORDER BY id`, roundFamilyPrefix(roundID))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var f string
			if err := rows.Scan(&f); err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	}
	if got := siblings(); !slices.Equal(got, []string{"gemini"}) {
		t.Fatalf("siblings at launch = %v, want [gemini] (claude deferred by the cap)", got)
	}

	// Gemini's job fails: a gateway slot is free for claude.
	for range 4 {
		w := a.poll(a.admin, box, RunnerPoll{})
		if w.Job == nil {
			break
		}
		if agentJobOf(t, w.Job).GatewayTargetFamily == "gemini" {
			if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, w.Job.ID, RunnerFinish{State: "failed", Error: "refused"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	a.s.Wait()

	ra, primary := a.roundAuditRow(roundID)
	if primary == nil {
		t.Fatal("no primary audit")
	}
	round := a.round(roundID)
	now := a.clockNow().UnixMilli()
	wait, err := a.s.settleCouncilSiblings(withQuotaSkipOnly(a.ctx), st, round, nil, primary, ra.at, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := siblings(); !slices.Equal(got, []string{"gemini"}) {
		t.Fatalf("a skip-only pass launched council siblings: %v", got)
	}
	if wait == "" {
		t.Fatal("skip-only settlement didn't wait for the family it held back")
	}
	var settled sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT council_settled_at FROM work_log WHERE id = ?`, roundID).Scan(&settled); err != nil {
		t.Fatal(err)
	}
	if settled.Valid {
		t.Fatal("a skip-only pass settled the council without the family it held back")
	}
	// The round's audits by any other key: none starts on a skip-only pass.
	if _, err := a.s.requestRoundAudit(withQuotaSkipOnly(a.ctx), round, AuditInput{requestKey: fmt.Sprintf(reviewerAuditKey, roundID)}); err == nil {
		t.Fatal("a skip-only pass asked for a Claude reviewer")
	}
	if rv, err := a.s.roundReviewer(a.ctx, roundID); err != nil || rv != nil {
		t.Fatalf("reviewer = %+v err=%v, want none", rv, err)
	}

	// Out of the pause, the same settlement launches claude.
	if _, err := a.s.settleCouncilSiblings(a.ctx, st, round, nil, primary, ra.at, now); err != nil {
		t.Fatal(err)
	}
	if got := siblings(); !slices.Contains(got, "claude") {
		t.Fatalf("siblings after the pause = %v, want claude launched", got)
	}
}
