package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// shipNewsEnv is a task held for its review round, and a way to queue the
// round's news for the session.
func shipNewsEnv(t *testing.T) (*apEnv, *IssueDetail, int64) {
	t.Helper()
	a, _, held := heldEnv(t)
	return a, held, a.heldRound()
}

func (a *apEnv) queueNews(t *testing.T, prefix string, round int64, body string) string {
	t.Helper()
	key := newsKey(t, a, prefix, round)
	if _, err := a.s.storeMessage(a.ctx, a.session, body, key, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	return key
}

func (a *apEnv) messageState(key string) (state, via string) {
	a.t.Helper()
	if err := a.s.db.R.QueryRow(`SELECT state, via FROM session_messages WHERE step_key = ?`, key).Scan(&state, &via); err != nil {
		a.t.Fatal(err)
	}
	return state, via
}

func (a *apEnv) await(key string, wait time.Duration) *ShipNews {
	a.t.Helper()
	got, err := a.s.AwaitShipNews(a.ctx, a.ag, a.cli, "box", key, wait)
	if err != nil {
		a.t.Fatal(err)
	}
	return got
}

// The wait returns the round's queued audit news, wrapped as the hook would,
// and leaves it queued until the client acks it (a lost response must not
// lose it); the ack delivers it so nothing types it again.
func TestAwaitShipNewsReturnsTheRoundsNews(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	audit := a.queueNews(t, "audit:", round, "Audit of the branch: 2 findings")
	check := a.queueNews(t, "check:", round, "the check disagrees with 1 mark")
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsFindings || !strings.Contains(got.Text, "2 findings") || !strings.Contains(got.Text, "disagrees with 1 mark") ||
		!strings.Contains(got.Text, "news of an audit you asked for") || !strings.Contains(got.Text, "the check of your marks") {
		t.Fatalf("got %+v", got)
	}
	if len(got.IDs) != 2 {
		t.Fatalf("ids %v", got.IDs)
	}
	for _, k := range []string{audit, check} {
		if st, _ := a.messageState(k); st != MessageQueued {
			t.Errorf("%s is %s before the ack", k, st)
		}
	}
	if again := a.await(held.Key, time.Second); again.Outcome != ShipNewsFindings || again.Text != got.Text {
		t.Fatalf("retry got %+v", again)
	}
	if err := a.s.AckShipNews(a.ctx, a.ag, a.cli, "box", held.Key, got.IDs); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{audit, check} {
		if st, via := a.messageState(k); st != MessageDelivered || via != "ship" {
			t.Errorf("%s: %s via %q", k, st, via)
		}
	}
	if after := a.await(held.Key, 50*time.Millisecond); after.Outcome != ShipNewsWaiting {
		t.Fatalf("after the ack: %+v", after)
	}
}

// News queued while a wait is blocked wakes it at once, not at the recheck.
func TestAwaitShipNewsWakesOnNews(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	done := make(chan *ShipNews, 1)
	go func() { done <- a.await(held.Key, 10*time.Second) }()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	a.queueNews(t, "audit:", round, "late findings")
	select {
	case got := <-done:
		if got.Outcome != ShipNewsFindings || time.Since(start) > shipNewsRecheck/2 {
			t.Fatalf("got %+v after %v", got, time.Since(start))
		}
	case <-time.After(shipNewsRecheck / 2):
		t.Fatal("the wait wasn't woken by the news")
	}
}

// Another task's audit news is not this round's.
func TestAwaitShipNewsIgnoresOtherTasksNews(t *testing.T) {
	a, held, _ := shipNewsEnv(t)
	other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other", Agent: "claude"})
	res, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, body, created_at, updated_at) VALUES (?, 'review', 'done', '', ?, ?)`, other.ID, a.clockNow().UnixMilli(), a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	otherRound, _ := res.LastInsertId()
	key := a.queueNews(t, "audit:", otherRound, "another task's audit")
	got := a.await(held.Key, 50*time.Millisecond)
	if got.Outcome != ShipNewsWaiting {
		t.Fatalf("got %+v", got)
	}
	if st, _ := a.messageState(key); st != MessageQueued {
		t.Errorf("the other task's news is %s", st)
	}
}

func (a *apEnv) openPull(t *testing.T, round int64, state string) {
	t.Helper()
	bp := roundBeforePR(a.ctx, a.s.db.R, round)
	if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, url, head_sha, head_ref, state, created_at, updated_at) VALUES ((SELECT id FROM forges LIMIT 1), ?, 12, 'https://git.example/acme/app/pulls/12', 'abc', ?, ?, 0, 0)`, bp.Repo, bp.Branch, state); err != nil {
		t.Fatal(err)
	}
}

func (a *apEnv) shipDone(t *testing.T, round int64) {
	t.Helper()
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_done', json('true')) WHERE id = ?`, round); err != nil {
		t.Fatal(err)
	}
}

func TestAwaitShipNewsPullRequestOpened(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "open")
	a.shipDone(t, round)
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsPull || got.Pull == nil || got.Pull.Number != 12 || got.Pull.State != "open" || !strings.Contains(got.Pull.URL, "/pulls/12") || !strings.Contains(got.Text, "PR 12") {
		t.Fatalf("got %+v", got)
	}
}

// An open pull request without Waypoint's own finished ship (a --review of a
// branch whose pull request is open) is no answer.
func TestAwaitShipNewsOpenPullWithoutShipDoneWaits(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "open")
	if got := a.await(held.Key, 80*time.Millisecond); got.Outcome != ShipNewsWaiting {
		t.Fatalf("got %+v", got)
	}
}

func TestAwaitShipNewsShippedPullMergedEnds(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "merged")
	a.shipDone(t, round)
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsEnded || !strings.Contains(got.Text, "PR 12") || !strings.Contains(got.Text, "merged") {
		t.Fatalf("got %+v", got)
	}
	if got.Pull == nil || got.Pull.Number != 12 || got.Pull.State != "merged" || !strings.Contains(got.Text, "https://git.example/acme/app/pulls/12") {
		t.Fatalf("merged news lacks the pull request: %+v", got)
	}
}

// A shipped round with no pull request of the branch's own repo recorded
// (Waypoint's open records it before the ship is done, so none will come) is
// over, not a wait to the client's bound.
func TestAwaitShipNewsShippedWithoutPullEnds(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	bp := roundBeforePR(a.ctx, a.s.db.R, round)
	if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, url, head_sha, head_ref, head_repo, state, created_at, updated_at) VALUES ((SELECT id FROM forges LIMIT 1), ?, 12, 'https://git.example/acme/app/pulls/12', 'abc', ?, 'fork/app', 'open', 0, 0)`, bp.Repo, bp.Branch); err != nil {
		t.Fatal(err)
	}
	a.shipDone(t, round)
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsEnded || !strings.Contains(got.Text, "over") || !strings.Contains(got.Text, bp.Branch) {
		t.Fatalf("got %+v", got)
	}
}

// A skipped round nobody will release is over.
func TestAwaitShipNewsSkippedRoundEnds(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, ended_at = ?, reason = ? WHERE id = ?`, RoundSkipped, a.clockNow().UnixMilli(), roundCancelledBy+" a person", round); err != nil {
		t.Fatal(err)
	}
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsEnded || !strings.Contains(got.Text, "over") {
		t.Fatalf("got %+v", got)
	}
	if got.Pull != nil || strings.Contains(got.Text, "PR ") {
		t.Fatalf("no pull request is recorded, yet %+v", got)
	}
}

// A shipped round whose pull request was closed without merging names it but
// carries no Pull: the agent has that to read.
func TestAwaitShipNewsShippedPullClosedCarriesNoPull(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "closed")
	a.shipDone(t, round)
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsEnded || got.Pull != nil || !strings.Contains(got.Text, "PR 12, is closed") {
		t.Fatalf("got %+v", got)
	}
}

