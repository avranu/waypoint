package core

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestAgentPRMergeCompetenceNotOwnership verifies WP-2987: any competent
// project-editor agent (>= sonnet 5.5 medium) can immediately merge any ready
// visible PR without having authored or claimed it, while weak/unknown models
// and merge-by-hand repo policies remain guarded.
func TestAgentPRMergeCompetenceNotOwnership(t *testing.T) {
	openReadyPR := func(t *testing.T, se *shipEnv, num int, sha, prAgent string) *PullRequest {
		t.Helper()
		fp := ForgePR{
			Number:  num,
			Title:   "Ready PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/" + itoa(num),
			HeadRef: "feat-" + itoa(num),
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
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET agent = ? WHERE id = ?`, prAgent, pr.ID); err != nil {
			t.Fatalf("set pr agent: %v", err)
		}
		se.sg.setChecks(sha, CommitCheck{Name: "ci", State: CheckSuccess})
		se.s.refreshPRChecks(se.ctx, pr.ID)
		se.s.Wait()
		return se.pr(num)
	}

	insertSessionWithModel := func(t *testing.T, se *shipEnv, cliID, agent, model, effort string) int64 {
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
			t.Fatalf("last insert id: %v", err)
		}
		if effort != "" {
			if _, err := se.s.db.W.ExecContext(se.ctx,
				`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', ?, 'hook', ?)`,
				id, effort, now); err != nil {
				t.Fatalf("insert effort: %v", err)
			}
		}
		return id
	}

	t.Run("competent non-author agent can immediately merge without owning or claiming PR", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 101, "cccc11110001", "anthropic/claude-fable-5-2")

		sessID := insertSessionWithModel(t, se, "sess-neon", "google/antigravity", "gemini-4-neon", "high")
		neon := agentActorFor(se.admin, "google/antigravity")
		neon.Session = sessID

		detail, err := se.s.GetPullRequest(se.ctx, neon, pr.ID)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if !detail.Shipping.CanMerge {
			t.Fatalf("expected competent non-author agent (gemini-4-neon high) to have CanMerge=true")
		}
		res, err := se.s.MergePR(se.ctx, neon, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("competent non-author immediate MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("sonnet 5.5 medium meets competence floor; sonnet 5.5 low and haiku are denied", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		pr := openReadyPR(t, se, 102, "cccc11110002", "anthropic/claude-fable-5-2")

		haikuSess := insertSessionWithModel(t, se, "sess-haiku", "anthropic/claude-code", "claude-haiku-5-5", "high")
		haiku := agentActorFor(se.admin, "anthropic/claude-code")
		haiku.Session = haikuSess
		if _, err := se.s.MergePR(se.ctx, haiku, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("haiku immediate MergePR err = %v, want ErrForbidden", err)
		}

		sonnetLowSess := insertSessionWithModel(t, se, "sess-sonnet-low", "anthropic/claude-code", "claude-sonnet-5-5", "low")
		sonnetLow := agentActorFor(se.admin, "anthropic/claude-code")
		sonnetLow.Session = sonnetLowSess
		if _, err := se.s.MergePR(se.ctx, sonnetLow, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("sonnet 5.5 low immediate MergePR err = %v, want ErrForbidden", err)
		}

		sonnetMedSess := insertSessionWithModel(t, se, "sess-sonnet-med", "anthropic/claude-code", "claude-sonnet-5-5", "medium")
		sonnetMed := agentActorFor(se.admin, "anthropic/claude-code")
		sonnetMed.Session = sonnetMedSess
		res, err := se.s.MergePR(se.ctx, sonnetMed, pr.ID, MergeInput{})
		if err != nil || !res.Merged {
			t.Fatalf("sonnet 5.5 medium immediate MergePR = %+v, %v; want merged", res, err)
		}
	})

	t.Run("merge-by-hand repo policy still blocks immediate agent merge", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		se.policy(MergePolicyInput{AutoMerge: ptr(false)})
		pr := openReadyPR(t, se, 103, "cccc11110003", "anthropic/claude-fable-5-2")

		sessID := insertSessionWithModel(t, se, "sess-opus", "anthropic/claude-code", "claude-opus-5-5", "high")
		opus := agentActorFor(se.admin, "anthropic/claude-code")
		opus.Session = sessID
		if _, err := se.s.MergePR(se.ctx, opus, pr.ID, MergeInput{}); !IsInvalid(err) || !strings.Contains(err.Error(), "by hand") {
			t.Fatalf("immediate agent merge on merge-by-hand repo err = %v, want invalid mentioning 'by hand'", err)
		}
	})
}

