package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

type supersedeForge struct {
	core.ForgeClient
	mu       sync.Mutex
	comments []string
	closed   []int
}

func (f *supersedeForge) GetItem(_ context.Context, _ *core.Forge, _ string, n int, pr bool) (*core.ForgeItem, error) {
	return &core.ForgeItem{Number: n, Title: "Change", State: "open", IsPR: pr}, nil
}

func (f *supersedeForge) GetPR(_ context.Context, _ *core.Forge, _ string, n int) (*core.ForgePR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := "open"
	for _, c := range f.closed {
		if c == n {
			st = "closed"
		}
	}
	return &core.ForgePR{Number: n, Title: "PR", State: st, HeadRef: "b", BaseRef: "main", HeadSHA: "abc1234", URL: "https://git.example.com/robin/waypoint/pulls/3"}, nil
}

func (f *supersedeForge) PRDiff(context.Context, *core.Forge, string, *core.ForgePR) (string, error) {
	return "", nil
}

func (f *supersedeForge) FileAt(context.Context, *core.Forge, string, string, string) (string, error) {
	return "", nil
}

func (f *supersedeForge) ReviewBodies(context.Context, *core.Forge, string, int) ([]core.ForgeComment, error) {
	return nil, nil
}

func (f *supersedeForge) PostReview(context.Context, *core.Forge, string, *core.ForgePR, string, []core.LineComment) (*core.PostedReview, error) {
	return &core.PostedReview{}, nil
}

func (f *supersedeForge) PostPRComment(_ context.Context, _ *core.Forge, _ string, _ int, body string) (*core.ForgeComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, body)
	return &core.ForgeComment{ID: "c1"}, nil
}

func (f *supersedeForge) React(context.Context, *core.Forge, string, int, string, string) (string, error) {
	return "r1", nil
}

func (f *supersedeForge) Unreact(context.Context, *core.Forge, string, int, string, string, string) error {
	return nil
}

func (f *supersedeForge) ClosePR(_ context.Context, _ *core.Forge, _ string, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, number)
	return nil
}

func TestCLIPRSupersede(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	fg := &supersedeForge{}
	e.svc.Forges = fg
	prRepo(t, e, me)
	// Seed replacement PR #4 on the same repo via webhook.
	ctx := context.Background()
	forges, err := e.svc.ListForges(ctx, me)
	if err != nil || len(forges) == 0 {
		t.Fatalf("forges: %v %v", forges, err)
	}
	// Agents write as "robin" too: a login only its person writes as is theirs
	// to supersede.
	if _, err := e.svc.SetForgePeople(ctx, me, forges[0].ID, []core.ForgePersonInput{{Login: "robin", User: me.User.Username}}); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"action": "opened", "repository": map[string]any{"full_name": "robin/waypoint"},
		"pull_request": map[string]any{"number": 4, "title": "Replacement 4", "state": "open",
			"html_url": "https://git.example.com/robin/waypoint/pulls/4", "user": map[string]string{"login": "robin"},
			"head": map[string]string{"ref": "b4", "sha": "abc1234def"}, "base": map[string]string{"ref": "main"}}})
	secret, _ := e.svc.ForgeSecret(ctx, me, forges[0].ID)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	h := http.Header{}
	h.Set("X-Forgejo-Event", "pull_request")
	h.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if err := e.svc.HandleForgeWebhook(ctx, forges[0].ID, h, payload); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	gitRepo(t, "git@git.example.com:robin/waypoint.git")

	// Missing --by fails with usage error.
	if out, code := e.run("pr", "supersede", "3"); code != 2 || !strings.Contains(out, "--by") {
		t.Fatalf("missing --by: code=%d out=%q", code, out)
	}

	// Supersede #3 by #4 with --keep-open and note.
	loadPR := func() prDetail {
		t.Helper()
		var d prDetail
		if err := json.Unmarshal([]byte(e.wp("pr", "show", "3", "--json")), &d); err != nil {
			t.Fatalf("pr show --json: %v", err)
		}
		return d
	}
	e.wp("pr", "supersede", "3", "--by", "4", "--keep-open", "-m", "split into smaller PRs")
	afterKeep := loadPR()
	if afterKeep.SupersededAt == "" || len(afterKeep.SupersededBy) != 1 || afterKeep.SupersededBy[0].Number != 4 || afterKeep.SupersededNote != "split into smaller PRs" {
		t.Fatalf("supersede keep-open state: %+v", afterKeep)
	}
	fg.mu.Lock()
	closedWhileKept := len(fg.closed)
	fg.mu.Unlock()
	if closedWhileKept != 0 {
		t.Fatalf("supersede --keep-open closed PR %d time(s)", closedWhileKept)
	}

	// wp pr show displays superseded target and note.
	shown := e.wp("pr", "show", "3")
	if !strings.Contains(shown, "#4") || !strings.Contains(shown, "split into smaller PRs") {
		t.Fatalf("wp pr show missing superseded info:\n%s", shown)
	}

	// An agent cannot clear with --off; a person can.
	if out, code := e.run("pr", "supersede", "3", "--off"); code != 1 || !strings.Contains(out, "only a person can clear a superseded pull request") {
		t.Fatalf("agent --off: code=%d out=%q", code, out)
	}
	if still := loadPR(); still.SupersededAt == "" {
		t.Fatalf("agent --off cleared superseded state: %+v", still)
	}
	shownPR := loadPR()
	if shownPR.ID == 0 {
		t.Fatalf("pr show --json missing ID: %+v", shownPR)
	}
	if _, err := e.svc.UnsupersedePullRequest(ctx, &core.Actor{User: me.User}, shownPR.ID); err != nil {
		t.Fatalf("person UnsupersedePullRequest: %v", err)
	}
	if cleared := loadPR(); cleared.SupersededAt != "" || len(cleared.SupersededBy) != 0 {
		t.Fatalf("PR still superseded after clear: %+v", cleared)
	}

	// Default supersede (without --keep-open) closes on the forge.
	e.wp("pr", "supersede", "3", "--by", "4")
	afterClose := loadPR()
	if afterClose.SupersededAt == "" || len(afterClose.SupersededBy) != 1 || afterClose.SupersededBy[0].Number != 4 {
		t.Fatalf("supersede close state: %+v", afterClose)
	}
	fg.mu.Lock()
	closedCount := len(fg.closed)
	fg.mu.Unlock()
	if closedCount != 1 {
		t.Fatalf("expected forge ClosePR called once, got %d", closedCount)
	}
}

