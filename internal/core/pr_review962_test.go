package core

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// labelFailForge makes the adds on the forge, then fails.
type labelFailForge struct{ *shipForge }

func (f *labelFailForge) ChangePRLabels(ctx context.Context, fg *Forge, repo string, number int, add, remove []string) error {
	if err := f.shipForge.ChangePRLabels(ctx, fg, repo, number, add, nil); err != nil {
		return err
	}
	return errors.New("remove label: forge 502")
}

// labelRaceForge runs meanwhile between the caller's read of the pull request
// and its local write.
type labelRaceForge struct {
	*shipForge
	meanwhile func()
}

func (f *labelRaceForge) ChangePRLabels(ctx context.Context, fg *Forge, repo string, number int, add, remove []string) error {
	f.meanwhile()
	return f.shipForge.ChangePRLabels(ctx, fg, repo, number, add, remove)
}

// pushOnCloseForge takes a push between the head check and the close.
type pushOnCloseForge struct {
	*closeForge
	push func()
}

func (f *pushOnCloseForge) ClosePR(ctx context.Context, fg *Forge, repo string, number int) error {
	f.push()
	return f.closeForge.ClosePR(ctx, fg, repo, number)
}

const (
	holdClose    = `{"approve_close":false,"reason_solid":true,"safe_to_close":false,"assessment":"Ask a person."}`
	approveClose = `{"approve_close":true,"reason_solid":true,"safe_to_close":true,"assessment":"Obsolete."}`
	closeWhy     = "Obsolete: replaced by the new sync cache."
)

