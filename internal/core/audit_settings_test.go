package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestAuditModelSettingsAndDefaultChain(t *testing.T) {
	e := newEnv(t)
	member := e.user("sam", false)
	agentAdmin := &Actor{User: e.admin.User, Agent: "anthropic/claude-code"}

	// Non-admin and agents cannot read/write server-wide audit model settings.
	if _, err := e.s.GetAuditModelSettings(e.ctx, member); err == nil {
		t.Fatal("non-admin GetAuditModelSettings succeeded")
	}
	yes := true
	if _, err := e.s.SetAuditModelSettings(e.ctx, member, AuditModelSettingsInput{AllowClaudeSonnet: &yes}); err == nil {
		t.Fatal("non-admin SetAuditModelSettings succeeded")
	}
	if _, err := e.s.SetAuditModelSettings(e.ctx, agentAdmin, AuditModelSettingsInput{AllowClaudeSonnet: &yes}); err == nil {
		t.Fatal("agent SetAuditModelSettings succeeded")
	}

	// Default chain without gateway.
	got, err := e.s.GetAuditModelSettings(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if got.Custom || got.AllowClaudeSonnet || got.ClaudeSonnetFirst {
		t.Fatalf("initial settings = %+v, want default", got)
	}
	wantDef := []string{"cursor/grok-4.7-medium"}
	if !slices.Equal(got.Default, wantDef) || !slices.Equal(got.Effective, wantDef) {
		t.Fatalf("default=%v effective=%v, want %v", got.Default, got.Effective, wantDef)
	}

	// Toggle allow_claude_sonnet: appends claude/sonnet after Cursor (and ahead of gateway when present).
	got, err = e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{AllowClaudeSonnet: &yes})
	if err != nil {
		t.Fatal(err)
	}
	wantFallback := []string{"cursor/grok-4.7-medium", "claude/sonnet"}
	if !got.Custom || !got.AllowClaudeSonnet || got.ClaudeSonnetFirst || !slices.Equal(got.Effective, wantFallback) {
		t.Fatalf("fallback settings = %+v, want effective %v", got, wantFallback)
	}
	if eff := auditModelNames(e.s.defaultAuditChain(e.ctx)); !slices.Equal(eff, wantFallback) {
		t.Fatalf("defaultAuditChain = %v, want %v", eff, wantFallback)
	}

	// Toggle claude_sonnet_first: puts claude/sonnet first.
	got, err = e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{ClaudeSonnetFirst: &yes})
	if err != nil {
		t.Fatal(err)
	}
	wantFirst := []string{"claude/sonnet", "cursor/grok-4.7-medium"}
	if !got.ClaudeSonnetFirst || !got.AllowClaudeSonnet || !slices.Equal(got.Effective, wantFirst) {
		t.Fatalf("first settings = %+v, want effective %v", got, wantFirst)
	}

	// Explicit custom chain overrides toggles and deduplicates.
	custom := []string{"claude/sonnet", "cursor/grok-4.7-high", "claude/sonnet"}
	got, err = e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{Models: &custom})
	if err != nil {
		t.Fatal(err)
	}
	wantCustom := []string{"claude/sonnet", "cursor/grok-4.7-high"}
	if !slices.Equal(got.Models, wantCustom) || !slices.Equal(got.Effective, wantCustom) {
		t.Fatalf("custom settings = %+v, want %v", got, wantCustom)
	}

	// Invalid model is rejected.
	bad := []string{"not a valid model name!"}
	if _, err := e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{Models: &bad}); err == nil {
		t.Fatal("invalid model accepted")
	}

	// Reset returns cleanly to built-in default.
	got, err = e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{Reset: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Custom || got.AllowClaudeSonnet || got.ClaudeSonnetFirst || len(got.Models) != 0 || !slices.Equal(got.Effective, wantDef) {
		t.Fatalf("reset settings = %+v, want default %v", got, wantDef)
	}
}

