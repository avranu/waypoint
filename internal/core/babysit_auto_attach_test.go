package core

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// WP-2220: An armed PR that could not be babysat when armed (because its
// author wasn't a project member yet, like Waypoint/wp-chat#2) is diagnosed
// by wp ci doctor naming the missing membership, and automatically gets a
// babysitter on the next scheduled sweep once membership is restored—without
// waiting for CI to fail or a manual `wp pr babysit`.
func TestCheckBabysitsAutoAttachesAfterMembershipRestored(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	author := be.user("claude", false)

	pr := be.open()
	// Remove any babysit and mark PR armed by repo policy (armed_by = NULL)
	// while checks are passing (NOT failed and NO conflict).
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM babysits WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = NULL, armed_agent = ?, ci_state = ?, ci_sha = head_sha WHERE id = ?`,
		be.s.nowMS(), mergeSettingAgent, CIPassed, pr.ID); err != nil {
		t.Fatal(err)
	}

	// While claude is NOT a member of project be.p, CheckBabysits must respect
	// D14 and NOT attach a babysitter, and wp ci doctor must emit a warning
	// naming the missing membership and project.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID); err != nil || b != nil {
		t.Fatalf("babysit started while author not a project member: %+v (err=%v)", b, err)
	}

	doc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	var missingFinding *CIFinding
	for i := range doc.Findings {
		if doc.Findings[i].Kind == "armed_no_babysitter" {
			missingFinding = &doc.Findings[i]
			break
		}
	}
	if missingFinding == nil {
		t.Fatalf("expected armed_no_babysitter warning, got findings: %+v", doc.Findings)
	}
	if missingFinding.Level != "warn" {
		t.Errorf("level = %q, want warn", missingFinding.Level)
	}
	if !strings.Contains(missingFinding.Detail, "claude") || !strings.Contains(missingFinding.Detail, be.p.Key) {
		t.Errorf("detail should name missing member and project key: %q", missingFinding.Detail)
	}

	// Restore membership: add claude as editor of be.p. Even with passing CI
	// and no conflicts, the scheduled babysit sweep must auto-start babysitting
	// onto the project owner's Claude runner (WP-2152 fallback) and clear the
	// doctor warning.
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, author.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()

	b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || b == nil || !b.Active {
		t.Fatalf("expected babysit auto-attached after membership restored, got %+v (err=%v)", b, err)
	}
	if b.ownerID != be.admin.User.ID {
		t.Errorf("ownerID = %d, want fallback project owner %d", b.ownerID, be.admin.User.ID)
	}

	doc2, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range doc2.Findings {
		if f.Kind == "armed_no_babysitter" {
			t.Errorf("unexpected armed_no_babysitter warning after auto-attachment: %+v", f)
		}
	}
}

// WP-2220: When an armed PR's author is a project member but no owner/member
// has a Claude Code runner registered yet, wp ci doctor diagnoses the missing
// runner and CheckBabysits auto-attaches once a runner registers—while still
// never restarting a babysitter a person explicitly stopped.
func TestCheckBabysitsAutoAttachesAfterRunnerRegisteredAndRespectsStop(t *testing.T) {
	be := newBabysitEnv(t)
	author := be.user("claude", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, author.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}

	pr := be.open()
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM babysits WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = NULL, armed_agent = ?, state = 'draft', ci_state = ?, ci_sha = head_sha WHERE id = ?`,
		be.s.nowMS(), mergeSettingAgent, CIPending, pr.ID); err != nil {
		t.Fatal(err)
	}

	// No runner registered yet: sweep leaves it unattached and doctor warns
	// specifically about the missing Claude Code runner.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID); err != nil || b != nil {
		t.Fatalf("babysit started with 0 runners registered: %+v (err=%v)", b, err)
	}

	doc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	var runnerWarn *CIFinding
	for i := range doc.Findings {
		if doc.Findings[i].Kind == "armed_no_babysitter" {
			runnerWarn = &doc.Findings[i]
			break
		}
	}
	if runnerWarn == nil || !strings.Contains(runnerWarn.Detail, "Claude Code") || !strings.Contains(runnerWarn.Detail, be.p.Key) {
		t.Fatalf("expected missing-runner warning naming Claude Code and %s, got %+v", be.p.Key, doc.Findings)
	}

	// Register a Claude Code runner for the project owner: next sweep auto-attaches
	// even on a draft PR with pending CI.
	be.runnerOnline()
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || b == nil || !b.Active {
		t.Fatalf("expected draft armed PR auto-attached once runner registered: %+v (err=%v)", b, err)
	}

	// A person explicitly stopping the babysitter must not be overridden by
	// subsequent sweeps or flagged as missing member/runner.
	if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	b, err = be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || b == nil || b.Active {
		t.Fatalf("manually stopped babysit was restarted by sweep: %+v (err=%v)", b, err)
	}
}

