package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestDecodePipelineOverrideLosslessRoundTrip(t *testing.T) {
	f := false
	sonnet := "sonnet"
	v3 := 3

	// 1. Direct sparse override
	rawSparse, _ := json.Marshal(core.PipelineConfigOverride{
		ExpandedChecks: &f,
		Checks:         map[string]core.PipelineCheckOverride{"tests": {Model: &sonnet}},
	})
	ov, ver, err := decodePipelineOverride(rawSparse)
	if err != nil || ver != nil || ov.ExpandedChecks == nil || *ov.ExpandedChecks != false || *ov.Checks["tests"].Model != "sonnet" {
		t.Fatalf("direct sparse decode failed: ov=%+v ver=%v err=%v", ov, ver, err)
	}

	// 2. Versioned wrapper emitted by `wp pipeline export`
	rawExport, _ := json.Marshal(core.SavePipelineOverrideInput{
		ExpectedVersion: &v3,
		Overrides: core.PipelineConfigOverride{
			ExpandedChecks: &f,
			Checks:         map[string]core.PipelineCheckOverride{"design": {Model: &sonnet}},
		},
	})
	ov2, ver2, err := decodePipelineOverride(rawExport)
	if err != nil || ver2 == nil || *ver2 != 3 || ov2.ExpandedChecks == nil || *ov2.ExpandedChecks != false || *ov2.Checks["design"].Model != "sonnet" {
		t.Fatalf("export wrapper decode failed: ov=%+v ver=%v err=%v", ov2, ver2, err)
	}

	// 3. Reject `wp pipeline show --json` explicitly with pointer to `wp pipeline export`.
	rawResolved, _ := json.Marshal(core.ResolvedPipeline{
		ProjectID: 1,
		Repo:      "org/app",
		Effective: core.PipelineConfig{ExpandedChecks: false},
	})
	if _, _, err := decodePipelineOverride(rawResolved); err == nil || !strings.Contains(err.Error(), "wp pipeline export") {
		t.Fatalf("expected show --json to be rejected with export hint, got %v", err)
	}

	// 4. Reject unknown keys, null payloads, and typos so imports never silently wipe overrides.
	for _, bad := range []string{
		`null`,
		`{"overrides":null}`,
		`{"check":{"tests":{"enabled":false}}}`,
		`{"expandedChecks":false}`,
		`{"overrides":{"check":{}}}`,
	} {
		if _, _, err := decodePipelineOverride([]byte(bad)); err == nil {
			t.Fatalf("expected decodePipelineOverride to reject %s", bad)
		}
	}
}

