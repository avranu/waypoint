package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunJudgeStageStrictMatchingAndNoFailOpen(t *testing.T) {
	candidates := []panelLead{
		{Title: "Real boundary bug", Path: "a.go", Line: 10, Severity: "medium", Problem: "misses auth check"},
		{Title: "Nice refactor", Path: "b.go", Line: 20, Severity: "low", Problem: "could extract helper"},
		{Title: "Weak idea", Path: "c.go", Line: 25, Severity: "low", Problem: "speculative idea"},
		{Title: "Omitted candidate", Path: "d.go", Line: 30, Severity: "low", Problem: "omitted by judge"},
	}
	chk := panelCheck{
		Name:        "improve",
		Tier:        "propose_judge",
		JudgeModel:  "sonnet",
		JudgePrompt: "Apply senior reviewer merge bar.",
	}

	t.Run("exact & bracketed ID matching keeps approved, honors followup strictly, and counts omitted", func(t *testing.T) {
		var calledModel string
		e := &helperEnv{
			h: &auditHelpers{Model: "haiku"},
			execModel: func(_ context.Context, model, _ string, _ string, _ time.Duration) (json.RawMessage, float64, error) {
				calledModel = model
				return json.RawMessage(`{"decisions":[
					{"id":"[c1]","keep":true,"severity":"high","reason":"blocks merge","followup":false},
					{"id":"c2","keep":false,"severity":"low","reason":"nice to have","followup":true},
					{"id":"c3","keep":false,"severity":"low","reason":"too weak","followup":false}
				]}`), 0.012, nil
			},
		}
		kept, cut, omitted, jm, jres, err := e.runJudgeStage(context.Background(), chk, candidates)
		if err != nil {
			t.Fatalf("runJudgeStage: %v", err)
		}
		if calledModel != "sonnet" || jm != "sonnet" || jres.tokens.CostUSD != 0.012 || omitted != 1 {
			t.Fatalf("unexpected judge model/cost/omitted: called=%q jm=%q cost=%v omitted=%d", calledModel, jm, jres.tokens.CostUSD, omitted)
		}
		if len(kept) != 1 || kept[0].Title != "Real boundary bug" || kept[0].Severity != "high" {
			t.Fatalf("unexpected kept leads: %+v", kept)
		}
		if len(cut) != 3 {
			t.Fatalf("expected 3 cut leads (1 followup + 1 rejected + 1 omitted), got %+v", cut)
		}
		if !strings.HasPrefix(cut[0].Why, "below merge bar (follow-up candidate):") {
			t.Fatalf("expected follow-up cut reason, got %q", cut[0].Why)
		}
		if !strings.HasPrefix(cut[1].Why, "judge rejected:") {
			t.Fatalf("expected strict judge rejected reason when followup=false on propose_judge, got %q", cut[1].Why)
		}
		if cut[2].Why != "judge omitted decision" {
			t.Fatalf("expected omitted cut reason, got %q", cut[2].Why)
		}
	})

	t.Run("judge error never fails open", func(t *testing.T) {
		e := &helperEnv{
			h: &auditHelpers{Model: "haiku"},
			execModel: func(_ context.Context, _ string, _ string, _ string, _ time.Duration) (json.RawMessage, float64, error) {
				return nil, 0.005, errors.New("provider timeout")
			},
		}
		kept, _, _, _, _, err := e.runJudgeStage(context.Background(), chk, candidates)
		if err == nil || len(kept) != 0 {
			t.Fatalf("expected judge error to fail cleanly without keeping leads, got kept=%+v err=%v", kept, err)
		}
	})

	t.Run("empty judge decisions JSON never silently drops all leads as pass", func(t *testing.T) {
		e := &helperEnv{
			h: &auditHelpers{Model: "haiku"},
			execModel: func(_ context.Context, _ string, _ string, _ string, _ time.Duration) (json.RawMessage, float64, error) {
				return json.RawMessage(`{"decisions":[]}`), 0.004, nil
			},
		}
		_, _, _, _, _, err := e.runJudgeStage(context.Background(), chk, candidates)
		if err == nil {
			t.Fatalf("expected empty judge decisions to error, got nil")
		}
	})
}

