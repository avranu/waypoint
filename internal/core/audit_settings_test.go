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
	wantDef := []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium"}
	if !slices.Equal(got.Default, wantDef) || !slices.Equal(got.Effective, wantDef) {
		t.Fatalf("default=%v effective=%v, want %v", got.Default, got.Effective, wantDef)
	}

	// Toggle allow_claude_sonnet: appends claude/sonnet after Cursor (and ahead of gateway when present).
	got, err = e.s.SetAuditModelSettings(e.ctx, e.admin, AuditModelSettingsInput{AllowClaudeSonnet: &yes})
	if err != nil {
		t.Fatal(err)
	}
	wantFallback := []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium", "claude/sonnet"}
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
	wantFirst := []string{"claude/sonnet", "cursor/grok-4.7-high", "cursor/grok-4.7-medium"}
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
	want := []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium", "claude/sonnet", "gateway/audit"}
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
	wantFirst := []string{"claude/sonnet", "cursor/grok-4.7-high", "cursor/grok-4.7-medium", "gateway/audit"}
	if !slices.Equal(got.Effective, wantFirst) {
		t.Fatalf("first with gateway = %v, want %v", got.Effective, wantFirst)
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
	agent := &Actor{User: be.admin.User, Agent: "anthropic/claude-opus-5-5"}
	now := be.s.nowMS()

	seedRound := func(roundState string, findingStates []string, severities []string) (auditID int64) {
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

	// Active (running) review round:
	// - finding 1: fixed medium -> flipping back to open MUST still be refused (WP-1320)
	// - finding 2: open medium -> marking confirmed --issue followUp MUST succeed
	// - finding 3: fixed medium -> handing off via confirmed --issue followUp MUST succeed
	// - finding 4: fixed high -> handing off via confirmed --issue followUp MUST still be refused
	activeAudit := seedRound(RoundRunning, []string{"fixed", "open", "fixed", "fixed"}, []string{"medium", "medium", "medium", "high"})

	if _, err := be.s.MarkAuditFindings(be.ctx, agent, MarkFindings{
		IDs:   []string{itoa64(activeAudit) + ".1"},
		State: "open",
		Note:  "reopen after check",
	}); err == nil || !strings.Contains(err.Error(), "marks were checked") {
		t.Fatalf("active fixed->open err = %v, want marks-were-checked refusal", err)
	}

	if _, err := be.s.MarkAuditFindings(be.ctx, agent, MarkFindings{
		IDs:   []string{itoa64(activeAudit) + ".2"},
		State: "confirmed",
		Issue: followUp.Key,
		Note:  "tracked in follow-up",
	}); err != nil {
		t.Fatalf("active open->confirmed --issue failed: %v", err)
	}

	if _, err := be.s.MarkAuditFindings(be.ctx, agent, MarkFindings{
		IDs:   []string{itoa64(activeAudit) + ".3"},
		State: "confirmed",
		Issue: followUp.Key,
		Note:  "tracked in follow-up",
	}); err != nil {
		t.Fatalf("active fixed medium->confirmed --issue failed: %v", err)
	}

	if _, err := be.s.MarkAuditFindings(be.ctx, agent, MarkFindings{
		IDs:   []string{itoa64(activeAudit) + ".4"},
		State: "confirmed",
		Issue: followUp.Key,
		Note:  "defer high",
	}); err == nil || !strings.Contains(err.Error(), "marks were checked") {
		t.Fatalf("active fixed high->confirmed --issue err = %v, want marks-were-checked refusal", err)
	}

	// Ended review round (e.g. carried onto PR #604): agent can mark even a
	// previously marked finding without hitting the pre-PR round lock.
	endedAudit := seedRound(RoundDone, []string{"confirmed", "open"}, []string{"medium", "medium"})
	if _, err := be.s.MarkAuditFindings(be.ctx, agent, MarkFindings{
		IDs:   []string{itoa64(endedAudit) + ".1", itoa64(endedAudit) + ".2"},
		State: "confirmed",
		Issue: followUp.Key,
		Note:  "left to follow-up",
	}); err != nil {
		t.Fatalf("ended round confirmed --issue failed: %v", err)
	}
}
