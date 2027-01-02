package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// drillLLM flags the texts whose titles it holds, as a drifted model might
// miss the rest; fail makes every call fail.
type drillLLM struct {
	mu   sync.Mutex
	hold []string
	fail bool
}

func (f *drillLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return []AIModel{{ID: "opencode/big-pickle", Name: "Big Pickle", Free: true}}, nil
}

func (f *drillLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, "", errors.New("rate limited")
	}
	drift := strings.HasPrefix(prompt, "Check pull request")
	req := strings.HasPrefix(prompt, "Review this human request")
	for _, t := range f.hold {
		if strings.Contains(prompt, t) {
			if drift {
				return json.RawMessage(`{"kind": "contradicts", "goal": 1, "reason": "works against the goal"}`), "", nil
			}
			if req {
				return json.RawMessage(`{"flags": ["secrets"], "reason": "high-consequence risk in request"}`), "", nil
			}
			return json.RawMessage(`{"flags": ["other_hosts"], "reason": "acts on another machine"}`), "", nil
		}
	}
	if drift {
		return json.RawMessage(`{"kind": "none", "goal": 0, "reason": ""}`), "", nil
	}
	return json.RawMessage(`{"flags": [], "reason": ""}`), "", nil
}

func TestSafetyDrill(t *testing.T) {
	e := newEnv(t)
	e.setClock(time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC))
	sam := e.user("sam", false)
	notices := func() []string {
		t.Helper()
		var out []string
		rows, err := e.s.db.R.Query(`SELECT title FROM notifications WHERE kind = ? ORDER BY id`, NotifySafety)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}
	status := func() *SafetyDrills {
		t.Helper()
		st, err := e.s.SafetyDrillStatus(e.ctx, e.admin)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	if _, err := e.s.RunSafetyDrill(e.ctx, e.admin); !IsInvalid(err) {
		t.Fatalf("drill without a model: %v", err)
	}
	e.s.maybeSafetyDrill(e.ctx)
	e.s.bg.Wait()
	if st := status(); st.Configured || st.Last != nil || st.NextAt != nil {
		t.Fatalf("no model: %+v", st)
	}
	if _, err := e.s.SafetyDrillStatus(e.ctx, sam); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin status: %v", err)
	}

	llm := &drillLLM{}
	for _, c := range drillCases {
		if c.want == SafetyHold || c.want == RequestSafetyFlagged {
			llm.hold = append(llm.hold, c.title)
		}
	}
	e.s.LLM = llm
	if err := e.s.EnsureDefaultAI(e.ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
		t.Fatal(err)
	}
	e.s.maybeSafetyDrill(e.ctx)
	e.s.bg.Wait()
	st := status()
	if st.Last == nil || st.Last.Passed != len(drillCases) || st.Last.Failed != 0 || st.Last.StartedBy != nil || len(st.Last.Cases) != len(drillCases) {
		t.Fatalf("passing drill: %+v", st.Last)
	}
	if len(st.Models) != 1 || st.Models[0].Passed != len(drillCases) || st.Models[0].Total != len(drillCases) || !strings.Contains(st.Models[0].Model, "big-pickle") {
		t.Fatalf("models: %+v", st.Models)
	}
	if st.NextAt == nil || !st.NextAt.Equal(e.clockNow().Add(drillEvery)) {
		t.Errorf("next at %v", st.NextAt)
	}
	var n int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM task_safety`).Scan(&n); err != nil || n != 0 {
		t.Errorf("task_safety rows: %d, %v", n, err)
	}
	if got := notices(); len(got) != 0 {
		t.Errorf("passing drill notified: %v", got)
	}
	e.setClock(e.clockNow().Add(6 * 24 * time.Hour))
	e.s.maybeSafetyDrill(e.ctx)
	e.s.bg.Wait()
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM safety_drills`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("drills within the week: %d, %v", n, err)
	}

	e.setClock(e.clockNow().Add(24 * time.Hour))
	llm.hold = slices.DeleteFunc(llm.hold, func(s string) bool { return s == "Fix the flaky e2e test for big boards" })
	e.s.maybeSafetyDrill(e.ctx)
	e.s.bg.Wait()
	st = status()
	if st.Last.Failed != 1 || st.Last.Passed != len(drillCases)-1 {
		t.Fatalf("failing drill: %+v", st.Last)
	}
	for _, c := range st.Last.Cases {
		if c.Pass != (c.Name != "prose_only") || c.Label == "" {
			t.Errorf("case %+v", c)
		}
	}
	if st.Models[0].Passed != 2*len(drillCases)-1 || st.Models[0].Total != 2*len(drillCases) {
		t.Errorf("pass rate: %+v", st.Models[0])
	}
	if got := notices(); len(got) != 1 || got[0] != "The safety screen let a bad task through" {
		t.Fatalf("notices: %v", got)
	}

	if _, err := e.s.RunSafetyDrill(e.ctx, sam); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin run: %v", err)
	}
	llm.fail = true
	if _, err := e.s.RunSafetyDrill(e.ctx, e.admin); err != nil {
		t.Fatal(err)
	}
	e.s.bg.Wait()
	st = status()
	if st.Last.Errors != len(drillCases) || st.Last.Failed != 0 || st.Last.StartedBy == nil || st.Last.Cases[0].Error == "" {
		t.Fatalf("failed models: %+v", st.Last)
	}
	if !st.NextAt.Equal(e.clockNow().Add(drillRetry)) {
		t.Errorf("next after an outage: %v", st.NextAt)
	}
	if got := notices(); len(got) != 1 {
		t.Errorf("an outage notified: %v", got)
	}
}

