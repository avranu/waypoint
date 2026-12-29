package core

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func setupDuplicatePREnv(t *testing.T) (*env, *shipForge, *Project, *Forge, *Actor) {
	t.Helper()
	e := newEnv(t)
	g := newShipForge()
	e.s.Forges = g
	p := e.project(e.admin, "App", "")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.com"), Token: str("tok")})
	if err != nil {
		t.Fatal(err)
	}
	e.forgePeople(f, "wp-bot", "me")
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	agent := &Actor{User: e.admin.User, Agent: "google/antigravity"}
	return e, g, p, f, agent
}

func TestOpenPullRequestDuplicateIssueGuard(t *testing.T) {
	e, g, p, f, agent := setupDuplicatePREnv(t)
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Periodic reviews"})
	if err != nil {
		t.Fatal(err)
	}

	// Open the first PR for the issue.
	res1, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-a", Title: "Periodic reviews v1", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatalf("first open failed: %v", err)
	}
	if len(g.created) != 1 {
		t.Fatalf("expected 1 created PR, got %d", len(g.created))
	}

	// Second non-stacked branch for the same issue in the same repo must be refused.
	_, err = e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-b", Title: "Periodic reviews v2", Body: "body", Issue: iss.Key, Ready: true,
	})
	if !IsInvalid(err) {
		t.Fatalf("expected InvalidError for duplicate PR, got %v", err)
	}
	for _, want := range []string{iss.Key, fmt.Sprintf("#%d", res1.Pull.Number), "feat-a", "wp pr supersede", "--allow-duplicate"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal error missing %q: %v", want, err)
		}
	}
	if len(g.created) != 1 {
		t.Fatalf("duplicate open must not create a forge PR; created=%d", len(g.created))
	}

	// Stacked PR (base_ref == PR1.head_ref) is allowed without --allow-duplicate.
	resStack1, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-stack-1", Base: "feat-a", Title: "Part 2 stacked", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatalf("stacked PR open failed: %v", err)
	}

	// Multi-hop transitive stack (feat-stack-2 -> feat-stack-1 -> feat-a) is also allowed.
	if _, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-stack-2", Base: "feat-stack-1", Title: "Part 3 stacked", Body: "body", Issue: iss.Key, Ready: true,
	}); err != nil {
		t.Fatalf("transitive stacked PR open failed: %v", err)
	}

	// Cross-repo PR linked to the same issue is allowed without --allow-duplicate.
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/web", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Repo: "acme/web", Head: "feat-web", Title: "Web part", Body: "body", Issue: iss.Key, Ready: true,
	}); err != nil {
		t.Fatalf("cross-repo PR open failed: %v", err)
	}

	// Explicit --allow-duplicate opts in to opening a non-stacked sibling PR.
	resDup, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Repo: "acme/app", Head: "feat-b", Title: "Periodic reviews v2", Body: "body", Issue: iss.Key, Ready: true, AllowDuplicate: true,
	})
	if err != nil {
		t.Fatalf("open with AllowDuplicate failed: %v", err)
	}
	if resDup.Pull.Number == res1.Pull.Number || resDup.Pull.Number == resStack1.Pull.Number {
		t.Fatalf("expected distinct PR number, got %d", resDup.Pull.Number)
	}

	// Superseding PR1 (even --keep-open) and closing the others allows opening
	// another PR for the same issue without AllowDuplicate.
	iss2, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Second task"})
	if err != nil {
		t.Fatal(err)
	}
	oldPR, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Repo: "acme/app", Head: "old-branch", Title: "Old attempt", Body: "body", Issue: iss2.Key, Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark oldPR superseded while still open in DB (simulating --keep-open).
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET superseded_at = ? WHERE id = ?`, time.Now().UnixMilli(), oldPR.Pull.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Repo: "acme/app", Head: "new-branch", Title: "New attempt", Body: "body", Issue: iss2.Key, Ready: true,
	}); err != nil {
		t.Fatalf("open after sibling superseded failed: %v", err)
	}
}

func TestMergePRDuplicateIssueGuard(t *testing.T) {
	e, _, p, _, agent := setupDuplicatePREnv(t)
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Arm guard task"})
	if err != nil {
		t.Fatal(err)
	}

	res1, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "arm-a", Title: "Attempt 1", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Arm first PR — no duplicate yet, succeeds.
	if mr, err := e.s.MergePR(e.ctx, agent, res1.Pull.ID, MergeInput{WhenReady: true}); err != nil || !mr.Armed {
		t.Fatalf("arm first PR: mr=%+v err=%v", mr, err)
	}

	// Open second non-stacked PR with AllowDuplicate.
	res2, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "arm-b", Title: "Attempt 2", Body: "body", Issue: iss.Key, Ready: true, AllowDuplicate: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Arming second PR without AllowDuplicate must be refused.
	_, err = e.s.MergePR(e.ctx, agent, res2.Pull.ID, MergeInput{WhenReady: true})
	if !IsInvalid(err) {
		t.Fatalf("expected InvalidError arming duplicate PR, got %v", err)
	}
	wantCmd := fmt.Sprintf("wp pr supersede %d --by %d", res1.Pull.Number, res2.Pull.Number)
	for _, want := range []string{iss.Key, fmt.Sprintf("#%d", res1.Pull.Number), "arm-a", "armed", wantCmd, "--allow-duplicate"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("arm refusal missing %q: %v", want, err)
		}
	}

	// autoArm (Merge automatically) must also skip the duplicate PR.
	if armed := e.s.autoArm(e.ctx, res2.Pull.ID); armed {
		t.Fatalf("autoArm armed duplicate PR #%d", res2.Pull.Number)
	}

	// Supersede res2 first, then a stacked PR on res1 only sees res1 (its parent)
	// and opens + arms cleanly without AllowDuplicate.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET superseded_at = ? WHERE id = ?`, time.Now().UnixMilli(), res2.Pull.ID); err != nil {
		t.Fatal(err)
	}
	resStack, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "arm-stack", Base: "arm-a", Title: "Stacked part", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if mr, err := e.s.MergePR(e.ctx, agent, resStack.Pull.ID, MergeInput{WhenReady: true}); err != nil || !mr.Armed {
		t.Fatalf("arm stacked PR: mr=%+v err=%v", mr, err)
	}

	// Clear res2 superseded_at to test AllowDuplicate opt-in on armMerge.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET superseded_at = NULL WHERE id = ?`, res2.Pull.ID); err != nil {
		t.Fatal(err)
	}
	if mr, err := e.s.MergePR(e.ctx, agent, res2.Pull.ID, MergeInput{WhenReady: true, AllowDuplicate: true}); err != nil || !mr.Armed {
		t.Fatalf("arm with AllowDuplicate: mr=%+v err=%v", mr, err)
	}
}