func TestAggregateCombinedEnforcesMaxFindingsAndDistinctCappedPrefix(t *testing.T) {
	in := []combined{
		{title: "Low 1", path: "a.go", line: 1, severity: "low", problem: "minor nit one in alpha", from: []string{"leftovers.1"}},
		{title: "High 1", path: "b.go", line: 10, severity: "high", problem: "nil pointer dereference in auth handler", from: []string{"quality.1"}},
		{title: "Medium 1", path: "c.go", line: 20, severity: "medium", problem: "missing error check on write", from: []string{"error_handling.1"}},
	}
	out, capped := aggregateCombined(in, 2, false)
	if len(out) != 2 {
		t.Fatalf("got %d findings, want 2", len(out))
	}
	if out[0].severity != "high" || out[1].severity != "medium" {
		t.Fatalf("expected worst-first ordering, got %+v", out)
	}
	why := capped["leftovers.1"]
	if !strings.HasPrefix(why, "capped by panel aggregator") || strings.HasPrefix(why, "confirmed") {
		t.Fatalf("expected capped lead why to use distinct capped prefix (not confirmed), got %q", why)
	}

	// Unmerged fallback (dedupe=true) collapses duplicates and boosts consensus.
	unm := []combined{
		{title: "Race 1", path: "b.go", line: 42, severity: "medium", problem: "concurrent unsynchronized write to shared pipeline map causes data race", from: []string{"quality.1"}},
		{title: "Race 2", path: "b.go", line: 44, severity: "high", problem: "concurrent unsynchronized write to shared pipeline map causes race", from: []string{"concurrency.1"}},
	}
	mergedOut, _ := aggregateCombined(unm, 5, true)
	if len(mergedOut) != 1 || mergedOut[0].severity != "high" || len(mergedOut[0].from) != 2 {
		t.Fatalf("expected dedupe=true to merge duplicates with max severity, got %+v", mergedOut)
	}
}

