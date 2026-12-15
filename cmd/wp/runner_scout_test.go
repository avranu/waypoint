package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
if [ -f .waypoint-audit/scout-report.md ]; then
	cp .waypoint-audit/scout-report.md "$FAKE_OUT/scout-report.md"
fi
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
			// Run calls the worker from its own goroutines, where t.Fatalf
			// would only exit that goroutine: report and return an error.
			t.Errorf("unexpected scout stage %q", req.Stage)
			return scout.WorkerResponse{}, fmt.Errorf("unexpected scout stage %q", req.Stage)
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
	// Audit 4611.9: verify .waypoint-audit/scout-report.md actually exists on disk
	// inside the checkout when Sonnet runs and holds the rendered report.
	reportBytes, err := os.ReadFile(filepath.Join(rec, "scout-report.md"))
	if err != nil {
		t.Fatalf("expected .waypoint-audit/scout-report.md on disk during reviewer run: %v", err)
	}
	if !strings.Contains(string(reportBytes), "CheckAuth") {
		t.Errorf("scout-report.md missing finding content:\n%s", string(reportBytes))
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
  printf '%s' "$*" > "$(mktemp "$FAKE_OUT/haiku-args.XXXXXX")"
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

	// Confined read-only flags must be present on every Haiku subprocess call:
	// the fake CLI records each call's arguments in a file of its own.
	haikuCalls, err := filepath.Glob(filepath.Join(rec, "haiku-args.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(haikuCalls) != 4 {
		t.Fatalf("expected 4 haiku subprocess calls (one per scout agent run), got %d", len(haikuCalls))
	}
	for _, f := range haikuCalls {
		args, err := os.ReadFile(f) // #nosec G304 -- a file the test's fake CLI wrote
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(args), "--tools Read,Grep,Glob") || !strings.Contains(string(args), "--permission-mode dontAsk") {
			t.Errorf("haiku subprocess call missing read-only confinement flags:\n%s", args)
		}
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
	// An installed but signed-out claude: without it on PATH (as on CI) the
	// scout is refused as not installed before sign-in is ever checked.
	fakeCLI(t, "claude", `#!/bin/sh
echo "claude must not run while signed out" >&2
exit 1
`)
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
			VerifyModel:      "opencode/opencode/deepseek-v4.1-flash-free", // ModelSpec.Canonical of opencode/deepseek-v4.1-flash-free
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
		"Scout: done — 12 agents (8/8 slices on claude/haiku, verifier opencode/opencode/deepseek-v4.1-flash-free)",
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
printf '%s\n' "$@" > "$FAKE_OUT/cursor-args"
printf '%s\n' '{"result":"{\"summary\":\"Cursor answered within 100KB limit.\",\"findings\":[]}","usage":{"inputTokens":200,"outputTokens":30}}'
`)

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
	if !strings.Contains(run2.out.text(), "Scout reused bundle "+sc1.BundleID) ||
		!strings.Contains(run2.out.text(), "no extra scout cost") ||
		strings.Contains(run2.out.text(), "($0.0000)") {
		t.Errorf("expected accurate reuse log line without misleading ($0.0000):\n%s", run2.out.text())
	}

	// 3. Audit 4611.1: missing ReuseBundleID (e.g. retried on a different runner)
	// must fall through to a fresh scout so the reviewer still gets a verified brief.
	callsBeforeMissing := calls
	run3 := newRun(time.Hour)
	o3 := p.execAgent(context.Background(), run3, "audit", agentJob{
		CLI:        "cursor",
		Model:      "grok-4.7-high",
		Prompt:     "Audit this.",
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:        []string{"claude/haiku"},
			Verify:        true,
			ReuseBundleID: "20261214-000000-not-on-this-runner",
			MaxSlices:     1,
		},
	})
	if o3.State != "done" {
		t.Fatalf("missing-bundle fallback audit failed: %+v\n%s", o3, run3.out.text())
	}
	if calls == callsBeforeMissing {
		t.Fatalf("expected fresh scout run when ReuseBundleID is missing on this runner")
	}
	args3, err := os.ReadFile(filepath.Join(rec, "cursor-args"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args3), "## Verified Scout Evidence Pack") {
		t.Errorf("reviewer prompt missing scout brief after missing-bundle fallback:\n%s", string(args3))
	}
	sc3 := o3.Result.(map[string]any)["scout"].(*core.AuditScoutTelemetry)
	if sc3.Reused || sc3.BundleID == "" || sc3.BundleID == "20261214-000000-not-on-this-runner" {
		t.Fatalf("expected fresh bundle telemetry, got %+v", sc3)
	}

	// 4. Audit 4611.6: cursor prompt leaving 256..1499 bytes (accounting for the
	// ~1027-byte "## The change under audit" section execAgent appends) injects
	// the short pointer.
	shortRoom := cursorPromptLimit - len(askForJSON("Audit.\n", `{"type":"object"}`)) - 1750
	shortPrompt := "Audit.\n" + strings.Repeat("y", shortRoom)
	run4 := newRun(time.Hour)
	o4 := p.execAgent(context.Background(), run4, "audit", agentJob{
		CLI:        "cursor",
		Model:      "grok-4.7-high",
		Prompt:     shortPrompt,
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:        []string{"claude/haiku"},
			Verify:        true,
			ReuseBundleID: sc1.BundleID,
		},
	})
	if o4.State != "done" {
		t.Fatalf("cursor short-pointer audit failed: %+v\n%s", o4, run4.out.text())
	}
	args4, err := os.ReadFile(filepath.Join(rec, "cursor-args"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args4), "Parallel scout probes and evidence verification ran on this checkout.") ||
		!strings.Contains(string(args4), ".waypoint-audit/scout-report.md") {
		t.Errorf("expected short scout pointer in cursor prompt:\n%s", string(args4))
	}

	// 5. Audit 4611.2: cursor prompt leaving <256 bytes (after the ~1027-byte
	// change section) skips scout BEFORE spending money.
	callsBeforeTiny := calls
	tinyRoom := cursorPromptLimit - len(askForJSON("Audit.\n", `{"type":"object"}`)) - 1150
	tinyPrompt := "Audit.\n" + strings.Repeat("z", tinyRoom)
	run5 := newRun(time.Hour)
	o5 := p.execAgent(context.Background(), run5, "audit", agentJob{
		CLI:        "cursor",
		Model:      "grok-4.7-high",
		Prompt:     tinyPrompt,
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:    []string{"claude/haiku"},
			Verify:    true,
			MaxSlices: 1,
		},
	})
	if o5.State != "done" {
		t.Fatalf("cursor tiny-room audit failed: %+v\n%s", o5, run5.out.text())
	}
	if calls != callsBeforeTiny {
		t.Fatalf("expected 0 scout calls when cursor leaves <256 bytes, got %d", calls-callsBeforeTiny)
	}
	sc5 := o5.Result.(map[string]any)["scout"].(*core.AuditScoutTelemetry)
	if sc5.Status != "skipped" || !strings.Contains(run5.out.text(), "Scout skipped:") {
		t.Fatalf("expected skipped scout telemetry and log for tiny cursor room: %+v\n%s", sc5, run5.out.text())
	}

	// 6. Audit 4610.9: a saved bundle is never reused once the head has moved:
	// the retry runs a fresh scout at the new head instead.
	if err := os.WriteFile(filepath.Join(remote, "more.go"), []byte("package main\nfunc More() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", ".")
	gitOut(t, remote, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "Add More")
	callsBeforeMoved := calls
	run6 := newRun(time.Hour)
	o6 := p.execAgent(context.Background(), run6, "audit", agentJob{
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
			MaxSlices:     1,
		},
	})
	if o6.State != "done" {
		t.Fatalf("moved-head audit failed: %+v\n%s", o6, run6.out.text())
	}
	sc6 := o6.Result.(map[string]any)["scout"].(*core.AuditScoutTelemetry)
	if calls == callsBeforeMoved || sc6.Reused || sc6.BundleID == sc1.BundleID ||
		!strings.Contains(run6.out.text(), "Scout bundle "+sc1.BundleID+" from an earlier attempt isn't available at") {
		t.Fatalf("bundle from the old head was reused after the head moved (calls %d->%d): %+v\n%s", callsBeforeMoved, calls, sc6, run6.out.text())
	}
}

// Covers Audit 4611.3, 4611.7, 4611.8, 4611.10, 4611.13, and 4611.14:
// default verifier behavior + env-source log, all-slices-failed & deadline/cancel
// branches, goal extraction, non-audit scout clearing, formatting branches, and
// uninstalled CLI checks.
func TestRunnerAuditScoutEdgeCasesAndFormatting(t *testing.T) {
	remote := newGitRepo(t)
	first := gitOut(t, remote, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(remote, "app.go"), []byte("package app\nfunc Run() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", ".")
	gitOut(t, remote, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "Add app.go")

	rec := fakeCLI(t, "claude", `#!/bin/sh
printf '%s' "$(cat)" > "$FAKE_OUT/prompt"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"OK","structured_output":{"summary":"Done","findings":[]}}'
`)

	// 1. Audit 4611.3 + 4611.8: default verifier (WAYPOINT_SCOUT_VERIFY_MODEL unset)
	// uses claude/haiku and logs "verify: claude/haiku" (never "cross-family"),
	// and empty Instructions falls back cleanly to extractAuditScoutGoal.
	t.Setenv("WAYPOINT_SCOUT_VERIFY_MODEL", "")
	var seenVerifyModel, seenGoal string
	p := newTestProc(t)
	p.scoutWorker = func(_ bool) scout.WorkerRunner {
		return runnerFakeScoutWorker{fn: func(_ context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error) {
			if req.Stage == "leaf" {
				if seenGoal == "" {
					seenGoal = req.Prompt
				}
				sev := "medium"
				scen := "Run returns 1"
				raw, _ := json.Marshal(scout.LeafOutput{
					Verdict:    scout.VerdictFinding,
					Summary:    "Found issue.",
					Checked:    []scout.CheckedItem{{Path: "app.go", StartLine: 2, EndLine: 2, Quote: "func Run() int { return 1 }"}},
					Claims:     []scout.LeafClaim{{Statement: "Run always returns 1", Severity: &sev, Scenario: &scen, Evidence: []scout.Evidence{{Path: "app.go", StartLine: 2, EndLine: 2, Quote: "func Run() int { return 1 }"}}}},
					Leads:      []string{},
					NotChecked: []string{},
				})
				return scout.WorkerResponse{Structured: raw, Usage: scout.TokenUsage{Input: 100, Output: 40, CostUSD: 0.001}}, nil
			}
			if req.Stage == "verify" {
				seenVerifyModel = req.Model.Canonical()
				raw, _ := json.Marshal(scout.VerifyOutput{
					Verdict:  scout.VerifyConfirmed,
					Reason:   "Confirmed.",
					Evidence: []scout.Evidence{{Path: "app.go", StartLine: 2, EndLine: 2, Quote: "func Run() int { return 1 }"}},
				})
				return scout.WorkerResponse{Structured: raw, Usage: scout.TokenUsage{Input: 80, Output: 30, CostUSD: 0.001}}, nil
			}
			return scout.WorkerResponse{}, nil
		}}
	}

	run1 := newRun(time.Hour)
	o1 := p.execAgent(context.Background(), run1, "audit", agentJob{
		CLI:        "claude",
		Model:      "sonnet",
		Prompt:     "Intro header.\n\nWhat to look for: race conditions in app.go.\n\n## The change under audit\ndiff",
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:    []string{"claude/haiku"},
			Verify:    true,
			MaxSlices: 1,
		},
	})
	if o1.State != "done" {
		t.Fatalf("default verifier audit failed: %+v\n%s", o1, run1.out.text())
	}
	if seenVerifyModel != "claude/haiku" {
		t.Fatalf("default verify model = %q, want claude/haiku", seenVerifyModel)
	}
	if !strings.Contains(run1.out.text(), "verify: claude/haiku") || strings.Contains(run1.out.text(), "cross-family") {
		t.Errorf("unexpected verifier label in log:\n%s", run1.out.text())
	}
	if !strings.Contains(seenGoal, "race conditions in app.go") {
		t.Errorf("expected extracted goal in leaf prompt:\n%s", seenGoal)
	}

	// 2. Audit 4611.13: WAYPOINT_SCOUT_VERIFY_MODEL env source is logged clearly.
	t.Setenv("WAYPOINT_SCOUT_VERIFY_MODEL", "opencode/deepseek-v4.1-flash-free")
	runEnv := newRun(time.Hour)
	oEnv := p.execAgent(context.Background(), runEnv, "audit", agentJob{
		CLI:        "claude",
		Model:      "sonnet",
		Prompt:     "Audit.",
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:    []string{"claude/haiku"},
			Verify:    true,
			MaxSlices: 1,
		},
	})
	if oEnv.State != "done" || !strings.Contains(runEnv.out.text(), "WAYPOINT_SCOUT_VERIFY_MODEL") {
		t.Errorf("expected env verifier source in log (state=%s):\n%s", oEnv.State, runEnv.out.text())
	}
	t.Setenv("WAYPOINT_SCOUT_VERIFY_MODEL", "")

	// 3. Audit 4611.8: non-audit kind clears Scout so 0 scout calls run.
	var nonAuditCalls atomic.Int32 // scout.Run calls the worker from one goroutine per leaf
	p.scoutWorker = func(_ bool) scout.WorkerRunner {
		return runnerFakeScoutWorker{fn: func(_ context.Context, _ scout.WorkerRequest) (scout.WorkerResponse, error) {
			nonAuditCalls.Add(1)
			return scout.WorkerResponse{}, nil
		}}
	}
	runNonAudit := newRun(time.Hour)
	oNonAudit := p.execAgent(context.Background(), runNonAudit, "review", agentJob{
		CLI:        "claude",
		Model:      "sonnet",
		Prompt:     "Review.",
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models: []string{"claude/haiku"},
			Verify: true,
		},
	})
	if oNonAudit.State != "done" || nonAuditCalls.Load() != 0 {
		t.Fatalf("non-audit job should clear Scout (state=%s calls=%d)", oNonAudit.State, nonAuditCalls.Load())
	}

	// 4. Audit 4611.7: all slices failing leaves brief empty while reviewer still runs.
	p.scoutWorker = func(_ bool) scout.WorkerRunner {
		return runnerFakeScoutWorker{fn: func(_ context.Context, _ scout.WorkerRequest) (scout.WorkerResponse, error) {
			return scout.WorkerResponse{}, fmt.Errorf("worker boom")
		}}
	}
	// Drop the earlier runs' reviewer prompt so the check below reads this run's.
	if err := os.Remove(filepath.Join(rec, "prompt")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	runFail := newRun(time.Hour)
	oFail := p.execAgent(context.Background(), runFail, "audit", agentJob{
		CLI:        "claude",
		Model:      "sonnet",
		Prompt:     "Audit failure fallback.",
		Repo:       remote,
		DiffFrom:   first,
		JSONSchema: `{"type":"object"}`,
		Scout: &core.AuditScout{
			Models:    []string{"claude/haiku"},
			MaxSlices: 1,
		},
	})
	if oFail.State != "done" {
		t.Fatalf("reviewer should still finish when all scout slices fail: %+v\n%s", oFail, runFail.out.text())
	}
	failPrompt, err := os.ReadFile(filepath.Join(rec, "prompt"))
	if err != nil {
		t.Fatalf("reviewer prompt not written: %v", err)
	}
	if strings.Contains(string(failPrompt), "## Verified Scout Evidence Pack") {
		t.Errorf("all-slices-failed scout should not inject brief:\n%s", string(failPrompt))
	}
	scFail := oFail.Result.(map[string]any)["scout"].(*core.AuditScoutTelemetry)
	if scFail.Status != "failed" || scFail.SlicesOK != 0 {
		t.Fatalf("expected failed scout telemetry, got %+v", scFail)
	}

	// 5. Audit 4611.7: context deadline exceeded & cancellation during scout stage.
	p.scoutWorker = func(_ bool) scout.WorkerRunner {
		return runnerFakeScoutWorker{fn: func(ctx context.Context, _ scout.WorkerRequest) (scout.WorkerResponse, error) {
			<-ctx.Done()
			return scout.WorkerResponse{}, ctx.Err()
		}}
	}
	dlCtx, dlCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dlCancel()
	oDL := p.execAgent(dlCtx, newRun(time.Hour), "audit", agentJob{
		CLI:      "claude",
		Model:    "sonnet",
		Prompt:   "Audit timeout.",
		Repo:     remote,
		DiffFrom: first,
		Scout:    &core.AuditScout{Models: []string{"claude/haiku"}, MaxSlices: 1},
	})
	if oDL.State != "failed" || !strings.Contains(oDL.Error, "timed out during its scout stage") {
		t.Fatalf("expected scout timeout failure, got %+v", oDL)
	}

	cancelCtx, doCancel := context.WithCancel(context.Background())
	p.scoutWorker = func(_ bool) scout.WorkerRunner {
		return runnerFakeScoutWorker{fn: func(ctx context.Context, _ scout.WorkerRequest) (scout.WorkerResponse, error) {
			doCancel()
			<-ctx.Done()
			return scout.WorkerResponse{}, ctx.Err()
		}}
	}
	oCan := p.execAgent(cancelCtx, newRun(time.Hour), "audit", agentJob{
		CLI:      "claude",
		Model:    "sonnet",
		Prompt:   "Audit cancel.",
		Repo:     remote,
		DiffFrom: first,
		Scout:    &core.AuditScout{Models: []string{"claude/haiku"}, MaxSlices: 1},
	})
	if oCan.State != "cancelled" || oCan.Error != "Stopped." {
		t.Fatalf("expected scout cancellation outcome, got %+v", oCan)
	}

	// 6. Audit 4611.10 + 4611.14: scoutLine branches, hasMultipleScoutFamilies,
	// formatScoutCost (est.), and uninstalled CLI refusal without scoutWorker.
	for _, tc := range []struct {
		sc   *core.AuditScoutTelemetry
		want string
	}{
		{&core.AuditScoutTelemetry{Status: "skipped", Error: "claude not signed in"}, "skipped — claude not signed in"},
		{&core.AuditScoutTelemetry{Status: "failed", Error: "boom"}, "failed — boom"},
		{&core.AuditScoutTelemetry{Status: "partial", Models: []string{"claude/haiku"}, AgentsRan: 3, SlicesTotal: 4, SlicesOK: 2}, "partial — 3 agents"},
	} {
		got := (&auditView{Scout: tc.sc}).scoutLine()
		if !strings.Contains(got, tc.want) {
			t.Errorf("scoutLine(%+v) = %q, want %q", tc.sc, got, tc.want)
		}
	}
	haikuSpec, _ := scout.ParseModelSpec("claude/haiku")
	deepseekSpec, _ := scout.ParseModelSpec("opencode/deepseek-v4.1-flash-free")
	if hasMultipleScoutFamilies([]scout.ModelSpec{haikuSpec, haikuSpec}) {
		t.Errorf("same-family models wrongly reported as multi-family")
	}
	if !hasMultipleScoutFamilies([]scout.ModelSpec{haikuSpec, deepseekSpec}) {
		t.Errorf("claude + deepseek should be reported as multi-family")
	}
	if got := formatScoutCost(&core.AuditScoutTelemetry{CostUSD: 0.0123, Estimated: true}); got != "$0.0123 (est.)" {
		t.Errorf("formatScoutCost(estimated) = %q", got)
	}

	// Uninstalled CLI refusal without scoutWorker hook.
	t.Setenv("PATH", t.TempDir())
	pReal := newTestProc(t)
	if why := pReal.scoutModelUnavailable(haikuSpec); !strings.Contains(why, "isn't installed") {
		t.Errorf("expected uninstalled CLI refusal, got %q", why)
	}

	// CLIs that can't be confined are refused whatever the reviewer's
	// Confine setting (Audit 4610.2).
	for _, cli := range []string{"codex", "antigravity"} {
		if why := pReal.scoutModelUnavailable(scout.ModelSpec{CLI: cli, Model: "x"}); !strings.Contains(why, "cannot be confined") {
			t.Errorf("%s: expected confinement refusal, got %q", cli, why)
		}
	}
}

type runnerFakeScoutWorker struct {
	fn func(ctx context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error)
}

func (w runnerFakeScoutWorker) Run(ctx context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error) {
	return w.fn(ctx, req)
}
