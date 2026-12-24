package core

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// TestWithdrawRequestOwnerAndAdminOrphaned verifies WP-1983 / WP-ADR172 §3:
// project owners and global admins acting directly as people may withdraw
// orphaned open requests even after the asking agent/session is gone, every
// withdrawal writes an audit_log row (even with an empty reason, WP-2053), and
// non-owner editors and agents remain strictly blocked.
func TestWithdrawRequestOwnerAndAdminOrphaned(t *testing.T) {
	r := newReqEnv(t)

	owner := r.user("owner", false)
	editor := r.user("editor", false)
	otherProjOwner := r.user("otherowner", false)
	outsider := r.user("outsider", false)
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "owner", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "editor", "editor"); err != nil {
		t.Fatal(err)
	}
	otherProj := r.project(r.admin, "OtherProj", "kanban")
	if err := r.s.SetMember(r.ctx, r.admin, otherProj.Key, "otherowner", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "otherowner", "editor"); err != nil {
		t.Fatal(err)
	}

	// Owner withdrawal also works while the asking session is still live; it
	// records DecidedBy for attribution and remains silent (not delivered on Stop).
	liveQ := r.ask(RequestInput{Kind: RequestQuestion, Title: "Live session owner withdraw", Questions: choiceQ()})
	gotLive, err := r.s.WithdrawRequest(r.ctx, owner, liveQ.Ref, "superseded while live")
	if err != nil {
		t.Fatalf("owner withdraw while session live: %v", err)
	}
	if gotLive.State != RequestWithdrawn || gotLive.DecidedBy == nil || gotLive.DecidedBy.Username != "owner" || gotLive.DecidedAt == nil {
		t.Fatalf("live owner withdraw = state:%q decidedBy:%+v decidedAt:%v", gotLive.State, gotLive.DecidedBy, gotLive.DecidedAt)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatalf("owner-withdrawn request was delivered on Stop: %d", len(res.Deliver))
	}

	// File orphaned requests of several kinds (change, action, question) and
	// delete the asking session row so the asking agent/session is completely gone.
	chg := r.ask(RequestInput{
		Kind:  RequestChange,
		Title: "Orphaned change request",
		Files: []RequestFileInput{{Path: "AGENTS.md", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}},
	})
	act := r.ask(RequestInput{Kind: RequestAction, Title: "Orphaned action request"})
	ownQ := r.ask(RequestInput{Kind: RequestQuestion, Title: "Agent self-withdraw empty reason", Questions: choiceQ()})
	noteKeep := r.ask(RequestInput{Kind: RequestAction, Title: "Preserve existing note on empty withdraw"})
	if _, err := r.s.db.W.Exec(`UPDATE requests SET note = 'existing context' WHERE id = ?`, noteKeep.ID); err != nil {
		t.Fatal(err)
	}
	personal, _, err := r.s.CreateRequest(r.ctx, agentActor(r.ana, "anthropic/claude-code"), RequestInput{
		Kind:  RequestAction,
		Title: "Personal orphaned action",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`PRAGMA foreign_keys = OFF; DELETE FROM agent_sessions WHERE id = ?; PRAGMA foreign_keys = ON`, r.session); err != nil {
		t.Fatal(err)
	}

	// Non-owner editor, owner of a DIFFERENT project (only editor here), outsider,
	// and any non-direct-person identity on owner/admin accounts must remain
	// forbidden from withdrawing ana's requests.
	if _, err := r.s.WithdrawRequest(r.ctx, editor, chg.Ref, "cleanup"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("editor withdrew another user's request: got %v, want ErrForbidden", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, otherProjOwner, chg.Ref, "cleanup"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("owner of another project withdrew r.p request: got %v, want ErrForbidden", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, outsider, chg.Ref, "cleanup"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider saw project request: got %v, want ErrNotFound", err)
	}
	// DecideRequest(done/dismiss) by non-person actors uses withdrawOwnOnly and
	// must never allow owner/admin override.
	adminShell := *r.admin
	adminShell.AgentEnv = "anthropic/claude-code"
	for _, op := range []string{"done", "dismiss"} {
		if _, err := r.s.DecideRequest(r.ctx, &adminShell, chg.Ref, RequestDecision{Decision: op, Note: "nope"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("admin agent-shell DecideRequest(%s) withdrew another user's request: got %v, want ErrForbidden", op, err)
		}
		if _, err := r.s.DecideRequest(r.ctx, agentActor(owner, "google/antigravity"), chg.Ref, RequestDecision{Decision: op, Note: "nope"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("owner agent DecideRequest(%s) withdrew another user's request: got %v, want ErrForbidden", op, err)
		}
	}
	for _, tc := range []struct {
		name  string
		actor *Actor
	}{
		{"owner-agent", agentActor(owner, "google/antigravity")},
		{"admin-agent", agentActor(r.admin, "google/antigravity")},
		{"owner-mcp", func() *Actor { a := *owner; a.MCP = true; return &a }()},
		{"admin-agent-env", func() *Actor { a := *r.admin; a.AgentEnv = "anthropic/claude-code"; return &a }()},
		{"admin-session", func() *Actor { a := *r.admin; a.Session = 999; return &a }()},
		{"owner-restricted", func() *Actor {
			a := *owner
			a.Permissions = PermissionSet{PermRequestsRead: true, PermRequestsCreate: true}
			return &a
		}()},
		{"admin-automation", func() *Actor { a := *r.admin; a.Automation = &AutomationRef{ID: 7, Name: "bot"}; return &a }()},
		{"owner-scoped-job", func() *Actor {
			a := *owner
			a.RunnerJob = 42
			a.Scope = map[int64]int{r.p.ID: RoleOwner}
			return &a
		}()},
		{"different-agent-same-user", agentActor(r.ana, "openai/codex")},
	} {
		if _, err := r.s.WithdrawRequest(r.ctx, tc.actor, chg.Ref, "cleanup"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s withdrew %s: got %v, want ErrForbidden", tc.name, chg.Ref, err)
		}
	}

	// Project owner (non-admin) withdraws orphaned change request with empty reason;
	// request records DecidedBy/DecidedAt, event carries withdrawn_by_user (not
	// agent-only withdrawn_by), and audit_log still records the withdrawal.
	sub := r.s.Hub.Subscribe(r.ana.User.ID)
	defer r.s.Hub.Unsubscribe(sub)

	gotChg, err := r.s.WithdrawRequest(r.ctx, owner, chg.Ref, "")
	if err != nil {
		t.Fatalf("project owner withdraw: %v", err)
	}
	if gotChg.State != RequestWithdrawn || gotChg.Decision != "withdraw" || gotChg.DeliveredAt == nil ||
		gotChg.DecidedBy == nil || gotChg.DecidedBy.Username != "owner" || gotChg.DecidedAt == nil {
		t.Fatalf("owner withdrawn request = %+v (decidedBy=%+v decidedAt=%v)", gotChg, gotChg.DecidedBy, gotChg.DecidedAt)
	}
	sawOwnerEvent := false
	for {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvRequestUpdated && ev.Data["request"] == chg.ID &&
				ev.Data["withdrawn_by_user"] == "owner" && ev.Data["withdrawn_by"] == nil {
				sawOwnerEvent = true
			}
		default:
			goto checkedOwnerEvent
		}
	}
checkedOwnerEvent:
	if !sawOwnerEvent {
		t.Fatalf("EvRequestUpdated missing withdrawn_by_user=owner (without agent withdrawn_by) for request %d", chg.ID)
	}
	var auditUserID int64
	var auditAbout, auditDetail string
	if err := r.s.db.R.QueryRow(`SELECT user_id, about_agent, detail FROM audit_log WHERE action = 'request.withdraw' AND target_id = ? ORDER BY id DESC LIMIT 1`, chg.ID).
		Scan(&auditUserID, &auditAbout, &auditDetail); err != nil {
		t.Fatalf("audit row for empty-reason owner withdraw: %v", err)
	}
	if auditUserID != owner.ID() || auditAbout != "anthropic/claude-code" || auditDetail != "" {
		t.Fatalf("owner withdraw audit = user:%d about:%q detail:%q", auditUserID, auditAbout, auditDetail)
	}

	// Empty reason preserves any pre-existing note on the request (audit 836.1).
	gotKeep, err := r.s.WithdrawRequest(r.ctx, owner, noteKeep.Ref, "")
	if err != nil || gotKeep.Note != "existing context" {
		t.Fatalf("empty-reason withdraw overwrote existing note: err=%v note=%q", err, gotKeep.Note)
	}

	// Global admin withdraws orphaned action request with a reason, and can also
	// withdraw a personal (project-less) request by numeric id.
	gotAct, err := r.s.WithdrawRequest(r.ctx, r.admin, act.Ref, "Orphaned after agent exit")
	if err != nil {
		t.Fatalf("admin withdraw project request: %v", err)
	}
	if gotAct.State != RequestWithdrawn || gotAct.Note != "Orphaned after agent exit" {
		t.Fatalf("admin withdrawn action = %+v", gotAct)
	}
	if err := r.s.db.R.QueryRow(`SELECT user_id, about_agent, detail FROM audit_log WHERE action = 'request.withdraw' AND target_id = ? ORDER BY id DESC LIMIT 1`, act.ID).
		Scan(&auditUserID, &auditAbout, &auditDetail); err != nil {
		t.Fatalf("audit row for admin withdraw: %v", err)
	}
	if auditUserID != r.admin.ID() || auditDetail != "Orphaned after agent exit" {
		t.Fatalf("admin withdraw audit = user:%d detail:%q", auditUserID, auditDetail)
	}

	// Project owner cannot withdraw another user's personal (no-project) request.
	if _, err := r.s.WithdrawRequest(r.ctx, owner, strconv.FormatInt(personal.ID, 10), "cleanup"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("project owner withdrew personal request: got %v, want ErrNotFound", err)
	}
	gotPersonal, err := r.s.WithdrawRequest(r.ctx, r.admin, strconv.FormatInt(personal.ID, 10), "")
	if err != nil || gotPersonal.State != RequestWithdrawn {
		t.Fatalf("admin withdraw personal request: %v %+v", err, gotPersonal)
	}

	// Asking agent withdrawing its own request with empty reason ALSO writes an audit row (WP-2053).
	gotOwn, err := r.s.WithdrawRequest(r.ctx, r.agent, ownQ.Ref, "")
	if err != nil || gotOwn.State != RequestWithdrawn {
		t.Fatalf("agent self-withdraw: %v %+v", err, gotOwn)
	}
	var selfAgent string
	if err := r.s.db.R.QueryRow(`SELECT user_id, agent, about_agent FROM audit_log WHERE action = 'request.withdraw' AND target_id = ? ORDER BY id DESC LIMIT 1`, ownQ.ID).
		Scan(&auditUserID, &selfAgent, &auditAbout); err != nil {
		t.Fatalf("audit row for empty-reason self-withdraw: %v", err)
	}
	if auditUserID != r.ana.ID() || selfAgent != "anthropic/claude-code" || auditAbout != "anthropic/claude-code" {
		t.Fatalf("self-withdraw audit = user:%d agent:%q about:%q", auditUserID, selfAgent, auditAbout)
	}
}

// TestRequestConvertedStateAndDelivery verifies WP-ADR172 §3:
// person-only markRequestConvertedTx, hard agent rejection, requests.result JSON
// storage of converted_to_ref, takeDecisions/DecisionsText delivery respecting
// followup rules, ListRequests filtering, stale/expire sweep immunity, and
// audit_log recording.
func TestRequestConvertedStateAndDelivery(t *testing.T) {
	r := newReqEnv(t)

	editor := r.user("editor", false)
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "editor", "editor"); err != nil {
		t.Fatal(err)
	}

	convert := func(actor *Actor, reqID int64, bugRef, note string) (*Request, error) {
		var out *Request
		err := r.s.write(r.ctx, actor, func(tx *tx) error {
			var err error
			out, err = r.s.markRequestConvertedTx(r.ctx, tx, actor, reqID, bugRef, note)
			return err
		})
		return out, err
	}

	q := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "Parser crashes on empty payload",
		Questions: choiceQ(),
	})
	qNever := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "Flaky test under load",
		Questions: choiceQ(),
		Followup:  "never",
	})
	qOnConverted := r.ask(RequestInput{
		Kind:       RequestQuestion,
		Title:      "Wake on converted",
		Questions:  choiceQ(),
		Followup:   "on",
		FollowupOn: []string{"converted"},
	})
	qOnApproved := r.ask(RequestInput{
		Kind:       RequestQuestion,
		Title:      "Wake only on approved",
		Questions:  choiceQ(),
		Followup:   "on",
		FollowupOn: []string{"approved"},
	})

	// Hard person-only boundary: agents, agent shells, sessions, MCP, restricted
	// tokens, automations, scoped jobs, and viewers are always blocked.
	for _, tc := range []struct {
		name  string
		actor *Actor
	}{
		{"asking-agent", r.agent},
		{"other-agent", agentActor(r.ana, "google/antigravity")},
		{"admin-agent", agentActor(r.admin, "google/antigravity")},
		{"mcp", func() *Actor { a := *r.ana; a.MCP = true; return &a }()},
		{"agent-env-shell", func() *Actor { a := *r.ana; a.AgentEnv = "anthropic/claude-code"; return &a }()},
		{"session-bound", func() *Actor { a := *r.ana; a.Session = r.session; return &a }()},
		{"restricted-token", func() *Actor {
			a := *r.ana
			a.Permissions = PermissionSet{PermRequestsAnswer: true, PermRequestsRead: true}
			return &a
		}()},
		{"automation", func() *Actor { a := *r.ana; a.Automation = &AutomationRef{ID: 3, Name: "triage"}; return &a }()},
		{"scoped-job", func() *Actor {
			a := *r.admin
			a.RunnerJob = 11
			a.Scope = map[int64]int{r.p.ID: RoleOwner}
			return &a
		}()},
		{"viewer", r.bob},
		{"read-only-person", func() *Actor { a := *r.ana; a.ReadOnly = true; return &a }()},
	} {
		if _, err := convert(tc.actor, q.ID, r.p.Key+":B-1", "move to bug"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s converted request: got %v, want ErrForbidden", tc.name, err)
		}
	}

	// Isolate actor.Need(PermRequestsAnswer): a token missing PermRequestsAnswer
	// fails specifically with *PermissionError on PermRequestsAnswer before
	// RequirePersonDirect runs.
	missingPerm := *r.ana
	missingPerm.Permissions = PermissionSet{PermRequestsRead: true}
	var permErr *PermissionError
	if _, err := convert(&missingPerm, q.ID, r.p.Key+":B-1", ""); !errors.As(err, &permErr) || permErr.Permission != PermRequestsAnswer {
		t.Fatalf("missing PermRequestsAnswer: got %v, want *PermissionError(%s)", err, PermRequestsAnswer)
	}

	// DecideRequest must not allow converting directly without creating a bug report.
	for _, dec := range []string{"convert", "converted"} {
		if _, err := r.s.DecideRequest(r.ctx, r.agent, q.Ref, RequestDecision{Decision: dec}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("agent DecideRequest(%q): got %v, want ErrForbidden", dec, err)
		}
		if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: dec}); !IsInvalid(err) {
			t.Fatalf("person DecideRequest(%q): got %v, want invalid", dec, err)
		}
	}

	// Invalid bug report refs (empty, whitespace, newline, control char, >100 chars)
	// and overly long notes (>2000 chars) are rejected.
	for _, badRef := range []string{"", "   ", "WP:B-1\nforged", "WP:B-1\x00nul", "WP:B-1\x1fctl", strings.Repeat("A", 101)} {
		if _, err := convert(r.ana, q.ID, badRef, ""); !IsInvalid(err) {
			t.Fatalf("bad ref %q: got %v, want invalid", badRef, err)
		}
	}
	if _, err := convert(r.ana, q.ID, r.p.Key+":B-1", strings.Repeat("x", 2001)); !IsInvalid(err) {
		t.Fatalf("2001-char note: got %v, want invalid", err)
	}

	// Convert the non-waking followup variants FIRST and verify Stop does NOT wake
	// for followup=never or followup=on:[approved], while UserPromptSubmit
	// (bundled) delivers both with the converted-to message.
	if _, err := convert(r.ana, qNever.ID, r.p.Key+":B-14", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := convert(r.ana, qOnApproved.ID, r.p.Key+":B-16", ""); err != nil {
		t.Fatal(err)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatalf("Stop woke for non-waking followup conversions: %d (%q)", len(res.Deliver), res.Text)
	}
	promptRes, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{
		hook("box", "cli-1", "UserPromptSubmit", nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(promptRes.Deliver) != 2 {
		t.Fatalf("UserPromptSubmit delivered %d requests, want 2 (qNever and qOnApproved)", len(promptRes.Deliver))
	}
	for _, ref := range []string{r.p.Key + ":B-14", r.p.Key + ":B-16"} {
		if !strings.Contains(promptRes.Text, ref) || !strings.Contains(promptRes.Text, "converted to ") {
			t.Fatalf("UserPromptSubmit text missing conversion for %q:\n%s", ref, promptRes.Text)
		}
	}

	// Direct person (project editor) converts q to ACME:B-12 with a note.
	sub := r.s.Hub.Subscribe(r.ana.User.ID)
	defer r.s.Hub.Unsubscribe(sub)

	bugRef := r.p.Key + ":B-12"
	got, err := convert(editor, q.ID, bugRef, "Tracked as a sighting for investigation.")
	if err != nil {
		t.Fatalf("editor convert: %v", err)
	}
	if got.State != RequestConverted || got.Decision != RequestDecisionConvert || got.Result.ConvertedToRef != bugRef {
		t.Fatalf("converted request = state:%q decision:%q result:%+v", got.State, got.Decision, got.Result)
	}
	if got.DecidedBy == nil || got.DecidedBy.Username != "editor" || got.DecidedAt == nil || got.DeliveredAt != nil {
		t.Fatalf("converted metadata = decidedBy:%+v decidedAt:%v deliveredAt:%v", got.DecidedBy, got.DecidedAt, got.DeliveredAt)
	}
	if !got.IsDecided() {
		t.Fatalf("converted request IsDecided() = false, want true")
	}

	// Re-converting a converted request fails as invalid (one-way terminal state).
	if _, err := convert(r.ana, q.ID, r.p.Key+":B-13", ""); !IsInvalid(err) {
		t.Fatalf("second convert: got %v, want invalid", err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "dismiss"}); !IsInvalid(err) {
		t.Fatalf("decide converted request: got %v, want invalid", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, r.admin, q.Ref, "cleanup"); !IsInvalid(err) {
		t.Fatalf("withdraw converted request: got %v, want invalid", err)
	}

	// Event and audit_log row are recorded.
	sawConvertEv := false
	for {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvRequestUpdated && ev.Data["request"] == q.ID &&
				ev.Data["state"] == RequestConverted &&
				ev.Data["decision"] == RequestConverted &&
				ev.Data["converted_to_ref"] == bugRef {
				sawConvertEv = true
			}
		default:
			goto checkedConvertEv
		}
	}
checkedConvertEv:
	if !sawConvertEv {
		t.Fatalf("EvRequestUpdated missing converted state/ref for request %d", q.ID)
	}
	var auditUserID int64
	var auditAbout, auditDetail string
	if err := r.s.db.R.QueryRow(`SELECT user_id, about_agent, detail FROM audit_log WHERE action = 'request.convert' AND target_id = ? ORDER BY id DESC LIMIT 1`, q.ID).
		Scan(&auditUserID, &auditAbout, &auditDetail); err != nil {
		t.Fatalf("audit row for convert: %v", err)
	}
	if auditUserID != editor.ID() || auditAbout != "anthropic/claude-code" || !strings.Contains(auditDetail, bugRef) {
		t.Fatalf("convert audit = user:%d about:%q detail:%q", auditUserID, auditAbout, auditDetail)
	}

	// Reload from DB (PeekRequest leaves delivered_at NULL) and verify JSON persistence.
	reloaded, err := r.s.PeekRequest(r.ctx, r.ana, q.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.State != RequestConverted || reloaded.Result.ConvertedToRef != bugRef {
		t.Fatalf("reloaded request = state:%q result:%+v", reloaded.State, reloaded.Result)
	}

	// Convert qOnConverted (followup=on:[converted]).
	if _, err := convert(r.ana, qOnConverted.ID, r.p.Key+":B-15", ""); err != nil {
		t.Fatal(err)
	}

	// ListRequests & WaitingOnYou treat converted as terminal (not open/snoozed),
	// while state=converted, decided, answered (undelivered), and all include them.
	if p, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "open"}); err != nil || p.Total != 0 {
		t.Fatalf("open list after converts: err=%v total=%d", err, p.Total)
	}
	if w, err := r.s.WaitingOnYou(r.ctx, r.ana); err != nil || len(w.Requests) != 0 {
		t.Fatalf("waiting after converts: err=%v len=%d", err, len(w.Requests))
	}
	if p, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: RequestConverted}); err != nil || p.Total != 4 {
		t.Fatalf("converted list: err=%v total=%d", err, p.Total)
	}
	if p, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "decided"}); err != nil || p.Total != 4 {
		t.Fatalf("decided list: err=%v total=%d", err, p.Total)
	}
	if p, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "answered"}); err != nil || p.Total != 2 {
		t.Fatalf("undelivered answered list: err=%v total=%d (want 2 undelivered)", err, p.Total)
	}

	// Stop hook wakes for q (followup=any) and qOnConverted (followup=on:converted).
	res := r.stop()
	if len(res.Deliver) != 2 {
		t.Fatalf("Stop delivered %d requests (%+v), want 2 (q and qOnConverted)", len(res.Deliver), res.Deliver)
	}
	if !strings.Contains(res.Text, bugRef) || !strings.Contains(res.Text, "converted to ") {
		t.Fatalf("Stop delivery text missing conversion for %q:\n%s", bugRef, res.Text)
	}
	if !strings.Contains(res.Text, "Tracked as a sighting for investigation.") {
		t.Fatalf("Stop delivery text missing note:\n%s", res.Text)
	}
	wantOnRef := r.p.Key + ":B-15"
	if !strings.Contains(res.Text, wantOnRef) || !strings.Contains(res.Text, "converted to ") {
		t.Fatalf("Stop delivery text missing conversion for %q:\n%s", wantOnRef, res.Text)
	}

	// Second Stop does not redeliver already-delivered conversions.
	if res2 := r.stop(); len(res2.Deliver) != 0 {
		t.Fatalf("second Stop redelivered %d requests", len(res2.Deliver))
	}

	// Cover fallback formatting when ConvertedToRef is empty and decisionWord mapping.
	fallback := DecisionsText([]*Request{{
		Ref:   r.p.Key + ":R-99",
		Kind:  RequestQuestion,
		Title: "Fallback conversion",
		State: RequestConverted,
	}})
	if !strings.Contains(fallback, "converted") || !strings.Contains(fallback, "bug") {
		t.Fatalf("DecisionsText fallback = %q", fallback)
	}
	if decisionWord(RequestDecisionConvert, RequestConverted) != RequestConverted || decisionWord(RequestConverted, RequestConverted) != RequestConverted {
		t.Fatalf("decisionWord for convert/converted = %q / %q", decisionWord(RequestDecisionConvert, RequestConverted), decisionWord(RequestConverted, RequestConverted))
	}

	// Converting a non-blocking permission request does not wake on Stop
	// (matching wakes()'s non-blocking permission policy) and is delivered on
	// UserPromptSubmit; FollowupOn:["convert"] (decision verb) does wake on Stop.
	permNonBlocking := r.ask(RequestInput{
		Kind:      RequestPermission,
		Title:     "Non-blocking permission request",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"ls"}`),
	})
	if _, err := convert(r.ana, permNonBlocking.ID, r.p.Key+":B-18", ""); err != nil {
		t.Fatal(err)
	}
	if resPerm := r.stop(); len(resPerm.Deliver) != 0 {
		t.Fatalf("Stop woke for non-blocking permission convert: %d (%q)", len(resPerm.Deliver), resPerm.Text)
	}
	promptPerm, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{
		hook("box", "cli-1", "UserPromptSubmit", nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(promptPerm.Deliver) != 1 || !strings.Contains(promptPerm.Text, r.p.Key+":B-18") {
		t.Fatalf("UserPromptSubmit for non-blocking perm = %d (%q), want B-18", len(promptPerm.Deliver), promptPerm.Text)
	}

	qOnConvertVerb := r.ask(RequestInput{
		Kind:       RequestQuestion,
		Title:      "Wake on convert verb",
		Questions:  choiceQ(),
		Followup:   "on",
		FollowupOn: []string{RequestDecisionConvert},
	})
	if _, err := convert(r.ana, qOnConvertVerb.ID, r.p.Key+":B-17", ""); err != nil {
		t.Fatal(err)
	}
	resVerb := r.stop()
	if len(resVerb.Deliver) != 1 || !strings.Contains(resVerb.Text, r.p.Key+":B-17") {
		t.Fatalf("Stop for on:[convert] = %d (%q), want B-17", len(resVerb.Deliver), resVerb.Text)
	}

	// Non-open states (answered, dismissed, withdrawn, expired) are all rejected.
	qAns := r.ask(RequestInput{Kind: RequestQuestion, Title: "Already answered", Questions: choiceQ()})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, qAns.Ref, RequestDecision{Decision: "answer", Text: "yes"}); err != nil {
		t.Fatal(err)
	}
	qDis := r.ask(RequestInput{Kind: RequestQuestion, Title: "Already dismissed", Questions: choiceQ()})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, qDis.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	qWith := r.ask(RequestInput{Kind: RequestQuestion, Title: "Already withdrawn", Questions: choiceQ()})
	if _, err := r.s.WithdrawRequest(r.ctx, r.agent, qWith.Ref, ""); err != nil {
		t.Fatal(err)
	}
	qExp := r.ask(RequestInput{Kind: RequestQuestion, Title: "Already expired", Questions: choiceQ()})
	if _, err := r.s.db.W.Exec(`UPDATE requests SET state = ? WHERE id = ?`, RequestExpired, qExp.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"answered", qAns.ID},
		{"dismissed", qDis.ID},
		{"withdrawn", qWith.ID},
		{"expired", qExp.ID},
	} {
		if _, err := convert(r.ana, tc.id, r.p.Key+":B-90", ""); !IsInvalid(err) {
			t.Fatalf("convert %s request: got %v, want invalid", tc.name, err)
		}
	}
}

// TestConvertedRequestIgnoredByStaleAndExpireSweeps verifies that converted
// requests are terminal and never overwritten by ExpireRequests or
// closeStaleRequests even when their linked issue resolves or session ends.
func TestConvertedRequestIgnoredByStaleAndExpireSweeps(t *testing.T) {
	r := newReqEnv(t)

	iss, err := r.s.CreateIssue(r.ctx, r.admin, IssueInput{Project: r.p.Key, Title: "Investigate flaky parser"})
	if err != nil {
		t.Fatal(err)
	}
	q := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "Auto-expirable question linked to issue",
		Issue:     iss.Key,
		Questions: choiceQ(),
		ToolUseID: "tool-convert-1",
	})
	err = r.s.write(r.ctx, r.ana, func(tx *tx) error {
		_, err := r.s.markRequestConvertedTx(r.ctx, tx, r.ana, q.ID, r.p.Key+":B-99", "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// Advance clock, end the session, and mark the linked issue done.
	r.setClock(r.clockNow().Add(time.Minute))
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{
		hook("box", "cli-1", "SessionEnd", nil),
	}); err != nil {
		t.Fatal(err)
	}
	doneStatus := "done"
	if _, err := r.s.UpdateIssue(r.ctx, r.admin, iss.Key, IssuePatch{Status: &doneStatus}); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(48 * time.Hour))

	if n, err := r.s.ExpireRequests(r.ctx); err != nil || n != 0 {
		t.Fatalf("ExpireRequests touched converted request: n=%d err=%v", n, err)
	}
	if n := r.s.closeStaleRequests(r.ctx); n != 0 {
		t.Fatalf("closeStaleRequests touched converted request: n=%d", n)
	}

	got, err := r.s.PeekRequest(r.ctx, r.ana, q.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestConverted || got.Result.ConvertedToRef != r.p.Key+":B-99" {
		t.Fatalf("after sweeps: state=%q result=%+v, want converted %s:B-99", got.State, got.Result, r.p.Key)
	}
}
