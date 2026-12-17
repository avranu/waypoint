package core

import (
	"errors"
	"fmt"
	"testing"
)

func TestMergeOwnership(t *testing.T) {
	openReadyPR := func(t *testing.T, se *shipEnv, num int, sha, agent string) *PullRequest {
		t.Helper()
		fp := ForgePR{
			Number:  num,
			Title:   fmt.Sprintf("PR #%d", num),
			Author:  "robin",
			URL:     fmt.Sprintf("https://github.com/me/app/pull/%d", num),
			HeadRef: fmt.Sprintf("feat-%d", num),
			HeadSHA: sha,
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(num)
		if err := se.s.DisarmMerge(se.ctx, se.admin, pr.ID); err != nil {
			t.Fatalf("disarm PR #%d: %v", num, err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET agent = ? WHERE id = ?`, agent, pr.ID); err != nil {
			t.Fatalf("set pr agent: %v", err)
		}
		se.sg.setChecks(sha, CommitCheck{Name: "ci", State: CheckSuccess})
		se.s.refreshPRChecks(se.ctx, pr.ID)
		se.s.Wait()
		return se.pr(num)
	}

	canMerge := func(t *testing.T, se *shipEnv, actor *Actor, prID int64) bool {
		t.Helper()
		detail, err := se.s.GetPullRequest(se.ctx, actor, prID)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if detail.Shipping == nil {
			t.Fatalf("expected Shipping details on open PR %d", prID)
		}
		return detail.Shipping.CanMerge
	}

	insertSession := func(t *testing.T, se *shipEnv, cliID, agent string) int64 {
		t.Helper()
		now := se.s.nowMS()
		res, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, state, started_at, last_seen_at)
			 VALUES (?, 'box', ?, 'claude', ?, ?, 'working', ?, ?)`,
			se.admin.User.ID, cliID, agent, cliID, now, now)
		if err != nil {
			t.Fatalf("insert agent_sessions: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("session last insert id: %v", err)
		}
		return id
	}

	claimPRForSession := func(t *testing.T, se *shipEnv, prID, sessID int64) {
		t.Helper()
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO pr_claims(pull_id, session_id, claimed_at, expires_at) VALUES (?, ?, ?, ?)`,
			prID, sessID, now, now+ClaimLease.Milliseconds()); err != nil {
			t.Fatalf("insert pr_claims: %v", err)
		}
	}

	t.Run("same family different model is denied", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 10, "aaaa11110001", "anthropic/claude-fable-5-2")

		haiku := agentActorFor(se.admin, "anthropic/claude-haiku-5-5")
		if canMerge(t, se, haiku, pr.ID) {
			t.Fatalf("haiku should not have CanMerge=true on fable's PR")
		}
		if _, err := se.s.MergePR(se.ctx, haiku, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("haiku immediate MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("cross-family agent with active claim on linked issue owns PR and blocks original author", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 11, "aaaa11110002", "anthropic/claude-fable-5-2")

		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Linked task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss.ID, pr.URL, pr.Repo, pr.Number, pr.Title, now); err != nil {
			t.Fatalf("insert external_links: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE issues SET claimed_by = ?, claimed_until = ? WHERE id = ?`,
			"google/gemini-4-neon-high", now+ClaimLease.Milliseconds(), iss.ID); err != nil {
			t.Fatalf("claim issue: %v", err)
		}

		fable := agentActorFor(se.admin, "anthropic/claude-fable-5-2")
		if canMerge(t, se, fable, pr.ID) {
			t.Fatalf("fable should not have CanMerge=true while gemini holds the linked issue")
		}
		if _, err := se.s.MergePR(se.ctx, fable, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("fable immediate MergePR while gemini holds linked issue err = %v, want ErrForbidden", err)
		}

		gemini := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if !canMerge(t, se, gemini, pr.ID) {
			t.Fatalf("gemini with active claim on linked issue should have CanMerge=true")
		}
		res, err := se.s.MergePR(se.ctx, gemini, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("gemini immediate MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("cross-family agent with matching live pr_claims session can merge", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 12, "aaaa11110003", "anthropic/claude-code")

		sessID := insertSession(t, se, "sess-12", "google/gemini-4-neon-high")
		claimPRForSession(t, se, pr.ID, sessID)

		gemini := agentActorFor(se.admin, "google/gemini-4-neon-high")
		gemini.Session = sessID
		if !canMerge(t, se, gemini, pr.ID) {
			t.Fatalf("gemini holding pr_claims session should have CanMerge=true")
		}
		res, err := se.s.MergePR(se.ctx, gemini, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("gemini with pr_claims session MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("unrelated agent without claim is denied", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 13, "aaaa11110004", "anthropic/claude-fable-5-2")

		for _, id := range []string{"openai/codex", "google/gemini-4-neon-high"} {
			act := agentActorFor(se.admin, id)
			if canMerge(t, se, act, pr.ID) {
				t.Fatalf("%s without claim should not have CanMerge=true", id)
			}
			if _, err := se.s.MergePR(se.ctx, act, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s immediate MergePR err = %v, want ErrForbidden", id, err)
			}
		}
	})

	t.Run("different live session with same agent identity is denied when S1 holds pr_claims", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 14, "aaaa11110005", "anthropic/claude-fable-5-2")

		s1 := insertSession(t, se, "sess-s1", "anthropic/claude-fable-5-2")
		s2 := insertSession(t, se, "sess-s2", "anthropic/claude-fable-5-2")
		claimPRForSession(t, se, pr.ID, s1)

		fableS2 := agentActorFor(se.admin, "anthropic/claude-fable-5-2")
		fableS2.Session = s2
		if canMerge(t, se, fableS2, pr.ID) {
			t.Fatalf("S2 should not have CanMerge=true while live session S1 holds pr_claims")
		}
		if _, err := se.s.MergePR(se.ctx, fableS2, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("S2 immediate MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("exact authenticated identity fallback succeeds when unclaimed", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 15, "aaaa11110006", "anthropic/claude-fable-5-2")

		fable := agentActorFor(se.admin, "anthropic/claude-fable-5-2")
		if !canMerge(t, se, fable, pr.ID) {
			t.Fatalf("exact identity match should have CanMerge=true")
		}
		res, err := se.s.MergePR(se.ctx, fable, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("exact identity immediate MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("unidentified MCP actor is denied", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 16, "aaaa11110007", "anthropic/claude-fable-5-2")

		mcp := &Actor{User: se.admin.User, MCP: true}
		if canMerge(t, se, mcp, pr.ID) {
			t.Fatalf("unidentified MCP actor should not have CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, mcp, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unidentified MCP actor immediate MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("paused run superseded by a newer ended run does not retain ownership", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 18, "aaaa11110009", "anthropic/claude-fable-5-2")

		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Released task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss.ID, pr.URL, pr.Repo, pr.Number, pr.Title, now); err != nil {
			t.Fatalf("insert external_links: %v", err)
		}
		sOld := insertSession(t, se, "sess-old", "google/gemini-4-neon-high")
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'google/gemini-4-neon-high', '', ?, ?, ?, 'paused', ?)`,
			iss.ID, se.admin.User.ID, now-5000, now-4000, sOld); err != nil {
			t.Fatalf("insert paused run: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'anthropic/claude-fable-5-2', '', ?, ?, ?, 'released', NULL)`,
			iss.ID, se.admin.User.ID, now-3000, now-2000); err != nil {
			t.Fatalf("insert newer ended run: %v", err)
		}

		geminiOld := agentActorFor(se.admin, "google/gemini-4-neon-high")
		geminiOld.Session = sOld
		if canMerge(t, se, geminiOld, pr.ID) {
			t.Fatalf("superseded paused run should not grant CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, geminiOld, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("superseded paused run MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("human user is allowed", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 17, "aaaa11110008", "anthropic/claude-fable-5-2")

		if !canMerge(t, se, se.admin, pr.ID) {
			t.Fatalf("human editor should have CanMerge=true")
		}
		res, err := se.s.MergePR(se.ctx, se.admin, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("human immediate MergePR = %+v, %v; want merged", res, err)
		}
	})
}
