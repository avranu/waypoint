package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestCancelAuditRequeueAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	admin, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	actor := &core.Actor{User: admin}
	tok, _, err := svc.CreateAPIToken(ctx, actor, "robin", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	cl := &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}

	kind, base := "forgejo", "https://git.example.com"
	f, err := svc.CreateForge(ctx, actor, core.ForgeInput{Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	name := "App"
	p, err := svc.CreateProject(ctx, actor, core.ProjectInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddProjectRepo(ctx, actor, p.Key, f.ID, "robin/app", false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterRunner(ctx, actor, core.RunnerRegistration{
		Name: "box", AllowedDirs: []string{t.TempDir()},
		CLIs: []core.RunnerCLI{{Name: "cursor"}}, Features: []string{core.FeatureAudit},
	}); err != nil {
		t.Fatal(err)
	}

	first, err := svc.RequestAudit(ctx, actor, core.AuditInput{Project: p.Key, Repo: "robin/app", Target: "repo", Ref: "main", Via: "api"})
	if err != nil {
		t.Fatal(err)
	}
	svc.Wait()

	// POST /api/v1/audits/{id}/cancel with requeue=true cancels and returns the replacement.
	var repl core.CodeAudit
	if code := cl.json("POST", fmt.Sprintf("/api/v1/audits/%d/cancel", first.ID), map[string]any{"requeue": true, "via": "api"}, &repl); code != 200 {
		t.Fatalf("cancel+requeue status = %d", code)
	}
	if repl.ID == 0 || repl.ID == first.ID || repl.Status == core.AuditCancelled {
		t.Fatalf("unexpected replacement response: %+v", repl)
	}

	// Old audit records requeued_as pointing at the replacement.
	var old core.CodeAudit
	if code := cl.json("GET", fmt.Sprintf("/api/v1/audits/%d", first.ID), nil, &old); code != 200 {
		t.Fatalf("get old audit status = %d", code)
	}
	if old.Status != core.AuditCancelled || old.RequeuedAs == nil || *old.RequeuedAs != repl.ID {
		t.Fatalf("old audit = status:%s requeued_as:%v, want cancelled -> %d", old.Status, old.RequeuedAs, repl.ID)
	}

	// Explicit requeue=false cancels without requeuing.
	var cancelled core.CodeAudit
	if code := cl.json("POST", fmt.Sprintf("/api/v1/audits/%d/cancel", repl.ID), map[string]any{"requeue": false}, &cancelled); code != 200 {
		t.Fatalf("cancel requeue=false status = %d", code)
	}
	if cancelled.ID != repl.ID || cancelled.Status != core.AuditCancelled || cancelled.RequeuedAs != nil {
		t.Fatalf("cancel requeue=false response = %+v", cancelled)
	}

	// Plain POST with no body cancels without requeuing, and invalid JSON returns 400.
	third, err := svc.RequestAudit(ctx, actor, core.AuditInput{Project: p.Key, Repo: "robin/app", Target: "repo", Ref: "main", Via: "api"})
	if err != nil {
		t.Fatal(err)
	}
	svc.Wait()
	if code, _ := cl.do("POST", fmt.Sprintf("/api/v1/audits/%d/cancel", third.ID), map[string]any{"unknown_field": true}); code != 400 {
		t.Fatalf("unknown field status = %d, want 400", code)
	}
	var plain core.CodeAudit
	if code := cl.json("POST", fmt.Sprintf("/api/v1/audits/%d/cancel", third.ID), nil, &plain); code != 200 {
		t.Fatalf("plain cancel status = %d", code)
	}
	if plain.ID != third.ID || plain.Status != core.AuditCancelled || plain.RequeuedAs != nil {
		t.Fatalf("plain cancel response = %+v", plain)
	}

	// API callers cannot forge requested_via="system" (Audit #5827.9).
	var forged core.CodeAudit
	if code := cl.json("POST", "/api/v1/audits", map[string]any{
		"project": p.Key, "repo": "robin/app", "target": "repo", "ref": "main", "via": "system",
	}, &forged); code != 200 {
		t.Fatalf("create audit status = %d", code)
	}
	if forged.Via != "api" {
		t.Fatalf("forged via = %q, want %q", forged.Via, "api")
	}
}
