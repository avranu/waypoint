package core

import (
	"errors"
	"fmt"
	"testing"
)

// TestMergeOwnership verifies WP-2987's competence-based immediate merge
// authority (replacing WP-2519's authorship/claim ownership restriction):
//   - Any competent project-editor agent (>= sonnet 5.5 medium) can merge any
//     ready visible PR regardless of which agent/session opened or claimed it.
//   - Weak models (Tier 1 like haiku/gemini-flash, mid-tier < sonnet 5.5, or
//     mid-tier on minimal/low reasoning) and unidentified/unranked sessions or
//     MCP actors are denied immediate merge.
//   - Session-backed actors always resolve their model from server-recorded
//     session observations (never trusting spoofed agent strings).
//   - Humans with project editor rights are always allowed.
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

	insertSession := func(t *testing.T, se *shipEnv, cliID, agent, model, effort string) int64 {
		t.Helper()
		now := se.s.nowMS()
		res, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, title, state, started_at, last_seen_at)
			 VALUES (?, 'box', ?, 'claude', ?, ?, ?, 'working', ?, ?)`,
			se.admin.User.ID, cliID, agent, model, cliID, now, now)
		if err != nil {
			t.Fatalf("insert agent_sessions: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("session last insert id: %v", err)
		}
		if effort != "" {
			if _, err := se.s.db.W.ExecContext(se.ctx,
				`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', ?, 'hook', ?)`,
				id, effort, now); err != nil {
				t.Fatalf("insert session effort: %v", err)
			}
		}
		return id
	}

	t.Run("weak models are denied immediate merge", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 10, "aaaa11110001", "anthropic/claude-fable-5-2")

		for _, weak := range []string{"anthropic/claude-haiku-5-5", "google/gemini-flash", "anthropic/claude-sonnet-5-4", "anthropic/claude-sonnet-5-5-low"} {
			act := agentActorFor(se.admin, weak)
			if canMerge(t, se, act, pr.ID) {
				t.Fatalf("%s should not have CanMerge=true", weak)
			}
			if _, err := se.s.MergePR(se.ctx, act, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s immediate MergePR err = %v, want ErrForbidden", weak, err)
			}
		}
	})

	t.Run("competent cross-family agent merges without owning or claiming PR", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr1 := openReadyPR(t, se, 11, "aaaa11110002", "anthropic/claude-fable-5-2")
		pr2 := openReadyPR(t, se, 12, "aaaa11110003", "anthropic/claude-code")

		gemini := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if !canMerge(t, se, gemini, pr1.ID) {
			t.Fatalf("gemini-4-neon-high should have CanMerge=true on another agent's PR")
		}
		if res, err := se.s.MergePR(se.ctx, gemini, pr1.ID, MergeInput{}); err != nil || !res.Merged {
			t.Fatalf("gemini-4-neon-high immediate MergePR = %+v, %v; want merged", res, err)
		}

		codex := agentActorFor(se.admin, "openai/codex")
		if !canMerge(t, se, codex, pr2.ID) {
			t.Fatalf("openai/codex should have CanMerge=true on another agent's PR")
		}
		if res, err := se.s.MergePR(se.ctx, codex, pr2.ID, MergeInput{}); err != nil || !res.Merged {
			t.Fatalf("openai/codex immediate MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("session-backed actor uses server-recorded model and blocks weak spoofing", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 13, "aaaa11110004", "anthropic/claude-fable-5-2")

		// A session recorded as haiku cannot spoof a stronger actor.Agent string.
		haikuSess := insertSession(t, se, "sess-haiku-spoof", "anthropic/claude-code", "claude-haiku-5-5", "high")
		spoof := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
		spoof.Session = haikuSess
		if canMerge(t, se, spoof, pr.ID) {
			t.Fatalf("haiku session spoofing opus should not have CanMerge=true")
		}
		if _, err := se.s.MergePR(se.ctx, spoof, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("haiku session spoofing opus MergePR err = %v, want ErrForbidden", err)
		}

		// A session recorded with no model fails closed.
		emptySess := insertSession(t, se, "sess-empty", "google/antigravity", "", "")
		emptyAct := agentActorFor(se.admin, "google/gemini-4-neon-high")
		emptyAct.Session = emptySess
		if canMerge(t, se, emptyAct, pr.ID) {
			t.Fatalf("session with no recorded model should not have CanMerge=true")
		}

		// A session recorded as sonnet 5.5 medium succeeds on any ready PR.
		sonnetSess := insertSession(t, se, "sess-sonnet-med", "anthropic/claude-code", "claude-sonnet-5-5", "medium")
		sonnetAct := agentActorFor(se.admin, "anthropic/claude-code")
		sonnetAct.Session = sonnetSess
		if !canMerge(t, se, sonnetAct, pr.ID) {
			t.Fatalf("sonnet 5.5 medium session should have CanMerge=true")
		}
		if res, err := se.s.MergePR(se.ctx, sonnetAct, pr.ID, MergeInput{}); err != nil || !res.Merged {
			t.Fatalf("sonnet 5.5 medium session MergePR = %+v, %v; want merged", res, err)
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
			t.Fatalf("MCP immediate MergePR err = %v, want ErrForbidden", err)
		}
	})

	t.Run("human user is always allowed", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 17, "aaaa11110008", "anthropic/claude-fable-5-2")

		if !canMerge(t, se, se.admin, pr.ID) {
			t.Fatalf("human editor should have CanMerge=true")
		}
		if res, err := se.s.MergePR(se.ctx, se.admin, pr.ID, MergeInput{}); err != nil || !res.Merged {
			t.Fatalf("human MergePR = %+v, %v; want merged", res, err)
		}
	})
}
