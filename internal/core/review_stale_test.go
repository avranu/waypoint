package core

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// pushingLLM answers as scriptLLM does, and lands a push while it answers
// call number at.
type pushingLLM struct {
	*scriptLLM
	at, n int
	push  func()
}

func (l *pushingLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	if l.n++; l.n == l.at {
		l.push()
	}
	return l.scriptLLM.Complete(ctx, p, model, system, prompt, schema)
}

// A push that lands while the reviewer or the verifier runs leaves the old
// head neither a review nor a sign-off, whether or not anything was found.
func TestReviewOfAnOldHeadPostsNothing(t *testing.T) {
	const muse, mimo = "opencode/muse-spark-1.3-contributor-free", "opencode/mimo-v2.6-flash-free"
	for _, c := range []struct {
		name, answer string
		at           int
	}{
		{"nothing found", `{"findings":[]}`, 1},
		{"push during the review", oneFinding, 1},
		{"push during the check", oneFinding, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			pe := newPREnv(t, "github")
			chain, err := pe.s.taskChain(pe.ctx, "review")
			if err != nil {
				t.Fatal(err)
			}
			if err := pe.s.SetAITask(pe.ctx, pe.admin, "verify_review", chain[0].ProviderID, mimo, nil); err != nil {
				t.Fatal(err)
			}
			pe.fg.mu.Lock()
			pe.fg.files["app/login.go"] = "package app\n\nfunc Login() error {\n\tuser := find()\n\tif user != nil {\n\t\treturn errNoUser\n\t}\n\treturn nil\n}\n"
			pe.fg.mu.Unlock()
			pe.llm.answers[muse] = c.answer
			pe.llm.answers[mimo] = `{"verdicts":[{"n":1,"verdict":"keep","reason":"ok","line":0,"severity":"","claim":""}]}`
			l := &pushingLLM{scriptLLM: pe.llm, at: c.at, push: func() {
				if _, err := pe.s.db.W.Exec(`UPDATE pull_requests SET head_sha = 'bbbbbbb2222'`); err != nil {
					t.Error(err)
				}
			}}
			pe.s.LLM = l
			pe.pullHook("opened", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "aaaaaaa1111", State: "open"})
			done := pe.drain()
			if l.n < c.at {
				t.Fatalf("%d model calls, the push lands on call %d", l.n, c.at)
			}
			if len(done) != 1 || done[0].Status != "skipped" || !strings.Contains(done[0].Summary, "newer push (bbbbbbb") {
				t.Errorf("runs = %+v", done)
			}
			if len(pe.fg.reviews) != 0 || len(pe.fg.lines) != 0 || slices.ContainsFunc(pe.fg.reactions, func(r string) bool { return strings.Contains(r, "+1@") }) {
				t.Errorf("the old head was answered: reviews %v, lines %v, reactions %v", pe.fg.reviews, pe.fg.lines, pe.fg.reactions)
			}
		})
	}
}

// Only a section with nothing to read goes unreviewed: a binary file, or no
// change at all. A change of mode is read (it can make a file executable).
func TestTrivialFileDiffs(t *testing.T) {
	for _, c := range []struct {
		name, diff string
		trivial    bool
	}{
		{"text", "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -1 +1 @@\n-x\n+y\n", false},
		{"only a deleted line", "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -1,2 +1 @@\n x\n-y\n", false},
		{"mode only", "diff --git a/hook.sh b/hook.sh\nold mode 100644\nnew mode 100755\n", false},
		{"mode of a binary", "diff --git a/b b/b\nold mode 100644\nnew mode 100755\nindex 1..2\nBinary files a/b and b/b differ\n", false},
		{"empty new file", "diff --git a/a b/a\nnew file mode 100644\nindex 000..e69\n", false},
		{"empty deleted file", "diff --git a/a b/a\ndeleted file mode 100644\nindex e69..000\n", false},
		{"rename", "diff --git a/a b/b\nsimilarity index 100%\nrename from a\nrename to b\n", false},
		{"binary", "diff --git a/a.png b/a.png\nindex 1..2 100644\nBinary files a/a.png and b/a.png differ\n", true},
		{"new binary", "diff --git a/a.png b/a.png\nnew file mode 100644\nindex 0..2\nBinary files /dev/null and b/a.png differ\n", true},
		{"nothing", "diff --git a/a b/a\nindex 1..1 100644\n", true},
	} {
		fds := splitDiff(c.diff)
		if len(fds) != 1 || isTrivialFileDiff(fds[0]) != c.trivial {
			t.Errorf("%s: want trivial %v: %+v", c.name, c.trivial, fds)
		}
	}
}

