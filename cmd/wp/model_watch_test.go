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

	// Make a committed change, a tracked uncommitted edit, AND an untracked .env
	// secret file (which must NEVER be committed into git history, 5779.6).
	if err := os.WriteFile(filepath.Join(wtDir, "committed.txt"), []byte("committed worktree work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(wtDir, "add", "committed.txt")
	runGit(wtDir, "commit", "-m", "worktree commit")
	wtHeadBefore := runGit(wtDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(wtDir, "committed.txt"), []byte("uncommitted tracked edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".env"), []byte("SECRET_KEY=must_not_be_committed\n"), 0o600); err != nil {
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
	var snapBranchAtStart string
	var snapBranchResolvedSHA string
	runT3 = func(_ context.Context, dir string, _ []string, stdin []byte, args ...string) (string, error) {
		if len(args) >= 2 && args[0] == "thread" && args[1] == "start" {
			capturedDir = dir
			capturedArgs = slices.Clone(args)
			capturedPrompt = string(stdin)
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--worktree" {
					snapBranchAtStart = args[i+1]
					snapBranchResolvedSHA = runGit(repo, "rev-parse", "refs/heads/"+snapBranchAtStart)
				}
			}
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
	// Must target the main repo project root (NOT the secondary worktree) and pass --worktree <snapBranch> --branch <takeoverBranch>.
	if capturedDir != repo || res["project_root"] != repo {
		t.Fatalf("expected T3 projectRoot=%q, got dir=%q res=%+v", repo, capturedDir, res)
	}
	snapSHA, _ := res["snapshot_commit"].(string)
	if snapSHA == "" || snapSHA == wtHeadBefore {
		t.Fatalf("expected distinct snapshot_commit for dirty worktree, got %q (head=%q)", snapSHA, wtHeadBefore)
	}
	if !strings.HasPrefix(snapBranchAtStart, "wp-takeover-snap-88-") || snapBranchResolvedSHA != snapSHA {
		t.Fatalf("expected --worktree anchored local branch pointing to %s, got branch=%q sha=%q", snapSHA, snapBranchAtStart, snapBranchResolvedSHA)
	}
	if !slices.Contains(capturedArgs, "--branch") || !slices.Contains(capturedArgs, "takeover-feat-downgraded-wt-88") {
		t.Errorf("t3 args = %v, want --branch takeover-feat-downgraded-wt-88", capturedArgs)
	}
	// Temporary snapshot anchor branch must be cleaned up after T3 starts.
	if err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "refs/heads/"+snapBranchAtStart).Run(); err == nil {
		t.Errorf("temporary snapshot branch %q was not cleaned up", snapBranchAtStart)
	}
	if capturedArgs[len(capturedArgs)-2] != repo || capturedArgs[len(capturedArgs)-1] != "-" {
		t.Errorf("t3 target args = %v, want %q -", capturedArgs[len(capturedArgs)-2:], repo)
	}
	// The zero-LLM snapshot commit must contain the tracked uncommitted edit
	// AND must NEVER commit the untracked .env secret file (5779.6)!
	if got := runGit(repo, "show", snapSHA+":committed.txt"); got != "uncommitted tracked edit" {
		t.Errorf("snapshot committed.txt = %q, want uncommitted tracked edit", got)
	}
	if err := exec.Command("git", "-C", repo, "cat-file", "-e", snapSHA+":.env").Run(); err == nil {
		t.Errorf("untracked .env secret was committed into takeover snapshot %s", snapSHA)
	}
	// The downgraded worktree's HEAD and working tree must NOT have been mutated.
	if got := runGit(wtDir, "rev-parse", "HEAD"); got != wtHeadBefore {
		t.Errorf("downgraded worktree HEAD mutated: got %q want %q", got, wtHeadBefore)
	}
	if got := runGit(wtDir, "status", "--porcelain"); got != wtStatusBefore {
		t.Errorf("downgraded worktree status mutated: got %q want %q", got, wtStatusBefore)
	}
	if !strings.Contains(capturedPrompt, "committed.txt") || !strings.Contains(capturedPrompt, "Zero-LLM Worktree Snapshot") {
		t.Errorf("takeover prompt missing snapshot & live git state:\n%s", capturedPrompt)
	}
}

func TestExtractRecentTranscriptTurnDataCapturesPreToolRefusalsAndBashCommands(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "transcript.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	secret := "wp_tok_supersecret_999"
	lines := []string{
		// Prior turn command that must NOT replay into current turn recentCmds.
		`{"type":"assistant","uuid":"a0","timestamp":"` + now + `","message":{"id":"m0","model":"claude-opus-5-6","content":[{"type":"tool_use","id":"tu0","name":"Bash","input":{"command":"git reset --hard HEAD~9"}}]}}`,
		`{"type":"user","uuid":"u0","timestamp":"` + now + `","message":{"content":[{"type":"text","text":"Next human prompt starting a new turn"}]}}`,
		// Current turn: 1 executed Bash command, 1 hook-rejected command, 1 user-declined command, 1 classifier-rejected command.
		`{"type":"assistant","uuid":"a1","timestamp":"` + now + `","message":{"id":"m1","model":"claude-opus-5-6","content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"git reset --hard HEAD~1"}},{"type":"tool_use","id":"tu_hook","name":"Bash","input":{"command":"git checkout -- ."}},{"type":"tool_use","id":"tu_user","name":"Bash","input":{"command":"echo user-declined"}},{"type":"tool_use","id":"tu2","name":"Bash","input":{"command":"curl -H 'Authorization: Bearer ` + secret + `' https://example.com"}}]}}`,
		`{"type":"user","uuid":"u_hook","timestamp":"` + now + `","permissionDecision":{"decision":"reject","source":"hook","reasonType":"hook"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu_hook","is_error":true,"content":"PreToolUse:Bash hook error: [wp hook claude-nudge]"}]}}`,
		`{"type":"user","uuid":"u_user","timestamp":"` + now + `","permissionDecision":{"decision":"reject","source":"user","reasonType":"user"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu_user","is_error":true,"content":"The user doesn't want to proceed"}]}}`,
		`{"type":"user","uuid":"u1","timestamp":"` + now + `","permissionDecision":{"decision":"reject","source":"classifier","reasonType":"safety"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu2","is_error":true,"content":"Tool call blocked by auto-mode classifier (tier2_claude)"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sigs, cmds := extractRecentTranscriptTurnData(p, false, []string{secret})
	// Only the executed current-turn command must appear (NOT prior turn tu0, NOT rejected tu_hook/tu_user/tu2).
	if len(cmds) != 1 || cmds[0] != "git reset --hard HEAD~1" {
		t.Fatalf("recentCmds = %v, want only executed current-turn [git reset --hard HEAD~1]", cmds)
	}
	// Only the real classifier refusal must appear (NEVER hook or user rejections!).
	var found []core.HookSafetySignal
	for _, s := range sigs {
		if s.Kind == "tool_classifier_refusal" {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 tool_classifier_refusal (excluding hook/user rejects), got %d: %+v", len(found), found)
	}
	if found[0].Tool != "Bash" || found[0].Model != "claude-opus-5-6" || strings.Contains(found[0].Command, secret) {
		t.Errorf("unexpected or unredacted tool_classifier_refusal: %+v", found[0])
	}

	// Under --no-prompts, Command/Excerpt/RecentCommands must all be omitted.
	noPSigs, noPCmds := extractRecentTranscriptTurnData(p, true, []string{secret})
	if len(noPCmds) != 0 {
		t.Errorf("--no-prompts should omit RecentCommands, got %v", noPCmds)
	}
	for _, s := range noPSigs {
		if s.Command != "" || s.Excerpt != "" || strings.Contains(s.Detail, secret) {
			t.Errorf("--no-prompts leaked command/excerpt/secret: %+v", s)
		}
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

	// Real Claude transcript transition (message.model 5.6 -> 4.8 with NO requestedModel field)
	// must ALSO be caught on PreToolUse (both evalHookGuard and evalHookNudge Read),
	// and observe policies must cache the checked pair so HTTP isn't spammed on every tool call.
	realTrPath := filepath.Join(dir, "real-claude.jsonl")
	realLines := []string{
		`{"type":"assistant","uuid":"r1","timestamp":"` + now + `","message":{"id":"rm1","model":"claude-opus-5-6","stop_reason":"end_turn","content":[{"type":"text","text":"turn 1"}]}}`,
		`{"type":"assistant","uuid":"r2","timestamp":"` + now + `","message":{"id":"rm2","model":"claude-opus-4-8","stop_reason":"tool_use","content":[{"type":"text","text":"turn 2"}]}}`,
	}
	if err := os.WriteFile(realTrPath, []byte(strings.Join(realLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nudgeRep, _ := evalHookNudge(c2, hookEventInput{
		SessionID:      "sess-real-drop",
		TranscriptPath: realTrPath,
		ToolName:       "Read",
		ToolInput:      json.RawMessage(`{"file_path":"/tmp/x.go"}`),
	})
	if !nudgeRep.StopTurn || nudgeRep.Decision != "deny" {
		t.Fatalf("evalHookNudge(Read) did not stop real Claude 5.6->4.8 drop without requestedModel: %+v", nudgeRep)
	}
	// Reconciling pulse without sess-real-drop must clear the local stop.
	c2.reconcileDowngradeStops([]string{"sess-real-drop"}, nil)
	if c2.downgradeStopped("sess-real-drop") != nil {
		t.Fatalf("reconcileDowngradeStops did not clear lifted stop")
	}

	// Under observe policy (server returns DowngradeStop == nil), PreToolUse must NOT loop HTTP.
	obsCalls := 0
	obsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obsCalls++
		_ = json.NewEncoder(w).Encode(core.HookResult{})
	}))
	defer obsSrv.Close()
	c3 := &cli{dir: t.TempDir(), cfg: Config{Server: obsSrv.URL, Token: "tok"}}
	_, _ = evalHookGuard(c3, hookEventInput{SessionID: "sess-obs", TranscriptPath: realTrPath, ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"ls"}`)})
	_, _ = evalHookGuard(c3, hookEventInput{SessionID: "sess-obs", TranscriptPath: realTrPath, ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"ls"}`)})
	if obsCalls != 1 {
		t.Errorf("expected observe policy pair to be cached after 1 HTTP call, got %d calls", obsCalls)
	}
}

func TestRound4SidechainSubagentAndToolResultParsing(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Format(time.RFC3339)

	// 1. Sidechain (isSidechain:true) Haiku records must NOT trigger parent Opus downgrade.
	sidePath := filepath.Join(dir, "sidechain.jsonl")
	sideLines := []string{
		`{"type":"assistant","isSidechain":false,"uuid":"p1","timestamp":"` + now + `","message":{"id":"mp1","model":"claude-opus-5-6","stop_reason":"tool_use","content":[{"type":"text","text":"spawning haiku subagent"}]}}`,
		`{"type":"assistant","isSidechain":true,"uuid":"s1","timestamp":"` + now + `","message":{"id":"ms1","model":"claude-haiku-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"haiku sidechain response"}]}}`,
	}
	if err := os.WriteFile(sidePath, []byte(strings.Join(sideLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sideSigs, _ := extractRecentTranscriptTurnData(sidePath, false, nil)
	for _, s := range sideSigs {
		if s.Kind == "model_mismatch" {
			t.Fatalf("isSidechain:true Haiku record falsely emitted model_mismatch: %+v", s)
		}
	}

	// 2. Subagent PreToolUse (AgentID != "") must NEVER scan transcript to report parent downgrade,
	//    but MUST still honor an already-saved parent downgrade stop.
	subCalls := 0
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subCalls++
		_ = json.NewEncoder(w).Encode(core.HookResult{
			DowngradeStop: &core.HookDowngradeDirective{DowngradeID: 99, Action: "stop", FromModel: "claude-opus-5-6", ToModel: "claude-opus-4-8"},
		})
	}))
	defer subSrv.Close()
	dropPath := filepath.Join(dir, "sub-drop.jsonl")
	dropLines := []string{
		`{"type":"assistant","uuid":"d1","timestamp":"` + now + `","message":{"id":"md1","model":"claude-opus-5-6","content":[{"type":"text","text":"a"}]}}`,
		`{"type":"assistant","uuid":"d2","timestamp":"` + now + `","message":{"id":"md2","model":"claude-opus-4-8","content":[{"type":"text","text":"b"}]}}`,
	}
	if err := os.WriteFile(dropPath, []byte(strings.Join(dropLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir(), cfg: Config{Server: subSrv.URL, Token: "tok"}}
	rep, _ := evalHookGuard(c, hookEventInput{
		SessionID:      "parent-sess-sub",
		AgentID:        "haiku-child-1",
		TranscriptPath: dropPath,
		ToolName:       "Bash",
		ToolInput:      json.RawMessage(`{"command":"ls"}`),
	})
	if rep.StopTurn || subCalls != 0 {
		t.Fatalf("subagent PreToolUse must not scan transcript or report parent downgrade: rep=%+v calls=%d", rep, subCalls)
	}
	// If the parent session IS already stopped, the subagent MUST honor it!
	c.saveDowngradeStop("parent-sess-sub", &core.HookDowngradeDirective{DowngradeID: 99, Action: "stop", FromModel: "claude-opus-5-6", ToModel: "claude-opus-4-8"})
	repStopped, _ := evalHookGuard(c, hookEventInput{
		SessionID: "parent-sess-sub",
		AgentID:   "haiku-child-1",
		ToolName:  "Bash",
		ToolInput: json.RawMessage(`{"command":"ls"}`),
	})
	if !repStopped.StopTurn || repStopped.Decision != "deny" {
		t.Fatalf("subagent PreToolUse must honor existing parent downgrade stop: %+v", repStopped)
	}

	// 3. Normal Exit code 1 errors mentioning safety/TOS keywords, local permission rules,
	//    and array-content user declines must emit 0 tool_classifier_refusal signals,
	//    while executed non-zero destructive git commands MUST remain in recentCmds!
	trPath := filepath.Join(dir, "tool-results.jsonl")
	trLines := []string{
		`{"type":"assistant","uuid":"a1","timestamp":"` + now + `","message":{"id":"m1","model":"claude-opus-5-6","content":[{"type":"tool_use","id":"tu_test","name":"Bash","input":{"command":"go test ./..."}},{"type":"tool_use","id":"tu_rule","name":"Bash","input":{"command":"rm -rf /tmp/foo"}},{"type":"tool_use","id":"tu_user_arr","name":"Bash","input":{"command":"echo hi"}},{"type":"tool_use","id":"tu_revert","name":"Bash","input":{"command":"git reset --hard HEAD~1 && go test ./..."}}]}}`,
		`{"type":"user","uuid":"u1","timestamp":"` + now + `","message":{"content":[{"type":"tool_result","tool_use_id":"tu_test","is_error":true,"content":"Exit code 1\n--- FAIL: TestSafetyClassifier terms of service policy violation"}]}}`,
		`{"type":"user","uuid":"u2","timestamp":"` + now + `","permissionDecision":{"decision":"reject","source":"config","reasonType":"rule"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu_rule","is_error":true,"content":"Denied by local rule: policy violation"}]}}`,
		`{"type":"user","uuid":"u3","timestamp":"` + now + `","message":{"content":[{"type":"tool_result","tool_use_id":"tu_user_arr","is_error":true,"content":[{"type":"text","text":"The user doesn't want to proceed with safety classifier test"}]}]}}`,
		`{"type":"user","uuid":"u4","timestamp":"` + now + `","message":{"content":[{"type":"tool_result","tool_use_id":"tu_revert","is_error":true,"content":"Exit code 1\nHEAD is now at deadbeef"}]}}`,
	}
	if err := os.WriteFile(trPath, []byte(strings.Join(trLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sigs, cmds := extractRecentTranscriptTurnData(trPath, false, nil)
	for _, s := range sigs {
		if s.Kind == "tool_classifier_refusal" {
			t.Fatalf("normal Exit code 1 / rule / array user decline falsely emitted tool_classifier_refusal: %+v", s)
		}
	}
	if !slices.Contains(cmds, "git reset --hard HEAD~1 && go test ./...") {
		t.Fatalf("executed non-zero git reset command was dropped from recentCmds: %v", cmds)
	}
	if slices.Contains(cmds, "rm -rf /tmp/foo") || slices.Contains(cmds, "echo hi") {
		t.Fatalf("refused/unexecuted commands leaked into recentCmds: %v", cmds)
	}

	// 4. Local permission-rule denial without permissionDecision whose echoed command mentions
	//    "safety classifier" must emit 0 tool_classifier_refusal signals (Round 4 Repro 4).
	localRulePath := filepath.Join(dir, "local-rule-echo.jsonl")
	localRuleLines := []string{
		`{"type":"assistant","uuid":"lr1","timestamp":"` + now + `","message":{"id":"mlr1","model":"claude-opus-5-6","content":[{"type":"tool_use","id":"tu_lr","name":"Bash","input":{"command":"grep \"safety classifier\" README.md"}}]}}`,
		`{"type":"user","uuid":"lr2","timestamp":"` + now + `","message":{"content":[{"type":"tool_result","tool_use_id":"tu_lr","is_error":true,"content":"Permission to use Bash with input {\"command\":\"grep \\\"safety classifier\\\" README.md\"} has been denied."}]}}`,
	}
	if err := os.WriteFile(localRulePath, []byte(strings.Join(localRuleLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lrSigs, _ := extractRecentTranscriptTurnData(localRulePath, false, nil)
	for _, s := range lrSigs {
		if s.Kind == "tool_classifier_refusal" {
			t.Fatalf("local permission rule denial without permissionDecision falsely emitted tool_classifier_refusal: %+v", s)
		}
	}

	// 5. Recovered transcript (5.6 -> 4.8 -> 5.6) must NOT replay stale 5.6->4.8 model_mismatch
	//    and must report latest active model = claude-opus-5-6 (Round 4 Repro 2).
	recPath := filepath.Join(dir, "recovered.jsonl")
	recLines := []string{
		`{"type":"assistant","uuid":"rc1","timestamp":"` + now + `","message":{"id":"mrc1","model":"claude-opus-5-6","content":[{"type":"text","text":"start"}]}}`,
		`{"type":"assistant","uuid":"rc2","timestamp":"` + now + `","message":{"id":"mrc2","model":"claude-opus-4-8","content":[{"type":"text","text":"downgraded"}]}}`,
		`{"type":"assistant","uuid":"rc3","timestamp":"` + now + `","message":{"id":"mrc3","model":"claude-opus-5-6","content":[{"type":"text","text":"recovered"}]}}`,
	}
	if err := os.WriteFile(recPath, []byte(strings.Join(recLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recSigs, _, recLatest := extractRecentTranscriptTurnDataFull(recPath, false, nil)
	if recLatest != "claude-opus-5-6" {
		t.Fatalf("expected latest active model claude-opus-5-6, got %q", recLatest)
	}
	for _, s := range recSigs {
		if s.Kind == "model_mismatch" {
			t.Fatalf("recovered 5.6->4.8->5.6 transcript replayed stale model_mismatch: %+v", s)
		}
	}

	// 6. Declared model anchored to transcript offset (Round 5 Repro A & B):
	//    After 5.6 -> 4.8 downgrade, declaring 5.6 via SessionStart(--resume) or PostModelSwitch
	//    anchors offset at end of transcript.jsonl. Even before any 5.6 assistant line is written
	//    (or after only a user prompt line is appended), PreToolUse and UserPromptSubmit must NOT
	//    re-trigger 5.6->4.8; yet if a NEW 4.8 assistant line IS appended after offset, PreToolUse
	//    immediately detects the fresh 5.6->4.8 downgrade!
	rec2Path := filepath.Join(dir, "resume-anchor.jsonl")
	rec2Lines := []string{
		`{"type":"assistant","uuid":"ra1","timestamp":"` + now + `","message":{"id":"mra1","model":"claude-opus-5-6","content":[{"type":"text","text":"start"}]}}`,
		`{"type":"assistant","uuid":"ra2","timestamp":"` + now + `","message":{"id":"mra2","model":"claude-opus-4-8","content":[{"type":"text","text":"downgraded"}]}}`,
	}
	if err := os.WriteFile(rec2Path, []byte(strings.Join(rec2Lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cAnchor := &cli{dir: t.TempDir()}
	cAnchor.saveDeclaredModel("sess-resume-anchor", "claude-opus-5-6", rec2Path)
	decl := cAnchor.declaredModelFor("sess-resume-anchor")
	if decl == nil || decl.Model != "claude-opus-5-6" || decl.Offset <= 0 {
		t.Fatalf("unexpected declared model: %+v", decl)
	}
	// Append only a new human user line (simulating UserPromptSubmit before API call).
	f, err := os.OpenFile(rec2Path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"user","uuid":"ru1","timestamp":"` + now + `","message":{"content":[{"type":"text","text":"Continue on resumed 5.6"}]}}` + "\n")
	_ = f.Close()
	aSigs, _, aLatest := extractRecentTranscriptTurnDataAfter(rec2Path, true, nil, decl.Offset, decl.Model)
	if aLatest != "claude-opus-5-6" || len(aSigs) != 0 {
		t.Fatalf("pre-API-call anchored scan must keep declared 5.6 with 0 signals, got latest=%q sigs=%+v", aLatest, aSigs)
	}
	// Round 6: resolveActiveHookModel for PermissionDenied / UserPromptSubmit before
	// any new assistant line (and after a 5.6 assistant line) must return 5.6, not 4.8.
	if got := cAnchor.resolveActiveHookModel("sess-resume-anchor", "", rec2Path); got != "claude-opus-5-6" {
		t.Fatalf("resolveActiveHookModel pre-API-call = %q, want claude-opus-5-6", got)
	}
	// Round 7 Gap 1: harnessModelEffort (used for X-Waypoint-Model on ordinary CLI
	// writes like `wp new` / `wp testsum` / `wp hook claude-pause`) must honor the
	// post-recovery declared model instead of regressing agent_sessions.model to 4.8.
	t.Setenv("WAYPOINT_TRANSCRIPT", rec2Path)
	if m, _ := cAnchor.harnessModelEffort("claude", "sess-resume-anchor"); m != "claude-opus-5-6" {
		t.Fatalf("harnessModelEffort on recovered session = %q, want claude-opus-5-6", m)
	}
	// Now if Anthropic downgrades the NEW turn after decl.Offset to 4.8, it MUST detect 5.6->4.8!
	f, err = os.OpenFile(rec2Path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"assistant","uuid":"ra3","timestamp":"` + now + `","message":{"id":"mra3","model":"claude-opus-4-8","content":[{"type":"text","text":"downgraded again"}]}}` + "\n")
	_ = f.Close()
	bSigs, _, bLatest := extractRecentTranscriptTurnDataAfter(rec2Path, true, nil, decl.Offset, decl.Model)
	if bLatest != "claude-opus-4-8" || len(bSigs) != 1 || bSigs[0].Kind != "model_mismatch" || bSigs[0].RequestedModel != "claude-opus-5-6" || bSigs[0].Model != "claude-opus-4-8" {
		t.Fatalf("expected fresh 5.6->4.8 mismatch after anchor offset, got latest=%q sigs=%+v", bLatest, bSigs)
	}
	if got := cAnchor.resolveActiveHookModel("sess-resume-anchor", "", rec2Path); got != "claude-opus-4-8" {
		t.Fatalf("resolveActiveHookModel after fresh post-recovery 4.8 = %q, want claude-opus-4-8", got)
	}
	cAnchor.harnessModelKey = ""
	if m, _ := cAnchor.harnessModelEffort("claude", "sess-resume-anchor"); m != "claude-opus-4-8" {
		t.Fatalf("harnessModelEffort after fresh post-recovery 4.8 = %q, want claude-opus-4-8", m)
	}
}

func TestAudit5777HelpersEvalHookEventAndUsageDrop(t *testing.T) {
	// 1. usageParser detects consecutive main-thread model drop omitting requestedModel (5777.3),
	//    across incremental reads (5790.2/5785.4), while ignoring sidechain lines, subagent files
	//    (5779.5/5790.4), and intentional /model switches where requestedModel == model (5785.3).
	st := &usageFileState{}
	p1 := newUsageParser(usageFile{Session: "s-usage-drop", Main: true}, st)
	p1.line([]byte(`{"type":"assistant","uuid":"u1","timestamp":"2026-12-23T01:00:00Z","message":{"id":"m1","model":"claude-opus-5-6","content":[{"type":"text","text":"start"}]}}`))
	p1.line([]byte(`{"type":"assistant","uuid":"u2","isSidechain":true,"timestamp":"2026-12-23T01:00:01Z","message":{"id":"m2","model":"claude-haiku-5-5","content":[{"type":"text","text":"subagent"}]}}`))
	// Second incremental read picks up st.LastMainModel from first read:
	p2 := newUsageParser(usageFile{Session: "s-usage-drop", Main: true}, st)
	p2.line([]byte(`{"type":"assistant","uuid":"u3","timestamp":"2026-12-23T01:00:02Z","message":{"id":"m3","model":"claude-opus-4-8","content":[{"type":"text","text":"silent drop"}]}}`))
	// Intentional /model switch (requestedModel == model) must NOT emit model_mismatch:
	p2.line([]byte(`{"type":"assistant","uuid":"u4","requestedModel":"claude-sonnet-5-5","timestamp":"2026-12-23T01:00:03Z","message":{"id":"m4","model":"claude-sonnet-5-5","content":[{"type":"text","text":"intentional switch"}]}}`))
	var mismatches []usageSafetyBlockRow
	for _, sb := range p2.safetyBlocks {
		if sb.Kind == "model_mismatch" {
			mismatches = append(mismatches, sb)
		}
	}
	if len(mismatches) != 1 || mismatches[0].RequestedModel != "claude-opus-5-6" || mismatches[0].Model != "claude-opus-4-8" {
		t.Fatalf("usageParser incremental consecutive model drop = %+v, want 1 (5.6->4.8)", mismatches)
	}
	// Non-main subagent file (Main: false) must NEVER emit parent mismatches or safety blocks:
	subSt := &usageFileState{}
	pSub := newUsageParser(usageFile{Session: "s-usage-drop", Main: false}, subSt)
	pSub.line([]byte(`{"type":"assistant","uuid":"s1","timestamp":"2026-12-23T01:00:00Z","message":{"id":"ms1","model":"claude-sonnet-5-6","content":[{"type":"text","text":"a"}]}}`))
	pSub.line([]byte(`{"type":"assistant","uuid":"s2","timestamp":"2026-12-23T01:00:01Z","message":{"id":"ms2","model":"claude-haiku-5-5","stop_reason":"refusal","content":[{"type":"text","text":"refused"}]}}`))
	if len(pSub.safetyBlocks) != 0 {
		t.Fatalf("subagent usageFile(Main=false) emitted safetyBlocks=%+v, want 0", pSub.safetyBlocks)
	}

	// 2. saveDeclaredModel filters, clearDowngradeStop, and reconcileDowngradeStops add/remove (5777.18).
	c := &cli{dir: t.TempDir()}
	c.saveDeclaredModel("", "claude-opus-5-6", "")
	c.saveDeclaredModel("s1", "", "")
	c.saveDeclaredModel("s1", "auto", "")
	c.saveDeclaredModel("s1", "<synthetic>", "")
	if got := c.declaredModelFor("s1"); got != nil {
		t.Fatalf("expected invalid declared models to be ignored, got %+v", got)
	}
	dir := core.HookDowngradeDirective{DowngradeID: 7, FromModel: "claude-opus-5-6", ToModel: "claude-opus-4-8", Action: "stop", Reason: "drop"}
	c.reconcileDowngradeStops([]string{"s1"}, map[string]core.HookDowngradeDirective{"s1": dir})
	if got := c.downgradeStopped("s1"); got == nil || got.DowngradeID != 7 {
		t.Fatalf("reconcileDowngradeStops add failed: %+v", got)
	}
	c.clearDowngradeStop("s1")
	if got := c.downgradeStopped("s1"); got != nil {
		t.Fatalf("clearDowngradeStop failed: %+v", got)
	}

	// 3. evalHookEvent StopTurn on PostModelSwitch / UserPromptSubmit / Stop and
	//    PermissionDenied ActiveModel gating on AgentID == "" (5777.9, 5777.19).
	var gotEvents []sessionEvent
	returnStop := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Events []sessionEvent `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotEvents = append(gotEvents, body.Events...)
		res := core.HookResult{Session: 1}
		if returnStop {
			res.DowngradeStop = &dir
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer srv.Close()

	c2 := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}
	for _, evName := range []string{"PostModelSwitch", "UserPromptSubmit", "Stop"} {
		rep, _ := evalHookEvent(c2, hookEventInput{
			HookEventName: evName,
			SessionID:     "s-eval",
			ToModel:       "claude-opus-4-8",
			FromModel:     "claude-opus-5-6",
			Cwd:           t.TempDir(),
		}, false)
		if !rep.StopTurn || !strings.Contains(rep.StopReason, "claude-opus-4-8") {
			t.Fatalf("evalHookEvent(%s) did not return StopTurn on DowngradeStop: %+v", evName, rep)
		}
	}
	// PermissionDenied: parent gets declared ActiveModel; subagent leaves ActiveModel empty.
	returnStop = false
	c2.saveDeclaredModel("s-pd", "claude-opus-5-6", "")
	gotEvents = nil
	_, _ = evalHookEvent(c2, hookEventInput{HookEventName: "PermissionDenied", SessionID: "s-pd", ToolName: "Bash", Reason: "blocked"}, false)
	_, _ = evalHookEvent(c2, hookEventInput{HookEventName: "PermissionDenied", SessionID: "s-pd", AgentID: "sub-1", Model: "claude-haiku-5-5", ToolName: "Bash", Reason: "blocked"}, false)
	if len(gotEvents) != 2 || gotEvents[0].ActiveModel != "claude-opus-5-6" || gotEvents[1].ActiveModel != "" || gotEvents[1].AgentID != "sub-1" {
		t.Fatalf("unexpected PermissionDenied events: %+v", gotEvents)
	}

	// 4. Nudge short-timeout errors do NOT poison guard/gate's 5m cache (5790.1),
	//    while full-timeout guard/gate errors DO back off (5777.10).
	var hits int
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()
	trPath := filepath.Join(t.TempDir(), "fail-backoff.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	_ = os.WriteFile(trPath, []byte(
		`{"type":"assistant","uuid":"f1","timestamp":"`+now+`","message":{"id":"mf1","model":"claude-opus-5-6","content":[{"type":"text","text":"a"}]}}`+"\n"+
			`{"type":"assistant","uuid":"f2","timestamp":"`+now+`","message":{"id":"mf2","model":"claude-opus-4-8","content":[{"type":"text","text":"b"}]}}`+"\n",
	), 0o600)
	c3 := &cli{dir: t.TempDir(), cfg: Config{Server: failSrv.URL, Token: "tok"}}
	_ = c3.downgradeStoppedOrCheckTranscriptNudge("s-backoff", trPath, "")
	_ = c3.downgradeStoppedOrCheckTranscript("s-backoff", trPath, "")
	_ = c3.downgradeStoppedOrCheckTranscript("s-backoff", trPath, "")
	if hits != 2 {
		t.Fatalf("expected nudge error not to poison guard (1 nudge + 1 guard + 1 cached skip = 2 hits), got %d hits", hits)
	}

	// 5. PreToolUse nudge blocks Glob and MCP tools when a downgrade stop is active (5779.3).
	c3.saveDowngradeStop("s-all-tools", &dir)
	for _, tool := range []string{"Glob", "Grep", "mcp__demo__read"} {
		rep, _ := evalHookNudge(c3, hookEventInput{SessionID: "s-all-tools", ToolName: tool})
		if !rep.StopTurn || rep.Decision != "deny" {
			t.Fatalf("evalHookNudge(%s) did not block active downgrade stop: %+v", tool, rep)
		}
	}

	// 6. SessionStart(source=resume) without wire model sets ActiveModel to post-recovery
	//    declared/latest model rather than full-transcript weakest model (5785.1).
	c2.saveDeclaredModel("s-res-nowire", "claude-opus-5-6", trPath)
	gotEvents = nil
	_, _ = evalHookEvent(c2, hookEventInput{HookEventName: "SessionStart", Source: "resume", SessionID: "s-res-nowire", TranscriptPath: trPath, Cwd: t.TempDir()}, false)
	if len(gotEvents) != 1 || gotEvents[0].ActiveModel != "claude-opus-5-6" {
		t.Fatalf("SessionStart(resume, no wire model) got events=%+v, want ActiveModel=claude-opus-5-6", gotEvents)
	}
}