// An ended round names its branch's merged pull request, which may be an
// earlier round's, but carries no Pull.
func TestAwaitShipNewsEndedNamesThePullRequest(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "merged")
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, ended_at = ?, reason = ? WHERE id = ?`, RoundSkipped, a.clockNow().UnixMilli(), roundCancelledBy+" a person", round); err != nil {
		t.Fatal(err)
	}
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsEnded || got.Pull != nil || !strings.Contains(got.Text, "PR 12 (merged): https://git.example/acme/app/pulls/12 Nothing more is waiting on you here.") {
		t.Fatalf("got %+v", got)
	}
}

// A round that ends once its run has, with the branch's pull request open,
// carries it: the work is in it.
func TestAwaitShipNewsEndedWithAnOpenPullCarriesIt(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "open")
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ? WHERE id = (SELECT run_id FROM work_log WHERE id = ?)`, a.clockNow().UnixMilli(), round); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, ended_at = ? WHERE id = ?`, RoundDone, a.clockNow().UnixMilli(), round); err != nil {
		t.Fatal(err)
	}
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsEnded || got.Pull == nil || got.Pull.Number != 12 || !strings.Contains(got.Text, "PR 12 (open)") {
		t.Fatalf("got %+v", got)
	}
}

// A ship Waypoint stopped names the pull request in its text but carries no
// Pull, so the client leaves the turn with the agent.
func TestAwaitShipNewsStoppedShipCarriesNoPull(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "open")
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_stop', 'the forge refused the push') WHERE id = ?`, round); err != nil {
		t.Fatal(err)
	}
	got := a.await(held.Key, time.Second)
	if got.Outcome != ShipNewsEnded || got.Pull != nil || !strings.Contains(got.Text, "the forge refused the push") || !strings.Contains(got.Text, "PR 12 (open)") {
		t.Fatalf("got %+v", got)
	}
}