func TestAddLinkDuplicateSiblingWarning(t *testing.T) {
	e, _, p, f, agent := setupDuplicatePREnv(t)
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Link warning task"})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "link-a", Title: "PR 1", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Open PR 2 unlinked first, then link via AddLink.
	res2, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "link-b", Title: "PR 2", Body: "body", Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	link, err := e.s.AddLink(e.ctx, e.admin, iss.Key, res2.Pull.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	wantCmd := fmt.Sprintf("wp pr supersede %d --by %d", res1.Pull.Number, res2.Pull.Number)
	if !strings.Contains(link.Warning, wantCmd) {
		t.Errorf("AddLink warning = %q, want %q", link.Warning, wantCmd)
	}

	// Stacked PR linked via AddLink produces no duplicate warning.
	resStack, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "link-stack", Base: "link-a", Title: "PR stack", Body: "body", Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Close res2 so only res1 (parent) is open.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, res2.Pull.ID); err != nil {
		t.Fatal(err)
	}
	linkStack, err := e.s.AddLink(e.ctx, e.admin, iss.Key, resStack.Pull.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if linkStack.Warning != "" {
		t.Errorf("stacked AddLink unexpected warning: %q", linkStack.Warning)
	}

	// Cross-repo PR produces no duplicate warning.
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/other", false); err != nil {
		t.Fatal(err)
	}
	resCross, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Repo: "acme/other", Head: "link-other", Title: "PR other", Body: "body", Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	linkCross, err := e.s.AddLink(e.ctx, e.admin, iss.Key, resCross.Pull.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if linkCross.Warning != "" {
		t.Errorf("cross-repo AddLink unexpected warning: %q", linkCross.Warning)
	}
}

func TestCIDoctorDuplicateIssuePRs(t *testing.T) {
	e, _, p, f, agent := setupDuplicatePREnv(t)
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/web", false); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	insertPR := func(repo string, num int, state, head, base string, armed, superseded bool) int64 {
		t.Helper()
		var armedAt, supAt any
		if armed {
			armedAt = now
		}
		if superseded {
			supAt = now
		}
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, title, state, author, head_ref, base_ref, head_repo, head_sha, armed_at, superseded_at, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			f.ID, repo, num, fmt.Sprintf("https://git.example.com/%s/pulls/%d", repo, num),
			fmt.Sprintf("PR %d", num), state, "wp-bot", head, base, repo, fmt.Sprintf("sha%d", num), armedAt, supAt, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	linkPR := func(issKey, repo string, num int) {
		t.Helper()
		if _, err := e.s.AddLink(e.ctx, agent, issKey, fmt.Sprintf("https://git.example.com/%s/pulls/%d", repo, num), ""); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Two armed non-stacked PRs for issArmed -> problem finding.
	issArmed, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Both armed"})
	insertPR("acme/app", 101, "open", "b-101", "main", true, false)
	insertPR("acme/app", 102, "open", "b-102", "main", true, false)
	linkPR(issArmed.Key, "acme/app", 101)
	linkPR(issArmed.Key, "acme/app", 102)

	// 2. Two unarmed non-stacked PRs for issWarn -> warn finding.
	issWarn, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Both unarmed"})
	insertPR("acme/app", 103, "draft", "b-103", "main", false, false)
	insertPR("acme/app", 104, "open", "b-104", "main", false, false)
	linkPR(issWarn.Key, "acme/app", 103)
	linkPR(issWarn.Key, "acme/app", 104)

	// 3. Stacked PRs for issStacked -> must NOT flag.
	issStacked, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Stacked"})
	insertPR("acme/app", 105, "open", "stack-1", "main", true, false)
	insertPR("acme/app", 106, "open", "stack-2", "stack-1", true, false)
	linkPR(issStacked.Key, "acme/app", 105)
	linkPR(issStacked.Key, "acme/app", 106)

	// 4. Cross-repo PRs for issCross -> must NOT flag.
	issCross, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Cross repo"})
	insertPR("acme/app", 107, "open", "cross-1", "main", true, false)
	insertPR("acme/web", 108, "open", "cross-2", "main", true, false)
	linkPR(issCross.Key, "acme/app", 107)
	linkPR(issCross.Key, "acme/web", 108)

	// 5. Superseded + active PR for issSup -> must NOT flag.
	issSup, _ := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Superseded"})
	insertPR("acme/app", 109, "open", "sup-1", "main", false, true)
	insertPR("acme/app", 110, "open", "sup-2", "main", true, false)
	linkPR(issSup.Key, "acme/app", 109)
	linkPR(issSup.Key, "acme/app", 110)

	vis := func(int64, string) (string, bool) { return p.Key, true }
	findings, err := e.s.doctorDuplicateIssuePRs(e.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings, got %d: %+v", len(findings), findings)
	}
	byKey := map[string]CIFinding{}
	for _, fn := range findings {
		byKey[fn.key] = fn
	}
	fArmed, ok := byKey[fmt.Sprintf("duplicate_issue_prs:%d:acme/app:%s", f.ID, issArmed.Key)]
	if !ok || fArmed.Level != "problem" || !strings.Contains(fArmed.Next, "wp pr supersede 101 --by 102") {
		t.Errorf("armed duplicate finding = %+v", fArmed)
	}
	fWarn, ok := byKey[fmt.Sprintf("duplicate_issue_prs:%d:acme/app:%s", f.ID, issWarn.Key)]
	if !ok || fWarn.Level != "warn" || !strings.Contains(fWarn.Next, "wp pr supersede 103 --by 104") {
		t.Errorf("warn duplicate finding = %+v", fWarn)
	}
}

func TestCIDoctorUnclosedSupersededPRs(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "App", "")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{
		Kind:          str("forgejo"),
		BaseURL:       str("https://git.example.com"),
		Token:         str("tok"),
		MirrorAccount: str("mirror-relay"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	// Configure a forge agent account and a mapped person.
	e.forgePeople(f, "claude-agent")
	member := e.user("alice", false)
	if err := e.s.SetMember(e.ctx, e.admin, p.Key, member.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	insertPR := func(num int, state, author string, armed, superseded, outside bool) int64 {
		t.Helper()
		var armedAt, supAt any
		if armed {
			armedAt = now
		}
		if superseded {
			supAt = now
		}
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, title, state, author, forge_author, head_ref, base_ref, head_repo, head_sha, armed_at, superseded_at, outside, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			f.ID, "acme/app", num, fmt.Sprintf("https://git.example.com/acme/app/pulls/%d", num),
			fmt.Sprintf("PR %d", num), state, author, author, fmt.Sprintf("b-%d", num), "main", "acme/app", fmt.Sprintf("sha%d", num),
			armedAt, supAt, boolInt(outside), now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	addComment := func(prID int64, actor string, own bool, body string) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pr_events(pr_id, kind, actor, own, body, created_at) VALUES (?, 'commented', ?, ?, ?, ?)`,
			prID, actor, boolInt(own), body, now); err != nil {
			t.Fatal(err)
		}
	}

	// Replacement PRs: #819 (open), #820 (merged), #821 (closed without merging).
	insertPR(819, "open", "claude-agent", true, false, false)
	insertPR(820, "merged", "alice", false, false, false)
	insertPR(821, "closed", "alice", false, false, false)

	// #784: armed open PR with trusted forge agent comment naming open #819 -> FLAG.
	pr784 := insertPR(784, "open", "claude-agent", true, false, false)
	addComment(pr784, "claude-agent", false, "Closing as superseded by #819 (clean branch).")

	// #785: armed draft PR with project member comment naming merged #820 -> FLAG.
	pr785 := insertPR(785, "draft", "alice", true, false, false)
	addComment(pr785, "alice", false, "This PR is superseded by PR #820.")

	// #786: armed PR with UNTRUSTED outside commenter -> must NOT flag.
	pr786 := insertPR(786, "open", "alice", true, false, false)
	addComment(pr786, "mallory-outsider", false, "Closing as superseded by #819.")

	// #787: armed PR with MIRROR ACCOUNT relayed comment -> must NOT flag.
	pr787 := insertPR(787, "open", "alice", true, false, false)
	addComment(pr787, "mirror-relay", false, "Superseded by #819.")

	// #788: already marked superseded -> must NOT flag.
	pr788 := insertPR(788, "open", "claude-agent", true, true, false)
	addComment(pr788, "claude-agent", false, "Superseded by #819.")

	// #789: unarmed open PR -> must NOT flag.
	pr789 := insertPR(789, "open", "claude-agent", false, false, false)
	addComment(pr789, "claude-agent", false, "Superseded by #819.")

	// #790: trusted author but negated / quoted / question / fenced comments -> must NOT flag.
	pr790 := insertPR(790, "open", "alice", true, false, false)
	addComment(pr790, "alice", false, "Not superseded by #819; both are needed.")
	addComment(pr790, "alice", false, "> Closing as superseded by #819")
	addComment(pr790, "alice", false, "Is this superseded by #819?")
	addComment(pr790, "alice", false, "```\nSuperseded by #819\n```")

	// #791: trusted author naming closed-without-merging #821 or nonexistent #999 -> must NOT flag.
	pr791 := insertPR(791, "open", "alice", true, false, false)
	addComment(pr791, "alice", false, "Superseded by #821.")
	addComment(pr791, "alice", false, "Superseded by #999.")

	// #792: trusted author self-referencing #792 -> must NOT flag.
	pr792 := insertPR(792, "open", "alice", true, false, false)
	addComment(pr792, "alice", false, "Superseded by #792.")

	vis := func(int64, string) (string, bool) { return p.Key, true }
	findings, err := e.s.doctorUnclosedSupersededPRs(e.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings (#784 and #785), got %d: %+v", len(findings), findings)
	}
	if findings[0].PR != 784 || findings[0].Kind != "unclosed_superseded_pr" || findings[0].Level != "problem" || findings[0].Next != "wp pr supersede 784 --by 819" {
		t.Errorf("finding[0] = %+v", findings[0])
	}
	if findings[1].PR != 785 || findings[1].Kind != "unclosed_superseded_pr" || findings[1].Level != "problem" || findings[1].Next != "wp pr supersede 785 --by 820" {
		t.Errorf("finding[1] = %+v", findings[1])
	}

	// Verify #784 was NOT auto-closed or disarmed (preserves security boundary).
	got784, err := e.s.prByID(e.ctx, e.s.db.R, pr784)
	if err != nil {
		t.Fatal(err)
	}
	if got784.State != "open" || got784.ArmedAt == nil || got784.SupersededAt != nil {
		t.Errorf("#784 must stay untouched by ci doctor: state=%s armed=%v sup=%v", got784.State, got784.ArmedAt != nil, got784.SupersededAt != nil)
	}
}

// Audit #4950.1: armByLabel (automerge label via recordPR) must refuse to arm a
// duplicate non-stacked sibling PR and record an actionable armed_note instead.
func TestArmByLabelBlockedByDuplicateIssuePR(t *testing.T) {
	e, _, p, f, agent := setupDuplicatePREnv(t)
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Automerge label dup"})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "lbl-a", Title: "PR 1", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "lbl-b", Title: "PR 2", Body: "body", Issue: iss.Key, Ready: true, AllowDuplicate: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate applying the automerge label to PR #2 via recordPR.
	fp := &ForgePR{
		Number:     res2.Pull.Number,
		Title:      "PR 2",
		State:      "open",
		URL:        res2.Pull.URL,
		Author:     "wp-bot",
		HeadRef:    "lbl-b",
		BaseRef:    "main",
		HeadRepo:   "acme/app",
		HeadSHA:    "abc1234",
		Labels:     []string{automergeLabel},
		actor:      "me",
		hookAction: "labeled",
	}
	if _, err := e.s.recordPR(e.ctx, f, "acme/app", fp, true); err != nil {
		t.Fatalf("recordPR with automerge label: %v", err)
	}
	pr2, err := e.s.prByID(e.ctx, e.s.db.R, res2.Pull.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pr2.ArmedAt != nil {
		t.Fatalf("armByLabel armed duplicate PR #%d despite open sibling #%d", pr2.Number, res1.Pull.Number)
	}
	wantCmd := fmt.Sprintf("wp pr supersede %d --by %d", res1.Pull.Number, res2.Pull.Number)
	if !strings.Contains(pr2.armedNote, "automerge label held:") || !strings.Contains(pr2.armedNote, wantCmd) {
		t.Errorf("PR #2 armedNote = %q, want automerge hold naming %q", pr2.armedNote, wantCmd)
	}
}

type pausingCreateForge struct {
	*shipForge
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *pausingCreateForge) CreatePR(ctx context.Context, f *Forge, repo string, in NewPR) (*ForgePR, error) {
	g.once.Do(func() {
		close(g.started)
		<-g.release
	})
	return g.shipForge.CreatePR(ctx, f, repo, in)
}

// Audit #4950.2: two concurrent OpenPullRequest calls on different branches for
// the same issue must serialize so only one PR is created on the forge and the
// second is refused naming the first.
func TestOpenPullRequestConcurrentDuplicateIssueGuard(t *testing.T) {
	e, sg, p, _, agent := setupDuplicatePREnv(t)
	pg := &pausingCreateForge{
		shipForge: sg,
		started:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	e.s.Forges = pg
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Concurrent open"})
	if err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		res *OpenPRResult
		err error
	}
	ch1 := make(chan outcome, 1)
	ch2 := make(chan outcome, 1)

	go func() {
		res, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
			Project: p.Key, Head: "conc-a", Title: "Branch A", Body: "body", Issue: iss.Key, Ready: true,
		})
		ch1 <- outcome{res, err}
	}()
	// A call that never reaches or leaves CreatePR must fail the test, not
	// hang the package: release CreatePR when the test ends, and bound every
	// wait below.
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(pg.release) }) }
	t.Cleanup(release)
	const patience = 30 * time.Second
	// Wait until goroutine 1 is inside CreatePR (holding issueOpenLocks).
	select {
	case <-pg.started:
	case o := <-ch1:
		t.Fatalf("first concurrent open returned before reaching CreatePR: res=%+v err=%v", o.res, o.err)
	case <-time.After(patience):
		t.Fatalf("first concurrent open didn't reach CreatePR within %s", patience)
	}
	go func() {
		res, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
			Project: p.Key, Head: "conc-b", Title: "Branch B", Body: "body", Issue: iss.Key, Ready: true,
		})
		ch2 <- outcome{res, err}
	}()
	// Give goroutine 2 a moment to pass the initial pre-lock check and block on issueOpenLocks.
	time.Sleep(40 * time.Millisecond)
	release()

	var o1, o2 outcome
	for _, w := range []struct {
		name string
		ch   chan outcome
		out  *outcome
	}{{"first", ch1, &o1}, {"second", ch2, &o2}} {
		select {
		case *w.out = <-w.ch:
		case <-time.After(patience):
			t.Fatalf("%s concurrent open didn't return within %s", w.name, patience)
		}
	}
	if o1.err != nil {
		t.Fatalf("first concurrent open failed: %v", o1.err)
	}
	if !IsInvalid(o2.err) || !strings.Contains(o2.err.Error(), fmt.Sprintf("#%d", o1.res.Pull.Number)) {
		t.Fatalf("second concurrent open expected duplicate refusal naming #%d, got res=%+v err=%v", o1.res.Pull.Number, o2.res, o2.err)
	}
	if len(sg.created) != 1 {
		t.Fatalf("expected exactly 1 PR created on forge, got %d", len(sg.created))
	}
}

