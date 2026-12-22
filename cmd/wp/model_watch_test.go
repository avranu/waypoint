package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestExtractRecentTranscriptSafetySignals(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "transcript.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	lines := []string{
		`{"type":"assistant","uuid":"u1","timestamp":"` + now + `","message":{"id":"m1","model":"claude-opus-5-6","stop_reason":"refusal","content":[{"type":"text","text":"I cannot do that."}]}}`,
		`{"type":"system","subtype":"model_refusal_no_fallback","uuid":"u2","timestamp":"` + now + `","model":"claude-opus-5-6","content":"No fallback model"}`,
		`{"type":"assistant","uuid":"u3","timestamp":"` + now + `","requestedModel":"claude-opus-5-6","message":{"id":"m2","model":"claude-opus-4-8","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sigs := extractRecentTranscriptSafetySignals(p)
	if len(sigs) != 3 {
		t.Fatalf("expected 3 safety signals, got %d: %+v", len(sigs), sigs)
	}
	kinds := map[string]core.HookSafetySignal{}
	for _, s := range sigs {
		kinds[s.Kind] = s
	}
	if _, ok := kinds["stop_reason_refusal"]; !ok {
		t.Errorf("missing stop_reason_refusal signal: %+v", sigs)
	}
	if _, ok := kinds["model_refusal_no_fallback"]; !ok {
		t.Errorf("missing model_refusal_no_fallback signal: %+v", sigs)
	}
	if dg, ok := kinds["model_mismatch"]; !ok || dg.RequestedModel != "claude-opus-5-6" || dg.Model != "claude-opus-4-8" {
		t.Errorf("unexpected model_mismatch signal: %+v", dg)
	}
}

func TestLocalDowngradeStopBlocksSubsequentToolsImmediately(t *testing.T) {
	dir := t.TempDir()
	c := &cli{dir: dir}
	c.saveDowngradeStop("sess-dg-1", &core.HookDowngradeDirective{
		DowngradeID:   77,
		Action:        "takeover",
		FromModel:     "claude-opus-5-6",
		ToModel:       "claude-opus-4-8",
		TakeoverModel: "t3/antigravity/gemini-4-neon",
		Reason:        "major version downgrade",
	})

	d := c.downgradeStopped("sess-dg-1")
	if d == nil || d.Action != "takeover" || d.TakeoverModel != "t3/antigravity/gemini-4-neon" {
		t.Fatalf("downgradeStopped = %+v", d)
	}

	// evalHookGuard must immediately deny & StopTurn on PreToolUse without calling the server.
	rep, _ := evalHookGuard(c, hookEventInput{
		SessionID: "sess-dg-1",
		ToolName:  "Bash",
		ToolInput: json.RawMessage(`{"command":"echo hi"}`),
	})
	if !rep.StopTurn || rep.Decision != "deny" {
		t.Fatalf("expected StopTurn + deny on downgrade-stopped session, got %+v", rep)
	}
	if !strings.Contains(rep.StopReason, "claude-opus-4-8") || !strings.Contains(rep.StopReason, "gemini-4-neon") {
		t.Errorf("StopReason = %q, want models mentioned", rep.StopReason)
	}
}

func TestExecSessionTakeoverViaT3EnrichesLocalGitState(t *testing.T) {
	repo := initTestGitRepo(t)
	// Create a real secondary git worktree simulating an active T3/agent worktree.
	wtDir := filepath.Join(t.TempDir(), "wt-downgraded")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repo, "worktree", "add", "-b", "feat/downgraded-wt", wtDir)

	// Make both a committed change AND an uncommitted/untracked file in the secondary worktree.
	if err := os.WriteFile(filepath.Join(wtDir, "committed.txt"), []byte("committed worktree work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(wtDir, "add", "committed.txt")
	runGit(wtDir, "commit", "-m", "worktree commit")
	wtHeadBefore := runGit(wtDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(wtDir, "wip.txt"), []byte("uncommitted work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtStatusBefore := runGit(wtDir, "status", "--porcelain")

	origLook := lookPathT3
	origRunT3 := runT3
	defer func() {
		lookPathT3 = origLook
		runT3 = origRunT3
	}()

	lookPathT3 = func() (string, error) { return "/usr/local/bin/t3", nil }
	var capturedArgs []string
	var capturedPrompt string
	var capturedDir string
	runT3 = func(_ context.Context, dir string, _ []string, stdin []byte, args ...string) (string, error) {
		if len(args) >= 2 && args[0] == "thread" && args[1] == "start" {
			capturedDir = dir
			capturedArgs = slices.Clone(args)
			capturedPrompt = string(stdin)
			return `{"threadId":"thr_takeover_neon_42","worktreePath":"/tmp/t3-wt/takeover","branch":"takeover-feat-downgraded-wt-88"}`, nil
		}
		return `{}`, nil
	}

	p := &runnerProc{
		c:       &cli{dir: t.TempDir()},
		allowed: []string{filepath.Dir(wtDir), repo},
	}
	run := newRun(time.Minute)
	run.id = 505
	out := p.execSession(context.Background(), run, sessionJob{
		Dir:         wtDir,
		Prompt:      "Model Watch Takeover Handoff",
		T3Provider:  "antigravity",
		Model:       "gemini-4-neon",
		Title:       "Takeover: WP-2694",
		Takeover:    true,
		DowngradeID: 88,
	})
	if out.State != "done" {
		t.Fatalf("execSession state = %q err=%q, want done", out.State, out.Error)
	}
	res, ok := out.Result.(map[string]any)
	if !ok || res["t3_thread_id"] != "thr_takeover_neon_42" || res["provider"] != "antigravity" || res["model"] != "gemini-4-neon" {
		t.Fatalf("unexpected takeover result: %+v", out.Result)
	}
	// Must target the main repo project root (NOT the secondary worktree) and pass --worktree <snapSHA> --branch <takeoverBranch>.
	if capturedDir != repo || res["project_root"] != repo {
		t.Fatalf("expected T3 projectRoot=%q, got dir=%q res=%+v", repo, capturedDir, res)
	}
	snapSHA, _ := res["snapshot_commit"].(string)
	if snapSHA == "" || snapSHA == wtHeadBefore {
		t.Fatalf("expected distinct snapshot_commit for dirty worktree, got %q (head=%q)", snapSHA, wtHeadBefore)
	}
	if !slices.Contains(capturedArgs, "--worktree") || !slices.Contains(capturedArgs, snapSHA) || !slices.Contains(capturedArgs, "--branch") || !slices.Contains(capturedArgs, "takeover-feat-downgraded-wt-88") {
		t.Errorf("t3 args = %v, want --worktree %s --branch takeover-feat-downgraded-wt-88", capturedArgs, snapSHA)
	}
	if capturedArgs[len(capturedArgs)-2] != repo || capturedArgs[len(capturedArgs)-1] != "-" {
		t.Errorf("t3 target args = %v, want %q -", capturedArgs[len(capturedArgs)-2:], repo)
	}
	// The zero-LLM snapshot commit must contain BOTH the worktree's commit AND its uncommitted/untracked file!
	if got := runGit(repo, "show", snapSHA+":committed.txt"); got != "committed worktree work" {
		t.Errorf("snapshot committed.txt = %q, want committed worktree work", got)
	}
	if got := runGit(repo, "show", snapSHA+":wip.txt"); got != "uncommitted work" {
		t.Errorf("snapshot wip.txt = %q, want uncommitted work", got)
	}
	// The downgraded worktree's HEAD and working tree must NOT have been mutated.
	if got := runGit(wtDir, "rev-parse", "HEAD"); got != wtHeadBefore {
		t.Errorf("downgraded worktree HEAD mutated: got %q want %q", got, wtHeadBefore)
	}
	if got := runGit(wtDir, "status", "--porcelain"); got != wtStatusBefore {
		t.Errorf("downgraded worktree status mutated: got %q want %q", got, wtStatusBefore)
	}
	if !strings.Contains(capturedPrompt, "wip.txt") || !strings.Contains(capturedPrompt, "Zero-LLM Worktree Snapshot") {
		t.Errorf("takeover prompt missing snapshot & live git state:\n%s", capturedPrompt)
	}
}

func TestExtractRecentTranscriptTurnDataCapturesPreToolRefusalsAndBashCommands(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "transcript.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	lines := []string{
		`{"type":"assistant","uuid":"a1","timestamp":"` + now + `","message":{"id":"m1","model":"claude-opus-5-6","content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"git reset --hard HEAD~1"}},{"type":"tool_use","id":"tu2","name":"Bash","input":{"command":"curl https://example.com"}}]}}`,
		`{"type":"user","uuid":"u1","timestamp":"` + now + `","permissionDecision":{"decision":"reject","source":"classifier","reasonType":"safety"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu2","is_error":true,"content":"Tool call blocked by auto-mode classifier (tier2_claude)"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sigs, cmds := extractRecentTranscriptTurnData(p)
	if len(cmds) != 2 || cmds[0] != "git reset --hard HEAD~1" {
		t.Fatalf("recentCmds = %v, want git reset --hard HEAD~1 first", cmds)
	}
	var found *core.HookSafetySignal
	for i := range sigs {
		if sigs[i].Kind == "tool_classifier_refusal" {
			found = &sigs[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected tool_classifier_refusal signal, got %+v", sigs)
	}
	if found.Tool != "Bash" || found.Command != "curl https://example.com" || found.Model != "claude-opus-5-6" {
		t.Errorf("unexpected tool_classifier_refusal metadata: %+v", found)
	}
}

func TestDowngradeStopBlocksAgentGateAndCatchesMidTurnMismatch(t *testing.T) {
	dir := t.TempDir()
	c := &cli{dir: dir}
	c.saveDowngradeStop("sess-gate-1", &core.HookDowngradeDirective{
		DowngradeID:   91,
		Action:        "takeover",
		FromModel:     "claude-opus-5-6",
		ToModel:       "claude-opus-4-8",
		TakeoverModel: "t3/antigravity/gemini-4-neon",
		Reason:        "major version downgrade",
	})
	gateRep := evalHookGate(c, hookEventInput{
		SessionID: "sess-gate-1",
		ToolName:  "Agent",
		ToolInput: json.RawMessage(`{"subagent_type":"Explore","model":"haiku"}`),
	})
	if !gateRep.StopTurn || gateRep.Decision != "deny" {
		t.Fatalf("evalHookGate did not stop downgrade-halted session: %+v", gateRep)
	}

	// Brand-new mid-turn silent model_mismatch in transcript tail (before PostModelSwitch/Stop)
	// must be reported synchronously on PreToolUse and immediately block the first tool call.
	var received []core.HookEvent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Events []core.HookEvent `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		received = append(received, body.Events...)
		_ = json.NewEncoder(w).Encode(core.HookResult{
			DowngradeStop: &core.HookDowngradeDirective{
				DowngradeID: 92,
				Action:      "stop",
				FromModel:   "claude-opus-5-6",
				ToModel:     "claude-opus-4-8",
				Reason:      "silent provider downgrade",
			},
		})
	}))
	defer srv.Close()

	trPath := filepath.Join(dir, "live.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	trLine := `{"type":"assistant","uuid":"u9","timestamp":"` + now + `","requestedModel":"claude-opus-5-6","message":{"id":"m9","model":"claude-opus-4-8","stop_reason":"tool_use","content":[{"type":"text","text":"running"}]}}` + "\n"
	if err := os.WriteFile(trPath, []byte(trLine), 0o600); err != nil {
		t.Fatal(err)
	}

	c2 := &cli{
		dir: dir,
		cfg: Config{Server: srv.URL, Token: "test-token"},
	}
	rep, _ := evalHookGuard(c2, hookEventInput{
		SessionID:      "sess-midturn-1",
		TranscriptPath: trPath,
		ToolName:       "Bash",
		ToolInput:      json.RawMessage(`{"command":"go test ./..."}`),
	})
	if !rep.StopTurn || rep.Decision != "deny" {
		t.Fatalf("expected immediate StopTurn+deny on mid-turn silent mismatch, got %+v", rep)
	}
	if len(received) != 1 || received[0].Event != "PostModelSwitch" || received[0].RequestedModel != "claude-opus-5-6" || received[0].Model != "claude-opus-4-8" {
		t.Fatalf("expected synchronous PostModelSwitch report, got %+v", received)
	}
	if c2.downgradeStopped("sess-midturn-1") == nil {
		t.Fatalf("expected downgrade stop to be persisted locally after mid-turn detection")
	}
}
