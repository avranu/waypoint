package core

import (
	"fmt"
	"strings"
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
	e.forgePeople(f, "wp-bot")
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
	fArmed, ok := byKey["duplicate_issue_prs:acme/app:"+issArmed.Key]
	if !ok || fArmed.Level != "problem" || !strings.Contains(fArmed.Next, "wp pr supersede 101 --by 102") {
		t.Errorf("armed duplicate finding = %+v", fArmed)
	}
	fWarn, ok := byKey["duplicate_issue_prs:acme/app:"+issWarn.Key]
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
