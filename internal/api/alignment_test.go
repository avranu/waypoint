package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/alignment"
)

type apiFuncDecider func(ctx context.Context, state string, preds []alignment.PredicateQuestion, opts alignment.DecideOpts) (*alignment.DecideResult, error)

func (f apiFuncDecider) Decide(ctx context.Context, state string, preds []alignment.PredicateQuestion, opts alignment.DecideOpts) (*alignment.DecideResult, error) {
	return f(ctx, state, preds, opts)
}

func TestAlignmentEndpointsAuthAndBehavior(t *testing.T) {
	ts, svc, _ := setupServerDB(t, nil)
	ctx := context.Background()

	adminUser, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "alice", Email: "alice@example.com", Password: "correct horse battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	memberUser, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "bob", Email: "bob@example.com", Password: "correct horse battery", IsAdmin: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	adminTok, _, err := svc.CreateToken(ctx, &core.Actor{User: adminUser}, core.TokenSpec{Name: "admin-cli"})
	if err != nil {
		t.Fatal(err)
	}
	memberTok, _, err := svc.CreateToken(ctx, &core.Actor{User: memberUser}, core.TokenSpec{Name: "member-cli"})
	if err != nil {
		t.Fatal(err)
	}

	adminClient := &client{t: t, base: ts.URL, http: &http.Client{}, token: adminTok}
	memberClient := &client{t: t, base: ts.URL, http: &http.Client{}, token: memberTok}

	// Non-admin is forbidden from settings, report, and drill.
	if code, _ := memberClient.do("GET", "/api/v1/ai/alignment/settings", nil); code != http.StatusForbidden {
		t.Fatalf("member GET settings = %d, want 403", code)
	}
	if code, _ := memberClient.do("GET", "/api/v1/usage/alignment", nil); code != http.StatusForbidden {
		t.Fatalf("member GET report = %d, want 403", code)
	}
	if code, _ := memberClient.do("POST", "/api/v1/ai/alignment-drill", nil); code != http.StatusForbidden {
		t.Fatalf("member POST drill = %d, want 403", code)
	}

	// Default settings are mode=off.
	code, body := adminClient.do("GET", "/api/v1/ai/alignment/settings", nil)
	if code != http.StatusOK {
		t.Fatalf("admin GET settings = %d: %s", code, body)
	}
	var cfg core.AlignmentSettings
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != alignment.ModeOff {
		t.Fatalf("default mode = %q, want off", cfg.Mode)
	}

	// Partial PUT updates only sent fields.
	code, body = adminClient.do("PUT", "/api/v1/ai/alignment/settings", map[string]any{"mode": "shadow", "stage1_threshold": 0.7})
	if code != http.StatusOK {
		t.Fatalf("admin PUT settings = %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != alignment.ModeShadow || cfg.Stage1Threshold != 0.7 || cfg.SampleRatePct != 10 {
		t.Fatalf("patched settings = %+v", cfg)
	}

	// Agent header on admin token is rejected by RequirePersonDirect.
	req, _ := http.NewRequest("PUT", ts.URL+"/api/v1/ai/alignment/settings", strings.NewReader(`{"mode":"nudge"}`))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Waypoint-Agent", "claude")
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusForbidden {
		t.Fatalf("agent PUT settings = %d, want 403", r2.StatusCode)
	}

	// POST /api/v1/ai/alignment-drill runs synchronously and enforces single-flight 409 Conflict.
	release := make(chan struct{})
	var closeOnce sync.Once
	unlock := func() { closeOnce.Do(func() { close(release) }) }
	defer unlock()

	// The drill decides its cases concurrently, so only one may close started.
	started := make(chan struct{})
	var startOnce sync.Once
	svc.SetAlignmentDeps(alignment.Deps{
		Decider: apiFuncDecider(func(_ context.Context, _ string, preds []alignment.PredicateQuestion, _ alignment.DecideOpts) (*alignment.DecideResult, error) {
			startOnce.Do(func() { close(started) })
			<-release
			ans := make(map[string]alignment.DecideAnswer, len(preds))
			for _, p := range preds {
				ans[p.Key] = alignment.DecideAnswer{Score: 0.1}
			}
			return &alignment.DecideResult{Backend: "mock", Model: "m1", Answers: ans}, nil
		}),
	})

	firstDone := make(chan int, 1)
	go func() {
		st, _ := adminClient.do("POST", "/api/v1/ai/alignment-drill", nil)
		firstDone <- st
	}()
	<-started

	if conflictCode, _ := adminClient.do("POST", "/api/v1/ai/alignment-drill", nil); conflictCode != http.StatusConflict {
		t.Fatalf("concurrent drill status = %d, want 409", conflictCode)
	}
	unlock()
	select {
	case st := <-firstDone:
		if st != http.StatusOK {
			t.Fatalf("first drill status = %d, want 200", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first drill timed out")
	}

	// Report clamps recent=500 cleanly and returns 200.
	if repCode, _ := adminClient.do("GET", "/api/v1/usage/alignment?recent=500", nil); repCode != http.StatusOK {
		t.Fatalf("GET report = %d", repCode)
	}
}
