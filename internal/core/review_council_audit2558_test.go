package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestMultiModelCouncilAudit2558Regressions proves Audits #2558.2, #2544.1,
// #2544.3, #2544.12 and #2544.14.
func TestMultiModelCouncilAudit2558Regressions(t *testing.T) {
	a, _ := auditAPEnv(t)
	now := a.clockNow().UnixMilli()
	iss := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Council follow-up fixes", Agent: "claude"})
	a.linkPR(iss.ID, 68, "sha68")
	var forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT forge_id FROM pull_requests WHERE number = 68`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	st := &stepRow{userID: a.admin.User.ID, projectID: a.p.ID}

	// 2558.2: a round that ended while a sibling was being promoted keeps its
	// own audit and note.
	rRes, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, audit_note, created_at, updated_at) VALUES (?, 'review', 'done', 'ended by ship', ?, ?)`, iss.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	roundID, _ := rRes.LastInsertId()
	sRes, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at, finished_at)
		VALUES (?, ?, 'acme/app', 'branch', 'feat', 'done', 'gateway/mistral/mistral-large', ?, 'review', ?, ?, ?)`,
		a.p.ID, forgeID, fmt.Sprintf(familyAuditKey, roundID, "mistral"), a.admin.User.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	sibID, _ := sRes.LastInsertId()
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state) VALUES (?, 1, 'Late finding', 'a.go', 1, 'high', 'Bug.', 'open')`, sibID); err != nil {
		t.Fatal(err)
	}
	review := &roundRow{id: roundID, issueID: iss.ID, key: iss.Key, createdAt: now}
	if promoted, _, perr := a.s.promoteFinishedCouncilSibling(a.ctx, st, review, nil, now, now+1000); !errors.Is(perr, ErrConflict) || promoted != nil {
		t.Fatalf("2558.2: promote on an ended round = %+v, %v; want a conflict", promoted, perr)
	}
	var auditID, settled int64
	var note string
	if err := a.s.db.R.QueryRow(`SELECT coalesce(audit_id, 0), audit_note, coalesce(council_settled_at, 0) FROM work_log WHERE id = ?`, roundID).Scan(&auditID, &note, &settled); err != nil {
		t.Fatal(err)
	}
	if auditID != 0 || note != "ended by ship" || settled != 0 {
		t.Fatalf("2558.2: ended round changed: audit_id=%d note=%q settled=%d", auditID, note, settled)
	}

	// 2544.3: report_openllms=false holds on a round no council runs on.
	off := false
	if _, err := a.s.SavePipeline(a.ctx, a.admin, a.p.Key, "", pipeline.SaveOverrideInput{
		Overrides: pipeline.ConfigOverride{MultiModel: &pipeline.MultiModelOverride{Enabled: &off, ReportOpenLLMs: &off}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, noFeedback := a.s.councilPrimarySettings(a.ctx, st, review, "acme/app", "gpt-5", nil); !noFeedback {
		t.Fatal("2544.3: report_openllms=false was ignored on a round without a council")
	}

	// 2544.1: a targeted task that succeeded without naming its model is not
	// the family's answer.
	job := &gatewayJob{in: AgentJob{CLI: GatewayCLI, Model: gatewayAuditModel, GatewayTargetFamily: "mistral"}}
	for _, served := range []string{"", "  "} {
		v := a.s.gatewayView(a.ctx, job, &gatewayTask{ID: "t_unnamed", Status: GatewayTaskSucceeded, ServedBy: served})
		if v.Status != GatewayTaskFailed || v.ErrorKind != "excluded_model" {
			t.Fatalf("2544.1: served_by %q = %+v, want excluded_model", served, v)
		}
	}

	// 2544.12: an o-series word must stand alone in the name.
	for model, want := range map[string]string{
		"openai/o1":           "gpt",
		"o3-mini":             "gpt",
		"openai/o4-mini-high": "gpt",
		"zhipu/chatglm-pro1":  "",
		"acme/turbo3":         "",
		"acme/solo4x":         "",
		"unknown-model":       "",
	} {
		if got := modelFamilyOf(model); got != want {
			t.Errorf("modelFamilyOf(%q) = %q, want %q", model, got, want)
		}
	}

	// 2544.14: a gateway audit job takes only a known target family, and no
	// other job keeps the council's gateway fields.
	job2544 := func(cli, family string) (AgentJob, error) {
		raw, _ := json.Marshal(AgentJob{CLI: cli, Model: gatewayAuditModel, Prompt: "p", Repo: "https://example.invalid/r.git", Base: "main",
			ReadOnly: true, Permission: AgentRead, GatewayTargetFamily: family, GatewayNoFeedback: true})
		_, _, out, err := checkRunnerInput(JobAudit, raw)
		if err != nil {
			return AgentJob{}, err
		}
		var j AgentJob
		return j, json.Unmarshal(out, &j)
	}
	if _, err := job2544(GatewayCLI, "nosuchfamily"); err == nil {
		t.Fatal("2544.14: an unknown gateway target family was accepted")
	}
	if j, err := job2544(GatewayCLI, " Mistral "); err != nil || j.GatewayTargetFamily != "mistral" || !j.GatewayNoFeedback {
		t.Fatalf("2544.14: gateway job = %+v, %v", j, err)
	}
	if j, err := job2544("claude", "mistral"); err != nil || j.GatewayTargetFamily != "" || j.GatewayNoFeedback {
		t.Fatalf("2544.14: a non-gateway job kept gateway fields: %+v, %v", j, err)
	}
}
