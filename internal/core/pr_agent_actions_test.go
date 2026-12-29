package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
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

	// Competent agent must be able to stop babysitting even with 2 undealt review comments.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, be.agent.Session); err != nil {
		t.Fatal(err)
	}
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

	// A person stopping the agent-stopped babysit can explicitly clear the hold
	// without re-running the full stop path (#7134.23).
	if !b.StoppedByAgent {
		t.Fatalf("expected StoppedByAgent=true after agent stop")
	}
	cleared, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatalf("person StopBabysit clearing agent-stopped hold: %v", err)
	}
	if cleared.StoppedByAgent {
		t.Fatalf("expected StoppedByAgent=false after person clear")
	}
	if be.s.babysitBlocks(be.ctx, pr.ID) {
		t.Fatalf("babysitBlocks = true after person StopBabysit; expected cleared")
	}
	var stoppedAudits, clearAudits int
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.babysit' AND detail = 'stopped'`).Scan(&stoppedAudits)
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.babysit' AND detail = 'cleared agent-stop comment hold'`).Scan(&clearAudits)
	if stoppedAudits != 1 || clearAudits != 1 {
		t.Fatalf("pr.babysit audit rows: stopped=%d cleared=%d, want 1 and 1", stoppedAudits, clearAudits)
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

// TestCheckPRAgentCompetenceBoundaries directly verifies every boundary of
// checkPRAgentCompetence (#7134.24).
func TestCheckPRAgentCompetenceBoundaries(t *testing.T) {
	cases := []struct {
		name   string
		model  strength.Model
		wantOK bool
	}{
		{"unknown empty", strength.Model{}, false},
		{"unranked name", strength.Parse("my-custom-llm", "high"), false},
		{"tier 1 haiku high", strength.Parse("claude-haiku-5-5", "high"), false},
		{"tier 1 gemini flash", strength.Parse("gemini-flash", "high"), false},
		{"sonnet 5.4 high", strength.Parse("claude-sonnet-5-4", "high"), false},
		{"sonnet 5.5 minimal", strength.Parse("claude-sonnet-5-5", "minimal"), false},
		{"sonnet 5.5 low", strength.Parse("claude-sonnet-5-5", "low"), false},
		{"sonnet 5.6 low", strength.Parse("claude-sonnet-5-6", "low"), false},
		{"sonnet 5.5 medium", strength.Parse("claude-sonnet-5-5", "medium"), true},
		{"sonnet 5.5 high", strength.Parse("claude-sonnet-5-5", "high"), true},
		{"sonnet 5.6 medium", strength.Parse("claude-sonnet-5-6", "medium"), true},
		{"flagship opus", strength.Parse("claude-opus-5-5", "medium"), true},
		{"flagship gemini neon", strength.Parse("gemini-4-neon", "low"), true},
		{"apex fable", strength.Parse("claude-fable-5-2", "low"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, why := checkPRAgentCompetence(tc.model)
			if ok != tc.wantOK {
				t.Fatalf("checkPRAgentCompetence(%v) = (%v, %q), want %v", tc.model, ok, why, tc.wantOK)
			}
		})
	}
}

type draftToggleForge struct {
	*shipForge
	toggles []bool
}

func (f *draftToggleForge) SetPRDraft(_ context.Context, _ *Forge, _ string, _ int, _ string, draft bool) error {
	f.toggles = append(f.toggles, draft)
	return nil
}

// TestAudit7134Regressions covers all bugs and security gaps found in Audit #7134:
//   - 7134.2 / 7134.12 / 7134.14: failed forge close leaves babysit/hold untouched;
//     successful agent close sets stopped_by_agent=1.
//   - 7134.3: GitLab Draft: prefix and GitHub ForgePRDraftToggler support.
//   - 7134.4 / 7134.15: automerge label guard enforces diagnose round and merge-by-hand policy.
//   - 7134.5: answering close Request "Close pull request" closes PR; "Keep pull request open" blocks retries.
//   - 7134.7: close assessor receives PR body, diff excerpt, and open review comments.
//   - 7134.8: unknown-model session still excludes its own agent family from close assessment.
//   - 7134.9: unbound bearer token cannot spoof competence via X-Waypoint-Agent header.
//   - 7134.11 / 7134.16 / 7134.18: structured pr.close.held and pr.competence.refused audit rows.
//   - 7134.23: person clearing agent-stopped babysit hold does not emit duplicate stopped tell.
func TestAudit7134Regressions(t *testing.T) {
	t.Run("7134.2 and 7134.12: failed forge close preserves babysit and comment hold; successful agent close sets stopped_by_agent", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.sharedLogins()
		cf := &closeForge{shipForge: be.sg}
		be.s.Forges = cf
		be.sg.setNotes(PRNote{ID: "611", Kind: "comment", Author: "carol", Body: "Fix race.", At: time.Now()})
		pr := be.open()
		be.start(pr)
		be.s.Wait()

		p, err := be.s.CreateAIProvider(be.ctx, be.admin, AIProviderInput{Name: ptr("Assessors"), Kind: ptr("openai"), BaseURL: ptr("https://api.example.com/v1"), APIKey: ptr("sk-test")})
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.SetAITask(be.ctx, be.admin, "review", p.ID, "claude-sonnet-5-5", nil); err != nil {
			t.Fatal(err)
		}
		be.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Safe to close."}`

		// Inject forge ClosePR failure: must return error and leave PR open, babysit active, hold intact.
		cf.closeErr = errors.New("forge 500")
		neon := agentActorFor(be.admin, "google/gemini-4-neon-high")
		if _, err := be.s.ClosePullRequest(be.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Obsolete PR superseded by upstream fix already on main.",
		}); err == nil {
			t.Fatalf("expected error when forge ClosePR fails")
		}
		if got := be.pr(pr.Number).State; got == "closed" {
			t.Fatalf("PR marked closed despite forge error")
		}
		if b := be.babysit(); b == nil || !b.Active {
			t.Fatalf("babysit stopped despite forge error: %+v", b)
		}
		if !be.s.babysitBlocks(be.ctx, pr.ID) {
			t.Fatalf("babysitBlocks lost after failed forge close")
		}

		// Now let forge close succeed: babysit stops with stopped_by_agent=1 so hold persists if reopened.
		cf.closeErr = nil
		res, err := be.s.ClosePullRequest(be.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Obsolete PR superseded by upstream fix already on main.",
		})
		if err != nil || !res.Closed {
			t.Fatalf("ClosePullRequest = %+v, %v; want closed", res, err)
		}
		b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
		if err != nil || b == nil || !b.StoppedByAgent {
			t.Fatalf("expected StoppedByAgent=true after agent close, got %+v %v", b, err)
		}
		if !be.s.babysitBlocks(be.ctx, pr.ID) {
			t.Fatalf("babysitBlocks = false after agent close; reopen must retain comment hold")
		}
	})

	t.Run("7134.3: GitLab Draft prefix and GitHub draft toggler", func(t *testing.T) {
		// GitLab: Draft: prefix stripped on ready, re-added on draft.
		seGL := newShipEnv(t, "gitlab")
		seGL.noWaits()
		fpGL := ForgePR{
			Number:  301,
			Title:   "Draft: GitLab MR",
			Author:  "robin",
			URL:     "https://gitlab.example.com/me/app/-/merge_requests/301",
			HeadRef: "feat-gl",
			BaseRef: "main",
			HeadSHA: "aaaa3010001",
			State:   "draft",
		}
		seGL.fg.setPR(seGL.f, "me/app", fpGL, sampleDiff)
		if _, err := seGL.s.recordPR(seGL.ctx, seGL.f, "me/app", &fpGL, false); err != nil {
			t.Fatalf("recordPR GitLab MR: %v", err)
		}
		seGL.s.Wait()
		prGL := seGL.pr(301)

		neonGL := agentActorFor(seGL.admin, "google/gemini-4-neon-high")
		d, err := seGL.s.SetPRDraft(seGL.ctx, neonGL, prGL.ID, false)
		if err != nil || d.State != "open" {
			t.Fatalf("GitLab undraft = %+v, %v; want open", d, err)
		}
		if got := seGL.sg.prs[mk(seGL.f, "me/app", 301)].Title; got != "GitLab MR" {
			t.Fatalf("GitLab forge title after undraft = %q, want %q", got, "GitLab MR")
		}
		d, err = seGL.s.SetPRDraft(seGL.ctx, neonGL, prGL.ID, true)
		if err != nil || d.State != "draft" {
			t.Fatalf("GitLab draft = %+v, %v; want draft", d, err)
		}
		if got := seGL.sg.prs[mk(seGL.f, "me/app", 301)].Title; got != "Draft: GitLab MR" {
			t.Fatalf("GitLab forge title after draft = %q, want %q", got, "Draft: GitLab MR")
		}

		// GitHub: fails cleanly if forge client lacks ForgePRDraftToggler; works with toggler.
		seGH := newShipEnv(t, "github")
		seGH.noWaits()
		fpGH := ForgePR{
			Number:  302,
			Title:   "GitHub Draft PR",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/302",
			HeadRef: "feat-gh",
			BaseRef: "main",
			HeadSHA: "aaaa3020001",
			State:   "draft",
		}
		seGH.fg.setPR(seGH.f, "me/app", fpGH, sampleDiff)
		seGH.pullHook("opened", fpGH)
		seGH.s.Wait()
		prGH := seGH.pr(302)
		neonGH := agentActorFor(seGH.admin, "google/gemini-4-neon-high")
		if _, err := seGH.s.SetPRDraft(seGH.ctx, neonGH, prGH.ID, false); !IsInvalid(err) {
			t.Fatalf("GitHub undraft without toggler err = %v, want invalid", err)
		}
		dtf := &draftToggleForge{shipForge: seGH.sg}
		seGH.s.Forges = dtf
		d, err = seGH.s.SetPRDraft(seGH.ctx, neonGH, prGH.ID, false)
		if err != nil || d.State != "open" || len(dtf.toggles) != 1 || dtf.toggles[0] != false {
			t.Fatalf("GitHub undraft with toggler = %+v err=%v toggles=%v", d, err, dtf.toggles)
		}
	})

	t.Run("7134.4 and 7134.15: automerge label enforces merge-by-hand and diagnose round", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()
		fp := ForgePR{
			Number:  303,
			Title:   "Label guard PR",
			Author:  "robin",
			URL:     "https://git.example.com/me/app/pulls/303",
			HeadRef: "feat-label",
			BaseRef: "main",
			HeadSHA: "aaaa3030001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(303)
		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")

		// Merge-by-hand policy blocks adding automerge label as agent.
		se.policy(MergePolicyInput{AutoMerge: ptr(false)})
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Add: []string{automergeLabel}}); !IsInvalid(err) || !strings.Contains(err.Error(), "by hand") {
			t.Fatalf("automerge label on merge-by-hand repo err = %v, want invalid by hand", err)
		}
		se.policy(MergePolicyInput{AutoMerge: ptr(true)})

		// Active diagnose round blocks adding automerge label as agent.
		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Diagnose task"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			 VALUES (?, 'forgejo', 'pull', ?, ?, ?, ?, 'open', ?)`,
			iss.ID, pr.URL, pr.Repo, pr.Number, pr.Title, se.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		now := se.s.nowMS()
		if _, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO objectives(issue_id, state, phase, round_kind, round_started_at, created_at, updated_at)
			 VALUES (?, 'active', '', 'diagnose', ?, ?, ?)`,
			iss.ID, now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Add: []string{automergeLabel}}); !IsInvalid(err) || !strings.Contains(err.Error(), "diagnose round") {
			t.Fatalf("automerge label during diagnose round err = %v, want invalid diagnose round", err)
		}

		// Once objective is done, competent agent can add automerge label.
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE objectives SET state = 'done' WHERE issue_id = ?`, iss.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.ChangePullRequestLabels(se.ctx, neon, pr.ID, ChangePRLabelsInput{Add: []string{automergeLabel}}); err != nil {
			t.Fatalf("competent agent adding automerge label when clear: %v", err)
		}
	})

	t.Run("7134.5, 7134.7, 7134.11, 7134.16: close Request closes PR on Approve and blocks retries on Keep Open; assessor receives PR context", func(t *testing.T) {
		se := newShipEnv(t, "github")
		cf := &closeForge{shipForge: se.sg}
		se.s.Forges = cf
		se.noWaits()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forge_people SET person_only = 0 WHERE forge_id = ?`, se.f.ID); err != nil {
			t.Fatal(err)
		}
		fp := ForgePR{
			Number:  304,
			Title:   "Keep or Close PR",
			Body:    "Adds unique cache invalidation helper for widget sync.",
			Author:  "robin",
			URL:     "https://github.com/me/app/pull/304",
			HeadRef: "feat-304",
			BaseRef: "main",
			HeadSHA: "aaaa3040001",
			State:   "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(304)

		p, err := se.s.CreateAIProvider(se.ctx, se.admin, AIProviderInput{Name: ptr("Assessors"), Kind: ptr("openai"), BaseURL: ptr("https://api.example.com/v1"), APIKey: ptr("sk-test")})
		if err != nil {
			t.Fatal(err)
		}
		if err := se.s.SetAITask(se.ctx, se.admin, "review", p.ID, "claude-sonnet-5-5", nil); err != nil {
			t.Fatal(err)
		}
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Widget cache helper is not on main yet."}`

		neon := agentActorFor(se.admin, "google/gemini-4-neon-high")
		res, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Proposing to close because this might duplicate another branch.",
		})
		if err != nil || res.Closed || res.RequestCode == "" {
			t.Fatalf("declined close = %+v, %v; want open with RequestCode", res, err)
		}
		// Verify #7134.7: assessor prompt included PR description and diff excerpt.
		se.llm.mu.Lock()
		var closePrompt string
		for _, p := range se.llm.prompts {
			if strings.Contains(p, "Proposed closure of pull request me/app#304") {
				closePrompt = p
				break
			}
		}
		se.llm.mu.Unlock()
		if !strings.Contains(closePrompt, "unique cache invalidation helper") || !strings.Contains(closePrompt, "Pull request diff excerpt") {
			t.Fatalf("expected close assessor prompt to include PR body and diff excerpt, got:\n%s", closePrompt)
		}
		// Verify #7134.11 / #7134.16: pr.close.held audit entry recorded.
		var heldCount int
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.close.held' AND target_id = ?`, pr.ID).Scan(&heldCount); err != nil || heldCount != 1 {
			t.Fatalf("pr.close.held audit rows = %d, err=%v; want 1", heldCount, err)
		}

		// Answer the filed request "Keep pull request open": must block agent retry on same head!
		if _, err := se.s.DecideRequest(se.ctx, se.admin, res.RequestCode, RequestDecision{
			Decision: "answer",
			Answers:  []Answer{{Choices: []string{prCloseChoiceKeepOpen}}},
		}); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()

		// Now even with an approving assessor, agent retry on the same head is refused.
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Looks obsolete now."}`
		if _, err := se.s.ClosePullRequest(se.ctx, neon, pr.ID, ClosePRInput{
			Reason: "Reworded retry trying to close after person said keep open.",
		}); !IsInvalid(err) || !strings.Contains(err.Error(), "already decided to keep") {
			t.Fatalf("retry after keep_open err = %v, want invalid mentioning already decided to keep", err)
		}

		// On a second PR, answering "Close pull request" automatically closes the PR!
		fp2 := fp
		fp2.Number = 305
		fp2.URL = "https://github.com/me/app/pull/305"
		fp2.HeadRef = "feat-305"
		fp2.HeadSHA = "aaaa3050001"
		se.fg.setPR(se.f, "me/app", fp2, sampleDiff)
		se.pullHook("opened", fp2)
		se.s.Wait()
		pr2 := se.pr(305)
		se.llm.answers["claude-sonnet-5-5"] = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Check with person first."}`
		res2, err := se.s.ClosePullRequest(se.ctx, neon, pr2.ID, ClosePRInput{
			Reason: "Obsolete after upstream refactor landed on main.",
		})
		if err != nil || res2.Closed || res2.RequestCode == "" {
			t.Fatalf("declined close #305 = %+v, %v", res2, err)
		}
		if _, err := se.s.DecideRequest(se.ctx, se.admin, res2.RequestCode, RequestDecision{
			Decision: "answer",
			Answers:  []Answer{{Choices: []string{prCloseChoiceApprove}}},
		}); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()
		if got := se.pr(305).State; got != "closed" {
			t.Fatalf("PR #305 state after person answered Close pull request = %q, want closed", got)
		}
	})

	t.Run("7134.8: unknown-model session still excludes its agent family from close assessor", func(t *testing.T) {
		se := newShipEnv(t, "github")
		cf := &closeForge{shipForge: se.sg}
		se.s.Forges = cf
		se.noWaits()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE forge_people SET person_only = 0 WHERE forge_id = ?`, se.f.ID); err != nil {
			t.Fatal(err)
		}
		fp := ForgePR{
			Number: 306, Title: "Family check PR", Author: "robin",
			URL: "https://github.com/me/app/pull/306", HeadRef: "feat-306", BaseRef: "main", HeadSHA: "aaaa3060001", State: "draft",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(306)

		// Put ONLY a Claude flagship model in the review chain.
		p, err := se.s.CreateAIProvider(se.ctx, se.admin, AIProviderInput{Name: ptr("ClaudeOnly"), Kind: ptr("openai"), BaseURL: ptr("https://api.example.com/v1"), APIKey: ptr("sk-claude")})
		if err != nil {
			t.Fatal(err)
		}
		if err := se.s.SetAITask(se.ctx, se.admin, "review", p.ID, "claude-opus-5-5", nil); err != nil {
			t.Fatal(err)
		}
		se.llm.answers["claude-opus-5-5"] = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Approved."}`

		// Session with empty model, Agent="anthropic/claude-code": Claude assessor MUST be excluded!
		now := se.s.nowMS()
		row, err := se.s.db.W.ExecContext(se.ctx,
			`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, title, state, started_at, last_seen_at)
			 VALUES (?, 'box', 'sess-nomodel-claude', 'claude', 'anthropic/claude-code', '', 'test', 'working', ?, ?)`,
			se.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		sessID, _ := row.LastInsertId()
		claudeNoModel := agentActorFor(se.admin, "anthropic/claude-code")
		claudeNoModel.Session = sessID

		res, err := se.s.ClosePullRequest(se.ctx, claudeNoModel, pr.ID, ClosePRInput{
			Reason: "Obsolete PR because another PR already landed the same fix.",
		})
		if err != nil {
			t.Fatalf("ClosePullRequest: %v", err)
		}
		if res.Closed {
			t.Fatalf("Claude assessor approved a Claude session whose model was unrecorded")
		}
		if res.RequestCode == "" {
			t.Fatalf("expected Request filed when no cross-family assessor remained")
		}
	})

	t.Run("7134.9 and 7134.18: unbound bearer token cannot spoof competence via Agent header; mutating refusal is audited but CanMerge is not", func(t *testing.T) {
		se := newShipEnv(t, "github")
		se.noWaits()
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		fp := ForgePR{
			Number: 307, Title: "Header spoof PR", Author: "robin",
			URL: "https://github.com/me/app/pull/307", HeadRef: "feat-307", BaseRef: "main", HeadSHA: "aaaa3070001", State: "open",
		}
		se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		se.pullHook("opened", fp)
		se.s.Wait()
		pr := se.pr(307)
		if err := se.s.DisarmMerge(se.ctx, se.admin, pr.ID); err != nil {
			t.Fatal(err)
		}
		se.sg.setChecks(fp.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
		se.s.refreshPRChecks(se.ctx, pr.ID)
		se.s.Wait()

		// Unbound personal bearer token (TokenID != 0, TokenAgent == "") with
		// client-supplied X-Waypoint-Agent naming opus must NOT pass competence!
		spoofedHeader := &Actor{
			User:       se.admin.User,
			TokenID:    42,
			TokenAgent: "",
			Agent:      "anthropic/claude-opus-5-5",
		}
		// Read-only GetPullRequest / CanMerge must NOT emit pr.competence.refused audit rows.
		det, err := se.s.GetPullRequest(se.ctx, spoofedHeader, pr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if det.Shipping.CanMerge {
			t.Fatalf("unbound bearer token spoofing X-Waypoint-Agent=opus should have CanMerge=false")
		}
		var refusedBefore int
		_ = se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.competence.refused'`).Scan(&refusedBefore)
		if refusedBefore != 0 {
			t.Fatalf("read-only GetPullRequest emitted %d pr.competence.refused audit rows, want 0", refusedBefore)
		}

		// Mutating MergePR refuses and writes a pr.competence.refused audit row.
		if _, err := se.s.MergePR(se.ctx, spoofedHeader, pr.ID, MergeInput{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("spoofed header MergePR err = %v, want ErrForbidden", err)
		}
		var refusedAfter int
		_ = se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM audit_log WHERE action = 'pr.competence.refused' AND target_id = ?`, pr.ID).Scan(&refusedAfter)
		if refusedAfter != 1 {
			t.Fatalf("mutating competence refusal audit rows = %d, want 1", refusedAfter)
		}

		// Server-bound agent token (TokenID != 0, TokenAgent == opus) passes cleanly.
		boundToken := &Actor{
			User:       se.admin.User,
			TokenID:    43,
			TokenAgent: "anthropic/claude-opus-5-5",
			Agent:      "anthropic/claude-opus-5-5",
		}
		if res, err := se.s.MergePR(se.ctx, boundToken, pr.ID, MergeInput{}); err != nil || !res.Merged {
			t.Fatalf("server-bound opus token MergePR = %+v, %v; want merged", res, err)
		}
	})
}
