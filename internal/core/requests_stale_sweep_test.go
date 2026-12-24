package core

import (
	"fmt"
	"strings"
	"testing"
)

// insertOpenRequests files n open requests straight into the table (no
// events), each built by col, and returns their ids in order.
func insertOpenRequests(t *testing.T, be *bsEnv, n, firstNumber int, col func(i int) (kind string, session, issue any, agent, toolUseID string)) []int64 {
	t.Helper()
	now := be.s.nowMS()
	var ids []int64
	if err := be.s.write(be.ctx, SystemActor(), func(tx *tx) error {
		for i := 0; i < n; i++ {
			kind, session, issue, agent, key := col(i)
			res, err := tx.ExecContext(be.ctx, `INSERT INTO requests(project_id, number, user_id, session_id, issue_id, agent, kind, title, state, payload, tool_use_id, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,'open','{}',?,?,?)`,
				be.p.ID, firstNumber+i, be.admin.User.ID, session, issue, agent, kind, fmt.Sprintf("Seeded %d", firstNumber+i), key, now, now)
			if err != nil {
				return err
			}
			id, _ := res.LastInsertId()
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

// Audit 2938.10(a), 2938.16, 2938.17: the merged-PR sweep on a session branch
// ignores merged fork and outside PRs with the branch's name, and once the
// session's own PR merges it closes every open question past one batch.
func TestStaleSweepMergedBranchPRPagesAndIgnoresForks(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	if _, err := be.s.db.W.Exec(`UPDATE agent_sessions SET branch = ?, repo = ? WHERE id = ?`, pr.HeadRef, pr.Repo, be.agent.Session); err != nil {
		t.Fatal(err)
	}
	ids := insertOpenRequests(t, be, staleSweepBatch+5, 3000, func(int) (string, any, any, string, string) {
		return RequestQuestion, be.agent.Session, nil, "claude", ""
	})
	later := be.s.nowMS() + 1000
	for _, c := range []struct {
		name, headRepo  string
		number, outside int
	}{{"fork", "stranger/app", 98, 0}, {"outside", "", 97, 1}} {
		if _, err := be.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_repo, head_sha, state, outside, created_at, updated_at, merged_at)
			VALUES (?, ?, ?, 'Same branch', 'stranger', 'https://git.example.com/me/app/pulls/1', 'main', ?, ?, 'ff111', 'merged', ?, ?, ?, ?)`,
			pr.ForgeID, pr.Repo, c.number, pr.HeadRef, c.headRepo, c.outside, later, later, later); err != nil {
			t.Fatal(err)
		}
		if n := be.s.closeStaleRequests(be.ctx); n != 0 {
			t.Fatalf("merged %s PR on the session branch closed %d requests", c.name, n)
		}
		if got := be.request(ids[0]); got.State != RequestOpen {
			t.Fatalf("merged %s PR closed the session's question: state=%s note=%q", c.name, got.State, got.Note)
		}
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, later, pr.ID); err != nil {
		t.Fatal(err)
	}
	if n := be.s.closeStaleRequests(be.ctx); n != len(ids) {
		t.Fatalf("sweep closed %d, want %d", n, len(ids))
	}
	for _, id := range ids {
		if got := be.request(id); got.State != RequestDismissed || !strings.Contains(got.Note, "merged since") {
			t.Fatalf("request %d after its branch PR merged: state=%s note=%q", id, got.State, got.Note)
		}
	}
}

// Audit 2938.10(b): a cancelled issue closes every kind of open request on it,
// not only actions.
func TestStaleSweepCancelledIssueClosesEveryKind(t *testing.T) {
	be := newBabysitEnv(t)
	iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Dropped work"})
	kinds := []string{RequestQuestion, RequestPermission, RequestChange, RequestAction, RequestCommand}
	ids := insertOpenRequests(t, be, len(kinds), 4000, func(i int) (string, any, any, string, string) {
		return kinds[i], nil, iss.ID, "claude", ""
	})
	if _, err := be.s.db.W.Exec(`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = 'canceled' LIMIT 1), resolved_at = ? WHERE id = ?`,
		be.p.ID, be.s.nowMS()+1000, iss.ID); err != nil {
		t.Fatal(err)
	}
	be.s.closeStaleRequests(be.ctx)
	for i, id := range ids {
		if got := be.request(id); got.State != RequestDismissed || !strings.Contains(got.Note, iss.Key) {
			t.Fatalf("%s on a cancelled issue: state=%s note=%q", kinds[i], got.State, got.Note)
		}
	}
	// Audit 2938.24: stale closures are their own audit action.
	var audited int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'request.stale'`).Scan(&audited); err != nil || audited != len(kinds) {
		t.Fatalf("request.stale audit rows: %d (err %v), want %d", audited, err, len(kinds))
	}
}

// Audit 2938.10(c): a request a person decided after the sweep read it is not
// overwritten when the sweep gets to it.
func TestStaleCloseKeepsDecidedRequest(t *testing.T) {
	be := newBabysitEnv(t)
	q := be.ask(RequestInput{Kind: RequestQuestion, Title: "Tabs or spaces?", Questions: choiceQ()})
	if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: "spaces"}); err != nil {
		t.Fatal(err)
	}
	if be.s.closeStaleRequest(be.ctx, q.ID, "Closed automatically: test.") {
		t.Fatal("closed a request that was already answered")
	}
	if got := be.request(q.ID); got.State != RequestAnswered || got.Answer != "spaces" {
		t.Fatalf("answered request overwritten: state=%s answer=%q", got.State, got.Answer)
	}
}

// Audit 2938.1, 2938.14, 2938.12(b): the babysit sweep reads past its scan
// batch, so a stale request behind more than a batch of open rows it can't
// act on (here, unparseable keys) is still closed; a request whose babysit
// no longer exists is closed as such.
func TestStaleBabysitSweepReadsPastScanBatch(t *testing.T) {
	be := newBabysitEnv(t)
	ids := insertOpenRequests(t, be, maxStaleBabysitScan+2, 6000, func(i int) (string, any, any, string, string) {
		key := fmt.Sprintf("auto:babysit-unknown:%d", i)
		if i == maxStaleBabysitScan+1 {
			key = heldRequestKey + "999999:1"
		}
		return RequestQuestion, nil, nil, "waypoint/babysit", key
	})
	if n := be.s.closeStaleBabysitRequests(be.ctx); n != 1 {
		t.Fatalf("babysit sweep closed %d, want 1", n)
	}
	last := ids[len(ids)-1]
	if got := be.request(last); got.State != RequestDismissed || !strings.Contains(got.Note, "no longer exists") {
		t.Fatalf("request for a missing babysit past the scan batch: state=%s note=%q", got.State, got.Note)
	}
	if got := be.request(ids[0]); got.State != RequestOpen {
		t.Fatalf("unparseable babysit key closed: state=%s note=%q", got.State, got.Note)
	}
}
