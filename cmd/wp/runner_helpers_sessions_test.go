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
  *"--model haiku"*)
    if mkdir "$proj/.fail-once" 2>/dev/null; then
      printf '%s' "$sid" > "$proj/.failed-sid"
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
	proj, _ := res["transcript_dir"].(string)
	failedRaw, err := os.ReadFile(filepath.Join(proj, ".failed-sid"))
	if err != nil {
		t.Fatalf("failed helper did not record .failed-sid: %v", err)
	}
	failedSID := string(failedRaw)
	var diskIDs []string
	for _, f := range jobTranscripts(proj) {
		diskIDs = append(diskIDs, filepath.Base(f[:len(f)-len(".jsonl")]))
	}
	slices.Sort(diskIDs)
	if len(helperIDs) != 2 {
		t.Fatalf("helper_session_ids = %v, want exactly 2 (including failed helper %q)\nresult=%+v\nlog:\n%s", helperIDs, failedSID, res, run.out.text())
	}
	if !slices.Contains(helperIDs, failedSID) {
		t.Fatalf("failed helper session %q missing from helper_session_ids %v", failedSID, helperIDs)
	}
	if !slices.Equal(allIDs, diskIDs) || len(allIDs) != 3 {
		t.Fatalf("session_ids = %v, disk = %v, want exact match of 3 sessions", allIDs, diskIDs)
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

// keepTranscripts with no project directory on disk still merges main and
// extra helper session ids into result.session_ids (4589.19).
func TestKeepTranscriptsNoDirLinksHelperSessionIDs(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	p := newTestProc(t)
	p.opts.NoUsageSync = true
	work := filepath.Join(t.TempDir(), "job7-missing")
	o := p.keepTranscripts(context.Background(), keepRun(time.Minute),
		agentJob{CLI: "claude", Helpers: &auditHelpers{CLI: "claude"}},
		work, time.Now(), &cliDriver{sessionID: "m1"}, outcome{State: "done"}, "h2", "h1")
	res, _ := o.Result.(map[string]any)
	if res["session_id"] != "m1" {
		t.Errorf("session_id = %v, want m1", res["session_id"])
	}
	if got := toStringSlice(res["session_ids"]); !slices.Equal(got, []string{"h1", "h2", "m1"}) {
		t.Errorf("session_ids = %v, want [h1 h2 m1]", got)
	}
	if _, has := res["transcript_dir"]; has {
		t.Errorf("unexpected transcript_dir in %+v", res)
	}

	// Finding 61606: when claudeDir is empty (no CLAUDE_CONFIG_DIR and no HOME),
	// keepTranscripts must still merge the Claude main session ID with extra helpers.
	t.Run("empty claudeDir still links main Claude session", func(t *testing.T) {
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		t.Setenv("HOME", "")
		p2 := newTestProc(t)
		p2.opts.NoUsageSync = true
		p2.opts.UsageDir = ""
		o2 := p2.keepTranscripts(context.Background(), keepRun(time.Minute),
			agentJob{CLI: "claude", Helpers: &auditHelpers{CLI: "claude"}},
			work, time.Now(), &cliDriver{sessionID: "m-nodir"}, outcome{State: "done"}, "h-nodir")
		res2, _ := o2.Result.(map[string]any)
		if res2["session_id"] != "m-nodir" {
			t.Errorf("session_id = %v, want m-nodir", res2["session_id"])
		}
		if got := toStringSlice(res2["session_ids"]); !slices.Equal(got, []string{"h-nodir", "m-nodir"}) {
			t.Errorf("session_ids = %v, want [h-nodir m-nodir]", got)
		}
	})
}

// Every branch of keepTranscripts links a Claude job's main session in
// session_ids, helpers or none (c10305, c10327), and never another CLI's.
func TestKeepTranscriptsLinksMainSessionInEveryBranch(t *testing.T) {
	cfg := t.TempDir()
	work := filepath.Join(t.TempDir(), "job8-1")
	branches := []struct {
		name string
		set  func(t *testing.T, p *runnerProc)
	}{
		{"no claude dir", func(t *testing.T, p *runnerProc) {
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv("HOME", "")
			p.opts.UsageDir = ""
		}},
		{"no project dir", func(t *testing.T, p *runnerProc) { t.Setenv("CLAUDE_CONFIG_DIR", cfg) }},
		{"project dir", func(t *testing.T, p *runnerProc) {
			t.Setenv("CLAUDE_CONFIG_DIR", cfg)
			writeAt(t, filepath.Join(cfg, "projects", "-x-job8-1", "m1.jsonl"), tline("a", "m1"))
		}},
	}
	for _, b := range branches {
		t.Run(b.name, func(t *testing.T) {
			p := newTestProc(t)
			p.opts.NoUsageSync = true
			b.set(t, p)
			o := p.keepTranscripts(context.Background(), keepRun(time.Minute), agentJob{CLI: "claude"},
				work, time.Now(), &cliDriver{sessionID: "m1"}, outcome{State: "done"})
			res, _ := o.Result.(map[string]any)
			if res["session_id"] != "m1" || !slices.Equal(toStringSlice(res["session_ids"]), []string{"m1"}) {
				t.Errorf("claude job without helpers: result = %+v, want session_id m1 and session_ids [m1]", res)
			}
			o = p.keepTranscripts(context.Background(), keepRun(time.Minute),
				agentJob{CLI: "antigravity", Helpers: &auditHelpers{CLI: "claude"}},
				work, time.Now(), &cliDriver{sessionID: "agy"}, outcome{State: "done"}, "h1")
			res, _ = o.Result.(map[string]any)
			if got := toStringSlice(res["session_ids"]); slices.Contains(got, "agy") || !slices.Contains(got, "h1") {
				t.Errorf("antigravity job with claude helpers: session_ids = %v, want h1 and not agy", got)
			}
		})
	}
}

// A transcript left in the job's project directory from before the job
// started is not linked to it (c10325); the recorded helper ids still are.
func TestKeepTranscriptsSkipsTranscriptsOlderThanTheJob(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	p := newTestProc(t)
	p.opts.NoUsageSync = true
	work := filepath.Join(t.TempDir(), "job9-1")
	proj := filepath.Join(cfg, "projects", "-x-job9-1")
	old := writeAt(t, filepath.Join(proj, "old.jsonl"), tline("a", "old"))
	writeAt(t, filepath.Join(proj, "new.jsonl"), tline("b", "new"))
	started := time.Now()
	if err := os.Chtimes(old, started.Add(-2*time.Hour), started.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	o := p.keepTranscripts(context.Background(), keepRun(time.Minute),
		agentJob{CLI: "gateway", Helpers: &auditHelpers{CLI: "claude"}},
		work, started, nil, outcome{State: "done"}, "h-recorded")
	res, _ := o.Result.(map[string]any)
	if got := toStringSlice(res["session_ids"]); !slices.Equal(got, []string{"h-recorded", "new"}) {
		t.Errorf("session_ids = %v, want [h-recorded new]", got)
	}
	b, err := os.ReadFile(filepath.Join(proj, jobSidecarFile))
	if err != nil {
		t.Fatal(err)
	}
	var meta jobMeta
	if err := json.Unmarshal(b, &meta); err != nil || !slices.Equal(meta.Sessions, []string{"h-recorded", "new"}) {
		t.Errorf("sidecar sessions = %v (err %v), want [h-recorded new]", meta.Sessions, err)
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

	// Non-Claude main driver with its own sessionID + Claude helpers must NOT
	// put the non-Claude main driver's sessionID into session_ids (Audit #4600.1).
	t.Run("non-Claude main driver sessionID stays out of session_ids", func(t *testing.T) {
		inAgy := agentJob{
			CLI:     "antigravity",
			Helpers: &auditHelpers{CLI: "claude", Model: "haiku"},
		}
		drv := &cliDriver{sessionID: "agy-main-99"}
		oAgy := p.keepTranscripts(context.Background(), keepRun(time.Minute), inAgy, work, time.Now(), drv, outcome{State: "done", Result: map[string]any{"cli": "antigravity"}})
		resAgy, _ := oAgy.Result.(map[string]any)
		if resAgy["session_id"] != "agy-main-99" {
			t.Errorf("session_id = %v, want agy-main-99", resAgy["session_id"])
		}
		gotAgy := toStringSlice(resAgy["session_ids"])
		if slices.Contains(gotAgy, "agy-main-99") {
			t.Fatalf("session_ids leaked non-Claude main sessionID: %v", gotAgy)
		}
		if !slices.Equal(gotAgy, []string{"h1", "h2"}) {
			t.Fatalf("session_ids = %v, want [h1 h2]", gotAgy)
		}
	})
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

	// Timeout path on resumed gateway audit must also preserve helper_session_ids
	// and session_ids through keepTranscripts (4589.7, 4589.16).
	t.Run("timeout preserves helper sessions", func(t *testing.T) {
		workTO := filepath.Join(t.TempDir(), "job7-timeout")
		if err := os.MkdirAll(workTO, 0o755); err != nil {
			t.Fatal(err)
		}
		projTO := filepath.Join(cfg, "projects", "-x-job7-timeout")
		writeAt(t, filepath.Join(projTO, "h-disk.jsonl"), tline("m1", "h-disk"))
		cpTO := gatewayCheckpoint{
			Job:              claimedJob{ID: 7, Kind: "audit", Input: inRaw, Timeout: 60, Lane: laneGateway},
			WorkDir:          workTO,
			Result:           map[string]any{"cli": gatewayCLI},
			View:             gatewayTaskView{ID: "task_to", Status: "running"},
			StartedAt:        time.Now().Add(-2 * time.Hour), // expired -> remaining <= 0
			HelperRuns:       []helperRun{{Check: "quality", State: "done", CostUSD: 0.4}},
			HelperSessionIDs: []string{"h-cp"},
		}
		runTO := keepRun(time.Minute)
		runTO.id = 7
		runTO.kind = "audit"
		outTO := p.execResumedGatewayAudit(context.Background(), runTO, cpTO)
		if outTO.State != "failed" {
			t.Fatalf("timeout outcome = %+v, want failed", outTO)
		}
		resTO, _ := outTO.Result.(map[string]any)
		if got := toStringSlice(resTO["helper_session_ids"]); !slices.Equal(got, []string{"h-cp"}) {
			t.Errorf("timeout helper_session_ids = %v, want [h-cp]", got)
		}
		if got := toStringSlice(resTO["session_ids"]); !slices.Equal(got, []string{"h-cp", "h-disk"}) {
			t.Errorf("timeout session_ids = %v, want [h-cp h-disk]", got)
		}
		if resTO["transcript_dir"] != projTO {
			t.Errorf("timeout transcript_dir = %v, want %q", resTO["transcript_dir"], projTO)
		}
	})

	// Round-trip saveCheckpoint through JSON persistence to disk (4589.15).
	t.Run("checkpoint save round-trips helper_session_ids", func(t *testing.T) {
		p2 := newTestProc(t)
		p2.id = 42
		hx := &helperEnv{h: &auditHelpers{CLI: "claude"}}
		hx.noteSession("hs-2")
		hx.noteSession("hs-1")
		hx.restoreLimit(true, "You've hit your weekly limit")
		// Job 7: the id fakeRelay serves the gateway task's polls for.
		aj := &activeJob{id: 7, lane: laneGateway}
		runS := keepRun(10 * time.Minute)
		runS.id = 7
		runS.kind = "audit"
		runS.job = aj
		runS.claimed = &claimedJob{ID: 7, Kind: "audit", Input: inRaw, Timeout: 600, Lane: laneGateway}

		relay2 := &fakeRelay{
			starts: []any{gatewayTaskView{ID: "task_rt", Status: "running"}},
			polls:  []any{gatewayTaskView{ID: "task_rt", Status: "running"}},
		}
		relay2.serve(t)
		ctx, cancel := context.WithCancel(context.Background())
		aj.cancel = cancel
		go func() {
			for range 100 {
				p2.mu.Lock()
				ready := aj.handoff == handoffReady
				if ready {
					aj.handoff = handoffClaimed
					cancel()
				}
				p2.mu.Unlock()
				if ready {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		o := p2.runGatewayPoll(ctx, runS, agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit."}, &gatewayPollState{
			hx:        hx,
			work:      work,
			prompt:    "Audit.",
			result:    map[string]any{"cli": gatewayCLI},
			view:      &gatewayTaskView{ID: "task_rt", Status: "running"},
			startedAt: time.Now(),
		})
		if !o.handoff || aj.checkpoint == nil {
			t.Fatalf("expected handoff checkpoint, got outcome=%+v cp=%+v", o, aj.checkpoint)
		}
		if err := p2.writeGatewayCheckpoints([]gatewayCheckpoint{*aj.checkpoint}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(p2.handoffPath())
		if err != nil {
			t.Fatal(err)
		}
		var loaded []gatewayCheckpoint
		if err := json.Unmarshal(raw, &loaded); err != nil || len(loaded) != 1 {
			t.Fatalf("loaded=%+v err=%v", loaded, err)
		}
		if !slices.Equal(loaded[0].HelperSessionIDs, []string{"hs-1", "hs-2"}) {
			t.Fatalf("round-tripped HelperSessionIDs = %v, want [hs-1 hs-2]", loaded[0].HelperSessionIDs)
		}
		if !loaded[0].HelperLimitHit || loaded[0].HelperLimitMsg != "You've hit your weekly limit" {
			t.Fatalf("round-tripped HelperLimitHit=%v HelperLimitMsg=%q, want true and weekly limit message", loaded[0].HelperLimitHit, loaded[0].HelperLimitMsg)
		}
	})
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
