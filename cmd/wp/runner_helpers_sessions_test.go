//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A Claude audit job with helpers records both its main session_id and every
// helper Claude session ID in result.session_ids and result.helper_session_ids,
// including helpers that failed after emitting system.init (WP-2403).
func TestClaudeJobRecordsHelperSessionIDs(t *testing.T) {
	const fakeHelperClaude = `#!/bin/sh
cat > /dev/null
proj="$CLAUDE_CONFIG_DIR/projects/$(pwd | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$proj"
now=$(date -u +%Y-%m-%dT%H:%M:%S.000Z)
sid="sess-$$-$(date +%s%N)"
printf '{"type":"assistant","message":{"id":"m1","model":"claude-haiku-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":3,"output_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}},"timestamp":"%s","cwd":"%s","sessionId":"%s"}\n' "$now" "$(pwd)" "$sid" > "$proj/$sid.jsonl"
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
case "$*" in
  *haiku*)
    if mkdir "$proj/.fail-once" 2>/dev/null; then
      # First helper fails before emitting a result event; init already carried session_id.
      exit 1
    fi
    printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","structured_output":{"leads":[]},"total_cost_usd":0.1}\n' "$sid"
    ;;
  *)
    printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","structured_output":{"findings":[]},"total_cost_usd":1.5}\n' "$sid"
    ;;
esac
`
	fakeCLI(t, "claude", fakeHelperClaude)
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	remote := newGitRepo(t)
	p := newTestProc(t)
	p.opts.NoUsageSync = true

	run := keepRun(10 * time.Minute)
	run.kind = "audit"
	in := agentJob{
		CLI: "claude", Model: "sonnet", Prompt: "Audit it.", Repo: remote,
		DiffFrom: "HEAD~1",
		Helpers: &auditHelpers{
			CLI: "claude", Model: "haiku",
			Panel: []panelCheck{
				{Name: "c1", Ask: "check 1"},
				{Name: "c2", Ask: "check 2"},
			},
		},
	}
	// Make a second commit so DiffFrom HEAD~1 has a non-empty change for the panel.
	if err := os.WriteFile(filepath.Join(remote, "extra.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "extra.txt"}, {"commit", "-q", "-m", "second"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = remote
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	o := p.execAgent(context.Background(), run, "audit", in)
	if o.State != "done" {
		t.Fatalf("outcome = %+v", o)
	}
	res, ok := o.Result.(map[string]any)
	if !ok {
		t.Fatalf("result = %T %+v", o.Result, o.Result)
	}
	allIDs := toStringSlice(res["session_ids"])
	helperIDs := toStringSlice(res["helper_session_ids"])
	if len(helperIDs) < 2 {
		t.Fatalf("helper_session_ids = %v, want at least 2 (including failed helper)\nresult=%+v\nlog:\n%s", helperIDs, res, run.out.text())
	}
	if len(allIDs) < 3 {
		t.Fatalf("session_ids = %v, want main + 2 helpers", allIDs)
	}
	mainID, _ := res["session_id"].(string)
	if mainID == "" || !slices.Contains(allIDs, mainID) {
		t.Fatalf("session_id = %q not in session_ids %v", mainID, allIDs)
	}
	for _, hid := range helperIDs {
		if !slices.Contains(allIDs, hid) {
			t.Errorf("helper session %q missing from session_ids %v", hid, allIDs)
		}
	}
}

// A non-Claude (e.g. gateway) job that runs Claude helpers must keep its
// Claude helper transcripts, write wp-job.json, and link session_ids and
// transcript_dir in the job result (WP-2403).
func TestKeepTranscriptsRunsForNonClaudeJobWithClaudeHelpers(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	p := newTestProc(t)
	p.opts.NoUsageSync = true
	work := filepath.Join(t.TempDir(), "job7-1")
	proj := filepath.Join(cfg, "projects", "-x-job7-1")
	writeAt(t, filepath.Join(proj, "h1.jsonl"), tline("m1", "h1"))
	writeAt(t, filepath.Join(proj, "h2.jsonl"), tline("m2", "h2"))

	in := agentJob{
		CLI:     "gateway",
		Helpers: &auditHelpers{CLI: "claude", Model: "haiku"},
	}
	o := p.keepTranscripts(context.Background(), keepRun(time.Minute), in, work, time.Now(), nil, outcome{State: "done", Result: map[string]any{"cli": "gateway"}})
	res, _ := o.Result.(map[string]any)
	got := toStringSlice(res["session_ids"])
	if !slices.Equal(got, []string{"h1", "h2"}) {
		t.Fatalf("session_ids = %v, want [h1 h2] (result=%+v)", got, res)
	}
	if res["transcript_dir"] != proj {
		t.Errorf("transcript_dir = %v, want %q", res["transcript_dir"], proj)
	}
	b, err := os.ReadFile(filepath.Join(proj, jobSidecarFile))
	if err != nil {
		t.Fatalf("sidecar not written for gateway job with Claude helpers: %v", err)
	}
	var meta jobMeta
	if err := json.Unmarshal(b, &meta); err != nil || !slices.Equal(meta.Sessions, []string{"h1", "h2"}) {
		t.Errorf("sidecar = %+v, err=%v", meta, err)
	}
}

// A resumed gateway audit checkpoint preserves helper_session_ids and
// session_ids across runner restarts (both on normal finish and timeout).
func TestResumedGatewayAuditPreservesHelperSessionIDs(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	work := filepath.Join(t.TempDir(), "job7-resume")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(cfg, "projects", "-x-job7-resume")
	writeAt(t, filepath.Join(proj, "h1.jsonl"), tline("m1", "h1"))

	quickGatewayPolls(t)
	relay := &fakeRelay{
		polls: []any{
			gatewayTaskView{ID: "task_1", Status: "succeeded", Model: "m/x", Text: `{"findings":[]}`},
		},
	}
	relay.serve(t)
	p := newTestProc(t)
	p.opts.NoUsageSync = true

	inRaw, _ := json.Marshal(agentJob{
		CLI:     gatewayCLI,
		Model:   "audit",
		Prompt:  "Audit it.",
		Helpers: &auditHelpers{CLI: "claude", Model: "haiku"},
	})
	cp := gatewayCheckpoint{
		Job:              claimedJob{ID: 7, Kind: "audit", Input: inRaw, Timeout: 60, Lane: laneGateway},
		WorkDir:          work,
		Result:           map[string]any{"cli": gatewayCLI},
		View:             gatewayTaskView{ID: "task_1", Status: "running"},
		StartedAt:        time.Now(),
		HelperRuns:       []helperRun{{Check: "quality", State: "done", CostUSD: 0.4}},
		HelperSessionIDs: []string{"h1", "h2"},
	}
	run := keepRun(10 * time.Minute)
	run.kind = "audit"
	out := p.execResumedGatewayAudit(context.Background(), run, cp)
	if out.State != "done" {
		t.Fatalf("outcome = %+v", out)
	}
	res, _ := out.Result.(map[string]any)
	if got := toStringSlice(res["helper_session_ids"]); !slices.Equal(got, []string{"h1", "h2"}) {
		t.Errorf("helper_session_ids = %v, want [h1 h2]", got)
	}
	if got := toStringSlice(res["session_ids"]); !slices.Equal(got, []string{"h1", "h2"}) {
		t.Errorf("session_ids = %v, want [h1 h2]", got)
	}
	if res["transcript_dir"] != proj {
		t.Errorf("transcript_dir = %v, want %q", res["transcript_dir"], proj)
	}
}

func toStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