// TestAgentStopBabysitWithOpenReviewComments verifies WP-2987: an agent can
// always stop a babysitter even when open review comments remain, and stopping
// it does NOT silently waive those open comments from merge readiness.
func TestAgentStopBabysitWithOpenReviewComments(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.setNotes(
		PRNote{ID: "603", Kind: "comment", Author: "carol", Body: "fix null check", At: time.Now()},
		PRNote{ID: "604", Kind: "comment", Author: "carol", Body: "add test", At: time.Now()},
	)
	pr := be.open()
	be.start(pr)
	be.s.Wait()

	// Agent must be able to stop babysitting even with 2 undealt review comments.
	b, err := be.s.StopBabysit(be.ctx, be.agent, pr.ID)
	if err != nil {
		t.Fatalf("agent StopBabysit with open comments failed: %v", err)
	}
	if b.Active || b.State != BabysitStopped {
		t.Fatalf("babysit after agent stop = active:%v state:%q, want inactive stopped", b.Active, b.State)
	}

	// Stopping as an agent must NOT waive the undealt review comments on readiness.
	if !be.s.babysitBlocks(be.ctx, pr.ID) {
		t.Fatalf("babysitBlocks = false after agent StopBabysit; open review comments must still hold merge")
	}
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatalf("PRReadiness: %v", err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "2 review comments not dealt with") {
		t.Fatalf("readiness after agent StopBabysit = ready:%v reasons:%v; want 2 review comments still holding merge", rd.Ready, rd.Reasons)
	}

	// A person stopping the agent-stopped babysit can explicitly clear the hold.
	if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
		t.Fatalf("person StopBabysit clearing agent-stopped hold: %v", err)
	}
	if be.s.babysitBlocks(be.ctx, pr.ID) {
		t.Fatalf("babysitBlocks = true after person StopBabysit; expected cleared")
	}
}

