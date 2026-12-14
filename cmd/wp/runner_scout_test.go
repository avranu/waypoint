package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/scout"
)

// Proves the full runner audit -> wp scout Haiku fan-out -> deterministic
// quote verification & .waypoint-audit rejection -> cross-family verifier ->
// Sonnet synthesis pipeline and telemetry attachment (WP-2400).
func TestRunnerAuditScoutPipelineToSonnetAndTelemetry(t *testing.T) {
	rec := fakeCLI(t, "claude", `#!/bin/sh
prompt=$(cat)
printf '%s' "$prompt" > "$FAKE_OUT/sonnet-prompt"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"Synthesized","structured_output":{"summary":"Confirmed nil dereference from verified scout evidence.","findings":[{"title":"Nil user dereference in CheckAuth","path":"internal/auth/check.go","line":4,"severity":"high","problem":"CheckAuth dereferences u.Role without checking u == nil.","confirm":"Call CheckAuth(nil).","refers_to":""}]},"usage":{"input_tokens":4200,"output_tokens":380,"cache_read_input_tokens":1200},"total_cost_usd":0.018}'
`)

	remote := newGitRepo(t)
	first := gitOut(t, remote, "rev-parse", "HEAD")

	authDir := filepath.Join(remote, "internal", "auth")
	if err := os.MkdirAll(authDir, 0o750); err != nil {
		t.Fatal(err)
	}
	authSrc := strings.Join([]string{
		"package auth",
		"type User struct { Role string }",
		"func CheckAuth(u *User) bool {",
		"    return u.Role == \"admin\"",
		"}",
		"func Guarded(u *User) bool {",
		"    if u == nil { return false }",
		"    return u.Role == \"admin\"",
		"}",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(authDir, "check.go"), []byte(authSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", ".")
	gitOut(t, remote, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "Add CheckAuth and Guarded helpers")

	var mu sync.Mutex
	var leafModels []string
	var verifyModels []string

	p := newTestProc(t)
	p.scoutWorker = func(_ bool) scout.WorkerRunner {
		return runnerFakeScoutWorker{fn: func(_ context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error) {
			mu.Lock()
			switch req.Stage {
			case "leaf":
				leafModels = append(leafModels, req.Model.Canonical())
			case "verify":
				verifyModels = append(verifyModels, req.Model.Canonical())
			}
			mu.Unlock()

			switch req.Stage {
			case "leaf":
				switch req.SliceID {
				case "code-1":
					sevHigh := "high"
					sevMed := "medium"
					scenNil := "Calling CheckAuth(nil) panics on u.Role"
					scenGuarded := "Calling Guarded(nil) panics"
					raw, _ := json.Marshal(scout.LeafOutput{
						Verdict: scout.VerdictFinding,
						Summary: "Found nil dereference and checked Guarded.",
						Checked: []scout.CheckedItem{{
							Path:      "internal/auth/check.go",
							StartLine: 3,
							EndLine:   5,
							Quote:     `func CheckAuth(u *User) bool { return u.Role == "admin" }`,
						}},
						Claims: []scout.LeafClaim{
							{
								Statement: "CheckAuth dereferences nil *User without guard",
								Severity:  &sevHigh,
								Scenario:  &scenNil,
								Evidence: []scout.Evidence{{
									Path:      "internal/auth/check.go",
									StartLine: 3,
									EndLine:   5,
									Quote:     `return u.Role == "admin"`,
								}},
							},
							{
								Statement: "Guarded dereferences nil *User without guard",
								Severity:  &sevMed,
								Scenario:  &scenGuarded,
								Evidence: []scout.Evidence{{
									Path:      "internal/auth/check.go",
									StartLine: 8,
									EndLine:   8,
									Quote:     `return u.Role == "admin"`,
								}},
							},
							{
								Statement: "Fabricated claim citing nonexistent line",
								Severity:  &sevMed,
								Scenario:  &scenNil,
								Evidence: []scout.Evidence{{
									Path:      "internal/auth/check.go",
									StartLine: 1,
									EndLine:   2,
									Quote:     `func TotallyInventedFunction() error`,
								}},
							},
						},
						Leads:      []string{"Inspect all callers of CheckAuth"},
						NotChecked: []string{},
					})
					return scout.WorkerResponse{
						Structured: raw,
						Usage:      scout.TokenUsage{Input: 2000, Output: 400, CacheRead: 1000, CostUSD: 0.004},
						ToolCalls:  3,
					}, nil
				case "tests-coverage":
					// Attempts a lazy CLEAN by citing .waypoint-audit/change.diff; must be downgraded to UNVERIFIED.
					raw, _ := json.Marshal(scout.LeafOutput{
						Verdict: scout.VerdictClean,
						Summary: "Read diff only",
						Checked: []scout.CheckedItem{{
							Path:      ".waypoint-audit/change.diff",
							StartLine: 1,
							EndLine:   2,
							Quote:     "diff --git a/internal/auth/check.go b/internal/auth/check.go",
						}},
						Claims:     []scout.LeafClaim{},
						Leads:      []string{},
						NotChecked: []string{},
					})
					return scout.WorkerResponse{
						Structured: raw,
						Usage:      scout.TokenUsage{Input: 800, Output: 120, CostUSD: 0.001},
					}, nil
				default:
					raw, _ := json.Marshal(scout.LeafOutput{
						Verdict: scout.VerdictClean,
						Summary: "Inspected auth helper; no issue in this lens.",
						Checked: []scout.CheckedItem{{
							Path:      "internal/auth/check.go",
							StartLine: 6,
							EndLine:   8,
							Quote:     `if u == nil { return false }`,
						}},
						Claims:     []scout.LeafClaim{},
						Leads:      []string{},
						NotChecked: []string{},
					})
					return scout.WorkerResponse{
						Structured: raw,
						Usage:      scout.TokenUsage{Input: 1000, Output: 150, CostUSD: 0.0015},
					}, nil
				}

			case "verify":
				if strings.Contains(req.Prompt, "CheckAuth dereferences nil *User") {
					raw, _ := json.Marshal(scout.VerifyOutput{
						Verdict: scout.VerifyConfirmed,
						Reason:  "CheckAuth accesses u.Role directly with no nil check.",
						Evidence: []scout.Evidence{{
							Path:      "internal/auth/check.go",
							StartLine: 3,
							EndLine:   5,
							Quote:     `func CheckAuth(u *User) bool { return u.Role == "admin" }`,
						}},
					})
					return scout.WorkerResponse{
						Structured: raw,
						Usage:      scout.TokenUsage{Input: 900, Output: 180, CostUSD: 0.001},
					}, nil
				}
				raw, _ := json.Marshal(scout.VerifyOutput{
					Verdict: scout.VerifyContested,
					Reason:  "Line 7 explicitly checks if u == nil before reading u.Role.",
					Evidence: []scout.Evidence{{
						Path:      "internal/auth/check.go",
						StartLine: 7,
						EndLine:   7,
						Quote:     `if u == nil { return false }`,
					}},
				})
				return scout.WorkerResponse{
					Structured: raw,
					Usage:      scout.TokenUsage{Input: 900, Output: 180, CostUSD: 0.001},
				}, nil

			case "dedup":
				raw, _ := json.Marshal(scout.DedupOutput{
					Groups: []scout.DedupGroup{{
						Title:    "CheckAuth nil dereference",
						ClaimIDs: []string{"C1"},
						Scenario: "Calling CheckAuth(nil) panics on u.Role",
					}},
				})
				return scout.WorkerResponse{
					Structured: raw,
					Usage:      scout.TokenUsage{Input: 500, Output: 100, CostUSD: 0.0005},
				}, nil
			}
			t.Fatalf("unexpected scout stage %q", req.Stage)
			return scout.WorkerResponse{}, nil
		}}
	}

	run := newRun(time.Hour)
	o := p.execAgent(context.Background(), run, "audit", agentJob{
		CLI:        "claude",
		Model:      "sonnet",
		Prompt:     "Audit this code adversarially for Waypoint.\n\nWhat to look for: nil dereferences and auth bugs.",
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:      []string{"claude/haiku"},
			Verify:      true,
			VerifyModel: "opencode/deepseek-v4.1-flash-free",
			Dedup:       true,
			MaxSlices:   5,
			BudgetUSD:   1.00,
			TimeoutSecs: 120,
		},
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}

	// Verify Stage 1 ran on Haiku and Stage 3 ran cross-family on DeepSeek.
	if len(leafModels) != 5 {
		t.Fatalf("expected 5 leaf runs, got %d (%v)", len(leafModels), leafModels)
	}
	for _, m := range leafModels {
		if m != "claude/haiku" {
			t.Errorf("leaf ran on %q, want claude/haiku", m)
		}
	}
	if len(verifyModels) != 2 {
		t.Fatalf("expected 2 Stage-3 verify runs (for the 2 evidence-verified claims, skipping the fabricated quote claim), got %d (%v)", len(verifyModels), verifyModels)
	}
	for _, m := range verifyModels {
		if m != "opencode/opencode/deepseek-v4.1-flash-free" {
			t.Errorf("verify ran on %q, want cross-family opencode/opencode/deepseek-v4.1-flash-free", m)
		}
	}

	// Verify Sonnet received the compiled, verified scout brief (including
	// confirmed finding, contested counter-evidence, and .waypoint-audit report pointer).
	sonnetPrompt, err := os.ReadFile(filepath.Join(rec, "sonnet-prompt"))
	if err != nil {
		t.Fatal(err)
	}
	sp := string(sonnetPrompt)
	for _, want := range []string{
		"## Verified Scout Evidence Pack",
		"<scout_report>",
		"CheckAuth nil dereference",
		"in_diff_hunk",
		"CONTESTED BY VERIFIER",
		"Line 7 explicitly checks if u == nil",
		".waypoint-audit/scout-report.md",
		"lazy_clean_no_verified_inspection",
	} {
		if !strings.Contains(sp, want) {
			t.Errorf("Sonnet prompt missing %q:\n%s", want, sp)
		}
	}

	// Verify structured telemetry attached to result["scout"].
	res := o.Result.(map[string]any)
	sc, ok := res["scout"].(*core.AuditScoutTelemetry)
	if !ok || sc == nil {
		t.Fatalf("result[scout] = %#v", res["scout"])
	}
	if sc.Status != "done" || sc.BundleID == "" {
		t.Fatalf("unexpected status/bundle_id: %+v", sc)
	}
	if sc.SlicesTotal != 5 || sc.SlicesOK != 5 || sc.SlicesFinding != 1 || sc.SlicesClean != 3 || sc.SlicesUnverified != 1 {
		t.Fatalf("unexpected slice counts: %+v", sc)
	}
	if sc.AgentsRan != 8 { // 5 leaf + 2 verify + 1 dedup
		t.Fatalf("AgentsRan = %d, want 8", sc.AgentsRan)
	}
	if sc.VerifiedFindings != 1 || sc.VerifyConfirmed != 1 || sc.VerifyContested != 1 || sc.UnverifiedClaims != 1 || sc.DedupGroups != 1 {
		t.Fatalf("unexpected finding/verify counts: %+v", sc)
	}
	if sc.VerifyModel != "opencode/opencode/deepseek-v4.1-flash-free" {
		t.Fatalf("VerifyModel = %q, want cross-family verifier", sc.VerifyModel)
	}
	if sc.InputTokens <= 0 || sc.OutputTokens <= 0 || sc.CostUSD <= 0 {
		t.Fatalf("expected non-zero scout token/cost telemetry: %+v", sc)
	}
	if !strings.Contains(run.out.text(), "Running wp scout fan-out:") || !strings.Contains(run.out.text(), "Scout done: 8 agents") {
		t.Errorf("job log missing scout progress/summary:\n%s", run.out.text())
	}
}

// Proves the real subprocess path (no scoutWorker stub): newRunnerScoutWorker
// invokes claude --model haiku read-only with confined --allowedTools and feeds
// the verified compiled report into the claude --model sonnet invocation.
func TestRunnerAuditScoutSubprocessCLIEndToEnd(t *testing.T) {
	rec := fakeCLI(t, "claude", `#!/bin/sh
prompt=$(cat)
case "$*" in
*"--model haiku"*)
  printf '%s\n' "$*" >> "$FAKE_OUT/haiku-args"
  case "$*" in
  *'"verdict"'*'"reason"'*)
    printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"verdict":"CONFIRMED","reason":"Verified directly on disk.","evidence":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func RunTask(x int) int { return 10 / x }"}]},"usage":{"input_tokens":500,"output_tokens":90},"total_cost_usd":0.001}'
    ;;
  *'"groups"'*)
    printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"groups":[{"title":"Division by zero in RunTask","claim_ids":["C1"],"scenario":"RunTask(0) panics","note":null}]},"usage":{"input_tokens":300,"output_tokens":60},"total_cost_usd":0.0005}'
    ;;
  *)
    case "$prompt" in
    *"slice (ID: code-1)"*)
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"verdict":"FINDING","summary":"Division by zero in RunTask","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func RunTask(x int) int { return 10 / x }"}],"claims":[{"statement":"RunTask divides by x without zero check","severity":"high","scenario":"RunTask(0) panics","evidence":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func RunTask(x int) int { return 10 / x }"}]}],"leads":[],"not_checked":[]},"usage":{"input_tokens":700,"output_tokens":150},"total_cost_usd":0.002}'
      ;;
    *)
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"verdict":"CLEAN","summary":"Checked app.go","checked":[{"path":"app.go","start_line":2,"end_line":2,"quote":"func RunTask(x int) int { return 10 / x }"}],"claims":[],"leads":[],"not_checked":[]},"usage":{"input_tokens":600,"output_tokens":80},"total_cost_usd":0.001}'
      ;;
    esac
    ;;
  esac
  ;;
*)
  printf '%s' "$prompt" > "$FAKE_OUT/sonnet-prompt"
  printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"Found div by zero","structured_output":{"summary":"Division by zero confirmed.","findings":[{"title":"Division by zero in RunTask","path":"app.go","line":2,"severity":"high","problem":"RunTask(0) panics.","confirm":"Call RunTask(0).","refers_to":""}]},"usage":{"input_tokens":2000,"output_tokens":200},"total_cost_usd":0.01}'
  ;;
esac
`)

	remote := newGitRepo(t)
	first := gitOut(t, remote, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(remote, "app.go"), []byte("package app\nfunc RunTask(x int) int { return 10 / x }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", ".")
	gitOut(t, remote, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "Add RunTask")

	p := newTestProc(t)
	run := newRun(time.Hour)
	o := p.execAgent(context.Background(), run, "audit", agentJob{
		CLI:        "claude",
		Model:      "sonnet",
		Prompt:     "Audit adversarially.",
		Repo:       remote,
		DiffFrom:   first,
		Confine:    true,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:      []string{"claude/haiku"},
			Verify:      true,
			VerifyModel: "antigravity/gemini-4-hydrogen", // must be refused under Confine: true, falling back to claude/haiku
			Dedup:       true,
			MaxSlices:   2,
			BudgetUSD:   0.50,
			TimeoutSecs: 120,
		},
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}

	// Confined read-only flags must be present on every Haiku subprocess call.
	haikuArgs, err := os.ReadFile(filepath.Join(rec, "haiku-args"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(haikuArgs), "--tools Read,Grep,Glob") || !strings.Contains(string(haikuArgs), "--permission-mode dontAsk") {
		t.Errorf("haiku subprocess missing read-only confinement flags:\n%s", haikuArgs)
	}
	// Verify unconfined antigravity verifier was refused under Confine: true.
	if !strings.Contains(run.out.text(), "cannot be confined") {
		t.Errorf("expected confinement warning in log:\n%s", run.out.text())
	}

	sonnetPrompt, err := os.ReadFile(filepath.Join(rec, "sonnet-prompt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sonnetPrompt), "Division by zero in RunTask") {
		t.Errorf("Sonnet prompt missing scout finding:\n%s", sonnetPrompt)
	}

	res := o.Result.(map[string]any)
	sc := res["scout"].(*core.AuditScoutTelemetry)
	if sc.Status != "done" || sc.VerifiedFindings != 1 || sc.VerifyConfirmed != 1 || sc.AgentsRan != 4 {
		t.Fatalf("unexpected subprocess scout telemetry: %+v", sc)
	}
}

func TestRunnerAuditScoutSkippedWhenClaudeSignedOutStillRunsReviewer(t *testing.T) {
	fakeCLI(t, "cursor-agent", `#!/bin/sh
printf '%s\n' '{"result":"{\"summary\":\"Direct review.\",\"findings\":[]}","usage":{"inputTokens":100,"outputTokens":20}}'
`)
	remote := newGitRepo(t)
	p := newTestProc(t)
	signedOut := false
	p.clis = []runnerCLI{{Name: "claude", SignedIn: &signedOut}}

	run := newRun(time.Hour)
	o := p.execAgent(context.Background(), run, "audit", agentJob{
		CLI:        "cursor",
		Model:      "grok-4.7-high",
		Prompt:     "Audit repo.",
		Repo:       remote,
		JSONSchema: `{"type":"object"}`,
		Scout:      &core.AuditScout{Models: []string{"claude/haiku"}, Verify: true},
	})
	if o.State != "done" {
		t.Fatalf("reviewer should still finish when scout is skipped: %+v\n%s", o, run.out.text())
	}
	res := o.Result.(map[string]any)
	sc := res["scout"].(*core.AuditScoutTelemetry)
	if sc.Status != "skipped" || !strings.Contains(sc.Error, "signed in") {
		t.Fatalf("expected skipped scout telemetry, got %+v", sc)
	}
}

func TestAuditShowExposesScoutTelemetry(t *testing.T) {
	a := auditView{
		ID:     4474,
		Repo:   "Jess/openllms",
		Target: "branch",
		Ref:    "t3/add-sandbase-support",
		Base:   "main",
		Status: "done",
		Model:  "claude/sonnet",
		Scout: &core.AuditScoutTelemetry{
			BundleID:         "20261214-120000-abc123",
			Status:           "done",
			Models:           []string{"claude/haiku"},
			VerifyModel:      "opencode/deepseek-v4.1-flash-free",
			AgentsRan:        12,
			SlicesTotal:      8,
			SlicesOK:         8,
			QuotesVerified:   24,
			QuotesTotal:      26,
			VerifiedFindings: 5,
			VerifyConfirmed:  4,
			VerifyContested:  1,
			UnverifiedClaims: 2,
			DedupGroups:      4,
			DurationMS:       47000,
			InputTokens:      42100,
			OutputTokens:     6800,
			CacheReadTokens:  180000,
			CostUSD:          0.0842,
		},
		URL: "/audits/4474",
	}
	out := a.text()
	for _, want := range []string{
		"Scout: done — 12 agents (8/8 slices on claude/haiku, verifier opencode/deepseek-v4.1-flash-free)",
		"5 verified findings; 4 dedup groups; verify: 4 confirmed, 1 contested; 2 unverified; 24/26 quotes verified",
		"42,100 in / 6,800 out / 180,000 cache, $0.0842, 47s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("wp audit show output missing %q:\n%s", want, out)
		}
	}

	// Audits without Scout omit the Scout line completely.
	plain := auditView{ID: 1, Repo: "a/b", Target: "repo", Status: "done", URL: "/audits/1"}
	if strings.Contains(plain.text(), "Scout:") {
		t.Errorf("audit without scout should not print Scout line:\n%s", plain.text())
	}

	// Unmeasured spend never prints bare "$0.0000".
	unm := &core.AuditScoutTelemetry{Status: "partial", CostUSD: 0, BudgetEstimateUSD: 0.0548, Unmeasured: true}
	if got := formatScoutCost(unm); !strings.Contains(got, "0.0548") || !strings.Contains(got, "unmeasured") {
		t.Errorf("formatScoutCost(unmeasured) = %q", got)
	}
}

func TestRunnerAuditScoutReusesSavedBundleAndRespectsCursorPromptLimit(t *testing.T) {
	remote := newGitRepo(t)
	first := gitOut(t, remote, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(remote, "main.go"), []byte("package main\nfunc DoWork(x int) int { return 10 / x }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", ".")
	gitOut(t, remote, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "Add DoWork")

	rec := fakeCLI(t, "cursor-agent", `#!/bin/sh
printf '%s\n' '{"result":"{\"summary\":\"Cursor answered within 100KB limit.\",\"findings\":[]}","usage":{"inputTokens":200,"outputTokens":30}}'
`)
	_ = rec

	calls := 0
	p := newTestProc(t)
	p.scoutWorker = func(_ bool) scout.WorkerRunner {
		return runnerFakeScoutWorker{fn: func(_ context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error) {
			calls++
			if req.Stage == "verify" {
				raw, _ := json.Marshal(scout.VerifyOutput{
					Verdict:  scout.VerifyConfirmed,
					Reason:   "Confirmed.",
					Evidence: []scout.Evidence{{Path: "main.go", StartLine: 2, EndLine: 2, Quote: "func DoWork(x int) int { return 10 / x }"}},
				})
				return scout.WorkerResponse{Structured: raw, Usage: scout.TokenUsage{Input: 100, Output: 40, CostUSD: 0.001}}, nil
			}
			sev := "high"
			scen := "x=0 panics"
			raw, _ := json.Marshal(scout.LeafOutput{
				Verdict:    scout.VerdictFinding,
				Summary:    strings.Repeat("Detailed scout evidence prose. ", 60),
				Checked:    []scout.CheckedItem{{Path: "main.go", StartLine: 2, EndLine: 2, Quote: "func DoWork(x int) int { return 10 / x }"}},
				Claims:     []scout.LeafClaim{{Statement: "DoWork divides by zero", Severity: &sev, Scenario: &scen, Evidence: []scout.Evidence{{Path: "main.go", StartLine: 2, EndLine: 2, Quote: "func DoWork(x int) int { return 10 / x }"}}}},
				Leads:      []string{},
				NotChecked: []string{},
			})
			return scout.WorkerResponse{Structured: raw, Usage: scout.TokenUsage{Input: 200, Output: 50, CostUSD: 0.002}}, nil
		}}
	}

	// 1. Run cursor audit with an already-85KB prompt: scout brief must trim so
	// cursorDriver stays under its 100KB limit and succeeds.
	bigPrompt := "Audit this.\n\n" + strings.Repeat("x", 85<<10)
	run1 := newRun(time.Hour)
	o1 := p.execAgent(context.Background(), run1, "audit", agentJob{
		CLI:        "cursor",
		Model:      "grok-4.7-high",
		Prompt:     bigPrompt,
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:       []string{"claude/haiku"},
			Verify:       true,
			Instructions: "Find division by zero bugs.",
			MaxSlices:    1,
		},
	})
	if o1.State != "done" {
		t.Fatalf("cursor audit with 85KB prompt + scout failed: %+v\n%s", o1, run1.out.text())
	}
	sc1 := o1.Result.(map[string]any)["scout"].(*core.AuditScoutTelemetry)
	if sc1.BundleID == "" || calls == 0 {
		t.Fatalf("expected bundle created on attempt 1: %+v calls=%d", sc1, calls)
	}

	// 2. Retry with ReuseBundleID on the same runner: 0 new worker calls!
	callsBeforeReuse := calls
	run2 := newRun(time.Hour)
	o2 := p.execAgent(context.Background(), run2, "audit", agentJob{
		CLI:        "cursor",
		Model:      "grok-4.7-high",
		Prompt:     "Audit this.",
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:        []string{"claude/haiku"},
			Verify:        true,
			ReuseBundleID: sc1.BundleID,
		},
	})
	if o2.State != "done" {
		t.Fatalf("reused scout audit failed: %+v\n%s", o2, run2.out.text())
	}
	if calls != callsBeforeReuse {
		t.Fatalf("expected 0 new scout worker calls on reuse, got %d new calls", calls-callsBeforeReuse)
	}
	sc2 := o2.Result.(map[string]any)["scout"].(*core.AuditScoutTelemetry)
	if !sc2.Reused || sc2.BundleID != sc1.BundleID {
		t.Fatalf("expected Reused telemetry, got %+v", sc2)
	}
	if !strings.Contains(run2.out.text(), "Scout reused bundle "+sc1.BundleID) {
		t.Errorf("expected reuse log line:\n%s", run2.out.text())
	}
}

type runnerFakeScoutWorker struct {
	fn func(ctx context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error)
}

func (w runnerFakeScoutWorker) Run(ctx context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error) {
	return w.fn(ctx, req)
}