// WP-2220: wp ci doctor deterministically flags open draft PRs whose checks
// all pass and have 0 unresolved findings/comments while unarmed for >2h,
// excluding fresh drafts (<=2h), explicitly parked/on-hold drafts (by label,
// title, babysit state, or linked held issue), drafts with open comments or
// findings, armed drafts, and non-draft open PRs.
func TestCIDoctorGreenUnarmedDrafts(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	now := be.clockNow()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }

	addDraft := func(num int, title string, labels []string, headAge time.Duration, state string, armed bool, gateOpen int) *PullRequest {
		t.Helper()
		fp := bsPR
		fp.Number = num
		fp.Title = title
		fp.HeadRef = "branch-" + itoa64(int64(num))
		fp.HeadSHA = strings.Repeat(string(rune('a'+(num%20))), 11)
		fp.State = state
		fp.Labels = labels
		be.pullHook("opened", fp)
		be.s.Wait()
		pr := be.pr(num)
		lblJSON, _ := json.Marshal(labels)
		if labels == nil {
			lblJSON = []byte("[]")
		}
		var armedAt any
		if armed {
			armedAt = ms(-headAge)
		}
		gateState := "passed"
		if gateOpen > 0 {
			gateState = "failed"
		}
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pull_requests SET state = ?, labels = ?, ci_state = ?, ci_sha = head_sha, head_at = ?, updated_at = ?, armed_at = ?, gate_state = ?, gate_sha = head_sha, gate_open = ? WHERE id = ?`,
			state, string(lblJSON), CIPassed, ms(-headAge), ms(-headAge), armedAt, gateState, gateOpen, pr.ID); err != nil {
			t.Fatal(err)
		}
		return be.pr(num)
	}

	// #101: green, unarmed, idle 3h, 0 comments, 0 findings -> MUST flag.
	addDraft(101, "Ready draft waiting to be armed", nil, 3*time.Hour, "draft", false, 0)
	// #102: idle only 90m (<=2h) -> must NOT flag.
	addDraft(102, "Fresh green draft", nil, 90*time.Minute, "draft", false, 0)
	// #103: labeled parked -> must NOT flag.
	addDraft(103, "Parked draft", []string{"parked"}, 5*time.Hour, "draft", false, 0)
	// #104: labeled on-hold -> must NOT flag.
	addDraft(104, "On hold draft", []string{"On-Hold"}, 5*time.Hour, "draft", false, 0)
	// #105: linked to a held issue -> must NOT flag.
	p105 := addDraft(105, "Draft for held issue", nil, 5*time.Hour, "draft", false, 0)
	iss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Held task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET hold_at = ?, hold_note = 'waiting on design' WHERE id = ?`, ms(-time.Hour), iss.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO external_links(issue_id, kind, url, repo, number, created_at) VALUES (?, 'pull', ?, ?, ?, ?)`,
		iss.ID, p105.URL, p105.Repo, p105.Number, ms(-5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// #106: has an undealt review comment -> must NOT flag.
	p106 := addDraft(106, "Draft with open comment", nil, 5*time.Hour, "draft", false, 0)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, body, verdict, created_at, updated_at, seen_at) VALUES (?, 'inline', 'c106', 'Please fix nil check', ?, ?, ?, ?)`,
		p106.ID, VerdictNew, ms(-4*time.Hour), ms(-4*time.Hour), ms(-4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// #107: has open review-gate finding -> must NOT flag.
	addDraft(107, "Draft with gate finding", nil, 5*time.Hour, "draft", false, 1)
	// #108: armed draft -> must NOT flag as green_unarmed_draft.
	addDraft(108, "Armed draft", nil, 5*time.Hour, "draft", true, 0)
	// #109: open (non-draft) unarmed PR -> must NOT flag as green_unarmed_draft.
	addDraft(109, "Open ready PR", nil, 5*time.Hour, "open", false, 0)

	doc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	var flagged []CIFinding
	for _, f := range doc.Findings {
		if f.Kind == "green_unarmed_draft" {
			flagged = append(flagged, f)
		}
	}
	if len(flagged) != 1 {
		t.Fatalf("flagged %d green unarmed drafts, want 1 (#101): %+v", len(flagged), flagged)
	}
	got := flagged[0]
	if got.PR != 101 || got.Level != "warn" {
		t.Errorf("got finding %+v, want warn for PR #101", got)
	}
	if !strings.Contains(got.Next, "wp pr merge 101 --when-ready") {
		t.Errorf("next = %q, want suggestion to arm with wp pr merge 101 --when-ready", got.Next)
	}
	if slices.ContainsFunc(flagged, func(f CIFinding) bool { return f.PR != 101 }) {
		t.Errorf("unexpected extra PRs flagged: %+v", flagged)
	}
}

// Review c8365: the enrollment sweep resumes where the last one stopped and
// wraps past the end, so a candidate before the cursor is reached even when
// a sweep's page budget runs out on PRs it can't attach.
func TestEnrollArmedBabysitsResumesAndWraps(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	author := be.user("claude", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, author.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	pr := be.open()
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM babysits WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = NULL, armed_agent = ?, ci_state = ?, ci_sha = head_sha WHERE id = ?`,
		be.s.nowMS(), mergeSettingAgent, CIPassed, pr.ID); err != nil {
		t.Fatal(err)
	}
	pages, size := enrollPages, enrollPageSize
	enrollPages, enrollPageSize = 2, 1
	t.Cleanup(func() { enrollPages, enrollPageSize = pages, size })
	be.s.enrollCursor.Store(pr.ID) // the last sweep stopped at it, before attaching it
	be.s.enrollArmedBabysits(be.ctx)
	be.s.Wait()
	if b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID); err != nil || b == nil || !b.Active {
		t.Fatalf("sweep didn't wrap to the PR before its cursor: %+v (err=%v)", b, err)
	}
	if c := be.s.enrollCursor.Load(); c != pr.ID {
		t.Fatalf("cursor = %d, want %d (the last visited)", c, pr.ID)
	}
	be.s.enrollArmedBabysits(be.ctx)
	if c := be.s.enrollCursor.Load(); c != 0 {
		t.Fatalf("cursor = %d after a sweep past the end, want 0", c)
	}
}