func TestPreflightBeforePushScansCommitHistoryAndIgnoresColorUI(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	// Force color.ui=always (H2) to verify our flags still produce clean diffs.
	runGit("config", "color.ui", "always")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "base.txt")
	runGit("commit", "-m", "initial")

	runGit("checkout", "-b", "feat/history-secret")
	// Commit 1 adds a secret.
	secretLine := "const tok = \"ghp_1234567890abcdef1234567890abcdef1234\"\n" // wp:allow-secret
	if err := os.WriteFile(filepath.Join(dir, "cfg.go"), []byte(secretLine), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "cfg.go")
	runGit("commit", "-m", "add config with secret")

	// Commit 2 deletes the secret (so net main...HEAD diff is clean!).
	if err := os.WriteFile(filepath.Join(dir, "cfg.go"), []byte("const tok = \"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "cfg.go")
	runGit("commit", "-m", "remove secret")

	origDir, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	// Calling preflightBeforePush against a fake server returning 404 (triggers local history scan)
	// must BLOCK because commit 1 still contains the secret in main..HEAD history!
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	c, err := newCLI(&strings.Builder{}, &strings.Builder{})
	if err != nil {
		t.Fatalf("newCLI: %v", err)
	}
	err = c.preflightBeforePush("WP", "owner/app", "feat/history-secret", "main", "main", "WP-1", "", "", nil)
	if err == nil || !strings.Contains(err.Error(), "pre-ship quality gate blocked before push") {
		t.Fatalf("expected commit-history secret scan to block commit-then-delete secret, got: %v", err)
	}
}

// A judge that leaves a candidate undecided must not send the ones it kept to
// the session unread: they still get their second read (audit 2467.1).
func TestPanelReadsKeptLeadsWhenTheJudgeOmitsACandidate(t *testing.T) {
	checks := []panelCheck{{Name: "improve", Ask: "propose", JudgePrompt: "merge bar", JudgeModel: "sonnet"}}
	var reads atomic.Int32
	env := &helperEnv{
		h:    &auditHelpers{Model: "haiku", Panel: checks},
		work: t.TempDir(),
		exec: func(_ context.Context, _, schema string, _ time.Duration) (json.RawMessage, float64, error) {
			if schema == panelLeadSchema {
				return json.RawMessage(`{"leads":[{"title":"Kept","path":"","line":0,"severity":"high","problem":"p1"},{"title":"Skipped","path":"","line":0,"severity":"high","problem":"p2"}]}`), 0.001, nil
			}
			reads.Add(1)
			return json.RawMessage(`{"verdict":"refuted","evidence":"the code says otherwise","severity":"high","title":"","path":"","line":0,"problem":""}`), 0.001, nil
		},
		execModel: func(context.Context, string, string, string, time.Duration) (json.RawMessage, float64, error) {
			return json.RawMessage(`{"decisions":[{"id":"c1","keep":true,"severity":"high","reason":"r","followup":false}]}`), 0.001, nil
		},
		run: &jobRun{out: newLogSink()},
	}
	pj := &panelJob{}
	env.panelWork(context.Background(), pj, "diff", nil, checks, nil)
	if n := reads.Load(); n != 1 {
		t.Fatalf("second reads = %d, want 1 (the kept candidate)", n)
	}
	if len(pj.leads) != 0 {
		t.Fatalf("a lead the second read refuted must not reach the session, got %+v", pj.leads)
	}
	if r := pj.runs[0]; r.State != "partial" || len(r.Cut) != 2 {
		t.Fatalf("run = %+v, want partial with both candidates cut", r)
	}
}

// The pre-push scan reads exactly the commits the push uploads: a local
// parent's unpushed ones too (audit 2467.3), none origin has already, and a
// later commit's allow marker clears an unpushed one (audit 2467.10). An old
// git without remerge diffs still scans (audit 2467.11).
func TestPreflightBeforePushScansWhatThePushUploads(t *testing.T) {
	origin := t.TempDir()
	gitOut(t, origin, "init", "-q", "--bare", "-b", "main")
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		gitOut(t, dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	}
	commit := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", name)
		git("commit", "-qm", "write "+name)
	}
	git("init", "-q", "-b", "main")
	git("remote", "add", "origin", origin)
	commit("base.txt", "hello\n")
	git("push", "-q", "origin", "main")

	t.Chdir(dir)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	c, err := newCLI(&strings.Builder{}, &strings.Builder{})
	if err != nil {
		t.Fatalf("newCLI: %v", err)
	}
	scan := func(branch string) error {
		return c.preflightBeforePush("WP", "owner/app", branch, "main", "origin/main", "WP-1", "", "", nil)
	}
	blocked := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "potential credential leak")
	}
	const token = "ghp_" + "1234567890abcdef1234567890abcdef1234"

	// The parent is pushed, then gets a local commit with a token the child
	// removes again.
	git("checkout", "-qb", "parent")
	commit("parent.go", "package p\n")
	git("push", "-q", "origin", "parent")
	commit("cfg.go", "const tok = \""+token+"\"\n")
	git("checkout", "-qb", "child")
	commit("cfg.go", "const tok = \"\"\n")
	if err := scan("child"); !blocked(err) {
		t.Fatalf("a local parent's unpushed secret goes up with the child's push, got: %v", err)
	}

	// Once origin has the commit, it no longer blocks a later ship.
	git("push", "-q", "origin", "child")
	commit("more.go", "package p\n")
	if err := scan("child"); err != nil {
		t.Fatalf("a commit origin already has must not block: %v", err)
	}

	// A later commit's marker on the same value clears the unpushed commit.
	git("checkout", "-qb", "fixture", "main")
	commit("fix_test.go", "const tok = \""+token+"\"\n")
	if err := scan("fixture"); !blocked(err) {
		t.Fatalf("unmarked token: got %v", err)
	}
	commit("fix_test.go", "const tok = \""+token+"\" // wp:allow-secret\n")
	if err := scan("fixture"); err != nil {
		t.Fatalf("the marker added later must clear it: %v", err)
	}

	// A git older than 2.36 refuses --diff-merges=remerge.
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	old := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *--diff-merges=remerge*) echo \"fatal: unknown value for --diff-merges: remerge\" >&2; exit 128 ;; esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(old, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- a test's fake git
		t.Fatal(err)
	}
	t.Setenv("PATH", old+string(os.PathListSeparator)+os.Getenv("PATH"))
	git("checkout", "-qb", "oldgit", "main")
	commit("clean.go", "package p\n")
	if err := scan("oldgit"); err != nil {
		t.Fatalf("an older git must still ship a clean branch: %v", err)
	}
	commit("leak.go", "const tok = \""+token+"\"\n")
	if err := scan("oldgit"); !blocked(err) {
		t.Fatalf("an older git must still find a secret: %v", err)
	}
}