// A failed round Waypoint will release keeps the wait going for the pull
// request it opens.
func TestAwaitShipNewsReleasedRoundKeepsWaiting(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, ended_at = ? WHERE id = ?`, RoundFailed, a.clockNow().UnixMilli(), round); err != nil {
		t.Fatal(err)
	}
	if got := a.await(held.Key, 80*time.Millisecond); got.Outcome != ShipNewsWaiting {
		t.Fatalf("got %+v", got)
	}
}

func TestAwaitShipNewsTimesOut(t *testing.T) {
	a, held, _ := shipNewsEnv(t)
	start := time.Now()
	got := a.await(held.Key, 80*time.Millisecond)
	if got.Outcome != ShipNewsWaiting || time.Since(start) < 70*time.Millisecond {
		t.Fatalf("got %+v after %v", got, time.Since(start))
	}
}

// While a wait is open (and for a moment after) the round's news stays
// queued for it: neither the post to an idle session nor the Stop takes it.
func TestShipNewsHeldWhileAWaiterIsOpen(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	end := a.s.openShipWait(a.session, held.ID)
	key := a.queueNews(t, "audit:", round, "findings")
	other := a.queueNews(t, "shipped:", round, "not the waiter's")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	a.s.postToSession(a.ctx, a.session, false)
	var taken []*SessionMessage
	err := a.s.write(a.ctx, a.ag, func(tx *tx) error {
		x, err := scanSession(tx.QueryRowContext(a.ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, a.session), a.s.nowMS())
		if err != nil {
			return err
		}
		taken, err = a.s.takeMessages(a.ctx, tx, x, "stop", false, false, -1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range taken {
		if m.stepKey == key {
			t.Fatalf("the Stop took the round's news: %+v", m)
		}
	}
	if st, _ := a.messageState(key); st != MessageQueued {
		t.Errorf("round news is %s while a waiter is open", st)
	}
	if st, _ := a.messageState(other); st == MessageQueued {
		t.Errorf("the non-held message is still %s after the Stop", st)
	}
	end()
	a.s.postToSession(a.ctx, a.session, false)
	if st, _ := a.messageState(key); st != MessageQueued {
		t.Errorf("round news is %s inside the linger", st)
	}
}

// The waiter went away without taking it: the news goes the normal way.
func TestShipNewsDeliveredWhenTheWaiterLapses(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	end := a.s.openShipWait(a.session, held.ID)
	key := a.queueNews(t, "audit:", round, "findings")
	end()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	a.s.shipWaitLapsed(a.ctx, a.session)
	if st, _ := a.messageState(key); st != MessageQueued {
		t.Fatalf("delivered inside the linger: %s", st)
	}
	a.setClock(a.clockNow().Add(shipWaitLinger + time.Second))
	a.s.shipWaitLapsed(a.ctx, a.session)
	if st, _ := a.messageState(key); st != MessageSending {
		t.Fatalf("after the lapse the news is %s", st)
	}
}

// An ack delivers only what a wait on the task returns: another task's
// audit news and a message that is no round's news stay queued.
func TestAckShipNewsLeavesOtherMessagesQueued(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other", Agent: "claude"})
	res, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, body, created_at, updated_at) VALUES (?, 'review', 'done', '', ?, ?)`, other.ID, a.clockNow().UnixMilli(), a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	otherRound, _ := res.LastInsertId()
	keys := []string{
		a.queueNews(t, "audit:", round, "this task's findings"),
		a.queueNews(t, "audit:", otherRound, "another task's audit"),
		a.queueNews(t, "shipped:", round, "not a round's findings"),
	}
	var ids []int64
	for _, k := range keys {
		var id int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM session_messages WHERE step_key = ?`, k).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := a.s.AckShipNews(a.ctx, a.ag, a.cli, "box", held.Key, ids); err != nil {
		t.Fatal(err)
	}
	if st, via := a.messageState(keys[0]); st != MessageDelivered || via != "ship" {
		t.Errorf("the task's findings: %s via %q", st, via)
	}
	for _, k := range keys[1:] {
		if st, _ := a.messageState(k); st != MessageQueued {
			t.Errorf("%s was acked: %s", k, st)
		}
	}
}

// A wait tells a task's round and pull request, so the actor must be able to
// read the task: its own session is not enough.
func TestShipNewsNeedsTheTaskToBeReadable(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.openPull(t, round, "open")
	a.shipDone(t, round)
	zed := a.user("zed", false)
	tok, _, err := a.s.CreateToken(a.ctx, zed, TokenSpec{Name: "zed", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := a.s.TokenActor(a.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{hook("box", "cli-z", "SessionStart", func(*HookEvent) {})}); err != nil {
		t.Fatal(err)
	}
	if got, err := a.s.AwaitShipNews(a.ctx, ag, "cli-z", "box", held.Key, 0); err == nil {
		t.Errorf("a wait on a task the actor can't read answered: %+v", got)
	}
	if err := a.s.AckShipNews(a.ctx, ag, "cli-z", "box", held.Key, nil); err == nil {
		t.Error("an ack on a task the actor can't read was taken")
	}
	if got := a.await(held.Key, 0); got.Outcome != ShipNewsPull {
		t.Errorf("the task's own agent got %+v", got)
	}
}

// takeStop is what a Stop hook takes for the session.
func (a *apEnv) takeStop(t *testing.T) []*SessionMessage {
	t.Helper()
	var taken []*SessionMessage
	err := a.s.write(a.ctx, a.ag, func(tx *tx) error {
		x, err := scanSession(tx.QueryRowContext(a.ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, a.session), a.s.nowMS())
		if err != nil {
			return err
		}
		taken, err = a.s.takeMessages(a.ctx, tx, x, "stop", false, false, -1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return taken
}

// What a wait holds doesn't use up the messages a hook takes at once, however
// many it holds: a message queued behind more held ones than one read of the
// queue covers still goes.
func TestHeldShipNewsDoesNotCrowdOutOtherMessages(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	defer a.s.openShipWait(a.session, held.ID)()
	key := strings.TrimSuffix(newsKey(t, a, "audit:", round), "done")
	for n := range hookTakePage + 1 {
		if _, err := a.s.storeMessage(a.ctx, a.session, "held findings", key+itoa64(int64(n)), messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.s.storeMessage(a.ctx, a.session, "do this next", "", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if taken := a.takeStop(t); len(taken) != 1 || taken[0].Body != "do this next" {
		t.Fatalf("took %d messages: %+v", len(taken), taken)
	}
}

// A hook takes hookTakeMax messages at once, oldest first; the rest go with
// the next.
func TestHookTakesAtMostItsCapOfMessages(t *testing.T) {
	a, _, _ := shipNewsEnv(t)
	for n := range hookTakeMax + 5 {
		if _, err := a.s.storeMessage(a.ctx, a.session, "message "+itoa64(int64(n)), "", messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	first := a.takeStop(t)
	if len(first) != hookTakeMax || first[0].Body != "message 0" {
		t.Fatalf("took %d messages first", len(first))
	}
	if rest := a.takeStop(t); len(rest) != 5 || rest[0].Body != "message "+itoa64(hookTakeMax) {
		t.Fatalf("took %d messages next", len(rest))
	}
}

// Behind exactly a page of held news, a hook still takes hookTakeMax others,
// then the rest: the cap counts only what it hands over.
func TestHookCapCountsOnlyWhatIsntHeld(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	defer a.s.openShipWait(a.session, held.ID)()
	key := strings.TrimSuffix(newsKey(t, a, "audit:", round), "done")
	for n := range hookTakePage {
		if _, err := a.s.storeMessage(a.ctx, a.session, "held findings", key+itoa64(int64(n)), messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	for n := range hookTakeMax + 5 {
		if _, err := a.s.storeMessage(a.ctx, a.session, "message "+itoa64(int64(n)), "", messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	if first := a.takeStop(t); len(first) != hookTakeMax || first[0].Body != "message 0" || first[hookTakeMax-1].Body != "message "+itoa64(hookTakeMax-1) {
		t.Fatalf("took %d messages first", len(first))
	}
	if rest := a.takeStop(t); len(rest) != 5 || rest[0].Body != "message "+itoa64(hookTakeMax) {
		t.Fatalf("took %d messages next", len(rest))
	}
}

// A full take of news on a stop doesn't keep back the task queued behind it:
// the task takes the newest one's place, so the stop continues, and the news
// left over waits for a turn (a stop never continues for news alone).
func TestStopTakesATaskQueuedBehindAFullTakeOfNews(t *testing.T) {
	a, _, _ := shipNewsEnv(t)
	for n := range hookTakeMax {
		if _, err := a.s.storeMessage(a.ctx, a.session, "news "+itoa64(int64(n)), "", messageFrom{}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.s.storeMessage(a.ctx, a.session, "the task", "", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	took := a.takeStop(t)
	if len(took) != hookTakeMax || took[0].Body != "news 0" || took[hookTakeMax-1].Body != "the task" {
		t.Fatalf("took %d messages: %v", len(took), took)
	}
	if rest := a.takeStop(t); len(rest) != 0 {
		t.Errorf("a stop took %d messages of news alone", len(rest))
	}
}

// countingQ counts the single-row lookups made through it.
type countingQ struct {
	queryer
	rows int
}

func (c *countingQ) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	c.rows++
	return c.queryer.QueryRowContext(ctx, q, args...)
}

// The hold check looks an audit's task up once for all of its messages, an
// audit of no task included, and holds only the waited task's.
func TestShipWaitHolderLooksAnAuditUpOnce(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	defer a.s.openShipWait(a.session, held.ID)()
	key := strings.TrimSuffix(newsKey(t, a, "audit:", round), "done")
	q := &countingQ{queryer: a.s.db.R}
	holds := a.s.shipWaits.holder(a.ctx, q, a.s.now(), a.session)
	if !holds(&SessionMessage{stepKey: key + "1"}) || q.rows == 0 {
		t.Fatalf("the round's audit news isn't held (%d lookups)", q.rows)
	}
	first := q.rows
	if !holds(&SessionMessage{stepKey: key + "2"}) || q.rows != first {
		t.Errorf("a second message of the audit: %d lookups after %d", q.rows, first)
	}
	if holds(&SessionMessage{stepKey: "audit:987654:1"}) {
		t.Error("news of an audit with no task is held")
	}
	none := q.rows
	if holds(&SessionMessage{stepKey: "audit:987654:2"}) || q.rows != none {
		t.Errorf("a second message of an audit with no task: %d lookups after %d", q.rows, none)
	}
	if holds(&SessionMessage{stepKey: ""}) || holds(&SessionMessage{stepKey: "shipped:" + itoa64(round)}) || q.rows != none {
		t.Errorf("a message that is no audit's or check's news was looked up or held (%d lookups after %d)", q.rows, none)
	}
}

// Messages on both sides of a read's end, behind held news, go oldest first
// and none is skipped or taken twice.
func TestHookTakesMessagesAcrossReadsOfTheQueue(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	defer a.s.openShipWait(a.session, held.ID)()
	key := strings.TrimSuffix(newsKey(t, a, "audit:", round), "done")
	store := func(body, stepKey string) {
		t.Helper()
		if _, err := a.s.storeMessage(a.ctx, a.session, body, stepKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	// 195 held, then 25 to take: 5 end the first read of 200, 20 follow it.
	for n := range 195 {
		store("held findings", key+itoa64(int64(n)))
	}
	for n := range 25 {
		store("message "+itoa64(int64(n)), "")
	}
	var got []string
	for _, m := range append(a.takeStop(t), a.takeStop(t)...) {
		got = append(got, m.Body)
	}
	if len(got) != 25 {
		t.Fatalf("took %d messages: %v", len(got), got)
	}
	for n, body := range got {
		if body != "message "+itoa64(int64(n)) {
			t.Fatalf("message %d taken is %q: %v", n, body, got)
		}
	}
	if rest := a.takeStop(t); len(rest) != 0 {
		t.Errorf("took %d more", len(rest))
	}
}

// Non-Claude CLI-polled harnesses that send UserPromptSubmit (Antigravity today;
// Codex, OpenCode, Gemini CLI as their prompt hooks land) don't receive tmux
// prompt-typing, so if wp ship's AwaitShipNews wait drops (e.g. --no-wait or a
// server restart), unheld review/check and round-bound audit findings are
// delivered when the user resumes the thread via UserPromptSubmit — while
// respecting active/lingering AwaitShipNews holds, /wp stop, agent pauses,
// unbound standalone audits, ended rounds, unrelated active work, and Claude
// Code's existing behavior (WP-2139).
func TestCLIPolledPromptDeliversUnheldReviewNews(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	// deliverCLIReview transitions the review round to RoundRunning in the same
	// transaction it queues review:<roundID> (autopilot_step.go:1883-1897).
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, round); err != nil {
		t.Fatal(err)
	}
	reviewKey := "review:" + itoa64(round)
	if _, err := a.s.storeMessage(a.ctx, a.session, "review findings for round", reviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	auditKey := a.queueNews(t, "audit:", round, "audit findings for round")
	checkKey := a.queueNews(t, "check:", round, "mark check disagreed")
	// Standalone audit not bound to any review round or PR must wait for start/stop (2609.3).
	resAud, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key)
		VALUES (?, (SELECT id FROM forges LIMIT 1), 'acme/app', 'branch', ?, ?, '')`, a.p.ID, a.admin.ID(), a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	standaloneAuditID, _ := resAud.LastInsertId()
	standaloneAuditKey := "audit:" + itoa64(standaloneAuditID) + ":done"
	if _, err := a.s.storeMessage(a.ctx, a.session, "standalone audit findings", standaloneAuditKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	otherKey := "work:next-task"
	if _, err := a.s.storeMessage(a.ctx, a.session, "unrelated active work", otherKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	promptHook := func(e *apEnv, cliName, prompt string) *HookResult {
		t.Helper()
		res, err := e.s.SessionHook(e.ctx, e.ag, []HookEvent{{
			Event:     "UserPromptSubmit",
			SessionID: e.cli,
			Machine:   "box",
			CLI:       cliName,
			Prompt:    prompt,
			At:        e.clockNow().UnixMilli(),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// 1. While an AwaitShipNews wait holds this task's round news (and inside its
	// 15s reconnect linger after normal return), UserPromptSubmit must NOT steal it.
	endWait := a.s.openShipWait(a.session, held.ID)
	resHeld := promptHook(a, "antigravity", "status?")
	for _, k := range []string{reviewKey, auditKey, checkKey, standaloneAuditKey, otherKey} {
		if st, _ := a.messageState(k); st != MessageQueued {
			t.Fatalf("while ship wait is open, %s became %s (text=%q)", k, st, resHeld.Text)
		}
	}
	if resHeld.Text != "" {
		t.Fatalf("expected empty prompt text while ship wait is open, got %q", resHeld.Text)
	}
	endWait()
	a.setClock(a.clockNow().Add(shipWaitLinger / 2))
	if resLinger := promptHook(a, "antigravity", "still inside linger"); resLinger.Text != "" {
		t.Fatalf("expected empty prompt text inside shipWaitLinger, got %q", resLinger.Text)
	}
	for _, k := range []string{reviewKey, auditKey, checkKey} {
		if st, _ := a.messageState(k); st != MessageQueued {
			t.Fatalf("inside shipWaitLinger, %s became %s", k, st)
		}
	}

	// 2. Once linger elapses, /wp stop and agent pause must still suppress prompt
	// delivery of active review/check/audit findings (2609.1).
	a.setClock(a.clockNow().Add(shipWaitLinger + time.Second))
	if resStop := promptHook(a, "antigravity", "/wp stop"); resStop.Block != SessionStoppedLine {
		t.Fatalf("/wp stop = %+v", resStop)
	}
	if resLeft := promptHook(a, "antigravity", "hello while stopped"); resLeft.Text != "" {
		t.Fatalf("expected empty prompt text after /wp stop, got %q", resLeft.Text)
	}
	for _, k := range []string{reviewKey, auditKey, checkKey} {
		if st, _ := a.messageState(k); st != MessageQueued {
			t.Fatalf("after /wp stop, %s became %s", k, st)
		}
	}
	if resCont := promptHook(a, "antigravity", "/wp continue"); !strings.HasPrefix(resCont.Block, SessionContinuedLine) {
		t.Fatalf("/wp continue = %+v", resCont)
	}
	if _, err := a.s.PauseAgents(a.ctx, a.admin, "any", "quota pause", true); err != nil {
		t.Fatal(err)
	}
	if resPaused := promptHook(a, "antigravity", "hello while paused"); resPaused.Text != "" {
		t.Fatalf("expected empty prompt text while paused, got %q", resPaused.Text)
	}
	for _, k := range []string{reviewKey, auditKey, checkKey} {
		if st, _ := a.messageState(k); st != MessageQueued {
			t.Fatalf("while paused, %s became %s", k, st)
		}
	}
	if _, err := a.s.ResumeAgents(a.ctx, a.admin, "any"); err != nil {
		t.Fatal(err)
	}

	// 3. Unheld prompt delivers live review: and check: findings with the proper
	// adversarial-review header (2609.7), while leaving active audit: rows
	// (2609.3, 2624.4) and unrelated active work queued for start/stop.
	res := promptHook(a, "antigravity", "continue")
	for _, want := range []string{"Waypoint, findings from your adversarial review:", "review findings for round", "mark check disagreed"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("expected prompt text to include %q, got %q", want, res.Text)
		}
	}
	if strings.Contains(res.Text, "your next task, queued for when you finished") {
		t.Fatalf("review findings should not use queued-next-task header: %q", res.Text)
	}
	for _, forbid := range []string{"audit findings for round", "standalone audit findings", "unrelated active work"} {
		if strings.Contains(res.Text, forbid) {
			t.Fatalf("%q should stay queued on prompt, got %q", forbid, res.Text)
		}
	}
	for _, k := range []string{reviewKey, checkKey} {
		if st, via := a.messageState(k); st != MessageDelivered || via != "prompt" {
			t.Errorf("%s: got state=%s via=%q, want delivered via prompt", k, st, via)
		}
	}
	for _, k := range []string{auditKey, standaloneAuditKey, otherKey} {
		if st, _ := a.messageState(k); st != MessageQueued {
			t.Errorf("%s became %s, want queued", k, st)
		}
	}

	// 4. Stale review:/check: news from an ended round is cancelled, never delivered
	// on prompt (2609.6, 2624.1), and a canceled AwaitShipNews wait (ctx.Done)
	// drops its hold immediately without a 15s linger delay (2609.5, 2624.5).
	a3, held3, round3 := shipNewsEnv(t)
	if _, err := a3.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'codex' WHERE id = ?`, a3.session); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancelWait := context.WithCancel(a3.ctx)
	waitErrCh := make(chan error, 1)
	go func() {
		_, err := a3.s.AwaitShipNews(waitCtx, a3.ag, a3.cli, "box", held3.Key, 10*time.Second)
		waitErrCh <- err
	}()
	// Synchronize deterministically on shipWaits registration before cancelling (2624.5).
	regDeadline := time.Now().Add(5 * time.Second)
	for !a3.s.shipWaits.held(a3.session, shipWaitKey{task: held3.ID}, a3.s.now()) {
		if time.Now().After(regDeadline) {
			cancelWait()
			t.Fatal("AwaitShipNews never registered its ship wait hold")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelWait()
	if err := <-waitErrCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("AwaitShipNews on ctx.Done returned unexpected error: %v", err)
	}
	if a3.s.shipWaits.held(a3.session, shipWaitKey{task: held3.ID}, a3.s.now()) {
		t.Fatal("ship wait hold lingered after ctx.Done disconnect")
	}
	liveReviewKey := "review:" + itoa64(round3)
	if _, err := a3.s.storeMessage(a3.ctx, a3.session, "codex findings right after disconnect", liveReviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	// No clock advance: disconnected wait must not linger 15s (2609.5).
	resAfterCancel := promptHook(a3, "codex", "resume after disconnect")
	if !strings.Contains(resAfterCancel.Text, "codex findings right after disconnect") {
		t.Fatalf("expected immediate delivery after ctx.Done disconnect, got %q", resAfterCancel.Text)
	}
	// Verify an ended/interrupted round's review: AND check: news are cancelled rather
	// than delivered on prompt or returned by AwaitShipNews (2609.6, 2615.1, 2624.1).
	resEnded, err := a3.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, body, created_at, updated_at) VALUES (?, 'review', 'interrupted', '', ?, ?)`, held3.ID, a3.clockNow().UnixMilli(), a3.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	endedRound, _ := resEnded.LastInsertId()
	staleReviewKey := "review:" + itoa64(endedRound)
	if _, err := a3.s.storeMessage(a3.ctx, a3.session, "stale interrupted review", staleReviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	staleCheckKey := a3.queueNews(t, "check:", endedRound, "stale interrupted check")
	// AwaitShipNews must also ignore ended-round review:/check: messages (2615.1, 2624.1).
	if gotWait := a3.await(held3.Key, 50*time.Millisecond); gotWait.Outcome == ShipNewsFindings || strings.Contains(gotWait.Text, "stale interrupted") {
		t.Fatalf("ended round review/check message must not be returned by AwaitShipNews: %+v", gotWait)
	}
	a3.setClock(a3.clockNow().Add(shipWaitLinger + time.Second))
	if resStale := promptHook(a3, "codex", "next prompt"); strings.Contains(resStale.Text, "stale interrupted") {
		t.Fatalf("ended round review/check message must not be delivered: %q", resStale.Text)
	}
	for _, k := range []string{staleReviewKey, staleCheckKey} {
		if st, _ := a3.messageState(k); st != "cancelled" {
			t.Errorf("ended round message %s state = %s, want cancelled", k, st)
		}
	}
	// Missing work_log round ID must also be treated as ended (cancelled, not fail-open; 2619.4).
	missingReviewKey := "review:999999"
	if _, err := a3.s.storeMessage(a3.ctx, a3.session, "orphan review with missing round", missingReviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if resMissing := promptHook(a3, "codex", "missing round prompt"); strings.Contains(resMissing.Text, "orphan review with missing round") {
		t.Fatalf("missing round review message must not be delivered: %q", resMissing.Text)
	}
	if st, _ := a3.messageState(missingReviewKey); st != "cancelled" {
		t.Errorf("missing round review message state = %s, want cancelled", st)
	}

	// 4b. When advanceRound ends a round via the shipEnds (ShipSpent) early return,
	// queued check: news for that round is cancelled so UserPromptSubmit does not
	// deliver stale check instructions for a stopped round (2621.2).
	a4, _, round4 := shipNewsEnv(t)
	if _, err := a4.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity' WHERE id = ?`, a4.session); err != nil {
		t.Fatal(err)
	}
	spentCheckKey := a4.queueNews(t, "check:", round4, "stale check on ship-spent round")
	shipFirst := a4.clockNow().Add(-shipGiveUp - time.Minute).UnixMilli()
	if _, err := a4.s.db.W.Exec(`UPDATE work_log SET state = ?, before_pr = json_set(before_pr, '$.ship_first', ?, '$.ship_err', 'forge 500') WHERE id = ?`,
		RoundDone, shipFirst, round4); err != nil {
		t.Fatal(err)
	}
	if _, err := a4.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ? WHERE id = (SELECT run_id FROM work_log WHERE id = ?)`,
		a4.clockNow().Add(-time.Minute).UnixMilli(), round4); err != nil {
		t.Fatal(err)
	}
	if _, err := a4.s.advanceRound(a4.ctx, round4); err != nil {
		t.Fatal(err)
	}
	if st, _ := a4.messageState(spentCheckKey); st != "cancelled" {
		t.Fatalf("shipEnds round check message state = %s, want cancelled", st)
	}
	if resSpent := promptHook(a4, "antigravity", "after ship give-up"); strings.Contains(resSpent.Text, "stale check on ship-spent round") {
		t.Fatalf("shipEnds round check message must not be delivered on prompt: %q", resSpent.Text)
	}

	// 5. Claude Code sessions (explicitly pinned to cli='claude') keep existing
	// behavior: active review:, check:, and audit: messages wait for start/stop/tmux,
	// not UserPromptSubmit (2609.8).
	a2, _, round2 := shipNewsEnv(t)
	if _, err := a2.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'claude' WHERE id = ?`, a2.session); err != nil {
		t.Fatal(err)
	}
	claudeReview := "review:" + itoa64(round2)
	if _, err := a2.s.storeMessage(a2.ctx, a2.session, "claude review findings", claudeReview, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	claudeAudit := a2.queueNews(t, "audit:", round2, "claude audit findings")
	claudeCheck := a2.queueNews(t, "check:", round2, "claude check findings")
	resClaude := promptHook(a2, "claude", "continue")
	for _, forbid := range []string{"claude review findings", "claude audit findings", "claude check findings"} {
		if strings.Contains(resClaude.Text, forbid) {
			t.Fatalf("claude session should not take active news %q on prompt, got %q", forbid, resClaude.Text)
		}
	}
	for _, k := range []string{claudeReview, claudeAudit, claudeCheck} {
		if st, _ := a2.messageState(k); st != MessageQueued {
			t.Errorf("claude %s became %s, want queued", k, st)
		}
	}

	// 6. Overlapping openWait: stale waiter ending with linger=false must NOT
	// clobber a newer waiter's active 15s linger, and firstWake on Stop behind
	// hookTakeMax passive rows must cancel ended-round review:/check: rows rather
	// than waking on them.
	a5, held5, round5 := shipNewsEnv(t)
	end1 := a5.s.openWait(a5.session, held5.ID, 0)
	end2 := a5.s.openWait(a5.session, held5.ID, 0)
	end2(true)  // waiter 2 returned findings and set 15s ack linger
	end1(false) // stale waiter 1 disconnected after waiter 2 returned
	if !a5.s.shipWaits.held(a5.session, shipWaitKey{task: held5.ID}, a5.s.now()) {
		t.Fatal("stale end(false) clobbered overlapping waiter's 15s linger")
	}
	a5.setClock(a5.clockNow().Add(shipWaitLinger + time.Second))
	// Fresh checks waiter clearing old checks linger must also clear e.until on disconnect.
	endChk1 := a5.s.openWait(a5.session, held5.ID, 42)
	endChk1(true)
	endChk2 := a5.s.openWait(a5.session, held5.ID, 42)
	endChk2(false)
	if a5.s.shipWaits.held(a5.session, shipWaitKey{task: held5.ID}, a5.s.now()) {
		t.Fatal("fresh checks waiter disconnect left stale checks linger in e.until")
	}
	// RoundDone + undecided check: stays live under cancelEndedRoundNews,
	// whereas RoundDone + review_again_decisions row is treated as ended.
	// Place it behind hookTakeMax passive rows so Stop reaches firstWake.
	for n := range hookTakeMax {
		if _, err := a5.s.storeMessage(a5.ctx, a5.session, "passive "+itoa64(int64(n)), "passive:"+itoa64(int64(n)), messageFrom{}, true); err != nil {
			t.Fatal(err)
		}
	}
	liveDoneCheck := a5.queueNews(t, "check:", round5, "live done check before decision")
	if _, err := a5.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundDone, round5); err != nil {
		t.Fatal(err)
	}
	r5, err := roundByID(a5.ctx, a5.s.db.R, round5)
	if err != nil {
		t.Fatal(err)
	}
	a5.s.cancelEndedRoundNews(a5.ctx, round5, r5)
	if st, _ := a5.messageState(liveDoneCheck); st != MessageQueued {
		t.Fatalf("undecided RoundDone check became %s under cancelEndedRoundNews, want queued", st)
	}
	if _, err := a5.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, arm, created_at) VALUES (?, ?, ?, ?)`, round5, held5.ID, AgainEnough, a5.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Stop fills hookTakeMax passive rows and reaches firstWake: it must cancel
	// the decided RoundDone check and NOT wake the stop.
	if taken := a5.takeStop(t); len(taken) != 0 {
		t.Fatalf("firstWake woke stop on stale decided check: %+v", taken)
	}
	if st, _ := a5.messageState(liveDoneCheck); st != "cancelled" {
		t.Errorf("stale decided check %s state = %s, want cancelled", liveDoneCheck, st)
	}
}

// WP-2169: postToSession must cancel queued review:/check: news whose round has
// ended instead of posting stale instructions to an idle session, while still
// posting live messages.
func TestPostToSessionCancelsEndedRoundReviewNews(t *testing.T) {
	a, _, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE runners SET features = '["autopilot","autopilot_review","t3_message","tmux_message"]' WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-test', state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	reviewKey := "review:" + itoa64(round)
	if _, err := a.s.storeMessage(a.ctx, a.session, "stale review findings", reviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	checkKey := a.queueNews(t, "check:", round, "stale check findings")
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundInterrupted, round); err != nil {
		t.Fatal(err)
	}

	jobsBefore := len(a.jobs)
	a.s.postToSession(a.ctx, a.session, false)

	for _, key := range []string{reviewKey, checkKey} {
		if st, _ := a.messageState(key); st != "cancelled" {
			t.Errorf("ended-round %s state = %s, want cancelled", key, st)
		}
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("postToSession enqueued %d job(s) for ended-round news, want 0", len(a.jobs)-jobsBefore)
	}

	// A live round's review: message alongside another ended round's message:
	// the ended one is cancelled, and only the live one is posted.
	a2, _, liveRound := shipNewsEnv(t)
	if _, err := a2.s.db.W.Exec(`UPDATE runners SET features = '["autopilot","autopilot_review","t3_message","tmux_message"]' WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	if _, err := a2.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-test', state = 'idle' WHERE id = ?`, a2.session); err != nil {
		t.Fatal(err)
	}
	missingKey := "review:999999"
	if _, err := a2.s.storeMessage(a2.ctx, a2.session, "orphan review", missingKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	liveKey := "review:" + itoa64(liveRound)
	if _, err := a2.s.storeMessage(a2.ctx, a2.session, "live review findings", liveKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	liveCheckKey := a2.queueNews(t, "check:", liveRound, "live check findings")
	jobsBefore2 := len(a2.jobs)
	a2.s.postToSession(a2.ctx, a2.session, false)

	if st, _ := a2.messageState(missingKey); st != "cancelled" {
		t.Errorf("missing-round %s state = %s, want cancelled", missingKey, st)
	}
	for _, key := range []string{liveKey, liveCheckKey} {
		if st, _ := a2.messageState(key); st != MessageSending {
			t.Errorf("live-round %s state = %s, want %s", key, st, MessageSending)
		}
	}
	if len(a2.jobs) != jobsBefore2+1 {
		t.Fatalf("postToSession enqueued %d job(s) for live review/check news, want 1", len(a2.jobs)-jobsBefore2)
	}
	if got := string(a2.jobs[jobsBefore2].Input); strings.Contains(got, "orphan review") || !strings.Contains(got, "live review findings") || !strings.Contains(got, "live check findings") {
		t.Errorf("posted job body = %s, want live review and check findings without orphan review", got)
	}
}

// A done round's pull request is merged or closed while it waits on the
// session's marks: its check: news must not reach the idle session
// afterwards, whether the open run settles (audit 2746.1), the run ended
// first so nothing settles it (2801.1), or the row was being sent when the
// round settled and its job put it back (2801.2).
func TestSettledDoneRoundCheckNewsIsNotPosted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		runEnds bool  // the run is paused, and its claim lapses, before the pull request goes
		sending int64 // the row is in this batch when the round settles
		want    int   // advanceRound's outcome
	}{
		{name: "open run settles", want: doSettle},
		{name: "run ended first", runEnds: true, want: doNothing},
		{name: "sent back after settling", sending: 1, want: doSettle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, held, round := shipNewsEnv(t)
			if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', state = 'idle' WHERE id = ?`, a.session); err != nil {
				t.Fatal(err)
			}
			checkKey := a.queueNews(t, "check:", round, "re-mark the findings")
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundDone, round); err != nil {
				t.Fatal(err)
			}
			if tc.runEnds {
				if _, err := a.s.AgentPause(a.ctx, a.ag, held.Key, ""); err != nil {
					t.Fatal(err)
				}
				// The claim lapses, so the paused run no longer carries the round.
				if _, err := a.s.db.W.Exec(`UPDATE issues SET claimed_by = '' WHERE id = ?`, held.ID); err != nil {
					t.Fatal(err)
				}
				if open, err := roundRunOpen(a.ctx, a.s.db.R, round); err != nil || open {
					t.Fatalf("roundRunOpen = %v, %v after the pause; want false", open, err)
				}
			}
			if tc.sending != 0 {
				if _, err := a.s.db.W.Exec(`INSERT INTO message_batches(id, session_id, created_at) VALUES (?, ?, 1)`, tc.sending, a.session); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE session_messages SET state = ?, sent_with = ? WHERE step_key = ?`, MessageSending, tc.sending, checkKey); err != nil {
					t.Fatal(err)
				}
			}
			var made int64
			if err := a.s.db.R.QueryRow(`SELECT created_at FROM work_log WHERE id = ?`, round).Scan(&made); err != nil {
				t.Fatal(err)
			}
			bp := roundBeforePR(a.ctx, a.s.db.R, round)
			if ended, err := roundNewsEnded(a.ctx, a.s.db.R, checkKey); err != nil || ended {
				t.Fatalf("roundNewsEnded = %v, %v before the pull request went; want live", ended, err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, url, state, head_ref, created_at, updated_at)
				VALUES ((SELECT id FROM forges LIMIT 1), ?, 77, 'u', 'merged', ?, ?, ?)`, bp.Repo, bp.Branch, made-1000, made+1000); err != nil {
				t.Fatal(err)
			}
			out, err := a.s.advanceRound(a.ctx, round)
			if err != nil || out.Do != tc.want {
				t.Fatalf("advanceRound = %+v, %v; want Do %d", out, err, tc.want)
			}
			if tc.sending != 0 {
				a.s.unsendBatch(a.ctx, tc.sending)
				if st, _ := a.messageState(checkKey); st != MessageQueued {
					t.Fatalf("%s state = %s after unsendBatch, want %s", checkKey, st, MessageQueued)
				}
			}
			jobsBefore := len(a.jobs)
			a.s.postToSession(a.ctx, a.session, false)

			if st, _ := a.messageState(checkKey); st != "cancelled" {
				t.Errorf("settled round %s state = %s, want %s", checkKey, st, "cancelled")
			}
			for _, j := range a.jobs[jobsBefore:] {
				if strings.Contains(string(j.Input), "re-mark the findings") {
					t.Errorf("the settled round's news was posted: %s", j.Input)
				}
			}
		})
	}
}

// A check: row's audit must be the round's mark check, named by its request
// key exactly: any other key leaves no round, so its news has ended (2801.3).
func TestCheckAuditRound(t *testing.T) {
	for key, want := range map[string]int64{
		"review-round:12:check":          12,
		"review-round:12:sonnet":         0,
		"review-round:12":                0,
		"review-round:012:check":         0,
		"review-round:x:check":           0,
		"review-round:+12:check":         0,
		"xreview-round:12:check":         0,
		"review-round:12:checkx":         0,
		"review-round:12:check:abc1234":  12,
		"review-round:012:check:abc1234": 0,
		"review-round:12:check:":         0,
	} {
		got, ok := checkAuditRound(key)
		if want == 0 && ok || want != 0 && (!ok || got != want) {
			t.Errorf("checkAuditRound(%q) = %d, %v; want %d", key, got, ok, want)
		}
	}
}

// Only non-passive review:/check: news of an ended round is cancelled: other
// news of the same round is still posted, a passive review: row stays queued
// for prompt delivery, and a row that left 'queued' after postToSession read
// it is left as it is (audit 2746.8, 2746.10).
func TestPostToSessionCancelsOnlyActiveRoundNews(t *testing.T) {
	a, _, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE runners SET features = '["autopilot","autopilot_review","t3_message","tmux_message"]' WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-test', state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	passiveKey := "review:" + itoa64(round)
	if _, err := a.s.storeMessage(a.ctx, a.session, "passive review notice", passiveKey, messageFrom{}, true); err != nil {
		t.Fatal(err)
	}
	otherKey := "stage:" + itoa64(round) + ":fix"
	if _, err := a.s.storeMessage(a.ctx, a.session, "other news of the round", otherKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundInterrupted, round); err != nil {
		t.Fatal(err)
	}
	jobsBefore := len(a.jobs)
	a.s.postToSession(a.ctx, a.session, false)

	if st, _ := a.messageState(passiveKey); st != MessageQueued {
		t.Errorf("passive %s state = %s, want %s", passiveKey, st, MessageQueued)
	}
	if st, _ := a.messageState(otherKey); st != MessageSending {
		t.Errorf("%s state = %s, want %s", otherKey, st, MessageSending)
	}
	if len(a.jobs) != jobsBefore+1 || !strings.Contains(string(a.jobs[jobsBefore].Input), "other news of the round") {
		t.Fatalf("postToSession enqueued %d job(s), want 1 carrying the other news", len(a.jobs)-jobsBefore)
	}

	// The row was read as queued but delivered before the cancel ran.
	checkKey := a.queueNews(t, "check:", round, "delivered meanwhile")
	var m SessionMessage
	if err := a.s.db.R.QueryRow(`SELECT id FROM session_messages WHERE step_key = ?`, checkKey).Scan(&m.ID); err != nil {
		t.Fatal(err)
	}
	m.stepKey = checkKey
	if _, err := a.s.db.W.Exec(`UPDATE session_messages SET state = ? WHERE id = ?`, MessageDelivered, m.ID); err != nil {
		t.Fatal(err)
	}
	if kept := a.s.cancelEndedRoundMessages(a.ctx, a.session, []*SessionMessage{&m}); len(kept) != 0 {
		t.Errorf("ended-round check kept for posting: %+v", kept)
	}
	if st, _ := a.messageState(checkKey); st != MessageDelivered {
		t.Errorf("delivered %s state = %s, want %s", checkKey, st, MessageDelivered)
	}
}

// roundNewsEnded's outcomes for every round state: review: news lives only
// while its round is pending or running; check: news also through a done
// round that is neither shipped, stopped nor decided (audit 2746.5, 2746.9).
func TestRoundNewsEndedOutcomes(t *testing.T) {
	a, _, round := shipNewsEnv(t)
	reviewKey := "review:" + itoa64(round)
	checkKey := newsKey(t, a, "check:", round)
	set := func(state, beforePR string, decided bool) {
		t.Helper()
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, before_pr = ? WHERE id = ?`, state, beforePR, round); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`DELETE FROM review_again_decisions WHERE round_id = ?`, round); err != nil {
			t.Fatal(err)
		}
		if decided {
			if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, arm, created_at)
				SELECT id, issue_id, 'again', 0 FROM work_log WHERE id = ?`, round); err != nil {
				t.Fatal(err)
			}
		}
	}
	var bp string
	if err := a.s.db.R.QueryRow(`SELECT before_pr FROM work_log WHERE id = ?`, round).Scan(&bp); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(bp), &fields); err != nil {
		t.Fatal(err)
	}
	with := func(k string, v any) string {
		m := map[string]any{k: v}
		for k2, v2 := range fields {
			if k2 != k {
				m[k2] = v2
			}
		}
		raw, _ := json.Marshal(m)
		return string(raw)
	}
	cases := []struct {
		name          string
		state, bp     string
		decided       bool
		review, check bool // ended
	}{
		{"pending", RoundPending, bp, false, false, false},
		{"running", RoundRunning, bp, false, false, false},
		{"done awaiting ship", RoundDone, bp, false, true, false},
		{"done and decided", RoundDone, bp, true, true, true},
		{"done and shipped", RoundDone, with("ship_done", true), false, true, true},
		{"done and ship stopped", RoundDone, with("ship_stop", "closed"), false, true, true},
		{"interrupted", RoundInterrupted, bp, false, true, true},
		{"failed", RoundFailed, bp, false, true, true},
		{"skipped", RoundSkipped, bp, false, true, true},
	}
	for _, c := range cases {
		set(c.state, c.bp, c.decided)
		for _, k := range []struct {
			key  string
			want bool
		}{{reviewKey, c.review}, {checkKey, c.check}} {
			got, err := roundNewsEnded(a.ctx, a.s.db.R, k.key)
			if err != nil || got != k.want {
				t.Errorf("%s: roundNewsEnded(%s) = %v, %v; want %v", c.name, k.key, got, err, k.want)
			}
		}
	}
	// A reminder that a fix wasn't pushed outlives the decision until the
	// pull request opens (2864.1).
	set(RoundDone, bp, true)
	if _, err := a.s.db.W.Exec(`UPDATE review_again_decisions SET arm = 'enough' WHERE round_id = ?`, round); err != nil {
		t.Fatal(err)
	}
	unpushed := strings.TrimSuffix(checkKey, ":done") + ":unpushed"
	if got, err := roundNewsEnded(a.ctx, a.s.db.R, unpushed); err != nil || got {
		t.Errorf("roundNewsEnded(%s) = %v, %v; want live", unpushed, got, err)
	}
	for _, key := range []string{"review:x", "review:999999", "check:x:done", "check:999999:done"} {
		if got, err := roundNewsEnded(a.ctx, a.s.db.R, key); err != nil || !got {
			t.Errorf("roundNewsEnded(%s) = %v, %v; want ended", key, got, err)
		}
	}
	// An audit that isn't a round's check has no round to end.
	plain := newsKey(t, a, "audit:", round)
	orphanCheck := "check:" + strings.TrimSuffix(strings.TrimPrefix(plain, "audit:"), ":done") + ":done"
	if got, err := roundNewsEnded(a.ctx, a.s.db.R, orphanCheck); err != nil || !got {
		t.Errorf("roundNewsEnded(%s) for an audit outside a round = %v, %v; want ended", orphanCheck, got, err)
	}
}

