package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// auditAnswer is a runner's structured answer.
func auditResult(summary string, findings ...map[string]any) map[string]any {
	list := []any{}
	for _, f := range findings {
		list = append(list, f)
	}
	return map[string]any{"structured": map[string]any{"summary": summary, "findings": list}, "answer": "(structured)"}
}

func (ae *agentEnv) audit(id int64) *CodeAudit {
	ae.t.Helper()
	ae.work()
	a, err := ae.s.GetAudit(ae.ctx, ae.admin, id)
	if err != nil {
		ae.t.Fatal(err)
	}
	return a
}

// A pull request's audit (WP-348): Grok reads the head read-only, against
// the base; its findings are kept worst first, posted on the pull request
// with a link back, and handed to Claude only when someone asks.
func TestAuditOfAPullRequest(t *testing.T) {
	ae := newAgentEnv(t)
	ae.prHook("opened", ForgePR{Number: 7, Title: "Export the board", Body: "Adds @sam's export. <script>", HeadRef: "export", HeadSHA: "abc1234def", HeadRepo: "me/app", Author: ae.admin.User.Username})
	pr := ae.pr(7)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{PRID: pr.ID, Via: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Target != "pr" || (a.Status != AuditQueued && a.Status != AuditRunning) || !a.PostComment || a.Fix || a.Instructions != DefaultAuditInstructions ||
		strings.Join(a.Models, ",") != "cursor/grok-4.7-medium" {
		t.Fatalf("audit = %+v", a)
	}
	ae.work()
	claim := ae.take()
	in := agentJobOf(t, claim)
	if claim.Kind != JobAudit || in.CLI != "cursor" || in.Model != "grok-4.7-medium" || !in.ReadOnly || in.Permission != AgentRead || in.Base != "abc1234def" ||
		in.DiffFrom != "main" || in.JSONSchema == "" || in.Branch != "" {
		t.Fatalf("job = %s %+v", claim.Kind, in)
	}
	for _, want := range []string{"me/app#7", "Export the board", "<untrusted>", DefaultAuditInstructions, "Change nothing"} {
		if !strings.Contains(in.Prompt, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, in.Prompt)
		}
	}
	if got := ae.audit(a.ID); got.Status != AuditRunning || got.JobID == nil || *got.JobID != claim.ID {
		t.Fatalf("running audit = %s job %v", got.Status, got.JobID)
	}
	ae.finish(claim.ID, "done", auditResult("Read the export.",
		map[string]any{"title": "A typo in a log line", "path": "internal/log.go", "line": "L9", "severity": "nit", "problem": "It says recieve."},
		map[string]any{"title": "Export skips the project check | anyone", "path": "./internal/api/export.go", "line": 42, "severity": "P1", "problem": "Any user exports any board.", "confirm": "GET /export?board=2 as a stranger"},
		map[string]any{"title": "Reads /etc", "path": "/etc/passwd", "line": 1, "severity": "critical", "problem": "x"},
	), "")
	got := ae.audit(a.ID)
	if got.Status != AuditDone || got.Model != "cursor/grok-4.7-medium" || got.Summary != "Read the export." || got.Counts.Total != 3 || got.Counts.Open != 3 {
		t.Fatalf("done audit = %s %q %q %+v (%s)", got.Status, got.Model, got.Summary, got.Counts, got.Error)
	}
	if got.RequestedBy == nil {
		t.Error("the audit doesn't say who asked")
	}
	if list, err := ae.s.ListAudits(ae.ctx, ae.admin, AuditFilter{}); err != nil || len(list) == 0 || list[0].RequestedBy == nil {
		t.Errorf("listed without who asked: %v", err)
	}
	f := got.Findings
	if f[0].Severity != "critical" || f[0].Path != "" || f[1].Severity != "high" || f[1].Path != "internal/api/export.go" || f[1].Line != 42 || f[1].ID != itoa64(a.ID)+".2" ||
		f[2].Severity != "low" || f[2].Line != 9 {
		t.Fatalf("findings = %+v", f)
	}
	if !strings.HasSuffix(f[1].URL, "/me/app/src/commit/abc1234def/internal/api/export.go#L42") {
		t.Errorf("finding url = %s", f[1].URL)
	}
	comments := ae.comments(7)
	if len(comments) != 1 {
		t.Fatalf("comments = %q", comments)
	}
	c := comments[0]
	for _, want := range []string{"<!-- waypoint-audit id=", "### Audit: 3 findings", `Export skips the project check \| anyone`, "`internal/api/export.go:42`",
		"/audits/" + itoa64(a.ID), "a model's claims"} {
		if !strings.Contains(c, want) {
			t.Errorf("the comment lacks %q:\n%s", want, c)
		}
	}
	if got.CommentURL == "" || got.FixIssue != "" {
		t.Errorf("comment %q fix %q", got.CommentURL, got.FixIssue)
	}
	ns, _, _ := ae.s.ListNotifications(ae.ctx, ae.admin, false, 5)
	if len(ns) == 0 || ns[0].Kind != NotifyAudit || !strings.Contains(ns[0].Title, "3 findings") {
		t.Errorf("notifications = %+v", ns)
	}

	if _, err := ae.s.MarkAuditFindings(ae.ctx, ae.admin, MarkFindings{IDs: []string{f[0].ID}, State: "rejected", Note: "outside the repository"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.MarkAuditFindings(ae.ctx, ae.admin, MarkFindings{IDs: []string{f[1].ID}, State: "confirmed"}); err != nil {
		t.Fatal(err)
	}
	if got := ae.audit(a.ID); got.Counts.Open != 2 {
		t.Errorf("to do after a rejection and a confirmation = %d, want 2", got.Counts.Open)
	}
	fixed, err := ae.s.FixAudit(ae.ctx, ae.admin, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := ae.s.GetIssue(ae.ctx, ae.admin, fixed.FixIssue)
	if err != nil {
		t.Fatal(err)
	}
	if task.Agent != "claude" || task.TextAgent != "cursor/grok-4.7-medium" || !task.Unreviewed || len(task.Labels) != 1 || task.Labels[0].Name != "audit" ||
		!strings.Contains(task.Title, "2 findings") || strings.Contains(task.Description, "Reads /etc") || !strings.Contains(task.Description, "Confirmed by ") ||
		!strings.Contains(task.Description, "wp audit mark "+itoa64(a.ID)+".1 fixed") || !strings.Contains(task.Description, "fix on its branch") {
		t.Errorf("task = %q agent %q text %q unreviewed %v labels %+v\n%s", task.Title, task.Agent, task.TextAgent, task.Unreviewed, task.Labels, task.Description)
	}
	if again, err := ae.s.FixAudit(ae.ctx, ae.admin, a.ID); err != nil || again.FixIssue != fixed.FixIssue {
		t.Errorf("asking twice = %v %v", again, err)
	}
	if got := ae.audit(a.ID); got.Findings[0].State != "rejected" || got.Findings[0].Note != "outside the repository" || got.Findings[0].By == "" {
		t.Errorf("verdict = %+v", got.Findings[0])
	}
}

// An automation's audit runs on the runners of whoever saved it, not of the
// person whose change set it off, and is refused when nobody can be named.
func TestAuditByAnAutomationUsesTheSaversRunners(t *testing.T) {
	ae := newAgentEnv(t)
	bob := ae.user("bob", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	auto := &Automation{ID: 1, ProjectID: ae.p.ID, Name: "nightly audit", savedBy: ae.admin.User.ID}
	a, err := ae.s.RequestAudit(ae.ctx, &Actor{User: bob.User, Automation: auto.ref()}, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	var owner int64
	if err := ae.s.db.R.QueryRowContext(ae.ctx, `SELECT owner_id FROM code_audits WHERE id = ?`, a.ID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != ae.admin.User.ID || a.Via != "automation" {
		t.Errorf("owner %d via %q, want %d by automation", owner, a.Via, ae.admin.User.ID)
	}
	auto.savedBy = 0
	_, err = ae.s.RequestAudit(ae.ctx, &Actor{User: ae.admin.User, Automation: auto.ref()}, AuditInput{Project: ae.p.Key})
	if err == nil || !strings.Contains(err.Error(), "no owner for its runners") {
		t.Errorf("an automation nobody saved asked for an audit: %v", err)
	}
}

// Busy models fall back down the chain, then the whole chain is tried again
// later; a spent plan ends it as limited.
func TestAuditFallsBackAndWaitsOutBusyModels(t *testing.T) {
	ae := newAgentEnv(t)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "wp-222-queue", Instructions: "races in the merge queue", Models: []string{"cursor/grok-4.7-medium", "claude/sonnet"}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Base != "main" || a.Ref != "wp-222-queue" {
		t.Fatalf("audit = %+v", a)
	}
	ae.work()
	claim := ae.take()
	if in := agentJobOf(t, claim); in.Base != "wp-222-queue" || in.DiffFrom != "main" || !strings.Contains(in.Prompt, "races in the merge queue") {
		t.Fatalf("job = %+v", in)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "429 Too Many Requests: the model is at capacity")
	ae.work()
	claim = ae.take()
	if in := agentJobOf(t, claim); in.CLI != "claude" || in.Model != "sonnet" {
		t.Fatalf("the fallback = %+v", in)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "rate limit exceeded")
	got := ae.audit(a.ID)
	if got.Status != AuditQueued || got.Retries != 1 || got.RetryAt == nil || len(got.Attempts) != 2 || got.Attempts[0].Outcome != "busy" {
		t.Fatalf("waiting audit = %s retries %d at %v attempts %+v", got.Status, got.Retries, got.RetryAt, got.Attempts)
	}
	ae.s.CheckAudits(ae.ctx)
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatal("a retry started before its time")
	}
	ae.setClock(ae.clockNow().Add(16 * time.Minute))
	ae.runnerSeen(ae.box, true)
	ae.s.CheckAudits(ae.ctx)
	ae.work()
	for range 2 {
		claim = ae.take()
		ae.finish(claim.ID, "failed", map[string]any{}, "You've hit your usage limit for Cursor models")
		ae.work()
	}
	got = ae.audit(a.ID)
	if got.Status != AuditLimited || !strings.Contains(got.Error, "usage limit") || len(got.Attempts) != 4 {
		t.Fatalf("limited audit = %s %q %+v", got.Status, got.Error, got.Attempts)
	}
}

// A failure another model won't change ends the audit at once; an answer
// out of form is kept and the next model tried; cancel stops the job.
func TestAuditFailuresAndCancel(t *testing.T) {
	ae := newAgentEnv(t)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"grok-4.7-high", "claude/opus"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.take()
	ae.finish(claim.ID, "done", map[string]any{"answer": "I looked around and it seems fine overall, though hard to say."}, "")
	ae.work()
	claim = ae.take()
	if in := agentJobOf(t, claim); in.CLI != "claude" || in.Model != "opus" {
		t.Fatalf("second model = %+v", in)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "can't get the repository: authentication failed")
	got := ae.audit(a.ID)
	if got.Status != AuditFailed || !strings.Contains(got.Error, "authentication failed") || got.Attempts[0].Outcome != "unreadable" || got.Answer == "" {
		t.Fatalf("failed audit = %s %q %+v", got.Status, got.Error, got.Attempts)
	}

	b, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Ref: "v1.0..v1.1"})
	if err != nil {
		t.Fatal(err)
	}
	if b.Target != "range" || b.Base != "v1.0" || b.Ref != "v1.1" {
		t.Fatalf("range = %+v", b)
	}
	ae.work()
	claim = ae.take()
	if _, err := ae.s.CancelAudit(ae.ctx, ae.admin, b.ID); err != nil {
		t.Fatal(err)
	}
	if got := ae.audit(b.ID); got.Status != AuditCancelled {
		t.Fatalf("cancelled = %s", got.Status)
	}
	if j, _ := ae.s.stepJobByID(ae.ctx, claim.ID); j == nil || j.State != "cancelled" {
		t.Errorf("the job = %+v", j)
	}
	if _, err := ae.s.CancelAudit(ae.ctx, ae.admin, b.ID); err == nil {
		t.Error("cancelling twice should say it has ended")
	}
}

// Asking checks what can be checked before anything is queued.
func TestRequestAuditRefusals(t *testing.T) {
	ae := newAgentEnv(t)
	for _, tc := range []struct {
		in   AuditInput
		want string
	}{
		{AuditInput{Project: ae.p.Key, Models: []string{"gpt-9"}}, "say which CLI"},
		{AuditInput{Project: ae.p.Key, Target: "range", Ref: "main"}, "FROM..TO"},
		{AuditInput{Project: ae.p.Key, Target: "commit", Ref: "abc;rm -rf"}, "isn't a branch"},
		{AuditInput{Project: ae.p.Key, Instructions: strings.Repeat("x", auditInstructionsMax+1)}, "at most"},
		{AuditInput{}, "say which project"},
	} {
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.in, err, tc.want)
		}
	}
	sam := ae.user("sam", true)
	ae.runner(sam, "old", func(r *RunnerRegistration) { r.CLIs = []RunnerCLI{{Name: "cursor"}} })
	if _, err := ae.s.RequestAudit(ae.ctx, sam, AuditInput{Project: ae.p.Key}); err == nil || !strings.Contains(err.Error(), "old runs an older wp") {
		t.Errorf("old runner: %v", err)
	}
	kim := ae.user("kim", true)
	ae.runner(kim, "nocursor", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureAudit}
	})
	if _, err := ae.s.RequestAudit(ae.ctx, kim, AuditInput{Project: ae.p.Key}); err == nil || !strings.Contains(err.Error(), "cursor-agent installed") {
		t.Errorf("no cursor: %v", err)
	}
}

