package core

import (
	"errors"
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
