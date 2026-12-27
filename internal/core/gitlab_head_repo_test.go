package core

import (
	"strings"
	"testing"
)

// GitLab MRs from the same project (source_project_id == target_project_id)
// must not be refused as forks by runner, audit, babysit, or fix_ci gates,
// while fork MRs (source_project_id != target_project_id) must still be refused
// everywhere (WP-2186).
func TestGitLabMRHeadRepoAndGates(t *testing.T) {
	a, glForge, client := newAPIFake(t, "gitlab")
	sameMR := map[string]any{
		"iid":               11,
		"title":             "Fix login",
		"description":       "body",
		"state":             "opened",
		"web_url":           glForge.BaseURL + "/me/app/-/merge_requests/11",
		"source_branch":     "fix-login",
		"target_branch":     "main",
		"sha":               "1111111aaaa",
		"source_project_id": 7,
		"target_project_id": 7,
		"author":            map[string]any{"username": "robin"},
	}
	forkMR := map[string]any{
		"iid":               12,
		"title":             "Fork change",
		"description":       "body",
		"state":             "opened",
		"web_url":           glForge.BaseURL + "/me/app/-/merge_requests/12",
		"source_branch":     "fix-login",
		"target_branch":     "main",
		"sha":               "2222222bbbb",
		"source_project_id": 9,
		"target_project_id": 7,
		"author":            map[string]any{"username": "robin"},
	}
	unknownMR := map[string]any{
		"iid":           13,
		"title":         "Unknown source",
		"description":   "body",
		"state":         "opened",
		"web_url":       glForge.BaseURL + "/me/app/-/merge_requests/13",
		"source_branch": "mystery",
		"target_branch": "main",
		"sha":           "3333333cccc",
		"author":        map[string]any{"username": "robin"},
	}
	a.setReply("GET /projects/me%2Fapp/merge_requests/11", sameMR)
	a.setReply("GET /projects/me%2Fapp/merge_requests/12", forkMR)
	a.setReply("GET /projects/me%2Fapp/merge_requests/13", unknownMR)
	a.setReply("GET /projects/me%2Fapp/merge_requests?state=all&order_by=updated_at&sort=desc&per_page=50", []any{sameMR, forkMR})
	a.setReply("GET /projects/me%2Fapp/merge_requests?state=opened&per_page=50&source_branch=fix-login", []any{forkMR, sameMR})
	a.setReply("POST /projects/me%2Fapp/merge_requests", sameMR)

	e := newEnv(t)
	e.s.Forges = client
	p := e.project(e.admin, "App", "")
	res, err := e.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('gitlab','GitLab',?,0)`, glForge.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	forgeID, _ := res.LastInsertId()
	if _, err := e.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'me/app', 0)`, p.ID, forgeID); err != nil {
		t.Fatal(err)
	}
	f, err := e.s.forgeByID(e.ctx, forgeID)
	if err != nil {
		t.Fatal(err)
	}
	// e.admin is "robin" (project owner); link robin on the GitLab forge and register an audit-capable runner.
	if _, err := e.s.db.W.Exec(`INSERT INTO forge_people(forge_id, login, user_id, person_only) VALUES (?, 'robin', ?, 0)`, forgeID, e.admin.User.ID); err != nil {
		t.Fatal(err)
	}
	e.runner(e.admin, "box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureAudit}
	})

	// 1. Forge client methods populate HeadRepo for same-repo GitLab MRs and a foreign marker for fork MRs.
	fpSame, err := client.GetPR(e.ctx, f, "me/app", 11)
	if err != nil {
		t.Fatal(err)
	}
	if fpSame.HeadRepo != "me/app" {
		t.Errorf("GetPR same-repo HeadRepo = %q, want %q", fpSame.HeadRepo, "me/app")
	}
	fpFork, err := client.GetPR(e.ctx, f, "me/app", 12)
	if err != nil {
		t.Fatal(err)
	}
	if fpFork.HeadRepo != "gitlab-project:9" || headRepoOf(fpFork, "me/app") != "gitlab-project:9" {
		t.Errorf("GetPR fork HeadRepo = %q / headRepoOf = %q, want %q", fpFork.HeadRepo, headRepoOf(fpFork, "me/app"), "gitlab-project:9")
	}
	fpUnknown, err := client.GetPR(e.ctx, f, "me/app", 13)
	if err != nil {
		t.Fatal(err)
	}
	if fpUnknown.HeadRepo != "" || headRepoOf(fpUnknown, "me/app") != "" {
		t.Errorf("GetPR unknown HeadRepo = %q, want empty", fpUnknown.HeadRepo)
	}

	listed, err := client.ListPRs(e.ctx, f, "me/app")
	if err != nil || len(listed) != 2 || listed[0].HeadRepo != "me/app" || listed[1].HeadRepo != "gitlab-project:9" {
		t.Fatalf("ListPRs = %+v %v", listed, err)
	}
	created, err := client.CreatePR(e.ctx, f, "me/app", NewPR{Head: "fix-login", Base: "main", Title: "Fix login"})
	if err != nil || created.HeadRepo != "me/app" {
		t.Fatalf("CreatePR HeadRepo = %q, err = %v", created.HeadRepo, err)
	}

	// 2. runnerGate and prRunnerBase (both via GetPR and via raw sameRepo-only ForgePR).
	if why := e.s.runnerGate(e.ctx, p.ID, "me/app", fpSame); why != "" {
		t.Errorf("runnerGate(same-repo GitLab MR) = %q, want empty", why)
	}
	if why := e.s.runnerGate(e.ctx, p.ID, "me/app", fpFork); !strings.Contains(why, "fork") {
		t.Errorf("runnerGate(fork GitLab MR) = %q, want fork refusal", why)
	}
	rawSame := &ForgePR{Number: 11, Author: "robin", HeadSHA: "1111111aaaa", sameRepo: true}
	if why := e.s.runnerGate(e.ctx, p.ID, "me/app", rawSame); why != "" {
		t.Errorf("runnerGate(sameRepo-only ForgePR) = %q, want empty", why)
	}
	if got := prRunnerBase(f, "me/app", 11, fpSame); got != "1111111aaaa" {
		t.Errorf("prRunnerBase(same-repo) = %q, want head SHA", got)
	}
	if got := prRunnerBase(f, "me/app", 12, fpFork); got != "refs/merge-requests/12/head" {
		t.Errorf("prRunnerBase(fork) = %q, want refs/merge-requests/12/head", got)
	}

	// 3. RequestAudit on a GitLab MR succeeds for same-repo and refuses fork.
	auditModels := []string{"claude"}
	if _, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{Project: p.Key, Target: "pr", Repo: "me/app", PR: 11, Models: auditModels}); err != nil {
		t.Errorf("RequestAudit(same-repo GitLab MR) failed: %v", err)
	}
	if _, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{Project: p.Key, Target: "pr", Repo: "me/app", PR: 12, Models: auditModels}); !IsInvalid(err) || !strings.Contains(err.Error(), "fork") {
		t.Errorf("RequestAudit(fork GitLab MR) = %v, want invalid fork refusal", err)
	}

	// 4. babysitStartGate and babysitGateFor (record PRs in DB first).
	prSame, err := e.s.recordPR(e.ctx, f, "me/app", fpSame, false)
	if err != nil {
		t.Fatal(err)
	}
	prFork, err := e.s.recordPR(e.ctx, f, "me/app", fpFork, false)
	if err != nil {
		t.Fatal(err)
	}
	prUnknown, err := e.s.recordPR(e.ctx, f, "me/app", fpUnknown, false)
	if err != nil {
		t.Fatal(err)
	}
	if why, tr := e.s.babysitStartGate(e.ctx, nil, prSame); why != "" || tr {
		t.Errorf("babysitStartGate(same-repo) = %q, %v", why, tr)
	}
	if why, tr := e.s.babysitGateFor(e.ctx, nil, prSame); why != "" || tr {
		t.Errorf("babysitGateFor(same-repo) = %q, %v", why, tr)
	}
	if why, tr := e.s.babysitStartGate(e.ctx, nil, prFork); !strings.Contains(why, "fork") || tr {
		t.Errorf("babysitStartGate(fork) = %q, %v, want fork refusal", why, tr)
	}
	if why, tr := e.s.babysitGateFor(e.ctx, nil, prFork); !strings.Contains(why, "fork") || tr {
		t.Errorf("babysitGateFor(fork) = %q, %v, want fork refusal", why, tr)
	}
	if why, tr := e.s.babysitStartGate(e.ctx, nil, prUnknown); why != "" || tr {
		t.Errorf("babysitStartGate(unknown) = %q, %v, want allow start", why, tr)
	}
	if why, tr := e.s.babysitGateFor(e.ctx, nil, prUnknown); !strings.Contains(why, "fork") || tr {
		t.Errorf("babysitGateFor(unknown) = %q, %v, want refusal at dispatch", why, tr)
	}

	// 5. fixCIGate for person and agent MRs.
	step := &StepCtx{Ctx: e.ctx, S: e.s, Automation: &Automation{ProjectID: p.ID}, Event: &Event{Kind: EvPRCI}}
	if why := step.fixCIGate(prSame); why != "" {
		t.Errorf("fixCIGate(same-repo person) = %q", why)
	}
	if why := step.fixCIGate(prFork); !strings.Contains(why, "fork") {
		t.Errorf("fixCIGate(fork person) = %q, want fork refusal", why)
	}
	agentSame := *prSame
	agentSame.Agent = "claude"
	if why := step.fixCIGate(&agentSame); why != "" {
		t.Errorf("fixCIGate(same-repo agent) = %q", why)
	}
	agentFork := *prFork
	agentFork.Agent = "claude"
	if why := step.fixCIGate(&agentFork); !strings.Contains(why, "fork") {
		t.Errorf("fixCIGate(fork agent) = %q, want fork refusal", why)
	}

	// 6. openOnForge skips the fork MR and picks the same-repo MR with the same source branch.
	if found := e.s.openOnForge(e.ctx, f, "me/app", "fix-login", "main"); found == nil || found.Number != 11 {
		t.Errorf("openOnForge = %+v, want #11 (same-repo), not #12 (fork)", found)
	}

	// 7. parseGitLabHook populates HeadRepo for same-repo, fork, and contradictory merge_request webhooks.
	evSame, err := parseGitLabHook([]byte(`{"object_kind":"merge_request","user":{"username":"robin"},"project":{"path_with_namespace":"me/app"},
		"object_attributes":{"iid":21,"title":"Same","state":"opened","source_branch":"feat","target_branch":"main","source_project_id":7,"target_project_id":7,"last_commit":{"id":"aaa"}}}`))
	if err != nil || evSame.pr.HeadRepo != "me/app" {
		t.Errorf("parseGitLabHook(same project ids) = %+v %v", evSame, err)
	}
	evFork, err := parseGitLabHook([]byte(`{"object_kind":"merge_request","user":{"username":"robin"},"project":{"path_with_namespace":"me/app"},
		"object_attributes":{"iid":22,"title":"Fork","state":"opened","source_branch":"feat","target_branch":"main","source_project_id":9,"target_project_id":7,"source":{"path_with_namespace":"stranger/app"},"last_commit":{"id":"bbb"}}}`))
	if err != nil || evFork.pr.HeadRepo != "stranger/app" {
		t.Errorf("parseGitLabHook(fork) = %+v %v", evFork, err)
	}
	evForkIDsOnly, err := parseGitLabHook([]byte(`{"object_kind":"merge_request","user":{"username":"robin"},"project":{"path_with_namespace":"me/app"},
		"object_attributes":{"iid":23,"title":"Fork IDs","state":"opened","source_branch":"feat","target_branch":"main","source_project_id":9,"target_project_id":7,"last_commit":{"id":"ccc"}}}`))
	if err != nil || evForkIDsOnly.pr.HeadRepo != "gitlab-project:9" || prRunnerBase(f, "me/app", 23, evForkIDsOnly.pr) != "refs/merge-requests/23/head" {
		t.Errorf("parseGitLabHook(fork ids only) = %+v %v base=%q", evForkIDsOnly, err, prRunnerBase(f, "me/app", 23, evForkIDsOnly.pr))
	}
	// Contradictory webhook: different project IDs but source.path_with_namespace matches target repo -> fail closed as fork.
	evContradict, err := parseGitLabHook([]byte(`{"object_kind":"merge_request","user":{"username":"robin"},"project":{"path_with_namespace":"me/app"},
		"object_attributes":{"iid":24,"title":"Contradict","state":"opened","source_branch":"feat","target_branch":"main","source_project_id":9,"target_project_id":7,"source":{"path_with_namespace":"me/app"},"last_commit":{"id":"ddd"}}}`))
	if err != nil || evContradict.pr.HeadRepo != "gitlab-project:9" {
		t.Errorf("parseGitLabHook(contradictory) = %+v %v", evContradict, err)
	}
	if why := e.s.runnerGate(e.ctx, p.ID, "me/app", evContradict.pr); !strings.Contains(why, "fork") {
		t.Errorf("runnerGate(contradictory webhook) = %q, want fork refusal", why)
	}
	prContradict, err := e.s.recordPR(e.ctx, f, "me/app", evContradict.pr, false)
	if err != nil {
		t.Fatal(err)
	}
	if why := autoArmSkip(prContradict, MergePolicy{AutoMerge: true}); !strings.Contains(why, "from a fork") {
		t.Errorf("autoArmSkip(contradictory webhook) = %q, want fork skip", why)
	}

	// 8. End-to-end onForgePull preserves the webhook's fork HeadRepo across GetPR and keeps
	// fork MRs out of prsStackedOn so merging a fork MR never deletes a target-repo branch.
	if _, err := e.s.recordPR(e.ctx, f, "me/app", &ForgePR{
		Number: 30, Title: "Child on target feat", State: "open", Author: "robin",
		BaseRef: "fix-login", HeadRef: "child-feat", HeadSHA: "4444444dddd", HeadRepo: "me/app",
	}, false); err != nil {
		t.Fatal(err)
	}
	if stacked, err := e.s.prsStackedOn(e.ctx, prFork); err != nil || len(stacked) != 0 {
		t.Errorf("prsStackedOn(API fork MR) = %+v, %v; want empty", stacked, err)
	}
	a.setReply("GET /projects/me%2Fapp/merge_requests/22", map[string]any{
		"iid": 22, "title": "Fork", "description": "body", "state": "opened",
		"web_url":       glForge.BaseURL + "/me/app/-/merge_requests/22",
		"source_branch": "fix-login", "target_branch": "main", "sha": "bbbbbbb2222",
		"source_project_id": 9, "target_project_id": 7,
		"author": map[string]any{"username": "robin"},
	})
	evFork.pr.HeadRef = "fix-login"
	e.s.onForgePull(e.ctx, f, "me/app", evFork.pr)
	storedFork, err := e.s.prByNumber(e.ctx, e.s.db.R, f.ID, "me/app", 22)
	if err != nil || storedFork == nil || storedFork.headRepo != "stranger/app" {
		t.Fatalf("stored fork after onForgePull = %+v (err=%v), want headRepo=stranger/app", storedFork, err)
	}
	// A later read through the API, which names no source path, keeps the
	// webhook's, both when recorded and when refreshed from the list.
	apiFork, err := client.GetPR(e.ctx, f, "me/app", 22)
	if err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func() error{
		"recordPR":  func() error { _, err := e.s.recordPR(e.ctx, f, "me/app", apiFork, false); return err },
		"refreshPR": func() error { return e.s.refreshPR(e.ctx, f, "me/app", apiFork) },
	} {
		if err := write(); err != nil {
			t.Fatal(err)
		}
		got, err := e.s.prByNumber(e.ctx, e.s.db.R, f.ID, "me/app", 22)
		if err != nil || got == nil || got.headRepo != "stranger/app" {
			t.Errorf("stored fork after %s = %+v (err=%v), want headRepo=stranger/app", name, got, err)
		}
	}
	// A person is told of the fork, not of the internal marker.
	if why := autoArmSkip(prContradict, MergePolicy{AutoMerge: true}); !strings.Contains(why, "GitLab project 9") || strings.Contains(why, gitlabForkRepoPrefix) {
		t.Errorf("autoArmSkip(marker) = %q, want the project named in words", why)
	}
	// The project ids decide: a same-project webhook naming another source path
	// is not a fork.
	evMoved, err := parseGitLabHook([]byte(`{"object_kind":"merge_request","user":{"username":"robin"},"project":{"path_with_namespace":"me/app"},
		"object_attributes":{"iid":25,"title":"Moved","state":"opened","source_branch":"feat","target_branch":"main","source_project_id":7,"target_project_id":7,"source":{"path_with_namespace":"me/old-app"},"last_commit":{"id":"eee"}}}`))
	if err != nil || evMoved.pr.HeadRepo != "me/app" || isForkPR(evMoved.pr, "me/app") {
		t.Errorf("parseGitLabHook(same ids, other path) = %+v %v, want same repo", evMoved, err)
	}
	if stacked, err := e.s.prsStackedOn(e.ctx, storedFork); err != nil || len(stacked) != 0 {
		t.Errorf("prsStackedOn(webhook fork MR) = %+v, %v; want empty", stacked, err)
	}

	// 9. MergePR on GitLab never requests deleting the source branch of a fork MR.
	a.setReply("PUT /projects/me%2Fapp/merge_requests/11/merge", map[string]any{})
	a.setReply("PUT /projects/me%2Fapp/merge_requests/12/merge", map[string]any{})
	if err := client.MergePR(e.ctx, f, "me/app", fpSame, MergeOptions{Style: MergeSquash, HeadSHA: fpSame.HeadSHA, DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}
	if b := a.call("PUT", "/projects/me%2Fapp/merge_requests/11/merge").body; b["should_remove_source_branch"] != true {
		t.Errorf("gitlab same-repo merge body = %+v, want should_remove_source_branch=true", b)
	}
	if err := client.MergePR(e.ctx, f, "me/app", fpFork, MergeOptions{Style: MergeSquash, HeadSHA: fpFork.HeadSHA, DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}
	if b := a.call("PUT", "/projects/me%2Fapp/merge_requests/12/merge").body; b["should_remove_source_branch"] != false {
		t.Errorf("gitlab fork merge body = %+v, want should_remove_source_branch=false", b)
	}
}