// TestAgentPRCloseAdversarialReview verifies WP-2987:
//   - Agents must provide a concrete reason.
//   - Independent cross-family assessor agreement closes the PR atomically (disarms,
//     stops babysit, comments, closes on forge).
//   - Assessor disagreement or unavailability leaves the PR open and files a Waypoint
//     question Request for a person.
//   - Weak/unranked agents require a flagship cross-family assessor (a Tier 2 assessor
//     is rejected and files a Request instead of closing).
//   - People can close directly without an LLM assessor.
func TestAgentPRCloseAdversarialReview(t *testing.T) {
	setupCloseEnv := func(t *testing.T, sharedLogin bool) (*shipEnv, *closeForge, *PullRequest) {
		t.Helper()
		se := newShipEnv(t, "github")
		cf := &closeForge{shipForge: se.sg}
		se.s.Forges = cf
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		if sharedLogin {
			if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forge_people SET person_only = 0 WHERE forge_id = ?`, se.f.ID); err != nil {
				t.Fatalf("mark forge_people shared: %v", err)
			}
		}
		fp := ForgePR{
			Number:  201,
			Title:   "Obsolete gitleaks workaround",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/201",
			HeadRef: "feat-obsolete",
			BaseRef: "main",
			HeadSHA: "dddd11110001",
			State:   "draft",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(201)
		// Configure a paid provider with sonnet (mid) and neon (flagship)
		// on the review chain so cross-family selection can pick an assessor.
		p, err := se.s.CreateAIProvider(se.ctx, se.admin, AIProviderInput{Name: ptr("Assessors"), Kind: ptr("openai"), BaseURL: ptr("https://api.example.com/v1"), APIKey: ptr("sk-test")})
		if err != nil {
			t.Fatalf("CreateAIProvider: %v", err)
		}
		if err := se.s.SetAITask(se.ctx, se.admin, "review", p.ID, "claude-sonnet-5-5", []ChainModel{
			{ProviderID: p.ID, Model: "gemini-4-neon"},
		}); err != nil {
			t.Fatalf("SetAITask: %v", err)
		}
		return se, cf, pr
	}

	t.Run("requires concrete reason for agents", func(t *testing.T) {
		se, _, pr := setupCloseEnv(t, true)
		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if _, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{Reason: "too short"}); !IsInvalid(err) {
			t.Fatalf("short reason err = %v, want invalid", err)
		}
	})

	t.Run("person_only forge login stays person-closed", func(t *testing.T) {
		se, _, pr := setupCloseEnv(t, false)
		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		if _, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Attempting to close a PR opened by a person_only forge login.",
		}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("person_only login close err = %v, want ErrForbidden", err)
		}
	})

	t.Run("assessor agreement closes PR atomically", func(t *testing.T) {
		se, cf, pr := setupCloseEnv(t, true)
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Concrete and obsolete: forge-sync 0.23.0 already covers these allowlists."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		res, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Obsolete because forge-sync 0.23.0 built-in allowlists already unblocked mirroring and no unique code remains.",
		})
		if err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}
		if !res.Closed {
			t.Fatalf("expected PR closed after assessor approval, got %+v", res)
		}
		if res.AssessorModel != "claude-sonnet-5-5" {
			t.Fatalf("AssessorModel = %q, want claude-sonnet-5-5 (cross-family from gemini)", res.AssessorModel)
		}
		if res.RequestCode != "" {
			t.Fatalf("unexpected RequestCode %q on approved close", res.RequestCode)
		}
		if got := se.pr(201).State; got != "closed" {
			t.Fatalf("PR state = %q, want closed", got)
		}
		if len(cf.closedNumbers()) != 1 || cf.closedNumbers()[0] != 201 {
			t.Fatalf("forge closed = %v, want [201]", cf.closedNumbers())
		}
	})

	t.Run("assessor disagreement leaves PR open and files a Request", func(t *testing.T) {
		se, cf, pr := setupCloseEnv(t, true)
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"PR still carries unmerged regression test worth keeping."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		res, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Closing because we think another PR might overlap with it.",
		})
		if err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}
		if res.Closed {
			t.Fatalf("PR should stay open when assessor disagrees")
		}
		if res.RequestCode == "" {
			t.Fatalf("expected a Waypoint Request to be filed on assessor disagreement, got empty RequestCode (warn=%q)", res.Warning)
		}
		if got := se.pr(201).State; got == "closed" {
			t.Fatalf("PR state = closed; expected open/draft after assessor disagreement")
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge closed = %v, want empty on disagreement", cf.closedNumbers())
		}
	})

	t.Run("weak agent requires flagship assessor (Tier 2 sonnet rejected -> files Request)", func(t *testing.T) {
		se, cf, pr := setupCloseEnv(t, true)
		// Configure ONLY a Tier 2 (sonnet) assessor; gemini-flash (below floor) needs flagship+.
		p, err := se.s.CreateAIProvider(se.ctx, se.admin, AIProviderInput{Name: ptr("MidOnly"), Kind: ptr("openai"), BaseURL: ptr("https://api.example.com/v1"), APIKey: ptr("sk-mid")})
		if err != nil {
			t.Fatalf("CreateAIProvider: %v", err)
		}
		if err := se.s.SetAITask(se.ctx, se.admin, "review", p.ID, "claude-sonnet-5-5", nil); err != nil {
			t.Fatalf("SetAITask: %v", err)
		}
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Looks fine."}`

		flash := agentActorFor(se.admin, "google/gemini-flash")
		res, err := se.s.ClosePullRequest(se.ctx, flash, pr.ID, ClosePRInput{
			Reason: "Closing this PR as obsolete because the fix landed elsewhere on main.",
		})
		if err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}
		if res.Closed {
			t.Fatalf("weak agent close must not be approved by non-flagship assessor")
		}
		if res.RequestCode == "" {
			t.Fatalf("expected Request filed when weak agent lacks flagship assessor")
		}
		if len(cf.closedNumbers()) != 0 {
			t.Fatalf("forge closed = %v, want empty", cf.closedNumbers())
		}
	})

	t.Run("person closes directly without LLM assessor", func(t *testing.T) {
		se, cf, pr := setupCloseEnv(t, false)
		res, err := se.s.ClosePullRequest(se.ctx, se.admin, pr.ID, ClosePRInput{Reason: "Dropping."})
		if err != nil {
			t.Fatalf("person ClosePullRequest: %v", err)
		}
		if !res.Closed || se.pr(201).State != "closed" {
			t.Fatalf("person close failed: %+v state=%q", res, se.pr(201).State)
		}
		if len(cf.closedNumbers()) != 1 || cf.closedNumbers()[0] != 201 {
			t.Fatalf("forge closed = %v, want [201]", cf.closedNumbers())
		}
	})
}