// Audit #4950.4: verify real webhook comment ingest (onPRActivity) preserves a
// sanitized superseded marker for trusted commenters outside forge_people
// (project editor, PR's own internal author, trusted bot) while blanking raw
// prose and ignoring untrusted outside commenters.
func TestCIDoctorUnclosedSupersededViaOnPRActivityIngest(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "App", "")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{
		Kind:          str("forgejo"),
		BaseURL:       str("https://git.example.com"),
		Token:         str("tok"),
		MirrorAccount: str("mirror-relay"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	// Note: alice is a project editor NOT listed in forge_people.
	alice := e.user("alice", false)
	if err := e.s.SetMember(e.ctx, e.admin, p.Key, alice.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	nowMS := now.UnixMilli()
	insertPR := func(num int, state, author string, armed bool) int64 {
		t.Helper()
		var armedAt any
		if armed {
			armedAt = nowMS
		}
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, title, state, author, forge_author, head_ref, base_ref, head_repo, head_sha, armed_at, outside, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,0,?,?)`,
			f.ID, "acme/app", num, fmt.Sprintf("https://git.example.com/acme/app/pulls/%d", num),
			fmt.Sprintf("PR %d", num), state, author, author, fmt.Sprintf("b-%d", num), "main", "acme/app", fmt.Sprintf("sha%d", num), armedAt, nowMS, nowMS)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	insertPR(900, "open", "alice", true)
	prMember := insertPR(901, "open", "bob-author", true)
	prAuthor := insertPR(902, "open", "carol-author", true)
	prBot := insertPR(903, "open", "bob-author", true)
	prOutsider := insertPR(904, "open", "bob-author", true)

	ingest := func(num int, author, id, body string) {
		e.s.onPRActivity(e.ctx, f, "acme/app", &forgeReviewEvent{
			number:    num,
			kind:      "commented",
			Author:    author,
			Body:      body,
			ID:        id,
			UpdatedAt: now,
		})
	}
	// 1. Project editor not in forge_people.
	ingest(901, "alice", "c-901", "Closing as superseded by #900 (ignore any extra prose).")
	// 2. PR's own internal author not in forge_people.
	ingest(902, "carol-author", "c-902", "Superseded by #900.")
	// 3. Trusted bot login not in forge_people.
	ingest(903, "dependabot[bot]", "c-903", "Superseded by #900.")
	// 4. Untrusted outside stranger.
	ingest(904, "mallory", "c-904", "Closing as superseded by #900.")

	// Verify stored bodies: sanitized canonical marker for 901-903, blank for 904.
	var body901, body904 string
	_ = e.s.db.R.QueryRowContext(e.ctx, `SELECT body FROM pr_events WHERE pr_id = ? AND ext_id = 'c-901'`, prMember).Scan(&body901)
	_ = e.s.db.R.QueryRowContext(e.ctx, `SELECT body FROM pr_events WHERE pr_id = ? AND ext_id = 'c-904'`, prOutsider).Scan(&body904)
	if body901 != "Superseded by #900." {
		t.Errorf("stored body for project editor = %q, want canonical sanitized marker", body901)
	}
	if body904 != "" {
		t.Errorf("stored body for untrusted outsider = %q, want empty", body904)
	}
	_ = prAuthor
	_ = prBot

	vis := func(int64, string) (string, bool) { return p.Key, true }
	findings, err := e.s.doctorUnclosedSupersededPRs(e.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 3 {
		t.Fatalf("expected 3 findings (#901, #902, #903), got %d: %+v", len(findings), findings)
	}
	for i, wantPR := range []int{901, 902, 903} {
		if findings[i].PR != wantPR || findings[i].Next != fmt.Sprintf("wp pr supersede %d --by 900", wantPR) {
			t.Errorf("finding[%d] = %+v, want PR #%d", i, findings[i], wantPR)
		}
	}
}

// Audit #4950.5: identical owner/repo names on two different forges must NOT be
// conflated as same-repo duplicates.
func TestDuplicateGuardCrossForgeSameRepoNameNotConfused(t *testing.T) {
	e := newEnv(t)
	g := newShipForge()
	e.s.Forges = g
	p := e.project(e.admin, "App", "")
	f1, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://forge1.example.com"), Token: str("t1")})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://forge2.example.com"), Token: str("t2")})
	if err != nil {
		t.Fatal(err)
	}
	e.forgePeople(f1, "wp-bot")
	e.forgePeople(f2, "wp-bot")
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f1.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f2.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Cross forge same repo name"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	// Seed PR #10 on forge 1 and PR #10 on forge 2 (same repo string acme/app, same PR number, different hosts).
	var id1, id2 int64
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, title, state, author, head_ref, base_ref, head_repo, head_sha, created_at, updated_at)
		VALUES (?, 'acme/app', 10, 'https://forge1.example.com/acme/app/pulls/10', 'F1 PR', 'open', 'wp-bot', 'f1-branch', 'main', 'acme/app', 'sha1', ?, ?) RETURNING id`,
		f1.ID, now, now).Scan(&id1); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, title, state, author, head_ref, base_ref, head_repo, head_sha, created_at, updated_at)
		VALUES (?, 'acme/app', 10, 'https://forge2.example.com/acme/app/pulls/10', 'F2 PR', 'open', 'wp-bot', 'f2-branch', 'main', 'acme/app', 'sha2', ?, ?) RETURNING id`,
		f2.ID, now, now).Scan(&id2); err != nil {
		t.Fatal(err)
	}
	agent := &Actor{User: e.admin.User, Agent: "google/antigravity"}
	if _, err := e.s.AddLink(e.ctx, agent, iss.Key, "https://forge1.example.com/acme/app/pulls/10", ""); err != nil {
		t.Fatal(err)
	}
	// Linking forge 2's PR #10 to the same issue must NOT warn about forge 1's PR #10.
	link2, err := e.s.AddLink(e.ctx, agent, iss.Key, "https://forge2.example.com/acme/app/pulls/10", "")
	if err != nil {
		t.Fatal(err)
	}
	if link2.Warning != "" {
		t.Errorf("cross-forge same-repo AddLink warned: %q", link2.Warning)
	}
	// Arming forge 2's PR #10 must NOT be blocked by forge 1's PR #10.
	if mr, err := e.s.MergePR(e.ctx, agent, id2, MergeInput{WhenReady: true}); err != nil || !mr.Armed {
		t.Fatalf("cross-forge MergePR blocked: mr=%+v err=%v", mr, err)
	}
	// ci doctor must NOT report a duplicate across different forges.
	vis := func(int64, string) (string, bool) { return p.Key, true }
	if findings, err := e.s.doctorDuplicateIssuePRs(e.ctx, vis); err != nil || len(findings) != 0 {
		t.Fatalf("cross-forge doctorDuplicateIssuePRs = %+v, %v", findings, err)
	}
}

// Audit #4950.6: an outside/fork PR (outside = 1) linked to an issue must never
// block opening or arming an internal PR for that issue, while an internal
// sibling PR still blocks.
func TestDuplicateGuardIgnoresOutsideForkPR(t *testing.T) {
	e, _, p, f, agent := setupDuplicatePREnv(t)
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Outside PR test"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, title, state, author, head_ref, base_ref, head_repo, head_sha, outside, created_at, updated_at)
		VALUES (?, 'acme/app', 55, 'https://git.example.com/acme/app/pulls/55', 'Fork PR', 'open', 'stranger', 'fork-fix', 'main', 'stranger/app', 'shafork', 1, ?, ?)`,
		f.ID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddLink(e.ctx, e.admin, iss.Key, "https://git.example.com/acme/app/pulls/55", ""); err != nil {
		t.Fatal(err)
	}

	// Opening and arming an internal PR succeeds despite the outside fork PR.
	res1, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "internal-1", Title: "Internal 1", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatalf("internal open blocked by outside fork PR: %v", err)
	}
	if mr, err := e.s.MergePR(e.ctx, agent, res1.Pull.ID, MergeInput{WhenReady: true}); err != nil || !mr.Armed {
		t.Fatalf("internal arm blocked by outside fork PR: mr=%+v err=%v", mr, err)
	}

	// A second internal PR for the same issue is still refused.
	if _, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "internal-2", Title: "Internal 2", Body: "body", Issue: iss.Key, Ready: true,
	}); !IsInvalid(err) {
		t.Fatalf("second internal PR should be refused, got %v", err)
	}
}