func TestParseAuditAnswer(t *testing.T) {
	for _, text := range []string{"NO FINDINGS", "**No findings.**\n", `{"summary": "Read it all.", "findings": []}`} {
		if a, err := parseAuditAnswer(map[string]any{"answer": text}); err != nil || len(a.Findings) != 0 || a.raised != 0 {
			t.Errorf("%q = %+v %v", text, a, err)
		}
	}
	for _, text := range []string{`{}`, `{"summary": "I can't review this."}`, `{"findings": null}`, "", "I found no findings in a.go, but b.go has a nil deref.",
		"There were NO FINDINGS because the diff could not be read."} {
		a, err := parseAuditAnswer(map[string]any{"answer": text})
		if err == nil {
			t.Errorf("%q read as an answer: %+v", text, a)
		}
	}
	if _, err := parseAuditAnswer(map[string]any{"answer": `{}`}); !errors.Is(err, errNoFindingsList) {
		t.Errorf("{} = %v", err)
	}
	var many []string
	for i := range 30 + 5 {
		many = append(many, fmt.Sprintf(`{"title": "Nit %d", "problem": "A small thing.", "severity": "trivial"}`, i))
	}
	many = append(many, `{"title": "Loses data", "problem": "The write is dropped.", "severity": "Severe"}`, `{"title": "Odd", "problem": "Hm.", "severity": "weird"}`)
	a, err := parseAuditAnswer(map[string]any{"answer": `{"summary": "", "findings": [` + strings.Join(many, ",") + `]}`})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Findings) != 30+7 || a.raised != 30+7 || a.Findings[0].Title != "Loses data" || a.Findings[0].Severity != "critical" ||
		a.Findings[1].Title != "Odd" || a.Findings[1].Severity != "medium" || a.Findings[2].Title != "Nit 0" || a.Findings[2].Severity != "low" {
		t.Errorf("many = %d findings, raised %d, first %+v", len(a.Findings), a.raised, a.Findings[:min(3, len(a.Findings))])
	}
	a, err = parseAuditAnswer(map[string]any{"answer": "```json\n{\"summary\":\"\",\"findings\":[{\"title\":\"\",\"problem\":\"Leaks a file handle\\nmore\",\"path\":\"a/x.go:17\",\"severity\":\"Major\"},{\"title\":\"\",\"problem\":\"\"},{\"title\":\"Climbs out\",\"path\":\"../../etc\",\"severity\":\"P0\"}]}\n```"})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Findings) != 2 || a.Findings[0].Title != "Climbs out" || a.Findings[0].Path != "" || a.Findings[0].Severity != "critical" ||
		a.Findings[1].Title != "Leaks a file handle" || a.Findings[1].Path != "x.go" || a.Findings[1].Line != 17 || a.Findings[1].Severity != "high" || a.Summary != "2 findings." {
		t.Errorf("parsed = %+v", a)
	}
	for _, v := range []string{"cursor/grok-4.7-high", "grok-4.7-medium", "claude/opus", "sonnet", "codex", "gateway/audit", "openllms/orcarouter/deepseek/deepseek-v4.1-flash-free", "opencode/openllms/free"} {
		if _, err := parseAuditModel(v); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
	if m, _ := parseAuditModel("grok-4.7-medium"); m.CLI != "cursor" {
		t.Errorf("a bare grok is cursor's: %+v", m)
	}
	for _, v := range []string{"opencode/opencode/deepseek-v4.1-flash-free", "opencode/deepseek-v4.1-flash-free", "opencode/beam-free"} {
		if _, err := parseAuditModel(v); err == nil || !strings.Contains(err.Error(), "OpenCode Zen") {
			t.Errorf("%s: direct OpenCode Zen audit model must be rejected, got %v", v, err)
		}
	}
}