// TestAgentPRDraftAndLabels verifies WP-2987: competent agents (>= sonnet 5.5
// medium) can undraft/draft and add/remove labels on approved PRs, while weak
// agents and merge-by-hand automerge label bypasses are refused.
func TestAgentPRDraftAndLabels(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.noWaits()
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	fp := ForgePR{
		Number:  205,
		Title:   "WIP: Improve queue",
		Author:  "robin",
		URL:     "https://git.example.com/me/app/pulls/205",
		HeadRef: "feat-queue",
		BaseRef: "main",
		HeadSHA: "eeee11110001",
		State:   "draft",
	}
	se.fg.setPR(se.f, "me/app", fp, sampleDiff)
	se.pullHook("opened", fp)
	se.s.Wait()
	pr := se.pr(205)

	haiku := agentActorFor(se.admin, "anthropic/claude-haiku-5-5")
	neon := agentActorFor(se.admin, "google/gemini-4-neon-high")

	if _, err := se.s.SetPRDraft(se.ctx, haiku, pr.ID, false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("haiku undraft err = %v, want ErrForbidden", err)
	}
	if _, err := se.s.ChangePullRequestLabels(se.ctx, haiku, pr.ID, ChangePRLabelsInput{Add: []string{"backend"}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("haiku label err = %v, want ErrForbidden", err)
	}

	// Competent agent undrafts and re-drafts cleanly.
	detail, err := se.s.SetPRDraft(se.ctx, neon, pr.ID, false)
	if err != nil {
		t.Fatalf("neon undraft: %v", err)
	}
	if detail.State != "open" {
		t.Fatalf("state after undraft = %q, want open", detail.State)
	}
	detail, err = se.s.SetPRDraft(se.ctx, neon, pr.ID, true)
	if err != nil {
		t.Fatalf("neon draft: %v", err)
	}
	if detail.State != "draft" {
		t.Fatalf("state after draft = %q, want draft", detail.State)
	}

	// Competent agent adds and removes labels cleanly.
	detail, err = se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Add: []string{"backend", "priority"}})
	if err != nil {
		t.Fatalf("neon add labels: %v", err)
	}
	if !strings.Contains(strings.Join(se.pr(205).Labels, ","), "backend") {
		t.Fatalf("labels after add = %v, want backend", se.pr(205).Labels)
	}
	if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Remove: []string{"priority"}}); err != nil {
		t.Fatalf("neon remove label: %v", err)
	}
	if strings.Contains(strings.Join(se.pr(205).Labels, ","), "priority") {
		t.Fatalf("labels after remove = %v, should not contain priority", se.pr(205).Labels)
	}
	_ = detail
}