func TestAuditModelSettingsPlacesClaudeSonnetBeforeGateway(t *testing.T) {
	e := newEnv(t)
	taskGateway(t, e.s)

	yes := true
	got, err := e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{AllowClaudeSonnet: &yes})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cursor/grok-4.7-medium", "claude/sonnet", "gateway/audit"}
	if !slices.Equal(got.Effective, want) {
		t.Fatalf("fallback with gateway = %v, want %v", got.Effective, want)
	}
	if !e.s.isDefaultAuditModels(e.ctx, want) {
		t.Fatalf("isDefaultAuditModels should recognize active configured chain %v", want)
	}

	got, err = e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{ClaudeSonnetFirst: &yes})
	if err != nil {
		t.Fatal(err)
	}
	wantFirst := []string{"claude/sonnet", "cursor/grok-4.7-medium", "gateway/audit"}
	if !slices.Equal(got.Effective, wantFirst) {
		t.Fatalf("first with gateway = %v, want %v", got.Effective, wantFirst)
	}
}

// A chain of blank entries is refused, not saved as a clear that throws the
// custom chain away; an empty list still clears it.
func TestAuditModelSettingsBlankEntries(t *testing.T) {
	e := newEnv(t)
	chain := []string{"cursor/grok-4.7-high"}
	if _, err := e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{Models: &chain}); err != nil {
		t.Fatal(err)
	}
	for _, list := range [][]string{{""}, {" "}, {"claude/sonnet", " "}} {
		if _, err := e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{Models: &list}); !IsInvalid(err) {
			t.Errorf("%q: err = %v, want invalid", list, err)
		}
	}
	got, err := e.s.GetAuditModelSettings(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Models, chain) {
		t.Fatalf("a refused save changed the chain: %v", got.Models)
	}
	empty := []string{}
	if got, err = e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{Models: &empty}); err != nil || got.Custom {
		t.Fatalf("empty list: %+v, %v", got, err)
	}
}