// Through postToSession, a done round's review: news and malformed review:
// news are cancelled while its undecided check: news is still posted
// (audit 2746.5, 2746.9).
func TestPostToSessionDoneRoundNews(t *testing.T) {
	a, _, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE runners SET features = '["autopilot","autopilot_review","t3_message","tmux_message"]' WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-test', state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	reviewKey := "review:" + itoa64(round)
	for key, body := range map[string]string{reviewKey: "done round's review findings", "review:x": "malformed review findings"} {
		if _, err := a.s.storeMessage(a.ctx, a.session, body, key, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	checkKey := a.queueNews(t, "check:", round, "re-mark before ship")
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundDone, round); err != nil {
		t.Fatal(err)
	}
	jobsBefore := len(a.jobs)
	a.s.postToSession(a.ctx, a.session, false)

	for _, key := range []string{reviewKey, "review:x"} {
		if st, _ := a.messageState(key); st != "cancelled" {
			t.Errorf("%s state = %s, want cancelled", key, st)
		}
	}
	if st, _ := a.messageState(checkKey); st != MessageSending {
		t.Errorf("undecided done round's %s state = %s, want %s", checkKey, st, MessageSending)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("postToSession enqueued %d job(s), want 1", len(a.jobs)-jobsBefore)
	}
	if got := string(a.jobs[jobsBefore].Input); !strings.Contains(got, "re-mark before ship") || strings.Contains(got, "review findings") {
		t.Errorf("posted job body = %s, want only the check news", got)
	}
}

// When the round's state can't be read, postToSession holds its news back:
// neither posted nor cancelled (audit 2746.3). The read fails in
// roundNewsEnded's decision lookup, which the message query doesn't touch.
func TestPostToSessionHoldsRoundNewsOnReadError(t *testing.T) {
	a, _, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE runners SET features = '["autopilot","autopilot_review","t3_message","tmux_message"]' WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-test', state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	checkKey := a.queueNews(t, "check:", round, "re-mark before ship")
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundDone, round); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`ALTER TABLE review_again_decisions RENAME TO review_again_decisions_gone`); err != nil {
		t.Fatal(err)
	}
	if _, err := roundNewsEnded(a.ctx, a.s.db.R, checkKey); err == nil {
		t.Fatal("roundNewsEnded read no error; the test needs one")
	}
	jobsBefore := len(a.jobs)
	a.s.postToSession(a.ctx, a.session, false)

	if st, _ := a.messageState(checkKey); st != MessageQueued {
		t.Errorf("%s state = %s, want %s", checkKey, st, MessageQueued)
	}
	if len(a.jobs) != jobsBefore {
		t.Errorf("postToSession enqueued %d job(s) for unreadable round news, want 0", len(a.jobs)-jobsBefore)
	}
}