// The panel's cap leaves out low findings only: a confirmed medium or worse
// one past it would reach nobody (audit 2467.7).
func TestAggregateCombinedNeverCapsMediumOrWorse(t *testing.T) {
	in := []combined{
		{title: "L", path: "a.go", line: 1, severity: "low", problem: "a nit in the alpha loader", from: []string{"a.1"}},
		{title: "M1", path: "b.go", line: 1, severity: "medium", problem: "writes are dropped on retry", from: []string{"b.1"}},
		{title: "M2", path: "c.go", line: 1, severity: "medium", problem: "timezone offset ignored", from: []string{"c.1"}},
		{title: "H", path: "d.go", line: 1, severity: "high", problem: "token printed to logs", from: []string{"d.1"}},
	}
	for _, dedupe := range []bool{false, true} {
		out, capped := aggregateCombined(in, 2, dedupe)
		if len(out) != 3 || out[0].title != "H" || len(capped) != 1 || capped["a.1"] == "" {
			t.Errorf("dedupe=%v: kept %+v, capped %v; want the three medium or worse kept and the low one capped", dedupe, out, capped)
		}
	}
}

func TestPanelStageBudgetAndConcurrencyScaleForExpandedChecks(t *testing.T) {
	base := make([]panelCheck, 9)
	if got := panelStageBudget(base); got != helperPanelBudget {
		t.Fatalf("baseline budget = %v, want %v", got, helperPanelBudget)
	}
	if got := panelConcurrency(base); got != helperParallel {
		t.Fatalf("baseline concurrency = %d, want %d", got, helperParallel)
	}
	expanded := make([]panelCheck, 20)
	expanded[19].JudgePrompt = "Apply merge bar"
	if got := panelStageBudget(expanded); got <= helperPanelBudget || got > helperPanelBudgetMax {
		t.Fatalf("expanded budget = %v, want (%v, %v]", got, helperPanelBudget, helperPanelBudgetMax)
	}
	if got := panelConcurrency(expanded); got != helperParallelExpanded {
		t.Fatalf("expanded concurrency = %d, want %d", got, helperParallelExpanded)
	}
}

func TestSecondReadsVerifiesKeptLeadsOfPartialJudgeRun(t *testing.T) {
	var calls atomic.Int32
	env := &helperEnv{
		h: &auditHelpers{},
		exec: func(_ context.Context, prompt string, _ string, _ time.Duration) (json.RawMessage, float64, error) {
			calls.Add(1)
			if strings.Contains(prompt, "Keep me") {
				return json.RawMessage(`{"verdict":"confirmed","evidence":"verified at a.go:10","severity":"high","title":"Keep me","path":"a.go","line":10,"problem":"real issue"}`), 0.01, nil
			}
			return json.RawMessage(`{"verdict":"refuted","evidence":"false positive in b.go","severity":"low","title":"Refute me","path":"b.go","line":20,"problem":"not real"}`), 0.01, nil
		},
	}
	runs := []helperRun{
		{
			Check: "improve",
			State: "partial",
			Error: "judge omitted 1 of 3 candidate(s)",
			Leads: []panelLead{
				{ID: "improve.1", Severity: "high", Title: "Keep me", Path: "a.go", Line: 10, Problem: "real issue"},
				{ID: "improve.2", Severity: "medium", Title: "Refute me", Path: "b.go", Line: 20, Problem: "not real"},
			},
		},
	}
	env.secondReads(context.Background(), runs)
	if calls.Load() != 2 {
		t.Fatalf("expected secondReads to verify both leads of partial run, got %d call(s)", calls.Load())
	}
	if len(runs[0].Leads) != 1 || !runs[0].Leads[0].Confirmed || runs[0].Leads[0].Title != "Keep me" {
		t.Fatalf("expected only confirmed lead kept after secondReads, got %+v", runs[0].Leads)
	}
	if len(runs[0].Cut) != 1 || !strings.HasPrefix(runs[0].Cut[0].Why, cutRefuted) {
		t.Fatalf("expected refuted lead moved to Cut, got %+v", runs[0].Cut)
	}
}