// A custom chain saved with the gateway in it keeps working once no gateway
// runs agent tasks: the entry is passed over, and a chain of nothing else
// falls back to the built-in one.
func TestAuditModelSettingsWithoutItsGateway(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		stored string
		want   []string
	}{
		{`{"models":["claude/sonnet","gateway/audit"]}`, []string{"claude/sonnet"}},
		{`{"models":["gateway/audit"]}`, []string{"cursor/grok-4.7-medium"}},
	} {
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT OR REPLACE INTO server_settings(key, value) VALUES (?, ?)`, auditModelsSettingKey, tc.stored); err != nil {
			t.Fatal(err)
		}
		if got := auditModelNames(e.s.defaultAuditChain(e.ctx)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: chain = %v, want %v", tc.stored, got, tc.want)
		}
	}
}

func TestRefuseMarkAfterCheckAllowsDeferOpenAndEndedRounds(t *testing.T) {
	be := newBabysitEnv(t)
	issue, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Main task"})
	if err != nil {
		t.Fatal(err)
	}
	followUp, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Follow-up task"})
	if err != nil {
		t.Fatal(err)
	}
	// A session on a model as strong as the finder's, so that only the
	// round's lock can refuse its rejections.
	agent := be.agent
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, agent.Session); err != nil {
		t.Fatal(err)
	}
	now := be.s.nowMS()

	pr := be.open()
	// carried: the round's audit was handed to its pull request.
	seedRound := func(roundState string, carried bool, findingStates []string, severities []string) (auditID int64) {
		t.Helper()
		var roundID int64
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, kind, state, created_at, updated_at) VALUES (?, 'review', ?, ?, ?)`,
			issue.ID, roundState, now, now)
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ = res.LastInsertId()
		res, err = be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, owner_id, created_at) VALUES (?, ?, 'me/app', 'branch', 'feat', 'done', ?, ?, ?)`,
			be.p.ID, be.f.ID, "review-round:"+itoa64(roundID), be.admin.ID(), now)
		if err != nil {
			t.Fatal(err)
		}
		auditID, _ = res.LastInsertId()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audits SET purpose = ?, model = 'haiku' WHERE id = ?`, AuditReview, auditID); err != nil {
			t.Fatal(err)
		}
		if carried {
			if err := be.s.handOverRoundAudit(be.ctx, auditID, pr.ID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, owner_id, created_at) VALUES (?, ?, 'me/app', 'branch', 'feat', 'done', ?, ?, ?)`,
			be.p.ID, be.f.ID, fmt.Sprintf(checkAuditKey, roundID), be.admin.ID(), now); err != nil {
			t.Fatal(err)
		}
		for i, st := range findingStates {
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audit_findings(audit_id, ordinal, title, severity, problem, state) VALUES (?, ?, 'Finding', ?, 'Problem', ?)`,
				auditID, i+1, severities[i], st); err != nil {
				t.Fatal(err)
			}
		}
		return auditID
	}

	mark := func(audit int64, n int, state, key string) error {
		_, err := be.s.MarkAuditFindings(be.ctx, agent, MarkFindings{
			IDs: []string{fmt.Sprintf("%d.%d", audit, n)}, State: state, Issue: key, Note: "x", Evidence: map[bool]string{true: "main.go:1"}[state == "rejected"],
		})
		return err
	}
	refused := func(err error) bool { return IsInvalid(err) && strings.Contains(err.Error(), "marks were checked") }

	// A checked round not carried to a pull request holds its marks, running
	// or done (a round is done once its report is in, before the check ends).
	for _, state := range []string{RoundRunning, RoundDone} {
		held := seedRound(state, false, []string{"fixed", "open", "fixed", "fixed", "open"}, []string{"medium", "medium", "medium", "high", "high"})
		for _, st := range []string{"open", "rejected", "confirmed"} {
			if err := mark(held, 1, st, ""); !refused(err) {
				t.Errorf("%s: fixed->%s = %v, want refusal", state, st, err)
			}
		}
		if err := mark(held, 2, "rejected", ""); !refused(err) {
			t.Errorf("%s: open->rejected = %v, want refusal", state, err)
		}
		if err := mark(held, 2, "confirmed", followUp.Key); err != nil {
			t.Errorf("%s: open->confirmed --issue: %v", state, err)
		}
		if err := mark(held, 3, "confirmed", followUp.Key); err != nil {
			t.Errorf("%s: fixed medium->confirmed --issue: %v", state, err)
		}
		if err := mark(held, 4, "confirmed", followUp.Key); !refused(err) {
			t.Errorf("%s: fixed high->confirmed --issue = %v, want refusal", state, err)
		}
		if err := mark(held, 5, "confirmed", ""); err != nil {
			t.Errorf("%s: open high->confirmed: %v", state, err)
		}
	}

	// Carried onto its pull request: a checked mark can be changed there.
	carried := seedRound(RoundDone, true, []string{"fixed", "open"}, []string{"high", "medium"})
	if err := mark(carried, 1, "rejected", ""); err != nil {
		t.Errorf("carried: fixed->rejected: %v", err)
	}
	if err := mark(carried, 2, "rejected", ""); err != nil {
		t.Errorf("carried: open->rejected: %v", err)
	}
}

func TestIsDefaultAuditModelsLegacySonnetChains(t *testing.T) {
	e := newEnv(t)
	for _, m := range [][]string{
		{"cursor/grok-4.7-high", "cursor/grok-4.7-medium", "claude/sonnet", "gateway/audit"},
		{"claude/sonnet", "cursor/grok-4.7-high", "cursor/grok-4.7-medium", "gateway/audit"},
		{"cursor/grok-4.7-high", "cursor/grok-4.7-medium", "claude/sonnet"},
	} {
		if !e.s.isDefaultAuditModels(e.ctx, m) {
			t.Fatalf("isDefaultAuditModels(%v) = false, want true", m)
		}
	}
	if e.s.isDefaultAuditModels(e.ctx, []string{"cursor/grok-4.7-high", "claude/opus"}) {
		t.Fatal("a custom chain counted as default")
	}
}