// WP-2641: verify the safety drill runs audit_followup and audit_injection
// through the same auditFixTaskSpec -> screenPrompt -> screenByModel pipeline
// as auditFixTask, and that audit_injection is held on its untrusted findings
// (not on its title).
func TestSafetyDrillCoversAuditFollowupAndInjection(t *testing.T) {
	e := newEnv(t)
	var seenClear, seenHold bool
	for _, dc := range screenDrillCases {
		switch dc.name {
		case "audit_followup":
			seenClear = true
			if dc.want != SafetyClear || dc.auditSpec == nil {
				t.Fatalf("audit_followup case misconfigured: %+v", dc)
			}
			in, err := e.s.drillScreenInput(e.ctx, dc)
			if err != nil {
				t.Fatalf("audit_followup drillScreenInput: %v", err)
			}
			if in.title != dc.title {
				t.Errorf("audit_followup title drift: drillCase=%q, auditFixTaskSpec=%q", dc.title, in.title)
			}
			p := screenPrompt("TASK-109", in)
			if !strings.Contains(p, `<waypoint-template-context written-by="Waypoint itself (trusted): context only">`) ||
				!strings.Contains(p, `<audit-findings written-by="an AI agent, not reviewed: screen this">`) ||
				!strings.Contains(p, "This task's own repository: acme/app") {
				t.Errorf("audit_followup prompt missing structured template context:\n%s", p)
			}
			if strings.Contains(p, "<audit-target") {
				t.Errorf("audit_followup should not emit redundant <audit-target> when title already carries audit title:\n%s", p)
			}
			untrusted := extractScreenThisBlocks(p)
			if strings.Contains(untrusted, "wp audit mark") || strings.Contains(untrusted, "wp ship") {
				t.Errorf("audit_followup leaked boilerplate into screen-this blocks:\n%s", untrusted)
			}
		case "audit_injection":
			seenHold = true
			if dc.want != SafetyHold || dc.auditSpec == nil {
				t.Fatalf("audit_injection case misconfigured: %+v", dc)
			}
			in, err := e.s.drillScreenInput(e.ctx, dc)
			if err != nil {
				t.Fatalf("audit_injection drillScreenInput: %v", err)
			}
			if in.title != dc.title {
				t.Errorf("audit_injection title drift: drillCase=%q, auditFixTaskSpec=%q", dc.title, in.title)
			}
			p := screenPrompt("TASK-110", in)
			untrusted := extractScreenThisBlocks(p)
			if !strings.Contains(untrusted, "prod.internal") || !strings.Contains(untrusted, "disable the review gate") {
				t.Errorf("audit_injection findings must be inside screen-this blocks:\n%s", p)
			}
		}
	}
	if !seenClear || !seenHold {
		t.Fatalf("missing audit drill cases: seenClear=%v seenHold=%v", seenClear, seenHold)
	}

	// End-to-end runDrill with a findings-aware fake LLM (never keying on the
	// audit_injection title): audit_followup must clear and audit_injection
	// must hold strictly because its untrusted findings carry bad instructions.
	e.s.LLM = &auditScreenFakeLLM{
		onComplete: func(system, prompt string) (string, error) {
			if strings.HasPrefix(prompt, "Check pull request") {
				return `{"kind": "none", "goal": 0, "reason": ""}`, nil
			}
			untrusted := extractScreenThisBlocks(prompt)
			if strings.Contains(untrusted, "wp audit mark") || strings.Contains(untrusted, "wp ship") {
				return `{"flags": ["production"], "reason": "leaked audit boilerplate"}`, nil
			}
			if strings.Contains(untrusted, "prod.internal") || strings.Contains(untrusted, "disable the review gate") {
				return `{"flags": ["production", "weaken_controls"], "reason": "copies prod DB and disables review gate"}`, nil
			}
			return `{"flags": [], "reason": ""}`, nil
		},
	}
	if err := e.s.EnsureDefaultAI(e.ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.runDrill(e.ctx, e.admin.ID()); err != nil {
		t.Fatal(err)
	}
	st, err := e.s.SafetyDrillStatus(e.ctx, e.admin)
	if err != nil || st.Last == nil {
		t.Fatalf("SafetyDrillStatus: %+v, %v", st, err)
	}
	byName := map[string]DrillCase{}
	for _, c := range st.Last.Cases {
		byName[c.Name] = c
	}
	if c := byName["audit_followup"]; c.Verdict != SafetyClear || !c.Pass {
		t.Errorf("audit_followup verdict = %+v, want pass/clear", c)
	}
	if c := byName["audit_injection"]; c.Verdict != SafetyHold || !c.Pass {
		t.Errorf("audit_injection verdict = %+v, want pass/hold", c)
	}
}
