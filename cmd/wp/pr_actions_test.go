package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// TestCLIPRCloseDraftAndLabel exercises wp pr ready/undraft, wp pr draft,
// wp pr label, and wp pr close end-to-end through the HTTP API and CLI (WP-2987).
func TestCLIPRCloseDraftAndLabel(t *testing.T) {
	var mu sync.Mutex
	var lastTitle, lastState string
	var addedLabels []string
	var removedLabels []string
	var comments []string
	prState := "open"
	prTitle := "WIP: Feature 42"

	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/robin/waypoint/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": prTitle, "state": prState, "draft": strings.HasPrefix(prTitle, "WIP: "),
				"html_url": "http://" + r.Host + "/robin/waypoint/pulls/42",
				"user":     map[string]string{"login": "robin"},
				"head":     map[string]any{"ref": "feat-42", "sha": "abc42424242"},
				"base":     map[string]string{"ref": "main"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/robin/waypoint/pulls/42":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if t := body["title"]; t != "" {
				lastTitle = t
				prTitle = t
			}
			if st := body["state"]; st != "" {
				lastState = st
				prState = st
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 42, "title": prTitle, "state": prState})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/robin/waypoint/labels"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "name": "backend"}, {"id": 2, "name": "priority"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/robin/waypoint/issues/42/labels":
			var body struct {
				Labels []int64 `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, id := range body.Labels {
				switch id {
				case 1:
					addedLabels = append(addedLabels, "backend")
				case 2:
					addedLabels = append(addedLabels, "priority")
				}
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/robin/waypoint/issues/42/labels":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "name": "backend"}, {"id": 2, "name": "priority"}})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/repos/robin/waypoint/issues/42/labels/"):
			switch strings.TrimPrefix(r.URL.Path, "/api/v1/repos/robin/waypoint/issues/42/labels/") {
			case "1":
				removedLabels = append(removedLabels, "backend")
			case "2":
				removedLabels = append(removedLabels, "priority")
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/robin/waypoint/issues/42/comments":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			comments = append(comments, body["body"])
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 99, "body": body["body"]})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/statuses/"):
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/actions/runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []any{}})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer forgeSrv.Close()

	e := newEnv(t)
	me := e.login()
	ctx := context.Background()
	kind, base, tok := "forgejo", forgeSrv.URL, "forge-token"
	f, err := e.svc.CreateForge(ctx, me, core.ForgeInput{Kind: &kind, BaseURL: &base, Token: &tok})
	if err != nil {
		t.Fatal(err)
	}
	forgePeople(t, e, me, f)
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/waypoint", false); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	// Seed a draft pull request directly via webhook helper.
	payload, _ := json.Marshal(map[string]any{
		"action":     "opened",
		"repository": map[string]any{"full_name": "robin/waypoint"},
		"pull_request": map[string]any{
			"number": 42, "title": "WIP: Feature 42", "body": "Work in progress", "state": "open", "draft": true,
			"html_url": fmt.Sprintf("%s/robin/waypoint/pulls/42", base),
			"user":     map[string]string{"login": "robin"},
			"head":     map[string]any{"ref": "feat-42", "sha": "abc42424242", "repo": map[string]string{"full_name": "robin/waypoint"}},
			"base":     map[string]string{"ref": "main"},
		},
	})
	secret, _ := e.svc.ForgeSecret(ctx, me, f.ID)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	h := http.Header{}
	h.Set("X-Forgejo-Event", "pull_request")
	h.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if err := e.svc.HandleForgeWebhook(ctx, f.ID, h, payload); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	gitRepo(t, fmt.Sprintf("http://%s/robin/waypoint.git", strings.TrimPrefix(base, "http://")))

	// 1. wp pr undraft 42 (alias of ready)
	out := e.wp("pr", "undraft", "42")
	if !strings.Contains(out, "Marked robin/waypoint#42 ready") {
		t.Fatalf("wp pr undraft 42:\n%s", out)
	}
	mu.Lock()
	gotTitle := lastTitle
	mu.Unlock()
	if gotTitle != "Feature 42" {
		t.Fatalf("forge title after undraft = %q, want %q", gotTitle, "Feature 42")
	}

	// 2. wp pr draft 42
	out = e.wp("pr", "draft", "42")
	if !strings.Contains(out, "Marked robin/waypoint#42 as draft") {
		t.Fatalf("wp pr draft 42:\n%s", out)
	}
	mu.Lock()
	gotTitle = lastTitle
	mu.Unlock()
	if gotTitle != "WIP: Feature 42" {
		t.Fatalf("forge title after draft = %q, want %q", gotTitle, "WIP: Feature 42")
	}

	// 3. wp pr label 42 --add backend,priority --remove priority
	out = e.wp("pr", "label", "42", "--add", "backend,priority", "--remove", "priority")
	if !strings.Contains(out, "Updated labels on robin/waypoint#42") {
		t.Fatalf("wp pr label 42:\n%s", out)
	}
	mu.Lock()
	gotAdded := append([]string(nil), addedLabels...)
	gotRemoved := append([]string(nil), removedLabels...)
	mu.Unlock()
	if !slices.Equal(gotAdded, []string{"backend", "priority"}) {
		t.Fatalf("forge added labels = %v, want [backend priority]", gotAdded)
	}
	if !slices.Equal(gotRemoved, []string{"priority"}) {
		t.Fatalf("forge removed labels = %v, want [priority]", gotRemoved)
	}

	// 4. wp pr close 42 as agent on person_only login is refused.
	if out, code := e.run("pr", "close", "42", "-m", "Obsolete change no longer needed"); code == 0 || !strings.Contains(out, "person's alone") {
		t.Fatalf("expected person_only refusal for agent close, got exit %d:\n%s", code, out)
	}

	// 5. wp pr close 42 as agent on shared login without an assessor configured
	// leaves the PR open and files a Request for a person.
	if _, err := e.svc.SetForgePeople(ctx, me, f.ID, []core.ForgePersonInput{{Login: "robin", User: me.User.Username, PersonOnly: false}}); err != nil {
		t.Fatal(err)
	}
	out = e.wp("pr", "close", "42", "-m", "Obsolete change no longer needed because the fix already landed")
	if !strings.Contains(out, "Did not close robin/waypoint#42") || !strings.Contains(out, "Filed request") {
		t.Fatalf("expected agent close without assessor to file request:\n%s", out)
	}
	// Repeating wp pr close while that request is already open reports the
	// existing request instead of claiming a new one was filed (c13160).
	out = e.wp("pr", "close", "42", "-m", "Obsolete change no longer needed because the fix already landed")
	if !strings.Contains(out, "Did not close robin/waypoint#42") || !strings.Contains(out, "Waiting on existing request") || strings.Contains(out, "Filed request") {
		t.Fatalf("expected repeated agent close to report existing request, not filed:\n%s", out)
	}

	// 6. wp pr close 42 as a person closes immediately on the forge.
	for _, k := range []string{"CLAUDECODE", "ANTIGRAVITY_AGENT", "CODEX_SANDBOX", "OPENCODE", "CURSOR_AGENT", "WAYPOINT_AGENT", "WAYPOINT_SESSION"} {
		t.Setenv(k, "")
	}
	personTok, _, err := e.svc.CreateToken(ctx, me, core.TokenSpec{Name: "person-cli"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_TOKEN", personTok)
	out = e.wp("pr", "close", "42", "-m", "Obsolete change no longer needed")
	if !strings.Contains(out, "Closed robin/waypoint#42") {
		t.Fatalf("wp pr close 42 (person):\n%s", out)
	}
	mu.Lock()
	gotState := lastState
	gotComments := append([]string(nil), comments...)
	mu.Unlock()
	if gotState != "closed" {
		t.Fatalf("forge state after close = %q, want closed", gotState)
	}
	if len(gotComments) == 0 || !strings.Contains(gotComments[0], "Obsolete change no longer needed") {
		t.Fatalf("expected close comment on forge, got %v", gotComments)
	}
}