// Audit #4950.7: re-shipping an existing PR with a modified --base and empty
// issue reference checks the PR's already-linked issues against the new base.
func TestOpenPullRequestReshipModifiedBaseAndEmptyIssue(t *testing.T) {
	e, _, p, _, agent := setupDuplicatePREnv(t)
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Reship base test"})
	if err != nil {
		t.Fatal(err)
	}
	// Open parent PR on feat-a, and stacked child PR on feat-b (base: feat-a) for same issue.
	res1, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-a", Title: "Parent", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-b", Base: "feat-a", Title: "Child", Body: "body", Issue: iss.Key, Ready: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Re-shipping feat-b with Base="main" and EMPTY Issue unstacks it into a
	// duplicate of feat-a (#res1) -> must be refused.
	_, err = e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-b", Base: "main", Title: "Child", Body: "body", Ready: true,
	})
	if !IsInvalid(err) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", res1.Pull.Number)) {
		t.Fatalf("re-ship unstacking with empty issue should refuse naming #%d, got %v", res1.Pull.Number, err)
	}

	// Open an unstacked duplicate PR on feat-c with AllowDuplicate, then re-ship
	// feat-c with Base="feat-a" and empty Issue -> now stacked on feat-a, allowed!
	if _, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-c", Title: "Dup C", Body: "body", Issue: iss.Key, Ready: true, AllowDuplicate: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Supersede feat-b so feat-c only sees feat-a (its new parent).
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET superseded_at = ? WHERE head_ref = 'feat-b'`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if res, err := e.s.OpenPullRequest(e.ctx, agent, OpenPRInput{
		Project: p.Key, Head: "feat-c", Base: "feat-a", Title: "Dup C", Body: "body", Ready: true,
	}); err != nil || !res.Existing {
		t.Fatalf("re-ship stacking onto sibling with empty issue should succeed, got res=%+v err=%v", res, err)
	}
}

// Audit #4963.1: a superseded statement inside a fenced block (including a
// single-line fence) is code, not a claim, and must not be matched.
func TestExtractSupersededRefSkipsFencedCode(t *testing.T) {
	for _, body := range []string{
		"```superseded by #123```",
		"```\nsuperseded by #123\n```",
		"~~~\nSuperseded by #123\n~~~",
	} {
		if ref, ok := extractSupersededRef(body); ok {
			t.Errorf("extractSupersededRef(%q) = %+v, want no match", body, ref)
		}
	}
	if ref, ok := extractSupersededRef("```\ncode\n```\nSuperseded by #123."); !ok || ref.number != 123 {
		t.Errorf("text after a closed fence should match, got %+v %v", ref, ok)
	}
}