func TestPR962ReviewFindings(t *testing.T) {
	neonFor := func(se *shipEnv) *Actor { return agentActorFor(se.admin, "google/gemini-4-neon-high") }
	forgePR := func(se *shipEnv, num int) ForgePR {
		t.Helper()
		fp, err := se.fg.GetPR(se.ctx, se.f, "me/app", num)
		if err != nil {
			t.Fatal(err)
		}
		return *fp
	}

	t.Run("an agent merge rechecks the base policy after reading the forge", func(t *testing.T) {
		se, _, pr := setupAudit7228CloseEnv(t, 601, "aaaa6010001")
		se.policy(MergePolicyInput{AutoMergeInto: ptr(IntoMatch), AutoMergeBases: &[]string{"release/**"}})
		se.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci", State: CheckSuccess})
		se.s.refreshPRChecks(se.ctx, pr.ID)
		se.s.Wait()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET base_ref = 'release/v1', armed_at = NULL WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		// The forge says it now targets main; no webhook has arrived.
		_, err := se.s.MergePR(se.ctx, neonFor(se), pr.ID, MergeInput{})
		if !IsInvalid(err) || !strings.Contains(err.Error(), "by hand") {
			t.Fatalf("agent merge of a retargeted pull request: err = %v, want a by-hand refusal", err)
		}
		if got := forgePR(se, 601).State; got != "open" {
			t.Fatalf("forge state = %q, want open", got)
		}
	})

	t.Run("a Request dismissed as moot is not a decision to keep the pull request open", func(t *testing.T) {
		se, _, pr := setupAudit7228CloseEnv(t, 602, "aaaa6020001")
		se.llm.answers["claude-sonnet-5-5"] = holdClose
		if res, err := se.s.ClosePullRequest(se.ctx, neonFor(se), pr.ID, ClosePRInput{Reason: closeWhy}); err != nil || res.RequestCode == "" {
			t.Fatalf("held close = %+v, %v", res, err)
		}
		fp := forgePR(se, 602)
		for _, state := range []string{"closed", "open"} {
			fp.State = state
			se.fg.setPR(se.f, "me/app", fp, sampleDiff)
			if _, err := se.s.recordPR(se.ctx, se.f, "me/app", &fp, false); err != nil {
				t.Fatal(err)
			}
			se.s.Wait()
		}
		if _, err := se.s.ClosePullRequest(se.ctx, neonFor(se), pr.ID, ClosePRInput{Reason: closeWhy}); err != nil {
			t.Fatalf("close after reopening: %v", err)
		}
	})

	t.Run("a close Request that can't be linked is not reported as filed", func(t *testing.T) {
		se, _, pr := setupAudit7228CloseEnv(t, 603, "aaaa6030001")
		se.llm.answers["claude-sonnet-5-5"] = holdClose
		if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER fail_link BEFORE INSERT ON pr_close_requests BEGIN SELECT RAISE(ABORT, 'no link'); END`); err != nil {
			t.Fatal(err)
		}
		res, err := se.s.ClosePullRequest(se.ctx, neonFor(se), pr.ID, ClosePRInput{Reason: closeWhy})
		if err != nil {
			t.Fatal(err)
		}
		if res.RequestCode != "" || !strings.Contains(res.Warning, "could not link") {
			t.Fatalf("result = %+v, want no Request code and a warning", res)
		}
		var open int
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM requests WHERE state = 'open' AND title = 'Close me/app#603 without merging?'`).Scan(&open); err != nil {
			t.Fatal(err)
		}
		if open != 0 {
			t.Fatalf("%d unlinked close Requests left open", open)
		}
	})

	t.Run("a push during the forge close is reported", func(t *testing.T) {
		se, cf, pr := setupAudit7228CloseEnv(t, 604, "aaaa6040001")
		se.llm.answers["claude-sonnet-5-5"] = approveClose
		se.s.Forges = &pushOnCloseForge{closeForge: cf, push: func() {
			fp := forgePR(se, 604)
			// What the forge reads back once closed.
			fp.HeadSHA, fp.State = "bbbb6040002", "closed"
			se.fg.setPR(se.f, "me/app", fp, sampleDiff)
		}}
		res, err := se.s.ClosePullRequest(se.ctx, neonFor(se), pr.ID, ClosePRInput{Reason: closeWhy})
		if err != nil || !res.Closed {
			t.Fatalf("close = %+v, %v", res, err)
		}
		if !strings.Contains(res.Warning, "head moved") {
			t.Fatalf("warning = %q, want the moved head", res.Warning)
		}
	})

	t.Run("a GitLab label with a comma is refused", func(t *testing.T) {
		se, _, pr := setupLabelEnv(t, "gitlab", 605)
		_, err := se.s.ChangePullRequestLabels(se.ctx, neonFor(se), pr.ID, ChangePRLabelsInput{Add: []string{"bug,automerge"}})
		if !IsInvalid(err) || !strings.Contains(err.Error(), "comma") {
			t.Fatalf("err = %v, want a comma refusal", err)
		}
		if got := forgePR(se, 605).Labels; len(got) != 0 {
			t.Fatalf("forge labels = %v, want none", got)
		}
	})

	t.Run("a partly failed label change is reconciled", func(t *testing.T) {
		se, _, pr := setupLabelEnv(t, "forgejo", 606)
		se.s.Forges = &labelFailForge{se.sg}
		sub := se.s.Hub.Subscribe(se.admin.User.ID)
		defer se.s.Hub.Unsubscribe(sub)
		if _, err := se.s.ChangePullRequestLabels(se.ctx, se.admin, pr.ID, ChangePRLabelsInput{Add: []string{"backend"}, Remove: []string{"wip"}}); err == nil {
			t.Fatal("want the forge's error")
		}
		se.s.Wait()
		if got := se.pr(606).Labels; !slices.Contains(got, "backend") {
			t.Fatalf("labels = %v, want the add the forge made", got)
		}
		if !hubHas(sub, EvPRLabeled) {
			t.Fatal("no pr.labeled event for the add the forge made")
		}
	})

	t.Run("a label change keeps one that landed meanwhile and emits pr.labeled", func(t *testing.T) {
		se, _, pr := setupLabelEnv(t, "forgejo", 607)
		se.s.Forges = &labelRaceForge{shipForge: se.sg, meanwhile: func() {
			if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET labels = '["priority"]' WHERE id = ?`, pr.ID); err != nil {
				t.Fatal(err)
			}
		}}
		sub := se.s.Hub.Subscribe(se.admin.User.ID)
		defer se.s.Hub.Unsubscribe(sub)
		if _, err := se.s.ChangePullRequestLabels(se.ctx, se.admin, pr.ID, ChangePRLabelsInput{Add: []string{"backend"}}); err != nil {
			t.Fatal(err)
		}
		if got := se.pr(607).Labels; !slices.Equal(got, []string{"priority", "backend"}) {
			t.Fatalf("labels = %v, want priority and backend", got)
		}
		if !hubHas(sub, EvPRLabeled) {
			t.Fatal("no pr.labeled event")
		}
	})

	// The forge's webhook finds these rows already changed, so the local write
	// has to say what happened.
	for _, c := range []struct {
		kind string
		num  int
	}{{"forgejo", 609}, {"gitlab", 610}} {
		t.Run("marking ready tells the bots and the history on "+c.kind, func(t *testing.T) {
			se, fp, pr := setupLabelEnv(t, c.kind, c.num)
			if _, err := se.s.SetPRDraft(se.ctx, se.admin, pr.ID, true); err != nil {
				t.Fatal(err)
			}
			se.s.Wait()
			sub := se.s.Hub.Subscribe(se.admin.User.ID)
			defer se.s.Hub.Unsubscribe(sub)
			if _, err := se.s.SetPRDraft(se.ctx, se.admin, pr.ID, false); err != nil {
				t.Fatal(err)
			}
			if !hubHas(sub, EvPRUpdated) {
				t.Fatal("no pr.updated event")
			}
			if n := prHistoryCount(t, se, pr.ID, "ready"); n != 1 {
				t.Fatalf("ready history rows = %d, want 1", n)
			}
			fp.State = "open"
			if _, err := se.s.recordPR(se.ctx, se.f, "me/app", &fp, true); err != nil {
				t.Fatal(err)
			}
			se.s.Wait()
			if n := prHistoryCount(t, se, pr.ID, "ready"); n != 1 {
				t.Fatalf("ready history rows after the webhook = %d, want 1", n)
			}
		})
	}

	t.Run("closing records the close in the history", func(t *testing.T) {
		se, _, pr := setupLabelEnv(t, "forgejo", 611)
		se.s.Forges = &closeForge{shipForge: se.sg}
		if _, err := se.s.ClosePullRequest(se.ctx, se.admin, pr.ID, ClosePRInput{Reason: closeWhy}); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()
		if n := prHistoryCount(t, se, pr.ID, "closed"); n != 1 {
			t.Fatalf("closed history rows = %d, want 1", n)
		}
	})

	t.Run("a repeated agent close marks the open close Request as existing", func(t *testing.T) {
		se, _, pr := setupAudit7228CloseEnv(t, 612, "aaaa6120001")
		se.llm.answers["claude-sonnet-5-5"] = holdClose
		first, err := se.s.ClosePullRequest(se.ctx, neonFor(se), pr.ID, ClosePRInput{Reason: closeWhy})
		if err != nil || first.Closed || first.RequestCode == "" || first.RequestExisting {
			t.Fatalf("first close = %+v, %v; want newly filed request", first, err)
		}
		second, err := se.s.ClosePullRequest(se.ctx, neonFor(se), pr.ID, ClosePRInput{Reason: closeWhy})
		if err != nil || second.Closed || second.RequestCode != first.RequestCode || !second.RequestExisting {
			t.Fatalf("second close = %+v, %v; want existing request %s", second, err, first.RequestCode)
		}
	})

	t.Run("a draft whose local write failed is still held after reconciling", func(t *testing.T) {
		se, _, pr := setupLabelEnv(t, "forgejo", 608)
		now := time.Now().UnixMilli()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET wip_auto = 1, armed_at = ?, queued_at = ? WHERE id = ?`, now, now, pr.ID); err != nil {
			t.Fatal(err)
		}
		// The request ends once the forge has drafted it, so the local write fails.
		ctx, cancel := context.WithCancel(se.ctx)
		defer cancel()
		se.sg.afterTitleEdit = func(string) { cancel() }
		if _, err := se.s.SetPRDraft(ctx, se.admin, pr.ID, true); err == nil {
			t.Fatal("want the local write's error")
		}
		se.s.Wait()
		got := se.pr(608)
		if got.State != "draft" || got.WipAuto || got.ArmedAt != nil || got.QueuedAt != nil {
			t.Fatalf("state=%q wipAuto=%v armed=%v queued=%v, want a held draft", got.State, got.WipAuto, got.ArmedAt, got.QueuedAt)
		}
	})
}

func prHistoryCount(t *testing.T, se *shipEnv, prID int64, kind string) int {
	t.Helper()
	var n int
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM pr_events WHERE pr_id = ? AND kind = ?`, prID, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func setupLabelEnv(t *testing.T, kind string, num int) (*shipEnv, ForgePR, *PullRequest) {
	t.Helper()
	se := newShipEnv(t, kind)
	se.noWaits()
	fp := ForgePR{
		Number:  num,
		Title:   "Labels PR",
		Author:  "robin",
		URL:     "https://git.example.com/me/app/pulls/" + itoa(num),
		HeadRef: "feat-" + itoa(num),
		BaseRef: "main",
		HeadSHA: "aaaa" + itoa(num) + "0001",
		State:   "open",
	}
	se.fg.setPR(se.f, "me/app", fp, sampleDiff)
	if _, err := se.s.recordPR(se.ctx, se.f, "me/app", &fp, false); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	return se, fp, se.pr(num)
}
