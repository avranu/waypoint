package core

import (
	"strings"
	"testing"
)

// WP-2334: the branch bind runs once a minute per unbound start under the
// write lock, so it must find the session by index, not read every session
// the user ever had (WP-2338).
func TestBindT3BranchUsesTheOpenBranchIndex(t *testing.T) {
	e := newEnv(t)
	rows, err := e.s.db.R.Query(`EXPLAIN QUERY PLAN `+bindT3BranchSQL, 1, 1, StepStarted, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	got := strings.Join(plan, "\n")
	if !strings.Contains(got, "agent_sessions_open_branch") || strings.Contains(got, "SCAN x") {
		t.Fatalf("the branch bind doesn't use agent_sessions_open_branch:\n%s", got)
	}
}