func TestCLIPRDuplicateMergeAndLinkWarning(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	fg := &supersedeForge{}
	e.svc.Forges = fg
	prRepo(t, e, me)
	ctx := context.Background()
	forges, err := e.svc.ListForges(ctx, me)
	if err != nil || len(forges) == 0 {
		t.Fatalf("forges: %v %v", forges, err)
	}
	if _, err := e.svc.SetForgePeople(ctx, me, forges[0].ID, []core.ForgePersonInput{{Login: "robin", User: me.User.Username}}); err != nil {
		t.Fatal(err)
	}
	// Seed sibling PR #4 on a distinct non-stacked branch into main.
	payload, _ := json.Marshal(map[string]any{"action": "opened", "repository": map[string]any{"full_name": "robin/waypoint"},
		"pull_request": map[string]any{"number": 4, "title": "Sibling 4", "state": "open",
			"html_url": "https://git.example.com/robin/waypoint/pulls/4", "user": map[string]string{"login": "robin"},
			"head": map[string]string{"ref": "b4", "sha": "abc1234def"}, "base": map[string]string{"ref": "main"}}})
	secret, _ := e.svc.ForgeSecret(ctx, me, forges[0].ID)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	h := http.Header{}
	h.Set("X-Forgejo-Event", "pull_request")
	h.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if err := e.svc.HandleForgeWebhook(ctx, forges[0].ID, h, payload); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	gitRepo(t, "git@git.example.com:robin/waypoint.git")

	iss, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: "WAYP", Title: "Duplicate CLI test"})
	if err != nil {
		t.Fatal(err)
	}
	// Link #3 cleanly (no warning).
	out1 := e.wp("pr", "link", "3", iss.Key)
	if strings.Contains(out1, "Warning:") {
		t.Fatalf("first link had unexpected warning: %q", out1)
	}
	// Link #4 via `wp link KEY URL` also surfaces the duplicate warning (Audit #4950.9).
	outLink := e.wp("link", iss.Key, "https://git.example.com/robin/waypoint/pulls/4")
	if !strings.Contains(outLink, "Warning:") || !strings.Contains(outLink, "wp pr supersede 3 --by 4") {
		t.Fatalf("wp link missing duplicate warning: %q", outLink)
	}
	// Link #4 via `wp pr link` -> warns about duplicate sibling #3 with wp pr supersede hint.
	out2 := e.wp("pr", "link", "4", iss.Key)
	if !strings.Contains(out2, "Warning:") || !strings.Contains(out2, "wp pr supersede 3 --by 4") {
		t.Fatalf("second link missing duplicate warning: %q", out2)
	}
	// Arming #4 without --allow-duplicate is refused.
	if out, code := e.run("pr", "merge", "4", "--when-ready"); code != 1 || !strings.Contains(out, "wp pr supersede 3 --by 4") || !strings.Contains(out, "--allow-duplicate") {
		t.Fatalf("duplicate merge --when-ready: code=%d out=%q", code, out)
	}
	// Arming #4 with --allow-duplicate succeeds.
	var armRes struct {
		Armed bool `json:"armed"`
	}
	if err := json.Unmarshal([]byte(e.wp("pr", "merge", "4", "--when-ready", "--allow-duplicate", "--json")), &armRes); err != nil || !armRes.Armed {
		t.Fatalf("merge --when-ready --allow-duplicate --json: %v %+v", err, armRes)
	}
}