// Asking for Claude's task before the audit finishes (WP-359) is kept, and
// the task is made when it finishes; an audit that ended without findings
// still says so.
func TestFixAnAuditThatHasNotFinished(t *testing.T) {
	ae := newAgentEnv(t)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	early, err := ae.s.FixAudit(ae.ctx, ae.admin, a.ID)
	if err != nil || early.FixIssue != "" || !early.Fix {
		t.Fatalf("asked early = %+v %v", early, err)
	}
	if again, err := ae.s.FixAudit(ae.ctx, ae.admin, a.ID); err != nil || again.FixIssue != "" {
		t.Fatalf("asked twice early = %+v %v", again, err)
	}
	ae.work()
	claim := ae.take()
	ae.finish(claim.ID, "done", auditResult("Read it.",
		map[string]any{"title": "Export skips the project check", "path": "internal/api/export.go", "line": 42, "severity": "high", "problem": "Any user exports any board."},
	), "")
	got := ae.audit(a.ID)
	if got.Status != AuditDone || got.FixIssue == "" {
		t.Fatalf("finished audit = %s fix %q (%s)", got.Status, got.FixIssue, got.Error)
	}
	if again, err := ae.s.FixAudit(ae.ctx, ae.admin, a.ID); err != nil || again.FixIssue != got.FixIssue {
		t.Errorf("asked after = %+v %v", again, err)
	}

	b, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"grok-4.7-high"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim = ae.take()
	ae.finish(claim.ID, "failed", map[string]any{}, "can't get the repository: authentication failed")
	if got := ae.audit(b.ID); got.Status != AuditFailed {
		t.Fatalf("audit = %s", got.Status)
	}
	if _, err := ae.s.FixAudit(ae.ctx, ae.admin, b.ID); err == nil || !strings.Contains(err.Error(), "ended failed") {
		t.Errorf("fix a failed audit = %v", err)
	}
}

