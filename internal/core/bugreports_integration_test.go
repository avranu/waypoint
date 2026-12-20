package core

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestBugReportsCoreFacadeIntegration(t *testing.T) {
	e := newEnv(t)
	alice := e.user("alice", false)
	bob := e.user("bob", false)

	wp, err := e.s.CreateProject(e.ctx, alice, ProjectInput{Key: str("WP"), Name: str("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.s.CreateProject(e.ctx, alice, ProjectInput{Key: str("OTH"), Name: str("Other")})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, alice, wp.Key, "bob", "viewer"); err != nil {
		t.Fatal(err)
	}

	// Create bug report through core.Service embedded facade.
	created, err := e.s.CreateBugReport(e.ctx, alice, CreateBugReportInput{
		ProjectKey: "WP",
		Title:      "Core facade sighting",
		Symptom:    "SQLITE_BUSY on concurrent write",
		Kind:       BugReportKindData,
		Severity:   BugReportSeverityHigh,
		Paths:      []BugReportPath{{Repo: "robin/waypoint", Path: "internal/core/core.go", Symbol: "New"}},
	})
	if err != nil {
		t.Fatalf("CreateBugReport via core.Service: %v", err)
	}
	if created.Report.Ref != "WP:B-1" {
		t.Fatalf("got ref %q, want WP:B-1", created.Report.Ref)
	}

	// Verify EvBugReportCreated was persisted to the events table via persistedKinds.
	var persisted int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM events WHERE kind = ? AND project_id = ?`, EvBugReportCreated, wp.ID).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if persisted != 1 {
		t.Fatalf("expected 1 persisted %s event, got %d", EvBugReportCreated, persisted)
	}

	// Viewer (bob) can MatchBugReportPaths and GetBugReport, but cannot settle.
	matches, err := e.s.MatchBugReportPaths(e.ctx, bob, BugReportMatchPathsInput{
		ProjectKey: "WP",
		Paths:      []string{"internal/core/core.go"},
	})
	if err != nil || len(matches) != 1 || matches[0].Ref != "WP:B-1" {
		t.Fatalf("MatchBugReportPaths via core.Service: %+v err=%v", matches, err)
	}
	if _, err := e.s.SettleBugReport(e.ctx, bob, "WP", "B-1", SettleBugReportInput{
		State:          BugReportStateFixed,
		FixedCommitSHA: "abcdef1",
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer settle expected ErrForbidden, got %v", err)
	}

	// Cross-project resolution_issue_id is rejected by RoleChecker.VerifyIssueInProject.
	otherIssue := e.issue(alice, IssueInput{Project: other.Key, Title: "Other project bug", Type: "bug"})
	if _, err := e.s.SettleBugReport(e.ctx, alice, "WP", "B-1", SettleBugReportInput{
		State:             BugReportStateConfirmed,
		ResolutionIssueID: &otherIssue.ID,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project resolution_issue_id expected ErrNotFound, got %v", err)
	}

	// Same-project resolution_issue_id succeeds and persists EvBugReportSettled.
	wpIssue := e.issue(alice, IssueInput{Project: wp.Key, Title: "Real bug", Type: "bug"})
	settled, err := e.s.SettleBugReport(e.ctx, alice, "WP", "B-1", SettleBugReportInput{
		State:             BugReportStateConfirmed,
		ResolutionIssueID: &wpIssue.ID,
		Note:              "Confirmed via core integration test",
	})
	if err != nil || settled.State != BugReportStateConfirmed {
		t.Fatalf("SettleBugReport confirmed: %+v err=%v", settled, err)
	}
	var settledEvents int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM events WHERE kind = ? AND project_id = ?`, EvBugReportSettled, wp.ID).Scan(&settledEvents); err != nil {
		t.Fatal(err)
	}
	if settledEvents != 1 {
		t.Fatalf("expected 1 persisted %s event, got %d", EvBugReportSettled, settledEvents)
	}

	// Verify permissions are registered in the catalog.
	for _, p := range []Permission{PermBugReportsRead, PermBugReportsCreate, PermBugReportsSettle, PermBugReportsInvestigate} {
		if !KnownPermission(p) {
			t.Errorf("permission %q missing from KnownPermission catalog", p)
		}
	}
}

// What core wires into the bug-reports domain: the acting session stamps the
// rows (WP-ADR145 point 6), an agent's model is the one its session has on
// record rather than the one it names, and the project's activity keeps what
// happened to an unscreened report from agents as Get and List do.
func TestBugReportsSessionModelAndActivityGate(t *testing.T) {
	e := newEnv(t)
	alice := e.user("alice", false)
	wp, err := e.s.CreateProject(e.ctx, alice, ProjectInput{Key: str("WP"), Name: str("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	// The agent names itself after a stronger model than its session runs.
	agent := agentActor(alice, "claude-fable-5-2")
	sess, err := e.s.SessionHook(e.ctx, agent, []HookEvent{hook("box", "bug-a", "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	agent.Session = sess.Session
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE agent_sessions SET model = 'claude-haiku-5-5' WHERE id = ?`, sess.Session); err != nil {
		t.Fatal(err)
	}

	created, err := e.s.CreateBugReport(e.ctx, agent, CreateBugReportInput{
		ProjectKey:    "WP",
		Symptom:       "panic: nil pointer dereference in the scheduler",
		ReporterModel: "claude-fable-5-2",
		Paths:         []BugReportPath{{Path: "internal/core/scheduler.go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Report.SafetyVerdict != "pending" || created.Report.ReporterModel != "claude-haiku-5-5" {
		t.Fatalf("verdict %q, reporter_model %q; want pending and the session's claude-haiku-5-5", created.Report.SafetyVerdict, created.Report.ReporterModel)
	}
	var stamped sql.NullInt64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT session_id FROM bug_reports WHERE id = ?`, created.Report.ID).Scan(&stamped); err != nil || stamped.Int64 != sess.Session {
		t.Fatalf("bug_reports.session_id = %v (%v), want session %d", stamped, err, sess.Session)
	}

	bugEvents := func(a *Actor) int {
		t.Helper()
		evs, err := e.s.ProjectActivity(e.ctx, a, wp.Key, 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ev := range evs {
			if strings.HasPrefix(ev.Kind, "bug_report.") {
				n++
			}
		}
		return n
	}
	other := agentActor(alice, "anthropic/claude-code")
	if n := bugEvents(other); n != 0 {
		t.Errorf("an agent's activity feed has %d events of a pending bug report, want none", n)
	}
	if n := bugEvents(alice); n != 1 {
		t.Errorf("a person's activity feed has %d events of it, want 1", n)
	}
	if _, err := e.s.ReleaseBugReportSafety(e.ctx, alice, "WP", created.Report.Code, created.Report.SafetyHash); err != nil {
		t.Fatal(err)
	}
	if n := bugEvents(other); n != 1 {
		t.Errorf("once released, an agent's activity feed has %d events of it, want 1", n)
	}

	// The haiku session doesn't reject as the fable it says it is.
	byPerson, err := e.s.CreateBugReport(e.ctx, alice, CreateBugReportInput{ProjectKey: "WP", Symptom: "a person saw this", ReporterModel: "claude-sonnet-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SettleBugReport(e.ctx, agent, "WP", byPerson.Report.Code, SettleBugReportInput{
		State: BugReportStateInvalid, Note: "no", Evidence: "none", DecidedModel: "claude-fable-5-2", DecidedEffort: "max",
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a haiku session rejecting a sonnet report as fable: %v, want forbidden", err)
	}
}
