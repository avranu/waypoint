package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// WP-2240: wp ci doctor emits strictly read-only info-level unarmed_green_pr
// findings for own-repo, non-draft, unarmed PRs with passing CI on current head,
// zero open review comments / blocking audit findings, idle >= 2h.
// Never auto-arms, never auto-merges, never escalates Verdict or ciNotifyKinds.
func TestCIDoctorUnarmedGreenPRs(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }

	type prSpec struct {
		num         int
		title       string
		state       string
		headRepo    string
		outside     int
		ciState     string
		ciSHAOffset bool // true => ci_sha differs from head_sha
		headAge     time.Duration
		armed       bool
		armDeclined int
		superseded  bool
		labels      []string
		gateOpen    int
		gateState   string
		conflict    bool
	}
	addPR := func(sp prSpec) *PullRequest {
		t.Helper()
		fp := bsPR
		fp.Number = sp.num
		fp.Title = sp.title
		fp.HeadRef = "branch-" + itoa64(int64(sp.num))
		fp.HeadSHA = fmt.Sprintf("a000000%04d", sp.num)
		fp.State = sp.state
		if fp.State == "" {
			fp.State = "open"
		}
		fp.Labels = sp.labels
		be.pullHook("opened", fp)
		be.s.Wait()
		pr := be.pr(sp.num)
		lblJSON, _ := json.Marshal(sp.labels)
		if sp.labels == nil {
			lblJSON = []byte("[]")
		}
		var armedAt any
		if sp.armed {
			armedAt = ms(-sp.headAge)
		}
		var supersededAt any
		if sp.superseded {
			supersededAt = ms(-time.Hour)
		}
		ciState := sp.ciState
		if ciState == "" {
			ciState = CIPassed
		}
		ciSHA := pr.HeadSHA
		if sp.ciSHAOffset {
			ciSHA = "00000000000"
		}
		gateState := sp.gateState
		if gateState == "" {
			gateState = "passed"
			if sp.gateOpen > 0 {
				gateState = "failed"
			}
		}
		var mergeable any
		if sp.conflict {
			mergeable = 0
		} else {
			mergeable = 1
		}
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pull_requests
			 SET state = ?, head_repo = ?, outside = ?, labels = ?,
			     ci_state = ?, ci_sha = ?, head_at = ?, updated_at = ?,
			     armed_at = ?, arm_declined = ?, superseded_at = ?,
			     gate_state = ?, gate_sha = head_sha, gate_open = ?,
			     mergeable = ?, mergeable_read_at = ?, mergeable_since = ?
			 WHERE id = ?`,
			fp.State, sp.headRepo, sp.outside, string(lblJSON),
			ciState, ciSHA, ms(-sp.headAge), ms(-sp.headAge),
			armedAt, sp.armDeclined, supersededAt,
			gateState, sp.gateOpen,
			mergeable, ms(-time.Minute), ms(-sp.headAge),
			pr.ID); err != nil {
			t.Fatal(err)
		}
		return be.pr(sp.num)
	}

	// --- INCLUSIONS ---
	ownRepo := bsPR.HeadRepo

	// #201: own-repo (explicit head_repo == repo), open, unarmed, green CI, idle 3h -> INCLUDE.
	p201 := addPR(prSpec{num: 201, title: "Own-repo green unarmed PR", headRepo: ownRepo, headAge: 3 * time.Hour})
	// #202: own-repo (legacy empty head_repo), exact 2h threshold, arm_declined=1 (ADR166 #2) -> INCLUDE.
	p202 := addPR(prSpec{num: 202, title: "Exact 2h idle arm-declined PR", headRepo: "", headAge: 2 * time.Hour, armDeclined: 1})
	// #203: dealt review comment + low-severity (non-blocking) audit finding -> INCLUDE.
	p203 := addPR(prSpec{num: 203, title: "Dealt comment and non-blocking audit PR", headRepo: ownRepo, headAge: 4 * time.Hour})
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO review_comments(pr_id, kind, ext_id, body, verdict, created_at, updated_at, seen_at)
		 VALUES (?, 'inline', 'c203', 'Fixed nit', ?, ?, ?, ?)`,
		p203.ID, VerdictFixed, ms(-4*time.Hour), ms(-3*time.Hour), ms(-4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	res203, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, attempts, created_at)
		 VALUES (?, ?, ?, ?, ?, 'pr', ?, 'done', ?, '', '[]', '[]', '', '[{"outcome":"done"}]', ?)`,
		be.p.ID, p203.ForgeID, p203.Repo, p203.ID, p203.Number, p203.HeadSHA, be.admin.User.ID, ms(-3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	a203ID, _ := res203.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		 VALUES (?, 1, 'Minor style nit', 'a.go', 1, 'low', 'nit', 'open')`, a203ID); err != nil {
		t.Fatal(err)
	}

	// --- EXCLUSIONS ---

	// #210: draft PR -> EXCLUDE (covered by green_unarmed_draft instead).
	addPR(prSpec{num: 210, title: "Draft PR", state: "draft", headRepo: ownRepo, headAge: 5 * time.Hour})
	// #211: closed PR -> EXCLUDE.
	addPR(prSpec{num: 211, title: "Closed PR", state: "closed", headRepo: ownRepo, headAge: 5 * time.Hour})
	// #212: merged PR -> EXCLUDE.
	addPR(prSpec{num: 212, title: "Merged PR", state: "merged", headRepo: ownRepo, headAge: 5 * time.Hour})
	// #213: fork PR (different head_repo) -> EXCLUDE.
	addPR(prSpec{num: 213, title: "Fork PR", headRepo: "contributor/fork", headAge: 5 * time.Hour})
	// #214: GitLab fork marker -> EXCLUDE.
	addPR(prSpec{num: 214, title: "GitLab fork MR", headRepo: gitlabForkRepoPrefix + "99", headAge: 5 * time.Hour})
	// #215: outside PR (ADR14 / ADR11) -> EXCLUDE.
	addPR(prSpec{num: 215, title: "Outside PR", headRepo: ownRepo, outside: 1, headAge: 5 * time.Hour})
	// #216: failing CI -> EXCLUDE.
	addPR(prSpec{num: 216, title: "Failing CI PR", headRepo: ownRepo, ciState: CIFailed, headAge: 5 * time.Hour})
	// #217: pending CI -> EXCLUDE.
	addPR(prSpec{num: 217, title: "Pending CI PR", headRepo: ownRepo, ciState: CIPending, headAge: 5 * time.Hour})
	// #218: stale CI (ci_sha != head_sha) -> EXCLUDE.
	addPR(prSpec{num: 218, title: "Stale CI PR", headRepo: ownRepo, ciSHAOffset: true, headAge: 5 * time.Hour})
	// #219: open (undealt) review comment -> EXCLUDE.
	p219 := addPR(prSpec{num: 219, title: "Open review comment PR", headRepo: ownRepo, headAge: 5 * time.Hour})
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO review_comments(pr_id, kind, ext_id, body, verdict, created_at, updated_at, seen_at)
		 VALUES (?, 'inline', 'c219', 'Please handle error', ?, ?, ?, ?)`,
		p219.ID, VerdictNew, ms(-4*time.Hour), ms(-4*time.Hour), ms(-4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// #220: held outside review comment awaiting person approval -> EXCLUDE.
	p220 := addPR(prSpec{num: 220, title: "Held outside comment PR", headRepo: ownRepo, headAge: 5 * time.Hour})
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO outside_pr_text(pr_id, external_id, kind, author, url, path, line, body, body_hash, state, created_at, updated_at)
		 VALUES (?, 'oc220', 'comment', 'stranger', '', '', 0, 'check this', 'h220', 'held', ?, ?)`,
		p220.ID, ms(-4*time.Hour), ms(-4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// #221: unresolved blocking (high) audit finding -> EXCLUDE.
	p221 := addPR(prSpec{num: 221, title: "Blocking audit finding PR", headRepo: ownRepo, headAge: 5 * time.Hour})
	res221, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, attempts, created_at)
		 VALUES (?, ?, ?, ?, ?, 'pr', ?, 'done', ?, '', '[]', '[]', '', '[{"outcome":"done"}]', ?)`,
		be.p.ID, p221.ForgeID, p221.Repo, p221.ID, p221.Number, p221.HeadSHA, be.admin.User.ID, ms(-3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	a221ID, _ := res221.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		 VALUES (?, 1, 'SQL injection', 'a.go', 10, 'high', 'unsanitized input', 'open')`, a221ID); err != nil {
		t.Fatal(err)
	}
	// #222: running PR audit -> EXCLUDE.
	p222 := addPR(prSpec{num: 222, title: "Running audit PR", headRepo: ownRepo, headAge: 5 * time.Hour})
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, attempts, created_at)
		 VALUES (?, ?, ?, ?, ?, 'pr', ?, 'running', ?, '', '[]', '[]', '', '[]', ?)`,
		be.p.ID, p222.ForgeID, p222.Repo, p222.ID, p222.Number, p222.HeadSHA, be.admin.User.ID, ms(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// #223: open review-gate finding -> EXCLUDE.
	addPR(prSpec{num: 223, title: "Open review-gate finding PR", headRepo: ownRepo, headAge: 5 * time.Hour, gateOpen: 1})
	// #224: recently pushed (< 2h) -> EXCLUDE.
	addPR(prSpec{num: 224, title: "Recently pushed PR", headRepo: ownRepo, headAge: 119 * time.Minute})
	// #225: already armed -> EXCLUDE.
	addPR(prSpec{num: 225, title: "Already armed PR", headRepo: ownRepo, headAge: 5 * time.Hour, armed: true})
	// #226: superseded PR -> EXCLUDE.
	addPR(prSpec{num: 226, title: "Superseded PR", headRepo: ownRepo, headAge: 5 * time.Hour, superseded: true})
	// #227: merge conflict -> EXCLUDE.
	addPR(prSpec{num: 227, title: "Conflicting PR", headRepo: ownRepo, headAge: 5 * time.Hour, conflict: true})
	// #228: explicitly labeled do-not-merge -> EXCLUDE.
	addPR(prSpec{num: 228, title: "Do not merge PR", headRepo: ownRepo, headAge: 5 * time.Hour, labels: []string{"do-not-merge"}})

	doc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	var got []CIFinding
	for _, f := range doc.Findings {
		if f.Kind == "unarmed_green_pr" {
			got = append(got, f)
		}
	}
	wantPRs := []int{201, 202, 203}
	var gotPRs []int
	for _, f := range got {
		gotPRs = append(gotPRs, f.PR)
		if f.Level != "info" {
			t.Errorf("PR #%d finding level = %q, want info", f.PR, f.Level)
		}
		if f.Repo != ownRepo {
			t.Errorf("PR #%d finding repo = %q, want %q", f.PR, f.Repo, ownRepo)
		}
		if !strings.Contains(f.Next, "--when-ready") || !strings.Contains(f.Next, "--repo "+ownRepo) {
			t.Errorf("PR #%d next = %q, want manual arming hint with --repo", f.PR, f.Next)
		}
		if f.URL == "" {
			t.Errorf("PR #%d finding missing URL", f.PR)
		}
	}
	if !slices.Equal(gotPRs, wantPRs) {
		t.Fatalf("unarmed_green_pr PRs = %v, want %v (findings: %+v)", gotPRs, wantPRs, got)
	}

	// Non-member actor must NOT see unarmed_green_pr findings for repos they can't view.
	outsider := be.user("outsider", false)
	outDoc, err := be.s.CIDoctor(be.ctx, outsider)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(outDoc.Findings, func(f CIFinding) bool { return f.Kind == "unarmed_green_pr" }) {
		t.Errorf("non-member saw unarmed_green_pr findings: %+v", outDoc.Findings)
	}

	// Strictly read-only guardrail: none of the flagged PRs were armed or merged.
	for _, id := range []int64{p201.ID, p202.ID, p203.ID} {
		cur, err := be.s.prByID(be.ctx, be.s.db.R, id)
		if err != nil {
			t.Fatal(err)
		}
		if cur.ArmedAt != nil || cur.State != "open" {
			t.Errorf("PR #%d mutated by CIDoctor: state=%q armed_at=%v", cur.Number, cur.State, cur.ArmedAt)
		}
	}
}

// WP-2240: unarmed_green_pr is strictly info-level, never escalates Verdict
// above "ok", is never in ciNotifyKinds, and SweepCIHealth sends no alerts.
func TestCIDoctorUnarmedGreenPRNoEscalationOrNotify(t *testing.T) {
	if ciNotifyKinds["unarmed_green_pr"] {
		t.Fatal("unarmed_green_pr must not be in ciNotifyKinds")
	}
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	fp := bsPR
	fp.Number = 301
	fp.Title = "Idle green open PR"
	fp.HeadRef = "branch-301"
	fp.HeadSHA = "bbbbbbbbbbb"
	fp.State = "open"
	be.pullHook("opened", fp)
	be.s.Wait()
	pr := be.pr(301)
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`UPDATE pull_requests SET state = 'open', head_repo = repo, outside = 0, ci_state = ?, ci_sha = head_sha, head_at = ?, updated_at = ?, armed_at = NULL, gate_state = 'passed', gate_sha = head_sha, gate_open = 0, mergeable = 1 WHERE id = ?`,
		CIPassed, now.Add(-3*time.Hour).UnixMilli(), now.Add(-3*time.Hour).UnixMilli(), pr.ID); err != nil {
		t.Fatal(err)
	}

	doc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(doc.Findings, func(f CIFinding) bool { return f.Kind == "unarmed_green_pr" && f.PR == 301 && f.Level == "info" }) {
		t.Fatalf("expected info unarmed_green_pr for #301, got %+v", doc.Findings)
	}
	if doc.Verdict != "ok" {
		t.Errorf("Verdict = %q, want ok (info finding must not escalate verdict)", doc.Verdict)
	}

	be.s.SweepCIHealth(be.ctx)
	var notified int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM notifications WHERE kind = ?`, NotifyCI).Scan(&notified); err != nil {
		t.Fatal(err)
	}
	if notified != 0 {
		t.Errorf("SweepCIHealth created %d CI notifications for info-only unarmed_green_pr, want 0", notified)
	}
}

// WP-2240: the unarmed step owns its own budget miss.
func TestCIDoctorUnarmedStepOwnsItsMiss(t *testing.T) {
	restoreDoctorBudgets(t)
	be := newBabysitEnvOn(t, "forgejo")
	ciDoctorBudgets.Unarmed = time.Nanosecond
	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Missing) != 1 || !strings.Contains(d.Missing[0], "the idle green unarmed pull requests") {
		t.Fatalf("missing %q, want only the idle green unarmed pull requests", d.Missing)
	}
}