// The parts of one review share everything up to the first chunk-specific
// section, so later parts read it from the prompt cache.
func TestReviewPromptPartsShareAPrefix(t *testing.T) {
	pr := &ForgePR{Title: "Fix it", Body: "why"}
	one := reviewPrompt(pr, "RULES", "FOCUS", "conversation one", "INTENT", "HISTORY", "churn one", reviewChunk{text: "diff one"}, 1, 2, strategyDiff, nil, 0)
	two := reviewPrompt(pr, "RULES", "FOCUS", "other talk", "INTENT", "HISTORY", "other churn", reviewChunk{text: "diff two", cut: true}, 2, 2, strategyDiff, nil, 0)
	n := 0
	for n < min(len(one), len(two)) && one[n] == two[n] {
		n++
	}
	for _, s := range []string{"RULES", "FOCUS", "INTENT", "HISTORY", promptLimit, promptEvidence} {
		if !strings.Contains(one[:n], s) {
			t.Errorf("%q isn't in the shared prefix:\n%s", s, one[:n])
		}
	}
}

// A reused run's later reads add to its row's counts and join its sessions.
func TestReusedHelperRunAddsItsMetrics(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "WP", "kanban")
	now := e.s.nowMS()
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh', 'github', 'https://github.com', ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := res.LastInsertId()
	res, err = e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat', 'done', 'grok', 'review-round:777', 'review', ?)`, p.ID, fid, e.admin.ID(), now)
	if err != nil {
		t.Fatal(err)
	}
	aid, _ := res.LastInsertId()
	record := func(r AuditHelperRun) AuditHelperRun {
		t.Helper()
		if err := e.s.write(e.ctx, e.admin, func(t *tx) error {
			return e.s.insertHelperRuns(e.ctx, t, aid, []AuditHelperRun{r}, true, now)
		}); err != nil {
			t.Fatal(err)
		}
		runs, err := e.s.helperRuns(e.ctx, aid)
		if err != nil || len(runs) != 1 {
			t.Fatalf("runs = %+v, %v", runs, err)
		}
		return runs[0]
	}
	r := AuditHelperRun{Check: "goals", State: "done", InputTokens: 100, OutputTokens: 10, CacheReadTokens: 50, CacheWrite5mTokens: 30, CacheWrite1hTokens: 20, LLMCalls: 2, DetSkipped: 1, Sessions: []string{"s1", " s1 ", ""}}
	first := record(r)
	if first.InputTokens != 100 || first.LLMCalls != 2 || !slices.Equal(first.Sessions, []string{"s1"}) {
		t.Errorf("first = %+v", first)
	}
	r.Reused, r.Row, r.Sessions = true, first.Row, []string{"s1", "s2"}
	got := record(r)
	if got.InputTokens != 200 || got.OutputTokens != 20 || got.CacheReadTokens != 100 || got.CacheWrite5mTokens != 60 || got.CacheWrite1hTokens != 40 || got.LLMCalls != 4 || got.DetSkipped != 2 || !slices.Equal(got.Sessions, []string{"s1", "s2"}) {
		t.Errorf("after the reuse = %+v", got)
	}
}

// The sweep ends a run whose pull request was superseded, and a running review
// of a head a push replaced, whose work it cancels; a current one stays.
func TestSkipStaleRuns(t *testing.T) {
	for _, c := range []struct {
		name, status, change, why string
	}{
		{"running, current", "running", `UPDATE pull_requests SET title = title`, ""},
		{"running, head moved", "running", `UPDATE pull_requests SET head_sha = 'bbbbbbb2222'`, "newer push (bbbbbbb"},
		{"running, superseded", "running", `UPDATE pull_requests SET superseded_at = 1`, "superseded"},
		{"queued, superseded", "queued", `UPDATE pull_requests SET superseded_at = 1`, "superseded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pe := newPREnv(t, "github")
			pe.pullHook("opened", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "aaaaaaa1111", State: "open"})
			runs := pe.runs()
			if len(runs) != 1 {
				t.Fatalf("runs = %+v", runs)
			}
			for _, q := range []string{`UPDATE bot_runs SET status = '` + c.status + `'`, c.change} {
				if _, err := pe.s.db.W.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			cancelled := false
			pe.s.botMu.Lock()
			pe.s.botCancels[runs[0].ID] = func() { cancelled = true }
			pe.s.botMu.Unlock()
			pe.s.skipStaleRuns(pe.ctx)
			r := pe.runs()[0]
			want := c.status
			if c.why != "" {
				want = "skipped"
			}
			if r.Status != want || !strings.Contains(r.Summary, c.why) {
				t.Errorf("run = %+v", r)
			}
			if cancelled != (c.why != "" && c.status == "running") {
				t.Errorf("cancelled = %v", cancelled)
			}
		})
	}
}
