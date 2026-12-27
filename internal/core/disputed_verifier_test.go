package core

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/needsperson"
)

// The hold's text and reason must follow the same rules as the merge gate
// (WP-2741): Waypoint's own follow-up audit counts whatever its instructions
// say, and only the rejections the gate doesn't accept are in dispute. Naming
// an accepted one sends a person to a finding that is already settled, and
// missing the audit calls a person's decision an automation gap (WP-2734).
func TestDisputedFollowUpAuditNamesOnlyRejectionsTheGateRefuses(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.auditBox()
	pr, _ := seedCarriedUnverifiedFix(t, be, "7de93faaaaa")

	be.setClock(be.clockNow().Add(time.Minute))
	ts := be.s.nowMS()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, requested_via, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '7de93faaaaa', 'main', '7de93faaaaa', ?, 7, 'done', 'claude/sonnet', 'Verifying follow-up audit for pre-PR findings', 'system', ?, ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, fmt.Sprintf(prAuditKey, pr.ID, "7de93faaaaa"), be.admin.User.ID, ts, ts)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, verdict, evidence, decided_strength, decided_model, decided_agent, decided_at) VALUES
		(%[1]d, 1, 'Accepted rejection', 'guard.go', 1, 'high', 'p', 'rejected', '', 'guard.go:1 is guarded', 'at_least: opus is at least sonnet', 'claude-opus-5-5', 'claude', %[2]d),
		(%[1]d, 2, 'Weak rejection', 'guard.go', 2, 'high', 'p', 'rejected', '', 'guard.go:2', 'weaker: haiku is weaker than sonnet', 'claude-haiku-5-5', 'claude', %[2]d)`, id, ts))

	be.step()
	b := be.babysit()
	if b.State != BabysitNeedsPerson || b.NeedsPersonReasonKind != needsperson.ReasonAuditVerifyDisputed {
		t.Fatalf("babysit = %s, reason %q, wait %q; want needs_person for a disputed audit", b.State, b.NeedsPersonReasonKind, b.Wait)
	}
	if !strings.Contains(b.Wait, fmt.Sprintf("(%d.2) was rejected", id)) || strings.Contains(b.Wait, fmt.Sprintf("%d.1", id)) {
		t.Fatalf("wait must name only the refused rejection %d.2: %q", id, b.Wait)
	}
}