// WP-2639: AwaitShipNews ending with linger=false (ended round or cancelled
// context) or linger=true (timer expiry) must not call s.goBG / bg.Add from an
// untracked time.AfterFunc concurrently with s.Wait(), and Service.Close() must
// cancel pending lapse timers cleanly.
func TestAwaitShipNewsEndDoesNotRaceWithWait(t *testing.T) {
	t.Run("linger false drops immediately, delivers queued news, and does not race Wait", func(t *testing.T) {
		a, held, round := shipNewsEnv(t)
		key := a.queueNews(t, "audit:", round, "findings")
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, a.session); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()

		// Hammer Service.Wait() concurrently with hold==0 open/end cycles so
		// any bg.Add vs bg.Wait race fails under -race, and verify the queued
		// message is actually released and delivered rather than skipped.
		stopWait := make(chan struct{})
		waitDone := make(chan struct{})
		go func() {
			defer close(waitDone)
			for {
				a.s.Wait()
				select {
				case <-stopWait:
					return
				default:
				}
			}
		}()

		for range 20 {
			end := a.s.openWait(a.session, held.ID, 0)
			end(false)
		}
		close(stopWait)
		<-waitDone
		a.s.Wait()

		a.s.shipWaits.mu.Lock()
		timers := len(a.s.shipWaits.timers)
		entries := len(a.s.shipWaits.by[a.session])
		a.s.shipWaits.mu.Unlock()
		if timers != 0 || entries != 0 {
			t.Fatalf("after linger=false: timers=%d entries=%d, want 0/0", timers, entries)
		}
		if st, _ := a.messageState(key); st != MessageSending {
			t.Fatalf("queued news state after linger=false = %s, want %s", st, MessageSending)
		}

		// AwaitShipNews ending with ShipNewsEnded also takes the linger=false
		// path and leaves no pending timers or entries.
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_stop', 'deferred') WHERE id = ?`, round); err != nil {
			t.Fatal(err)
		}
		got := a.await(held.Key, 50*time.Millisecond)
		if got.Outcome != ShipNewsEnded {
			t.Fatalf("got %+v, want %s", got, ShipNewsEnded)
		}
		a.s.Wait()
		a.s.shipWaits.mu.Lock()
		timers = len(a.s.shipWaits.timers)
		entries = len(a.s.shipWaits.by[a.session])
		a.s.shipWaits.mu.Unlock()
		if timers != 0 || entries != 0 {
			t.Fatalf("after ShipNewsEnded: timers=%d entries=%d, want 0/0", timers, entries)
		}
	})

	t.Run("linger true lapse timer fires cleanly alongside Wait and Close cancels pending timers", func(t *testing.T) {
		oldLinger, oldSlack := shipWaitLinger, shipWaitLapseSlack
		shipWaitLinger = 10 * time.Millisecond
		shipWaitLapseSlack = 10 * time.Millisecond
		t.Cleanup(func() {
			shipWaitLinger = oldLinger
			shipWaitLapseSlack = oldSlack
		})

		a, held, round := shipNewsEnv(t)
		key := a.queueNews(t, "audit:", round, "findings")
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, a.session); err != nil {
			t.Fatal(err)
		}
		// Advance the service clock monotonically with wall time so the
		// real-time linger timer always sees s.now() >= e.until when it fires,
		// regardless of goroutine scheduling delays.
		a.s.Wait()
		base := a.clockNow()
		wallStart := time.Now()
		a.s.SetClock(func() time.Time { return base.Add(time.Since(wallStart)) })

		end := a.s.openShipWait(a.session, held.ID)
		end()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a.s.Wait()
			if st, _ := a.messageState(key); st == MessageSending {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if st, _ := a.messageState(key); st != MessageSending {
			t.Fatalf("queued news state = %s, want %s after linger timer lapsed", st, MessageSending)
		}

		// Close stops any pending linger timer cleanly.
		shipWaitLinger = time.Hour
		end2 := a.s.openShipWait(a.session, held.ID)
		end2()
		a.s.shipWaits.mu.Lock()
		pending := len(a.s.shipWaits.timers)
		a.s.shipWaits.mu.Unlock()
		if pending != 1 {
			t.Fatalf("pending shipWait timers before Close = %d, want 1", pending)
		}
		a.s.Close()
		a.s.shipWaits.mu.Lock()
		remaining := len(a.s.shipWaits.timers)
		a.s.shipWaits.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("Close left %d pending shipWait timers", remaining)
		}
	})

	t.Run("Wait blocks until in-progress lapse delivery finishes", func(t *testing.T) {
		oldLinger, oldSlack := shipWaitLinger, shipWaitLapseSlack
		shipWaitLinger = 10 * time.Millisecond
		shipWaitLapseSlack = 10 * time.Millisecond
		t.Cleanup(func() {
			shipWaitLinger = oldLinger
			shipWaitLapseSlack = oldSlack
		})

		a, held, round := shipNewsEnv(t)
		key := a.queueNews(t, "audit:", round, "findings")
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, a.session); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()

		entered := make(chan struct{})
		release := make(chan struct{})
		oldOnline := runnerOnline
		var once sync.Once
		runnerOnline = func(ctx context.Context, s *Service, user int64, machine string) bool {
			once.Do(func() { close(entered) })
			<-release
			return true
		}
		t.Cleanup(func() {
			// Ensure release is closed and lapse callbacks are drained before
			// restoring runnerOnline so cleanup cannot hang or race.
			select {
			case <-release:
			default:
				close(release)
			}
			a.s.Close()
			a.s.Wait()
			a.s.bg.mu.Lock()
			a.s.bg.onWait = nil
			a.s.bg.mu.Unlock()
			runnerOnline = oldOnline
		})

		base := a.clockNow()
		wallStart := time.Now()
		a.s.SetClock(func() time.Time { return base.Add(time.Since(wallStart)) })

		end := a.s.openShipWait(a.session, held.ID)
		end()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("lapse delivery did not start")
		}

		// A Wait goroutine that hasn't run yet looks the same as a blocked
		// one, so require Wait to reach its block on the lapse first.
		blocked := make(chan struct{}, 1)
		a.s.bg.mu.Lock()
		a.s.bg.onWait = func() {
			select {
			case blocked <- struct{}{}:
			default:
			}
		}
		a.s.bg.mu.Unlock()

		waitDone := make(chan struct{})
		go func() {
			a.s.Wait()
			close(waitDone)
		}()
		select {
		case <-blocked:
		case <-waitDone:
			t.Fatal("Service.Wait returned while shipWait lapse delivery was still in progress")
		case <-time.After(2 * time.Second):
			t.Fatal("Service.Wait never blocked on the lapse delivery")
		}
		select {
		case <-waitDone:
			t.Fatal("Service.Wait returned while shipWait lapse delivery was still in progress")
		case <-time.After(30 * time.Millisecond):
		}

		close(release)
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Service.Wait did not return after lapse delivery finished")
		}
		if st, _ := a.messageState(key); st != MessageSending {
			t.Fatalf("queued news state immediately after Wait = %s, want %s", st, MessageSending)
		}
	})

	// Audit 7199.1: Service.Close() stops queued background work and pending
	// timers, while in-flight ship-wait deliveries must finish cleanly (not be
	// aborted mid-batch by s.bgCancel(), which strands session_messages in
	// state='sending' with no runner_jobs row).
	for _, tc := range []struct {
		name   string
		linger bool
	}{
		{name: "Close does not abort in-flight lapse delivery", linger: true},
		{name: "Close does not abort in-flight immediate hold=0 delivery", linger: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldLinger, oldSlack := shipWaitLinger, shipWaitLapseSlack
			shipWaitLinger = 10 * time.Millisecond
			shipWaitLapseSlack = 10 * time.Millisecond
			t.Cleanup(func() {
				shipWaitLinger = oldLinger
				shipWaitLapseSlack = oldSlack
			})

			a, held, round := shipNewsEnv(t)
			key := a.queueNews(t, "audit:", round, "findings")
			if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, a.session); err != nil {
				t.Fatal(err)
			}
			a.s.Wait()

			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			var enqueuedErr error
			var enqueuedJobID int64
			a.s.enqueueJobFn = func(ctx context.Context, s *Service, actor *Actor, in RunnerJobInput) (*RunnerJob, error) {
				if in.Kind == JobMessage {
					once.Do(func() { close(entered) })
					<-release
				}
				if in.RunnerID == 0 && in.Label != "" {
					r := s.runnerOnMachine(ctx, in.OwnerID, in.Label)
					if r == nil {
						if in.Kind == JobMessage {
							enqueuedErr = ErrNoRunner
						}
						return nil, ErrNoRunner
					}
					in.RunnerID, in.Label = r.ID, ""
				}
				job, err := s.EnqueueRunnerJob(ctx, actor, in)
				if in.Kind == JobMessage {
					enqueuedErr = err
					if job != nil {
						enqueuedJobID = job.ID
					}
				}
				return job, err
			}
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})

			base := a.clockNow()
			wallStart := time.Now()
			a.s.SetClock(func() time.Time { return base.Add(time.Since(wallStart)) })

			end := a.s.openWait(a.session, held.ID, 0)
			end(tc.linger)

			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("ship-wait delivery did not reach enqueueRunnerJob")
			}

			// The message is now state='sending' in SQLite; trigger graceful
			// shutdown (Close -> Wait) while enqueueRunnerJob is mid-flight.
			closeDone := make(chan struct{})
			go func() {
				a.s.Close()
				a.s.Wait()
				close(closeDone)
			}()
			// Wait until Service.Close() has cancelled s.bgCtx before releasing
			// the in-flight delivery, reproducing the shutdown race deterministically.
			select {
			case <-a.s.bgCtx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("Service.Close did not cancel bgCtx")
			}
			close(release)
			select {
			case <-closeDone:
			case <-time.After(2 * time.Second):
				t.Fatal("Service.Close/Wait did not return after releasing in-flight delivery")
			}

			if enqueuedErr != nil || enqueuedJobID == 0 {
				st, _ := a.messageState(key)
				t.Fatalf("in-flight delivery aborted on Close: err=%v jobID=%d message_state=%s", enqueuedErr, enqueuedJobID, st)
			}
			var count int
			if err := a.s.db.R.QueryRow(`SELECT COUNT(*) FROM runner_jobs WHERE id = ? AND kind = ?`, enqueuedJobID, JobMessage).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("runner_jobs row count for job %d = %d, want 1", enqueuedJobID, count)
			}
		})
	}
}