func TestPipelineCLICommandsEndToEnd(t *testing.T) {
	var savedExpanded *bool
	var savedOv core.PipelineConfigOverride
	existingMaxRounds := 4
	puts := 0
	serverVer := 0 // the stored override's version, checked as the server does
	var sentVer *int
	var sentPut core.SavePipelineOverrideInput
	exportExpanded := false
	exportDesignModel := "sonnet"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects":
			_, _ = w.Write([]byte(`[{"id":1,"key":"WP","name":"Waypoint","matched_by":"key"}]`))
		case r.Method == "GET" && r.URL.Path == "/api/v1/me/pipeline-defaults":
			_ = json.NewEncoder(w).Encode(core.UserPipelineDefaults{
				UserID:         1,
				ExpandedChecks: true,
				Overrides:      core.PipelineConfigOverride{Loop: &core.PipelineLoopPolicyOverride{MaxRounds: &existingMaxRounds}},
				Version:        1,
			})
		case r.Method == "PATCH" && r.URL.Path == "/api/v1/me/pipeline-defaults":
			var in core.SaveUserPipelineDefaultsInput
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.ExpandedChecks != nil {
				savedExpanded = in.ExpandedChecks
			}
			exp := false
			if savedExpanded != nil {
				exp = *savedExpanded
			}
			var ov core.PipelineConfigOverride
			if in.Overrides != nil {
				ov = *in.Overrides
				savedOv = ov
			}
			_ = json.NewEncoder(w).Encode(core.UserPipelineDefaults{UserID: 1, ExpandedChecks: exp, Overrides: ov, Version: 2})
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/pipeline":
			_ = json.NewEncoder(w).Encode(core.ResolvedPipeline{
				ProjectID: 1,
				Repo:      r.URL.Query().Get("repo"),
				Source:    "user",
				Version:   serverVer,
				RepoOverride: core.PipelineConfigOverride{
					ExpandedChecks: &exportExpanded,
					Checks:         map[string]core.PipelineCheckOverride{"design": {Model: &exportDesignModel}},
				},
				Effective: core.PipelineConfig{
					ExpandedChecks: true,
					Checks:         map[string]core.PipelineCheckConfig{"tests": {Enabled: true, Model: "haiku"}},
					MultiModel: core.PipelineMultiModelConfig{Enabled: true, Families: []string{"grok", "gemini"}, TriggerStakes: []string{"high"},
						FirstRoundOnly: true, MaxConcurrentGateway: 3},
				},
				Provenance: core.PipelineLayerProvenance{
					ExpandedChecks: "user",
					Checks:         map[string]string{"tests": "system"},
					MultiModel:     "project",
				},
			})
		case r.Method == "PUT" && r.URL.Path == "/api/v1/projects/WP/pipeline":
			puts++
			var in core.SavePipelineOverrideInput
			_ = json.NewDecoder(r.Body).Decode(&in)
			sentVer = in.ExpectedVersion
			sentPut = in
			if in.ExpectedVersion != nil && *in.ExpectedVersion != serverVer {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"pipeline override changed concurrently","code":"conflict"}`))
				return
			}
			serverVer++
			_ = json.NewEncoder(w).Encode(core.ResolvedPipeline{
				ProjectID: 1,
				Repo:      r.URL.Query().Get("repo"),
				Source:    "repo",
				Version:   serverVer,
				Effective: core.PipelineConfig{ExpandedChecks: false, Checks: map[string]core.PipelineCheckConfig{"tests": {Enabled: true, Model: "sonnet"}}},
			})
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/pipeline/efficacy":
			_ = json.NewEncoder(w).Encode(core.PipelineEfficacyReport{
				Days:         30,
				TotalRuns:    4,
				TotalCostUSD: 0.025,
				ByCheck: []core.PipelineCheckEfficacyStat{{
					CheckName: "tests", Model: "haiku", Runs: 4, ConfirmationRate: 0.75, SettledPrecision: 0.8, Fixed: 4, Rejected: 1, PriorWeight: 0.71, TotalCostUSD: 0.025,
				}},
			})
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/pipeline/pre-task/WP-42":
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey:      "WP",
				IssueKey:        "WP-42",
				Repo:            "org/app",
				RecommendedBase: "feat/parent",
				StackReason:     "open parent PR #12 (Parent)",
				PrepStale:       true,
				PrepReason:      "task prep is 30h old (limit 24h)",
				BaselineNotes:   []string{"Related parent PR #12 is open on branch feat/parent."},
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "git_sync", Kind: "git_sync", Phase: "pre_launch", Enabled: true, Source: "system"},
					{ID: "custom_check", Kind: "custom_command", Phase: "post_worktree", Command: "echo ok", CommandSHA256: core.PipelineCommandDigest("echo ok"), Enabled: true, Blocking: true, Source: "repo", Authorized: true, TrustStatus: "owner_authorized"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)

	var out, errb bytes.Buffer
	if code := run([]string{"pipeline", "defaults", "--expanded=true"}, &out, &errb); code != 0 {
		t.Fatalf("pipeline defaults: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if savedExpanded == nil || !*savedExpanded {
		t.Fatalf("expected expanded=true sent to server")
	}

	out.Reset()
	if code := run([]string{"pipeline", "defaults", "--multi-model=true"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "multi_model=on") {
		t.Fatalf("pipeline defaults --multi-model=true: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if savedOv.Loop == nil || savedOv.Loop.MaxRounds == nil || *savedOv.Loop.MaxRounds != 4 {
		t.Fatalf("2493.26: --multi-model=true failed to preserve existing overrides: %+v", savedOv)
	}
	if savedOv.MultiModel == nil || savedOv.MultiModel.Enabled == nil || !*savedOv.MultiModel.Enabled {
		t.Fatalf("2493.26: expected multi_model.enabled=true, got %+v", savedOv.MultiModel)
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "defaults", "--multi-model=false"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "multi_model=off") {
		t.Fatalf("2493.26: pipeline defaults --multi-model=false: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if savedOv.MultiModel == nil || savedOv.MultiModel.Enabled == nil || *savedOv.MultiModel.Enabled {
		t.Fatalf("2493.26: expected multi_model.enabled=false, got %+v", savedOv.MultiModel)
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "defaults", "--multi-model=maybe"}, &out, &errb); code == 0 {
		t.Fatalf("2493.26: expected --multi-model=maybe to fail, got code=0 out=%s", out.String())
	}

	out.Reset()
	if code := run([]string{"pipeline", "show", "-p", "WP", "--repo", "org/app"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "Expanded checks: true (from user)") || !strings.Contains(out.String(), "Multi-model council: enabled=true families=[grok,gemini] trigger_stakes=[high] first_round_only=true max_concurrent_gateway=3 report_openllms=false (from project)") {
		t.Fatalf("pipeline show: code=%d out=%s err=%s", code, out.String(), errb.String())
	}

	off := false
	// Export -> import round-trips with automatic CAS version protection;
	// stale exports conflict unless --version overrides it, and show --json is
	// rejected with a pointer to export.
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "export", "-p", "WP", "--repo", "org/app"}, &out, &errb); code != 0 {
		t.Fatalf("pipeline export: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	exportFile := filepath.Join(cfgDir, "export.json")
	_ = os.WriteFile(exportFile, out.Bytes(), 0o600)
	puts = 0
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "import", "-p", "WP", "--repo", "org/app", "-f", exportFile}, &out, &errb); code != 0 || puts != 1 || sentVer == nil || *sentVer != 0 {
		t.Fatalf("import exported file: code=%d puts=%d sentVer=%v out=%s err=%s", code, puts, sentVer, out.String(), errb.String())
	}
	if sentPut.Overrides.ExpandedChecks == nil || *sentPut.Overrides.ExpandedChecks != false || sentPut.Overrides.Checks["design"].Model == nil || *sentPut.Overrides.Checks["design"].Model != "sonnet" {
		t.Fatalf("wrapper import did not send expected overrides in PUT body: %+v", sentPut.Overrides)
	}
	// Re-importing the now-stale export file must conflict (serverVer is now 1).
	before := serverVer
	errb.Reset()
	code := run([]string{"pipeline", "import", "-p", "WP", "--repo", "org/app", "-f", exportFile}, &out, &errb)
	if code == 0 || serverVer != before || sentVer == nil || *sentVer != 0 || !strings.Contains(errb.String(), "re-export") {
		t.Fatalf("stale export import must be refused: code=%d ver=%d sent=%v err=%s", code, serverVer, sentVer, errb.String())
	}
	// Passing --version overrides the exported version.
	errb.Reset()
	code = run([]string{"pipeline", "import", "-p", "WP", "--repo", "org/app", "--version", fmt.Sprint(before), "-f", exportFile}, &out, &errb)
	if code != 0 || serverVer != before+1 {
		t.Fatalf("--version must override exported version: code=%d ver=%d err=%s", code, serverVer, errb.String())
	}
	// Importing `wp pipeline show --json` is refused cleanly with no PUT.
	showFile := filepath.Join(cfgDir, "show.json")
	rawShow, _ := json.Marshal(core.ResolvedPipeline{
		ProjectID:    1,
		Repo:         "org/app",
		Effective:    core.PipelineConfig{ExpandedChecks: true},
		RepoOverride: core.PipelineConfigOverride{Checks: map[string]core.PipelineCheckOverride{"design": {Enabled: &off}}},
	})
	_ = os.WriteFile(showFile, rawShow, 0o600)
	puts = 0
	errb.Reset()
	if code := run([]string{"pipeline", "import", "-p", "WP", "--repo", "org/app", "-f", showFile}, &out, &errb); code == 0 || puts != 0 || !strings.Contains(errb.String(), "wp pipeline export") {
		t.Fatalf("import show --json must be refused without PUT: code=%d puts=%d err=%s", code, puts, errb.String())
	}

	// Invalid JSON passed to `wp pipeline import` fails cleanly without issuing a PUT (WP-2103 / 2382.31).
	badJSONFile := filepath.Join(cfgDir, "invalid.json")
	_ = os.WriteFile(badJSONFile, []byte(`{not valid json`), 0o600)
	puts = 0
	errb.Reset()
	if code := run([]string{"pipeline", "import", "-p", "WP", "--repo", "org/app", "-f", badJSONFile}, &out, &errb); code == 0 || puts != 0 {
		t.Fatalf("import invalid JSON must fail without PUT: code=%d puts=%d err=%s", code, puts, errb.String())
	}

	ovFile := filepath.Join(cfgDir, "ov.json")
	_ = os.WriteFile(ovFile, []byte(`{"expanded_checks":false,"checks":{"tests":{"model":"sonnet"}}}`), 0o600)
	sentPut = core.SavePipelineOverrideInput{}
	out.Reset()
	if code := run([]string{"pipeline", "import", "-p", "WP", "--repo", "org/app", "-f", ovFile}, &out, &errb); code != 0 || !strings.Contains(out.String(), "Saved quality pipeline override") {
		t.Fatalf("pipeline import: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if sentPut.ExpectedVersion != nil || sentPut.Overrides.ExpandedChecks == nil || *sentPut.Overrides.ExpandedChecks != false || sentPut.Overrides.Checks["tests"].Model == nil || *sentPut.Overrides.Checks["tests"].Model != "sonnet" {
		t.Fatalf("raw sparse import did not send expected PUT payload: %+v", sentPut)
	}

	// Stdin import (`-f -`) reads wrapper JSON and sends both expected_version and overrides (WP-2103 / 2382.31).
	oldStdin := os.Stdin
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(wPipe, `{"expected_version":%d,"overrides":{"expanded_checks":true,"checks":{"claims":{"enabled":false}}}}`, serverVer)
	_ = wPipe.Close()
	os.Stdin = rPipe
	sentPut = core.SavePipelineOverrideInput{}
	out.Reset()
	errb.Reset()
	stdinCode := run([]string{"pipeline", "import", "-p", "WP", "--repo", "org/app", "-f", "-"}, &out, &errb)
	os.Stdin = oldStdin
	_ = rPipe.Close()
	if stdinCode != 0 {
		t.Fatalf("pipeline import -f -: code=%d out=%s err=%s", stdinCode, out.String(), errb.String())
	}
	if sentPut.ExpectedVersion == nil || *sentPut.ExpectedVersion != serverVer-1 ||
		sentPut.Overrides.ExpandedChecks == nil || !*sentPut.Overrides.ExpandedChecks ||
		sentPut.Overrides.Checks["claims"].Enabled == nil || *sentPut.Overrides.Checks["claims"].Enabled {
		t.Fatalf("stdin import did not send expected PUT payload: %+v", sentPut)
	}

	out.Reset()
	if code := run([]string{"report", "quality", "pipeline", "-p", "WP"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "settled= 80%") {
		t.Fatalf("report quality pipeline: code=%d out=%s err=%s", code, out.String(), errb.String())
	}

	// wp pipeline pre-task shows recommended base, prep staleness, baseline notes, and local trust hint.
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "pre-task", "WP-42", "--repo", "org/app"}, &out, &errb); code != 0 ||
		!strings.Contains(out.String(), "origin/feat/parent") ||
		!strings.Contains(out.String(), "local=untrusted") ||
		!strings.Contains(out.String(), "wp runner trust-pretask --repo org/app --digest") {
		t.Fatalf("pipeline pre-task: code=%d out=%s err=%s", code, out.String(), errb.String())
	}

	// Trust digest locally via CLI, then re-run pre-task and confirm local=trusted; then revoke.
	digest := core.PipelineCommandDigest("echo ok")
	asPerson(t, "org/app")
	out.Reset()
	errb.Reset()
	if code := run([]string{"runner", "trust-pretask", "--repo", "org/app", "--digest", digest}, &out, &errb); code != 0 {
		t.Fatalf("runner trust-pretask: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "pre-task", "WP-42", "--repo", "org/app"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "local=trusted") {
		t.Fatalf("pipeline pre-task after trust: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"runner", "trust-pretask", "--revoke", "--repo", "org/app", "--digest", digest}, &out, &errb); code != 0 {
		t.Fatalf("runner trust-pretask revoke: code=%d out=%s err=%s", code, out.String(), errb.String())
	}

	// 2540.2: the installed runner's --trust-pretask-repo counts too.
	if err := (&cli{dir: cfgDir}).updateState(func(s *State) { s.Runner = &runnerInstalled{TrustPreTaskRepos: []string{"org/app"}} }); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "pre-task", "WP-42", "--repo", "org/app"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "local=trusted (runner --trust-pretask-repo)") {
		t.Fatalf("pipeline pre-task with runner flag: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
}

func TestHelperPanelHonorsModelOverrideAndRejectsFlagInjection(t *testing.T) {
	checks := []panelCheck{
		{Name: "design", Ask: "check design", Model: "sonnet"},
		{Name: "tests", Ask: "check tests", Model: "--bad-flag"},
		{Name: "claims", Ask: "check claims", Model: "haiku; rm -rf /"},
		{Name: "quality", Ask: "check quality", Model: strings.Repeat("m", 81)},
		{Name: "improve", Ask: "check improve", JudgePrompt: "Judge.", JudgeModel: "sonnet; id"},
	}
	var mu sync.Mutex
	var seenModels []string
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "a.go"), []byte("package a\n"), 0o600)
	env := &helperEnv{
		h:    &auditHelpers{Model: "haiku", Panel: checks},
		work: work,
		exec: func(_ context.Context, prompt, schema string, _ time.Duration) (json.RawMessage, float64, error) {
			mu.Lock()
			seenModels = append(seenModels, "default:haiku")
			mu.Unlock()
			if strings.Contains(prompt, "check improve") && schema == panelLeadSchema {
				return json.RawMessage(`{"leads":[{"title":"T","path":"a.go","line":1,"severity":"high","problem":"P"}]}`), 0.001, nil
			}
			if schema == readSchema {
				return json.RawMessage(`{"verdict":"confirmed","evidence":"a.go:1","severity":"high","title":"T","path":"a.go","line":1,"problem":"P"}`), 0.001, nil
			}
			return json.RawMessage(`{"leads":[]}`), 0.001, nil
		},
		execModel: func(_ context.Context, model, _, schema string, _ time.Duration) (json.RawMessage, float64, error) {
			mu.Lock()
			seenModels = append(seenModels, "override:"+model)
			mu.Unlock()
			if schema == judgeSchema {
				return json.RawMessage(`{"decisions":[{"id":"c1","keep":true,"severity":"high","reason":"real","followup":false}]}`), 0.002, nil
			}
			return json.RawMessage(`{"leads":[]}`), 0.005, nil
		},
		run: &jobRun{out: newLogSink()},
	}
	pj := &panelJob{}
	env.panelWork(context.Background(), pj, "diff", nil, checks, nil)
	if len(pj.runs) != 5 {
		t.Fatalf("expected 5 runs, got %d", len(pj.runs))
	}
	if pj.runs[0].Model != "sonnet" {
		t.Fatalf("expected design run to use overridden model sonnet, got %q", pj.runs[0].Model)
	}
	for _, idx := range []int{1, 2, 3} {
		if pj.runs[idx].Model != "haiku" {
			t.Fatalf("expected invalid model on check %q to fall back to default haiku, got %q", pj.runs[idx].Check, pj.runs[idx].Model)
		}
	}
	if pj.runs[4].JudgeModel != "sonnet" {
		t.Fatalf("expected invalid judge model on improve to fall back to sonnet, got %q", pj.runs[4].JudgeModel)
	}
	joined := strings.Join(seenModels, ",")
	if strings.Count(joined, "override:sonnet") != 2 || strings.Count(joined, "default:haiku") < 4 {
		t.Fatalf("unexpected model execution routing: %v", seenModels)
	}
	logs := strings.Join(pj.logs, "")
	for _, want := range []string{
		`rejected invalid model "--bad-flag"`,
		`rejected invalid model "haiku; rm -rf /"`,
		`panel check quality: rejected invalid model`,
		`Helper judge improve: rejected invalid model "sonnet; id"`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected panel logs to record rejected model %q, got:\n%s", want, logs)
		}
	}
}

// TestHaikuRunModelBlankWhitespaceAndInvalidModelFallback exercises haikuRunModel
// and runJudgeStage end-to-end with blank, whitespace, flag-like, shell-metachar,
// over-80-char, and valid models using the single pipeline model-slug validator
// (WP-2103 / 2382.35, WP-2104 / 2382.41).
func TestHaikuRunModelBlankWhitespaceAndInvalidModelFallback(t *testing.T) {
	fakeCLI(t, "claude", `#!/bin/sh
model=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    model="$2"
    shift 2
    continue
  fi
  shift
done
printf '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"model":"%s"},"usage":{"input_tokens":1,"output_tokens":1},"total_cost_usd":0.001}\n' "$model"
`)
	cases := []struct {
		name       string
		input      string
		wantModel  string
		wantLogged bool
	}{
		{"blank falls back silently", "", "haiku", false},
		{"whitespace falls back silently", "  \t\n ", "haiku", false},
		{"leading hyphen rejected and logged", "--evil", "haiku", true},
		{"shell metachar rejected and logged", "haiku; id", "haiku", true},
		{"81-char slug rejected and logged", strings.Repeat("x", 81), "haiku", true},
		{"valid override passed through", "claude-sonnet-5-5", "claude-sonnet-5-5", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := newLogSink()
			env := &helperEnv{
				h:    &auditHelpers{Model: "haiku"},
				bin:  "claude",
				work: t.TempDir(),
				run:  &jobRun{out: sink},
			}
			raw, _, err := env.haikuRunModel(context.Background(), tc.input, "hello", `{"type":"object"}`, 10*time.Second)
			if err != nil {
				t.Fatalf("haikuRunModel(%q): %v", tc.input, err)
			}
			var got struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal %s: %v", raw, err)
			}
			if got.Model != tc.wantModel {
				t.Fatalf("executed model = %q, want %q", got.Model, tc.wantModel)
			}
			logged := strings.Contains(string(sink.raw), "rejected invalid model")
			if logged != tc.wantLogged {
				t.Fatalf("logged warning = %v (want %v); log=%q", logged, tc.wantLogged, string(sink.raw))
			}
		})
	}

	// runJudgeStage uses the same validator and logs rejected judge models.
	sink := newLogSink()
	var judgeCalled string
	env := &helperEnv{
		h:   &auditHelpers{Model: "haiku"},
		run: &jobRun{out: sink},
		execModel: func(_ context.Context, model, _, _ string, _ time.Duration) (json.RawMessage, float64, error) {
			judgeCalled = model
			return json.RawMessage(`{"decisions":[{"id":"c1","keep":true,"severity":"high","reason":"real","followup":false}]}`), 0.002, nil
		},
	}
	_, _, _, jm, _, err := env.runJudgeStage(context.Background(), panelCheck{
		Name: "improve", JudgeModel: "sonnet; id", JudgePrompt: "Judge.",
	}, []panelLead{{Title: "T", Path: "a.go", Line: 1, Severity: "high", Problem: "P"}})
	if err != nil {
		t.Fatalf("runJudgeStage: %v", err)
	}
	if judgeCalled != "sonnet" || jm != "sonnet" {
		t.Fatalf("invalid judge model must fall back to sonnet, got called=%q jm=%q", judgeCalled, jm)
	}
	if !strings.Contains(string(sink.raw), `Helper judge improve: rejected invalid model "sonnet; id"`) {
		t.Fatalf("expected judge rejection warning in log, got %q", string(sink.raw))
	}
}

// Without execModel only the default model can run, so a check that names
// another model runs the default and its run record says so (2382.38).
func TestHelperPanelRecordsTheModelThatRan(t *testing.T) {
	checks := []panelCheck{{Name: "design", Ask: "check design", Model: "sonnet"}}
	env := &helperEnv{
		h: &auditHelpers{Model: "haiku", Panel: checks},
		exec: func(_ context.Context, _, _ string, _ time.Duration) (json.RawMessage, float64, error) {
			return json.RawMessage(`{"leads":[]}`), 0.001, nil
		},
		run: &jobRun{out: newLogSink()},
	}
	pj := &panelJob{}
	env.panelWork(context.Background(), pj, "diff", nil, checks, nil)
	if len(pj.runs) != 1 || pj.runs[0].Model != "haiku" {
		t.Fatalf("expected the default model haiku recorded, got %+v", pj.runs)
	}
}

// wp pipeline show doesn't call an expanded check on while expanded checks are
// off: it wouldn't run (2463.2).
func TestPipelineShowMarksGatedExpandedChecksOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects":
			_, _ = w.Write([]byte(`[{"id":1,"key":"WP","name":"Waypoint","matched_by":"key"}]`))
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/pipeline":
			_ = json.NewEncoder(w).Encode(core.ResolvedPipeline{ProjectID: 1, Source: "system", Effective: core.PipelineConfig{
				Checks: map[string]core.PipelineCheckConfig{"tests": {Enabled: true, Model: "haiku"}, "security": {Enabled: true, Model: "haiku"}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	var out, errb bytes.Buffer
	if code := run([]string{"pipeline", "show", "-p", "WP"}, &out, &errb); code != 0 {
		t.Fatalf("pipeline show: code=%d err=%s", code, errb.String())
	}
	for _, want := range []string{"[OFF] security", "expanded checks off)", "[ON ] tests"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("pipeline show output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestPipelineSimulateRunsResetExportAndAlarmsCLI(t *testing.T) {
	var gotSim core.PipelineSimulateInput
	var gotResetVer string
	var gotRunsQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects":
			_, _ = w.Write([]byte(`[{"id":1,"key":"WP","name":"Waypoint","matched_by":"key"}]`))
		case r.Method == "POST" && r.URL.Path == "/api/v1/projects/WP/pipeline/simulate":
			if err := json.NewDecoder(r.Body).Decode(&gotSim); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(core.PipelineSimulateResult{
				Repo:      gotSim.Repo,
				Source:    "draft",
				Stakes:    gotSim.Stakes,
				Round:     gotSim.Round,
				HumanTask: gotSim.HumanTask != nil && *gotSim.HumanTask,
				DiffProfile: core.PipelineDiffProfile{
					DiffType:   "code",
					RenderedUI: true,
					Domains:    []string{"api_security", "frontend_ui"},
				},
				PreTask: []core.PipelineSimulatedPreTaskStep{
					{ID: "git_sync", Label: "Git Fetch", Kind: "git_sync", Phase: "pre_launch", Enabled: true, WillRun: true, Source: "system"},
				},
				Deterministic: []core.PipelineSimulatedGate{
					{ID: "secrets", Label: "Secret Scanner", Mode: "block", WillRun: true, TriggeredHint: "scans all added diff lines", Source: "system"},
					{ID: "ui_screenshots", Label: "UI Screenshots", Mode: "warn", WillRun: true, TriggeredHint: "triggered by 1 rendered UI file(s)", Source: "system"},
				},
				Checks: []core.PipelineSimulatedCheck{
					{ID: "tests", Label: "Test Coverage", Tier: "mechanical", EveryRound: true, Model: "haiku", WillRun: true, Source: "system"},
					{ID: "improve", Label: "Propose & Judge", Tier: "propose_judge", Expanded: true, Model: "haiku", JudgeModel: "sonnet", WillRun: false, SkipReason: "expanded checks off", Source: "system"},
				},
				Council: core.PipelineSimulatedCouncil{
					Enabled:              true,
					WillRun:              true,
					Families:             []string{"grok", "gemini", "claude"},
					MaxConcurrentGateway: 4,
					ReportOpenLLMs:       true,
					Source:               "draft",
					FamilyCaveat:         "families may be skipped at run time",
				},
				Loop:       core.PipelineLoopPolicy{MaxRounds: 6, YieldFloor: 0.25, NeedBase: 1, NeedGrowth: 2},
				LoopEnded:  gotSim.Round > 6,
				Aggregator: core.PipelineAggregatorConfig{MaxFindings: 20},
				Counts: core.PipelineSimulateCounts{
					PreTaskActive:      1,
					PreTaskTotal:       1,
					DeterministicBlock: 1,
					DeterministicWarn:  1,
					ChecksActive:       1,
					ChecksSkipped:      1,
					CouncilFamilies:    3,
				},
			})
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/pipeline":
			exp := false
			_ = json.NewEncoder(w).Encode(core.ResolvedPipeline{
				ProjectID:    1,
				Repo:         r.URL.Query().Get("repo"),
				Source:       "repo",
				Version:      3,
				RepoOverride: core.PipelineConfigOverride{ExpandedChecks: &exp},
			})
		case r.Method == "DELETE" && r.URL.Path == "/api/v1/projects/WP/pipeline":
			gotResetVer = r.URL.Query().Get("version")
			_ = json.NewEncoder(w).Encode(core.ResolvedPipeline{ProjectID: 1, Repo: r.URL.Query().Get("repo"), Source: "user", Version: 4})
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/pipeline/runs":
			gotRunsQuery = r.URL.RawQuery
			if r.URL.Query().Get("check") == "empty" {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_ = json.NewEncoder(w).Encode([]core.PipelineCheckRunRecord{
				{IssueKey: "WP-42", Phase: "pre_ship", CheckName: "improve", Model: "haiku", JudgeModel: "sonnet", DiffType: "code", Verdict: "warn", FindingsCount: 3, ConfirmedCount: 2, FixedCount: 2, RejectedCount: 0, DurationMS: 420},
			})
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/pipeline/efficacy":
			_ = json.NewEncoder(w).Encode(core.PipelineEfficacyReport{
				Days: 14, TotalRuns: 12, TotalCostUSD: 0.145,
				ByCheck: []core.PipelineCheckEfficacyStat{
					{CheckName: "improve", Model: "haiku", JudgeModel: "sonnet", DiffType: "code", Runs: 12, ConfirmationRate: 0.5, SettledPrecision: 0.2, Fixed: 2, Rejected: 8, PriorWeight: 0.25, TotalCostUSD: 0.145},
				},
				Alarms: []core.PipelineEfficacyAlarm{
					{Severity: "medium", Kind: "low_precision", Target: "improve", Message: `Check "improve" has low settled precision 20%`},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)

	diffFile := filepath.Join(cfgDir, "change.diff")
	_ = os.WriteFile(diffFile, []byte("diff --git a/a.go b/a.go\n+func f() {}\n"), 0o600)
	ovFile := filepath.Join(cfgDir, "draft.json")
	_ = os.WriteFile(ovFile, []byte(`{"multi_model":{"enabled":true}}`), 0o600)

	// 1. wp pipeline simulate (text)
	var out, errb bytes.Buffer
	code := run([]string{
		"pipeline", "simulate", "-p", "WP", "--repo", "org/app",
		"--paths", "internal/api/auth.go,web/src/Login.tsx",
		"--diff-file", diffFile, "--override-file", ovFile,
		"--stakes", "high", "--round", "1", "--human=false",
	}, &out, &errb)
	if code != 0 {
		t.Fatalf("pipeline simulate failed: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if gotSim.Repo != "org/app" || len(gotSim.Paths) != 2 || gotSim.Stakes != "high" || gotSim.HumanTask == nil || *gotSim.HumanTask || gotSim.Overrides == nil || gotSim.Overrides.MultiModel == nil || !*gotSim.Overrides.MultiModel.Enabled {
		t.Fatalf("unexpected simulate request payload: %+v", gotSim)
	}
	for _, want := range []string{
		"Pipeline Simulation [WP] scope=org/app source=draft stakes=high round=1 author=agent",
		"domains=[api_security, frontend_ui]",
		"[RUN ] git_sync",
		"[block] secrets",
		"[RUN ] tests",
		"[SKIP] improve",
		"model=haiku->sonnet",
		"families=[grok,gemini,claude]",
		"(families may be skipped at run time)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("simulate output missing %q:\n%s", want, out.String())
		}
	}

	// 2. wp pipeline simulate --json (defaults --stakes to "" / server unknown) + validation & file errors
	gotSim = core.PipelineSimulateInput{}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--json"}, &out, &errb); code != 0 || !strings.Contains(out.String(), `"diff_profile"`) || gotSim.Stakes != "" {
		t.Fatalf("pipeline simulate --json: code=%d stakes=%q out=%s err=%s", code, gotSim.Stakes, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--round", "99"}, &out, &errb); code == 0 {
		t.Fatalf("expected invalid --round to fail")
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--human=maybe"}, &out, &errb); code == 0 {
		t.Fatalf("expected invalid --human to fail")
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--diff-file", filepath.Join(cfgDir, "missing.diff")}, &out, &errb); code == 0 {
		t.Fatalf("expected missing --diff-file to fail")
	}
	badOv := filepath.Join(cfgDir, "bad.json")
	_ = os.WriteFile(badOv, []byte(`{not-json`), 0o600)
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--override-file", badOv}, &out, &errb); code == 0 {
		t.Fatalf("expected invalid --override-file JSON to fail")
	}
	// Stdin "-" diff-file reads diff text cleanly.
	oldStdin := os.Stdin
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = wPipe.WriteString("diff --git a/stdin.go b/stdin.go\n--- a/stdin.go\n+++ b/stdin.go\n@@ -0,0 +1,1 @@\n+package s\n")
	_ = wPipe.Close()
	os.Stdin = rPipe
	out.Reset()
	errb.Reset()
	code = run([]string{"pipeline", "simulate", "-p", "WP", "--diff-file", "-"}, &out, &errb)
	os.Stdin = oldStdin
	_ = rPipe.Close()
	if code != 0 || !strings.Contains(gotSim.Diff, "stdin.go") {
		t.Fatalf("pipeline simulate --diff-file -: code=%d diff=%q err=%s", code, gotSim.Diff, errb.String())
	}

	// Client-side bounds and path merging (2575.14 / 2603.15): round 0 and an
	// oversized diff fail before any request; positional paths join --paths;
	// a round past max_rounds says the loop ends.
	sentinel := core.PipelineSimulateInput{Repo: "untouched"}
	gotSim = sentinel
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--round", "0"}, &out, &errb); code == 0 || gotSim.Repo != "untouched" {
		t.Fatalf("expected --round 0 to fail before a request: code=%d sent=%+v", code, gotSim)
	}
	bigDiff := filepath.Join(cfgDir, "big.diff")
	_ = os.WriteFile(bigDiff, bytes.Repeat([]byte("a"), core.PipelineMaxSimulateDiffBytes+1), 0o600)
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--diff-file", bigDiff}, &out, &errb); code == 0 || gotSim.Repo != "untouched" || !strings.Contains(errb.String(), "diff exceeds") {
		t.Fatalf("expected oversized --diff-file to fail before a request: code=%d err=%s", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "simulate", "-p", "WP", "--paths", "a.go", "--round", "7", "b.go", "c.go"}, &out, &errb); code != 0 ||
		!slices.Equal(gotSim.Paths, []string{"a.go", "b.go", "c.go"}) || gotSim.Round != 7 {
		t.Fatalf("positional paths: code=%d paths=%v round=%d err=%s", code, gotSim.Paths, gotSim.Round, errb.String())
	}
	if !strings.Contains(out.String(), "Round 7 is past max_rounds=6") {
		t.Fatalf("round past the loop cap should say so:\n%s", out.String())
	}

	// 3. wp pipeline export, reset (--version), runs (populated & empty), efficacy with alarms
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "export", "-p", "WP", "--repo", "org/app"}, &out, &errb); code != 0 || !strings.Contains(out.String(), `"expanded_checks": false`) {
		t.Fatalf("pipeline export: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "reset", "-p", "WP", "--repo", "org/app", "--version", "3"}, &out, &errb); code != 0 || gotResetVer != "3" || !strings.Contains(out.String(), "inheriting from user") {
		t.Fatalf("pipeline reset: code=%d ver=%q out=%s err=%s", code, gotResetVer, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "runs", "-p", "WP", "--issue", "WP-42", "--phase", "pre_ship", "--check", "improve", "--limit", "10"}, &out, &errb); code != 0 || !strings.Contains(gotRunsQuery, "issue=WP-42") || !strings.Contains(out.String(), "haiku->sonnet") {
		t.Fatalf("pipeline runs: code=%d query=%q out=%s err=%s", code, gotRunsQuery, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "runs", "-p", "WP", "--check", "empty"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "No quality check runs recorded.") {
		t.Fatalf("pipeline runs empty: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"pipeline", "efficacy", "-p", "WP", "--days", "14"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "Active Efficacy Alarms:") || !strings.Contains(out.String(), "haiku->sonnet") {
		t.Fatalf("pipeline efficacy alarms: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
}
