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

	t.Run("body-parsed pr.Agent alone never grants sessionless ownership (WP-2706)", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 15, "aaaa11110006", "anthropic/claude-fable-5-2")

		fable := agentActorFor(se.admin, "anthropic/claude-fable-5-2")
		if canMerge(t, se, fable, pr.ID) {
			t.Fatalf("sessionless agent should not have CanMerge=true solely from pr.Agent")
		}
		if _, err := se.s.MergePR(se.ctx, fable, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("sessionless agent MergePR err = %v, want ErrForbidden", err)
		}
		// With a verified opener session recorded on pull_requests.session_id, ownership succeeds.
		sFable := insertSession(t, se, "sess-fable-15", "anthropic/claude-fable-5-2")
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET session_id = ? WHERE id = ?`, sFable, pr.ID); err != nil {
			t.Fatal(err)
		}
		fableSess := agentActorFor(se.admin, "anthropic/claude-fable-5-2")
		fableSess.Session = sFable
		if !canMerge(t, se, fableSess, pr.ID) {
			t.Fatalf("verified opener session should have CanMerge=true")
		}
		res, err := se.s.MergePR(se.ctx, fableSess, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("verified opener session MergePR = %+v, %v; want merged", res, err)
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

	t.Run("agent-bound token cannot hijack another agent's live pr_claims or agent_runs session", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings

		// Case A: live pr_claims session owned by gemini.
		pr1 := openReadyPR(t, se, 19, "aaaa11110019", "anthropic/claude-fable-5-2")
		sGemini := insertSession(t, se, "sess-gem-19", "google/gemini-4-neon-high")
		claimPRForSession(t, se, pr1.ID, sGemini)

		haikuSpoof := &Actor{
			User:       se.admin.User,
			Agent:      "anthropic/claude-haiku-5-5",
			TokenAgent: "anthropic/claude-haiku-5-5",
			Session:    sGemini,
		}
		if canMerge(t, se, haikuSpoof, pr1.ID) {
			t.Fatalf("agent-bound haiku token pointing at gemini pr_claims session should not have CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, haikuSpoof, pr1.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("agent-bound haiku token pointing at gemini pr_claims session MergePR err = %v, want ErrForbidden", err)
		}

		// Case B: live agent_runs session on a linked issue owned by gemini.
		pr2 := openReadyPR(t, se, 20, "aaaa11110020", "anthropic/claude-fable-5-2")
		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Gemini linked task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss.ID, pr2.URL, pr2.Repo, pr2.Number, pr2.Title, now); err != nil {
			t.Fatalf("insert external_links: %v", err)
		}
		sGemini2 := insertSession(t, se, "sess-gem-20", "google/gemini-4-neon-high")
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'google/gemini-4-neon-high', '', ?, ?, NULL, '', ?)`,
			iss.ID, se.admin.User.ID, now-1000, sGemini2); err != nil {
			t.Fatalf("insert agent_runs: %v", err)
		}

		haikuSpoofRun := &Actor{
			User:       se.admin.User,
			Agent:      "anthropic/claude-haiku-5-5",
			TokenAgent: "anthropic/claude-haiku-5-5",
			Session:    sGemini2,
		}
		if canMerge(t, se, haikuSpoofRun, pr2.ID) {
			t.Fatalf("agent-bound haiku token pointing at gemini agent_runs session should not have CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, haikuSpoofRun, pr2.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("agent-bound haiku token pointing at gemini agent_runs session MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("live agent_runs on linked issue blocks identity fallback when claimed_until is zero", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 21, "aaaa11110021", "anthropic/claude-code")

		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Live run task"})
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
			`UPDATE issues SET claimed_by = '', claimed_until = 0 WHERE id = ?`, iss.ID); err != nil {
			t.Fatalf("clear claimed_until: %v", err)
		}

		s1 := insertSession(t, se, "sess-21-s1", "anthropic/claude-code")
		s2 := insertSession(t, se, "sess-21-s2", "anthropic/claude-code")
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'anthropic/claude-code', '', ?, ?, NULL, '', ?)`,
			iss.ID, se.admin.User.ID, now-1000, s1); err != nil {
			t.Fatalf("insert open agent_runs: %v", err)
		}

		// Session s2 must be refused.
		actS2 := agentActorFor(se.admin, "anthropic/claude-code")
		actS2.Session = s2
		if canMerge(t, se, actS2, pr.ID) {
			t.Fatalf("session s2 should not have CanMerge=true while live session s1 holds open run")
		}
		if _, err := se.s.MergePR(se.ctx, actS2, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("session s2 MergePR err = %v, want ErrForbidden", err)
		}

		// Session 0 must also be refused (identity fallback must not bypass live run in s1).
		actNoSess := agentActorFor(se.admin, "anthropic/claude-code")
		actNoSess.Session = 0
		if canMerge(t, se, actNoSess, pr.ID) {
			t.Fatalf("session 0 should not have CanMerge=true while live session s1 holds open run")
		}
		if _, err := se.s.MergePR(se.ctx, actNoSess, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("session 0 MergePR err = %v, want ErrForbidden", err)
		}

		// Paused run under live session s1 must also refuse both s2 and session 0.
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE agent_runs SET ended_at = ?, outcome = 'paused' WHERE issue_id = ?`,
			now-500, iss.ID); err != nil {
			t.Fatalf("pause agent_runs: %v", err)
		}
		if canMerge(t, se, actS2, pr.ID) {
			t.Fatalf("session s2 should not have CanMerge=true while live session s1 holds paused run")
		}
		if _, err := se.s.MergePR(se.ctx, actS2, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("session s2 paused run MergePR err = %v, want ErrForbidden", err)
		}
		if canMerge(t, se, actNoSess, pr.ID) {
			t.Fatalf("session 0 should not have CanMerge=true while live session s1 holds paused run")
		}
		if _, err := se.s.MergePR(se.ctx, actNoSess, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("session 0 paused run MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("expired leases and stale session issue_id do not grant ownership", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		now := se.s.nowMS()
		expiredAt := now - ClaimLease.Milliseconds() - 60_000

		// 1) Expired pr_claims lease.
		pr1 := openReadyPR(t, se, 22, "aaaa11110022", "anthropic/claude-fable-5-2")
		sExp := insertSession(t, se, "sess-exp-22", "google/gemini-4-neon-high")
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, expiredAt, sExp); err != nil {
			t.Fatalf("backdate session last_seen_at: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO pr_claims(pull_id, session_id, claimed_at, expires_at) VALUES (?, ?, ?, ?)`,
			pr1.ID, sExp, expiredAt-1000, expiredAt); err != nil {
			t.Fatalf("insert expired pr_claims: %v", err)
		}
		geminiExp := agentActorFor(se.admin, "google/gemini-4-neon-high")
		geminiExp.Session = sExp
		if canMerge(t, se, geminiExp, pr1.ID) {
			t.Fatalf("expired pr_claims lease should not grant CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, geminiExp, pr1.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expired pr_claims MergePR err = %v, want ErrForbidden", err)
		}

		// 2) Expired issues.claimed_until.
		pr2 := openReadyPR(t, se, 23, "aaaa11110023", "anthropic/claude-fable-5-2")
		iss2, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Expired claim task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss2.ID, pr2.URL, pr2.Repo, pr2.Number, pr2.Title, now); err != nil {
			t.Fatalf("insert external_links: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE issues SET claimed_by = ?, claimed_until = ? WHERE id = ?`,
			"google/gemini-4-neon-high", now-60_000, iss2.ID); err != nil {
			t.Fatalf("set expired issue claim: %v", err)
		}
		gemini2 := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if canMerge(t, se, gemini2, pr2.ID) {
			t.Fatalf("expired issues.claimed_until should not grant CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, gemini2, pr2.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expired issues.claimed_until MergePR err = %v, want ErrForbidden", err)
		}

		// 3) Stale agent_sessions.issue_id with no active claim or run.
		pr3 := openReadyPR(t, se, 24, "aaaa11110024", "anthropic/claude-fable-5-2")
		iss3, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Stale session task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss3.ID, pr3.URL, pr3.Repo, pr3.Number, pr3.Title, now); err != nil {
			t.Fatalf("insert external_links: %v", err)
		}
		sStale := insertSession(t, se, "sess-stale-24", "google/gemini-4-neon-high")
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss3.ID, sStale); err != nil {
			t.Fatalf("set stale session issue_id: %v", err)
		}
		gemini3 := agentActorFor(se.admin, "google/gemini-4-neon-high")
		gemini3.Session = sStale
		if canMerge(t, se, gemini3, pr3.ID) {
			t.Fatalf("stale agent_sessions.issue_id should not grant CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, gemini3, pr3.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("stale agent_sessions.issue_id MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("active claim on issue linked to a different PR does not grant ownership", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings

		prFable := openReadyPR(t, se, 28, "aaaa11110028", "anthropic/claude-fable-5-2")
		prHaiku := openReadyPR(t, se, 29, "aaaa11110029", "anthropic/claude-haiku-5-5")

		issHaiku, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Haiku task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			issHaiku.ID, prHaiku.URL, prHaiku.Repo, prHaiku.Number, prHaiku.Title, now); err != nil {
			t.Fatalf("insert external_links: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE issues SET claimed_by = ?, claimed_until = ? WHERE id = ?`,
			"anthropic/claude-haiku-5-5", now+ClaimLease.Milliseconds(), issHaiku.ID); err != nil {
			t.Fatalf("claim haiku issue: %v", err)
		}

		haiku := agentActorFor(se.admin, "anthropic/claude-haiku-5-5")
		if canMerge(t, se, haiku, prFable.ID) {
			t.Fatalf("haiku claiming issue for PR #29 should not have CanMerge=true on fable's PR #28")
		}
		if _, err := se.s.MergePR(se.ctx, haiku, prFable.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("haiku MergePR on fable's PR #28 err = %v, want ErrForbidden", err)
		}
	})

	t.Run("5043.2 personal-token session mismatch cannot hijack live pr_claims or agent_runs", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings

		// Case A: live pr_claims owned by gemini; personal token with TokenAgent="" and Agent=haiku points at gemini's session.
		pr1 := openReadyPR(t, se, 30, "aaaa11110030", "anthropic/claude-fable-5-2")
		sGemini := insertSession(t, se, "sess-gem-30", "google/gemini-4-neon-high")
		claimPRForSession(t, se, pr1.ID, sGemini)

		haikuPersonal := &Actor{
			User:       se.admin.User,
			Agent:      "anthropic/claude-haiku-5-5",
			TokenAgent: "",
			Session:    sGemini,
		}
		if canMerge(t, se, haikuPersonal, pr1.ID) {
			t.Fatalf("personal-token haiku pointing at gemini pr_claims session should not have CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, haikuPersonal, pr1.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("personal-token haiku pr_claims MergePR err = %v, want ErrForbidden", err)
		}

		// Legitimate personal-token gemini on its own session succeeds.
		geminiPersonal := &Actor{
			User:       se.admin.User,
			Agent:      "google/gemini-4-neon-high",
			TokenAgent: "",
			Session:    sGemini,
		}
		if !canMerge(t, se, geminiPersonal, pr1.ID) {
			t.Fatalf("personal-token gemini on its own pr_claims session should have CanMerge=true")
		}

		// Case B: live agent_runs on a linked issue owned by gemini; personal token with Agent=haiku points at gemini's session.
		pr2 := openReadyPR(t, se, 31, "aaaa11110031", "anthropic/claude-fable-5-2")
		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Personal token run task"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss.ID, pr2.URL, pr2.Repo, pr2.Number, pr2.Title, now); err != nil {
			t.Fatalf("insert external_links: %v", err)
		}
		sGemini2 := insertSession(t, se, "sess-gem-31", "google/gemini-4-neon-high")
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'google/gemini-4-neon-high', '', ?, ?, NULL, '', ?)`,
			iss.ID, se.admin.User.ID, now-1000, sGemini2); err != nil {
			t.Fatalf("insert agent_runs: %v", err)
		}

		haikuPersonalRun := &Actor{
			User:       se.admin.User,
			Agent:      "anthropic/claude-haiku-5-5",
			TokenAgent: "",
			Session:    sGemini2,
		}
		if canMerge(t, se, haikuPersonalRun, pr2.ID) {
			t.Fatalf("personal-token haiku pointing at gemini agent_runs session should not have CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, haikuPersonalRun, pr2.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("personal-token haiku agent_runs MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("5043.1 and 5081.1 session-scoped ownership protects Opus/Fable/Neon PRs across harnesses without model-string matching", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		now := se.s.nowMS()

		openViaWaypoint := func(num int, sha string, opener *Actor, webhookAgent string) int64 {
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
			prID, err := se.s.recordOpened(se.ctx, opener, se.p.ID, se.f, "me/app", &fp, false, 0, false)
			if err != nil {
				t.Fatalf("recordOpened #%d: %v", num, err)
			}
			if err := se.s.DisarmMerge(se.ctx, se.admin, prID); err != nil {
				t.Fatalf("DisarmMerge #%d: %v", num, err)
			}
			if webhookAgent != "" {
				if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET agent = ? WHERE id = ?`, webhookAgent, prID); err != nil {
					t.Fatalf("set webhook agent #%d: %v", num, err)
				}
			}
			se.sg.setChecks(sha, CommitCheck{Name: "ci", State: CheckSuccess})
			se.s.refreshPRChecks(se.ctx, prID)
			se.s.Wait()
			return prID
		}

		sOpus := insertSession(t, se, "sess-cc-opus", "anthropic/claude-code")
		sOpus2 := insertSession(t, se, "sess-cc-opus-2", "anthropic/claude-code")
		sHaiku := insertSession(t, se, "sess-cc-haiku", "anthropic/claude-code")
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id IN (?, ?)`, sOpus, sOpus2); err != nil {
			t.Fatalf("set opus session models: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE agent_sessions SET model = 'claude-haiku-5-5' WHERE id = ?`, sHaiku); err != nil {
			t.Fatalf("set haiku session model: %v", err)
		}
		ccOpus := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sOpus}
		ccOpus2 := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sOpus2}
		ccHaiku := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sHaiku}
		ccNoSess := &Actor{User: se.admin.User, Agent: "anthropic/claude-code"}
		haikuDirect := agentActorFor(se.admin, "anthropic/claude-haiku-5-5")
		opusDirect := agentActorFor(se.admin, "anthropic/claude-opus-5-5")

		// Case A (5043.1 & 5081.1): PR opened via Waypoint by sOpus, then webhook rewrote
		// pull_requests.agent to anthropic/claude-opus-5-5 (no live pr_claims).
		// Durable pull_requests.session_id lets sOpus merge while blocking Haiku, a second
		// concurrent Opus session, sessionless claude-code, and sessionless direct Opus/Haiku.
		pr1ID := openViaWaypoint(32, "aaaa11110032", ccOpus, "anthropic/claude-opus-5-5")
		for _, denied := range []struct {
			name string
			act  *Actor
		}{
			{"haiku claude-code session", ccHaiku},
			{"second opus claude-code session", ccOpus2},
			{"sessionless claude-code", ccNoSess},
			{"direct haiku", haikuDirect},
			{"sessionless direct opus", opusDirect},
		} {
			if canMerge(t, se, denied.act, pr1ID) {
				t.Fatalf("%s must not have CanMerge=true on sOpus-opened PR", denied.name)
			}
			if _, err := se.s.MergePR(se.ctx, denied.act, pr1ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s MergePR on sOpus-opened PR err = %v, want ErrForbidden", denied.name, err)
			}
		}
		if !canMerge(t, se, ccOpus, pr1ID) {
			t.Fatalf("opener opus claude-code session should have CanMerge=true after webhook rewrote pull_requests.agent")
		}
		res1, err := se.s.MergePR(se.ctx, ccOpus, pr1ID, MergeInput{})
		if err != nil || !res1.Merged {
			t.Fatalf("opener opus claude-code MergePR = %+v, %v; want merged", res1, err)
		}

		// Case B: Webhook-only generic claude-code PR (no pull_requests.session_id, no pr_claims).
		// Neither Haiku nor an unrelated Opus session may merge until it holds a live pr_claims lease.
		pr2 := openReadyPR(t, se, 33, "aaaa11110033", "anthropic/claude-code")
		for _, denied := range []struct {
			name string
			act  *Actor
		}{
			{"haiku claude-code session", ccHaiku},
			{"unclaimed opus claude-code session", ccOpus},
		} {
			if canMerge(t, se, denied.act, pr2.ID) {
				t.Fatalf("%s must not have CanMerge=true on unclaimed webhook-only claude-code PR", denied.name)
			}
			if _, err := se.s.MergePR(se.ctx, denied.act, pr2.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s MergePR on unclaimed webhook-only claude-code PR err = %v, want ErrForbidden", denied.name, err)
			}
		}
		claimPRForSession(t, se, pr2.ID, sOpus)
		if canMerge(t, se, ccHaiku, pr2.ID) {
			t.Fatalf("haiku must not have CanMerge=true while opus holds pr_claims")
		}
		if canMerge(t, se, ccNoSess, pr2.ID) {
			t.Fatalf("sessionless claude-code must not have CanMerge=true while opus holds pr_claims")
		}
		if !canMerge(t, se, ccOpus, pr2.ID) {
			t.Fatalf("opus holding live pr_claims on generic claude-code PR should have CanMerge=true")
		}
		res2, err := se.s.MergePR(se.ctx, ccOpus, pr2.ID, MergeInput{})
		if err != nil || !res2.Merged {
			t.Fatalf("opus with live pr_claims MergePR = %+v, %v; want merged", res2, err)
		}

		// Case C: Linked issue claimed_by anthropic/claude-code with NO session-bound run
		// (e.g., handoff reservation): no session-backed actor (Haiku, Opus, or Fable) inherits it,
		// and a non-claiming direct Fable actor is also blocked while the issue is actively claimed.
		pr3 := openReadyPR(t, se, 35, "aaaa11110035", "anthropic/claude-fable-5-2")
		iss3, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Harness-claimed task (fable PR)"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss3.ID, pr3.URL, pr3.Repo, pr3.Number, pr3.Title, now); err != nil {
			t.Fatalf("insert external_links #35: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE issues SET claimed_by = 'anthropic/claude-code', claimed_at = ?, claimed_until = ? WHERE id = ?`,
			now-1000, now+ClaimLease.Milliseconds(), iss3.ID); err != nil {
			t.Fatalf("claim issue #35: %v", err)
		}
		sFable := insertSession(t, se, "sess-cc-fable", "anthropic/claude-code")
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE agent_sessions SET model = 'claude-fable-5-2[1m]' WHERE id = ?`, sFable); err != nil {
			t.Fatalf("set fable session model: %v", err)
		}
		ccFable := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sFable}
		fableDirect := agentActorFor(se.admin, "anthropic/claude-fable-5-2")
		for _, denied := range []struct {
			name string
			act  *Actor
		}{
			{"haiku claude-code session", ccHaiku},
			{"opus claude-code session on fable PR", ccOpus},
			{"unclaiming fable claude-code session", ccFable},
			{"non-claiming direct fable while issue is actively claimed", fableDirect},
		} {
			if canMerge(t, se, denied.act, pr3.ID) {
				t.Fatalf("%s must not have CanMerge=true on claude-code claimed issue without a matching session run", denied.name)
			}
			if _, err := se.s.MergePR(se.ctx, denied.act, pr3.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s MergePR err = %v, want ErrForbidden", denied.name, err)
			}
		}

		// Case D: Linked issue claimed_by anthropic/claude-code with generic pr.Agent;
		// once sOpus holds a live agent_runs on the linked issue, sOpus owns it while Haiku is denied.
		pr4 := openReadyPR(t, se, 36, "aaaa11110036", "anthropic/claude-code")
		iss4, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Harness-claimed task (generic PR)"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss4.ID, pr4.URL, pr4.Repo, pr4.Number, pr4.Title, now); err != nil {
			t.Fatalf("insert external_links #36: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE issues SET claimed_by = 'anthropic/claude-code', claimed_at = ?, claimed_until = ? WHERE id = ?`,
			now-2000, now+ClaimLease.Milliseconds(), iss4.ID); err != nil {
			t.Fatalf("claim issue #36: %v", err)
		}
		if canMerge(t, se, ccHaiku, pr4.ID) {
			t.Fatalf("haiku must not have CanMerge=true on generic claude-code PR with no open run")
		}
		if _, err := se.s.MergePR(se.ctx, ccHaiku, pr4.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("haiku MergePR on generic claude-code PR with no open run err = %v, want ErrForbidden", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'anthropic/claude-code', '', ?, ?, NULL, '', ?)`,
			iss4.ID, se.admin.User.ID, now-1000, sOpus); err != nil {
			t.Fatalf("insert live opus run: %v", err)
		}
		if !canMerge(t, se, ccOpus, pr4.ID) {
			t.Fatalf("opus with live agent_runs on linked issue should have CanMerge=true")
		}
		res4, err := se.s.MergePR(se.ctx, ccOpus, pr4.ID, MergeInput{})
		if err != nil || !res4.Merged {
			t.Fatalf("opus with live agent_runs MergePR = %+v, %v; want merged", res4, err)
		}

		// Case E: Non-Claude harnesses (google/antigravity) get identical session-ID protection
		// with no hardcoded harness allowlist/denylist.
		sFlash := insertSession(t, se, "sess-ag-flash", "google/antigravity")
		sNeon := insertSession(t, se, "sess-ag-neon", "google/antigravity")
		sNeon2 := insertSession(t, se, "sess-ag-neon-2", "google/antigravity")
		agFlash := &Actor{User: se.admin.User, Agent: "google/antigravity", Session: sFlash}
		agNeon := &Actor{User: se.admin.User, Agent: "google/antigravity", Session: sNeon}
		agNeon2 := &Actor{User: se.admin.User, Agent: "google/antigravity", Session: sNeon2}
		pr5ID := openViaWaypoint(37, "aaaa11110037", agNeon, "google/gemini-4-neon-high")
		for _, denied := range []struct {
			name string
			act  *Actor
		}{
			{"antigravity flash session", agFlash},
			{"second antigravity neon session", agNeon2},
		} {
			if canMerge(t, se, denied.act, pr5ID) {
				t.Fatalf("%s must not have CanMerge=true on agNeon-opened PR", denied.name)
			}
			if _, err := se.s.MergePR(se.ctx, denied.act, pr5ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s MergePR err = %v, want ErrForbidden", denied.name, err)
			}
		}
		if !canMerge(t, se, agNeon, pr5ID) {
			t.Fatalf("opener antigravity neon session should have CanMerge=true")
		}
		res5, err := se.s.MergePR(se.ctx, agNeon, pr5ID, MergeInput{})
		if err != nil || !res5.Merged {
			t.Fatalf("opener antigravity neon MergePR = %+v, %v; want merged", res5, err)
		}

		// Case F: Adopted PRs (found already open on forge) never record pull_requests.session_id.
		fpAdopt := ForgePR{
			Number:  42,
			Title:   "Adopted PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/42",
			HeadRef: "feat-42",
			HeadSHA: "aaaa11110042",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fpAdopt, sampleDiff)
		prAdoptID, err := se.s.recordOpened(se.ctx, ccHaiku, se.p.ID, se.f, "me/app", &fpAdopt, true, 0, false)
		if err != nil {
			t.Fatalf("recordOpened adopted: %v", err)
		}
		if err := se.s.DisarmMerge(se.ctx, se.admin, prAdoptID); err != nil {
			t.Fatalf("DisarmMerge adopted: %v", err)
		}
		se.sg.setChecks("aaaa11110042", CommitCheck{Name: "ci", State: CheckSuccess})
		se.s.refreshPRChecks(se.ctx, prAdoptID)
		se.s.Wait()
		if canMerge(t, se, ccHaiku, prAdoptID) {
			t.Fatalf("adopting an already-open PR must not grant durable session ownership")
		}
	})

	t.Run("5043.6 issue-claim holding-run check enforces live holder and fails closed on read errors", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings

		pr := openReadyPR(t, se, 34, "aaaa11110034", "anthropic/claude-fable-5-2")
		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Held elsewhere task"})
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
			"anthropic/claude-code", now+ClaimLease.Milliseconds(), iss.ID); err != nil {
			t.Fatalf("claim issue: %v", err)
		}
		s1 := insertSession(t, se, "sess-34-s1", "anthropic/claude-code")
		s2 := insertSession(t, se, "sess-34-s2", "anthropic/claude-code")
		// Older open run for claiming agent in s1, followed by a newer ended run for another agent
		// so the latest-run check sees the ended run and activeClaim must rely on issueRunHeldElsewhere.
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'anthropic/claude-code', '', ?, ?, NULL, '', ?)`,
			iss.ID, se.admin.User.ID, now-5000, s1); err != nil {
			t.Fatalf("insert holding run: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'google/gemini-4-neon-high', '', ?, ?, ?, 'released', NULL)`,
			iss.ID, se.admin.User.ID, now-3000, now-2000); err != nil {
			t.Fatalf("insert newer ended run: %v", err)
		}

		actS2 := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: s2}
		if canMerge(t, se, actS2, pr.ID) {
			t.Fatalf("s2 must not have CanMerge=true while s1 holds the claiming agent's open run")
		}
		if _, err := se.s.MergePR(se.ctx, actS2, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("s2 MergePR while s1 holds open run err = %v, want ErrForbidden", err)
		}
		actNoSess := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: 0}
		if _, err := se.s.MergePR(se.ctx, actNoSess, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("session 0 MergePR while s1 holds open run err = %v, want ErrForbidden", err)
		}

		// Force a read failure on agent_runs and verify MergePR fails closed (returns error, never merges).
		if _, err := se.s.db.W.ExecContext(se.ctx, `DROP TABLE agent_runs`); err != nil {
			t.Fatalf("drop agent_runs: %v", err)
		}
		if res, err := se.s.MergePR(se.ctx, actS2, pr.ID, MergeInput{}); err == nil || (res != nil && res.Merged) {
			t.Fatalf("MergePR must fail closed when holding-run read fails, got res=%+v err=%v", res, err)
		}
		if held, err := se.s.issueRunHeldElsewhere(se.ctx, actS2, iss.ID, "anthropic/claude-code"); err == nil || held {
			t.Fatalf("issueRunHeldElsewhere on dropped table = (%v, %v), want (false, non-nil error)", held, err)
		}
	})

	t.Run("arbitrary harness identity (e.g. github/copilot) enforces session ownership without a hardcoded list", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings

		pr := openReadyPR(t, se, 38, "aaaa11110038", "github/copilot")
		s1 := insertSession(t, se, "sess-copilot-1", "github/copilot")
		s2 := insertSession(t, se, "sess-copilot-2", "github/copilot")

		// An unrelated github/copilot session cannot merge a webhook-only github/copilot PR
		// without owning pr_claims, pull_requests.session_id, or a linked-issue run.
		otherSession := &Actor{User: se.admin.User, Agent: "github/copilot", Session: s2}
		if canMerge(t, se, otherSession, pr.ID) {
			t.Fatalf("unrelated github/copilot session should not have CanMerge=true on github/copilot PR")
		}
		if _, err := se.s.MergePR(se.ctx, otherSession, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unrelated github/copilot session MergePR err = %v, want ErrForbidden", err)
		}

		// Once s1 holds pr_claims, s1 owns the PR while s2 and sessionless actors are denied.
		claimPRForSession(t, se, pr.ID, s1)
		noSession := &Actor{User: se.admin.User, Agent: "github/copilot"}
		if canMerge(t, se, noSession, pr.ID) {
			t.Fatalf("sessionless github/copilot actor should not have CanMerge=true while s1 holds pr_claims")
		}
		if _, err := se.s.MergePR(se.ctx, noSession, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("sessionless github/copilot MergePR while s1 holds pr_claims err = %v, want ErrForbidden", err)
		}
		ownerSession := &Actor{User: se.admin.User, Agent: "github/copilot", Session: s1}
		if !canMerge(t, se, ownerSession, pr.ID) {
			t.Fatalf("github/copilot session holding pr_claims should have CanMerge=true")
		}
		res, err := se.s.MergePR(se.ctx, ownerSession, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("github/copilot owner session MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("5193.1 concurrent same-model session cannot merge another session's PR via shared-harness issue claim", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		now := se.s.nowMS()

		pr := openReadyPR(t, se, 39, "aaaa11110039", "anthropic/claude-fable-5-2")
		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Concurrent Fable claim"})
		if err != nil {
			t.Fatalf("CreateIssue: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'github', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss.ID, pr.URL, pr.Repo, pr.Number, pr.Title, now); err != nil {
			t.Fatalf("insert external_links #39: %v", err)
		}
		sFableA := insertSession(t, se, "sess-fable-a", "anthropic/claude-code")
		sFableB := insertSession(t, se, "sess-fable-b", "anthropic/claude-code")
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE agent_sessions SET model = 'claude-fable-5-2' WHERE id IN (?, ?)`, sFableA, sFableB); err != nil {
			t.Fatalf("set fable session models: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`UPDATE issues SET claimed_by = 'anthropic/claude-code', claimed_at = ?, claimed_until = ? WHERE id = ?`,
			now-5000, now+ClaimLease.Milliseconds(), iss.ID); err != nil {
			t.Fatalf("claim issue #39: %v", err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			 VALUES (?, 'anthropic/claude-code', '', ?, ?, ?, 'done', ?)`,
			iss.ID, se.admin.User.ID, now-4000, now-2000, sFableA); err != nil {
			t.Fatalf("insert ended run for sFableA: %v", err)
		}

		// Session B (same user, same harness, same model) did NOT claim the issue or PR -> must be denied.
		fableB := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sFableB}
		if canMerge(t, se, fableB, pr.ID) {
			t.Fatalf("concurrent same-model session B must not have CanMerge=true on session A's claimed issue PR")
		}
		if _, err := se.s.MergePR(se.ctx, fableB, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("concurrent same-model session B MergePR err = %v, want ErrForbidden", err)
		}

		// Session A (the session that actually claimed the issue) may merge.
		fableA := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sFableA}
		if !canMerge(t, se, fableA, pr.ID) {
			t.Fatalf("claiming session A should have CanMerge=true while its claim lease is active")
		}
		res, err := se.s.MergePR(se.ctx, fableA, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("claiming session A MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("5193.2 generic-harness PR stays mergeable by its opener session after pr_claims lapses", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings

		sOpener := insertSession(t, se, "sess-opener-40", "anthropic/claude-code")
		sOther := insertSession(t, se, "sess-other-40", "anthropic/claude-code")
		opener := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sOpener}
		other := &Actor{User: se.admin.User, Agent: "anthropic/claude-code", Session: sOther}
		noSess := &Actor{User: se.admin.User, Agent: "anthropic/claude-code"}

		fp := ForgePR{
			Number:  40,
			Title:   "Generic harness PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/40",
			HeadRef: "feat-40",
			HeadSHA: "aaaa11110040",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		prID, err := se.s.recordOpened(se.ctx, opener, se.p.ID, se.f, "me/app", &fp, false, 0, false)
		if err != nil {
			t.Fatalf("recordOpened: %v", err)
		}
		if err := se.s.DisarmMerge(se.ctx, se.admin, prID); err != nil {
			t.Fatalf("DisarmMerge: %v", err)
		}
		se.sg.setChecks("aaaa11110040", CommitCheck{Name: "ci", State: CheckSuccess})
		se.s.refreshPRChecks(se.ctx, prID)
		se.s.Wait()

		// Even with no live pr_claims row (lease expired/deleted), the opener session still owns the PR,
		// while another claude-code session and sessionless claude-code are denied.
		if _, err := se.s.db.W.ExecContext(se.ctx, `DELETE FROM pr_claims WHERE pull_id = ?`, prID); err != nil {
			t.Fatalf("delete pr_claims: %v", err)
		}
		if canMerge(t, se, other, prID) {
			t.Fatalf("other claude-code session must not have CanMerge=true on opener's PR")
		}
		if _, err := se.s.MergePR(se.ctx, other, prID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("other claude-code session MergePR err = %v, want ErrForbidden", err)
		}
		if canMerge(t, se, noSess, prID) {
			t.Fatalf("sessionless claude-code must not have CanMerge=true on session-opened PR")
		}
		if !canMerge(t, se, opener, prID) {
			t.Fatalf("opener session must retain CanMerge=true after pr_claims lapses")
		}
		res, err := se.s.MergePR(se.ctx, opener, prID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("opener session MergePR after pr_claims lapse = %+v, %v; want merged", res, err)
		}
	})

	t.Run("5193.3 ended or foreign session never falls back to bare agent-string match", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		now := se.s.nowMS()

		pr := openReadyPR(t, se, 41, "aaaa11110041", "anthropic/claude-fable-5-2")

		// Ended session for same user and matching agent string.
		sEnded := insertSession(t, se, "sess-ended-41", "anthropic/claude-fable-5-2")
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE agent_sessions SET state = 'ended', last_seen_at = ? WHERE id = ?`, now-ClaimLease.Milliseconds()-1000, sEnded); err != nil {
			t.Fatalf("end session: %v", err)
		}
		endedActor := &Actor{User: se.admin.User, Agent: "anthropic/claude-fable-5-2", Session: sEnded}
		if canMerge(t, se, endedActor, pr.ID) {
			t.Fatalf("ended session must not fall back to bare agent-string match")
		}
		if _, err := se.s.MergePR(se.ctx, endedActor, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("ended session MergePR err = %v, want ErrForbidden", err)
		}

		// Live session owned by another user with matching agent string.
		otherUser := se.user("alex", true)
		resUser, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, state, started_at, last_seen_at)
			 VALUES (?, 'box', 'sess-foreign-41', 'claude', 'anthropic/claude-fable-5-2', 'foreign', 'working', ?, ?)`,
			otherUser.User.ID, now, now)
		if err != nil {
			t.Fatalf("insert foreign session: %v", err)
		}
		sForeign, err := resUser.LastInsertId()
		if err != nil {
			t.Fatalf("foreign session id: %v", err)
		}
		foreignActor := &Actor{User: se.admin.User, Agent: "anthropic/claude-fable-5-2", Session: sForeign}
		if canMerge(t, se, foreignActor, pr.ID) {
			t.Fatalf("foreign-user session must not fall back to bare agent-string match")
		}
		if _, err := se.s.MergePR(se.ctx, foreignActor, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("foreign-user session MergePR err = %v, want ErrForbidden", err)
		}
	})
}