// A runner takes a pull request's audit before audits asked for earlier of
// a repository, so a backlog of those never holds up the one a pull request
// waits for (WP-356).
func TestAPullRequestsAuditGoesBeforeOtherAudits(t *testing.T) {
	ae := newAgentEnv(t)
	repo, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	ae.prHook("opened", ForgePR{Number: 8, Title: "Faster board", HeadRef: "fast", HeadSHA: "fed1234abc", HeadRepo: "me/app", Author: ae.admin.User.Username})
	pr, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{PRID: ae.pr(8).ID, Via: "web"})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	first := ae.take()
	second := ae.take()
	if a, b := ae.audit(pr.ID), ae.audit(repo.ID); a.JobID == nil || *a.JobID != first.ID || b.JobID == nil || *b.JobID != second.ID {
		t.Errorf("took jobs %d then %d; the pull request's audit has job %v, the repository's %v", first.ID, second.ID, a.JobID, b.JobID)
	}
}

// The news that an audit ended, queued for the session that asked for it,
// is withdrawn once every finding in it is decided before it is typed in:
// it would be the session's next task with nothing left to do (WP-1525).
// News of an audit with a finding still to do stays.
func TestAuditNewsWithdrawnOnceDecided(t *testing.T) {
	ae := newAgentEnv(t)
	ae.prHook("opened", ForgePR{Number: 7, Title: "Export the board", HeadRef: "export", HeadSHA: "abc1234def", HeadRepo: "me/app", Author: ae.admin.User.Username})
	res, err := ae.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, started_at, last_seen_at) VALUES (?, 'devhost', 'claude', 5, 5)`, ae.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := res.LastInsertId()
	audit := func() *CodeAudit {
		t.Helper()
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{PRID: ae.pr(7).ID, Via: "cli"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.Exec(`UPDATE code_audits SET session_id = ? WHERE id = ?`, session, a.ID); err != nil {
			t.Fatal(err)
		}
		ae.work()
		ae.finish(ae.take().ID, "done", auditResult("Read it.",
			map[string]any{"title": "Export skips the project check", "path": "internal/api/export.go", "line": 42, "severity": "high", "problem": "Any user exports any board."},
			map[string]any{"title": "A typo in a log line", "path": "internal/log.go", "line": 9, "severity": "low", "problem": "It says recieve."},
		), "")
		return ae.audit(a.ID)
	}
	news := func(id int64) string {
		t.Helper()
		var state string
		if err := ae.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, session, auditNewsKey(id, AuditDone)).Scan(&state); err != nil {
			t.Fatalf("news of audit %d: %v", id, err)
		}
		return state
	}
	markOn := func(id, state, issue string) {
		t.Helper()
		if _, err := ae.s.MarkAuditFindings(ae.ctx, ae.admin, MarkFindings{IDs: []string{id}, State: state, Note: "checked", Issue: issue}); err != nil {
			t.Fatal(err)
		}
		ae.work()
	}
	mark := func(id, state string) { t.Helper(); markOn(id, state, "") }
	high := func(a *CodeAudit) string {
		return a.Findings[slices.IndexFunc(a.Findings, func(f CodeAuditFinding) bool { return f.Severity == "high" })].ID
	}
	low := func(a *CodeAudit) string {
		return a.Findings[slices.IndexFunc(a.Findings, func(f CodeAuditFinding) bool { return f.Severity == "low" })].ID
	}

	a := audit()
	if st := news(a.ID); st != MessageQueued {
		t.Fatalf("news of the audit = %q, want queued", st)
	}
	mark(a.Findings[0].ID, "fixed")
	if st := news(a.ID); st != MessageQueued {
		t.Fatalf("with a finding still to do the news is %q", st)
	}
	mark(a.Findings[1].ID, "rejected")
	if st := news(a.ID); st != "cancelled" {
		t.Fatalf("with every finding decided the news is %q", st)
	}

	b := audit()
	mark(b.Findings[0].ID, "rejected")
	mark(b.Findings[1].ID, "confirmed")
	if st := news(b.ID); st != MessageQueued {
		t.Fatalf("with a finding confirmed the news is %q", st)
	}

	later := ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "Fix the log typo later"})
	c := audit()
	mark(high(c), "fixed")
	markOn(low(c), "confirmed", later.Key)
	if st := news(c.ID); st != "cancelled" {
		t.Fatalf("with the low finding filed and the high one fixed the news is %q", st)
	}
	d := audit()
	mark(low(d), "rejected")
	markOn(high(d), "confirmed", later.Key)
	if st := news(d.ID); st != MessageQueued {
		t.Fatalf("with the high finding filed the news is %q", st)
	}

	e := audit()
	mark(high(e), "fixed")
	mark(low(e), "rejected")
	if _, err := ae.s.db.W.Exec(`DELETE FROM session_messages WHERE step_key = ?`, auditNewsKey(e.ID, AuditDone)); err != nil {
		t.Fatal(err)
	}
	ae.s.auditEnded(ae.ctx, e.ID)
	if st := news(e.ID); st != "cancelled" {
		t.Fatalf("news stored after every finding was decided is %q", st)
	}
	if _, err := ae.s.db.W.Exec(`UPDATE session_messages SET state = ? WHERE step_key = ?`, MessageDelivered, auditNewsKey(b.ID, AuditDone)); err != nil {
		t.Fatal(err)
	}
	mark(low(b), "fixed")
	if st := news(b.ID); st != MessageDelivered {
		t.Fatalf("delivered news became %q", st)
	}

	g := audit()
	res, err = ae.s.db.W.Exec(`INSERT INTO message_batches(session_id, created_at) VALUES (?, 5)`, session)
	if err != nil {
		t.Fatal(err)
	}
	batch, _ := res.LastInsertId()
	if _, err := ae.s.db.W.Exec(`UPDATE session_messages SET state = 'sending', sent_with = ? WHERE step_key = ?`, batch, auditNewsKey(g.ID, AuditDone)); err != nil {
		t.Fatal(err)
	}
	mark(high(g), "fixed")
	mark(low(g), "rejected")
	if st := news(g.ID); st != "sending" {
		t.Fatalf("news being posted became %q", st)
	}
	ae.s.sessionMessageJobFinished(ae.ctx, &Event{Data: map[string]any{"source": sessionBatchSource, "source_id": batch, "state": "failed"}})
	if st := news(g.ID); st != "cancelled" {
		t.Fatalf("news whose post failed after every finding was decided is %q", st)
	}
}

// WP-2840 / 6536.1: Clean empty-output JSONSchema failures (tagged
// empty_output=true by runAgentCLI) must classify as Outcome="unreadable" in
// code audits so single-slot non-PR audits still get their one immediate retry
// and multi-pass busy-gateway chains still enforce the cross-pass unreadable
// cap (WP-2617).
func TestEmptyOutputAuditClassifiedAsUnreadable(t *testing.T) {
	t.Run("single_model_non_pr_audit_retries_once", func(t *testing.T) {
		ae := newAgentEnv(t)
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-empty", Base: "main",
			Instructions: "find bugs", Models: []string{"claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		j1 := ae.take()
		ae.finish(j1.ID, "failed", map[string]any{"answer": "", "empty_output": true}, "claude ended without an answer")
		mid := ae.audit(a.ID)
		if mid.Status != AuditQueued && mid.Status != AuditRunning {
			t.Fatalf("after 1st empty-output attempt: status=%s attempts=%+v, want immediate retry", mid.Status, mid.Attempts)
		}
		if len(mid.Attempts) != 1 || mid.Attempts[0].Outcome != "unreadable" {
			t.Fatalf("1st attempt = %+v, want outcome=unreadable", mid.Attempts)
		}

		// Retry attempt succeeds cleanly.
		j2 := ae.take()
		ae.finish(j2.ID, "done", auditResult("Clean after retry."), "")
		done := ae.audit(a.ID)
		if done.Status != AuditDone || len(done.Attempts) != 2 || done.Attempts[1].Outcome != "answered" {
			t.Fatalf("after retry: status=%s attempts=%+v, want AuditDone", done.Status, done.Attempts)
		}
	})

	t.Run("busy_gateway_chain_caps_empty_output_local_cli_across_passes", func(t *testing.T) {
		e := newBabysitEnv(t)
		taskGateway(t, e.s)
		now := e.clockNow()
		yes := true
		box := e.runner(e.admin, "ag-empty-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
		})
		if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			e.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 100.0, now.Add(48*time.Hour).UnixMilli(), "ag-empty-box"); err != nil {
			t.Fatal(err)
		}
		e.s.auditSpent.noteUntil(now, now.Add(24*time.Hour), e.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)

		chain := e.s.defaultAuditChain(e.ctx)
		audit, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
			Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-empty-cap", Base: "main",
			Instructions: "find bugs", Models: auditModelNames(chain), owner: e.admin.User.ID,
			authorModel: "claude-sonnet-5-5",
		})
		if err != nil {
			t.Fatal(err)
		}
		e.s.Wait()

		claimJob := func() (int64, AgentJob) {
			t.Helper()
			w := e.env.poll(e.admin, box, RunnerPoll{})
			if w.Job == nil {
				t.Fatalf("expected queued runner job, got nil")
			}
			return w.Job.ID, agentJobOf(t, w.Job)
		}

		// Round 0: gateway/audit fails busy -> falls back to antigravity/gemini-4-neon-high.
		gwID, gwIn := claimJob()
		if gwIn.CLI != GatewayCLI {
			t.Fatalf("round 0 first job CLI = %q, want %q", gwIn.CLI, GatewayCLI)
		}
		if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, gwID, RunnerFinish{
			State:  "failed",
			Error:  "The gateway didn't take the audit (unavailable): HTTP 502: no reason given",
			Result: []byte(`{"gateway_error":"unavailable"}`),
		}); err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		e.s.Wait()

		// Antigravity fails twice with clean empty_output (initial + 1 unreadable retry).
		for i := 0; i < auditUnreadableRetries+1; i++ {
			id, in := claimJob()
			if in.CLI != assessorCLI || in.Model != assessorModel {
				t.Fatalf("antigravity attempt %d = %s/%s, want %s/%s", i, in.CLI, in.Model, assessorCLI, assessorModel)
			}
			if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, id, RunnerFinish{
				State:  "failed",
				Error:  "antigravity ended without an answer",
				Result: []byte(`{"answer":"","empty_output":true}`),
			}); err != nil {
				t.Fatal(err)
			}
			e.s.Wait()
			e.s.Wait()
		}

		got, err := e.s.GetAudit(e.ctx, e.admin, audit.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditQueued || got.Retries != 1 || got.RetryAt == nil {
			t.Fatalf("after round 0 busy+empty_output: status=%s retries=%d retryAt=%v attempts=%+v", got.Status, got.Retries, got.RetryAt, got.Attempts)
		}

		// Round 1: gateway/audit fails busy again; antigravity MUST be skipped (not re-run).
		e.setClock(got.RetryAt.Add(time.Second))
		e.s.CheckAudits(e.ctx)
		e.s.Wait()
		gwID2, gwIn2 := claimJob()
		if gwIn2.CLI != GatewayCLI {
			t.Fatalf("round 1 first job CLI = %q, want %q", gwIn2.CLI, GatewayCLI)
		}
		if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, gwID2, RunnerFinish{
			State:  "failed",
			Error:  "The gateway didn't take the audit (unavailable): HTTP 502: no reason given",
			Result: []byte(`{"gateway_error":"unavailable"}`),
		}); err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		e.s.Wait()

		if w := e.env.poll(e.admin, box, RunnerPoll{}); w.Job != nil {
			t.Fatalf("round 1 unexpectedly queued another runner job %d after antigravity exhausted empty_output unreadable retries", w.Job.ID)
		}
		got, err = e.s.GetAudit(e.ctx, e.admin, audit.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditQueued || got.Retries != 2 {
			t.Fatalf("after round 1 busy+skipped: status=%s retries=%d attempts=%+v", got.Status, got.Retries, got.Attempts)
		}
	})
}
