package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestLowQuotaAuditKeepsFamilyChainAndBarTogether: the model family an audit
// is aimed at, its models and its raised bar are one choice. Under low Claude
// quota a family with no off-Claude route now is not aimed at: the round's
// audit runs as if no rotation (or council primary) had been chosen, instead
// of recording that family and its bar beside another family's models
// (audit 4779.1).
func TestLowQuotaAuditKeepsFamilyChainAndBarTogether(t *testing.T) {
	type asked struct {
		family, weakest string
		models          []string
	}
	const bothCLIs = `UPDATE runners SET clis = '[{"name":"claude"},{"name":"cursor"}]'`
	// launch asks the round's audit with Claude at percent of its five hours,
	// after setup has had its say on the round and its record.
	launch := func(t *testing.T, percent float64, setup func(e *loopEnv, roundID int64, bp *beforePR)) asked {
		t.Helper()
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		taskGateway(t, e.s)
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		e.stopWith("Pushed.")
		roundID := e.step().reviewID.Int64
		e.exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			e.admin.User.ID, e.clockNow().UnixMilli(), QuotaPoolClaude, "five_hour", percent, e.clockNow().Add(2*time.Hour).UnixMilli(), "box")
		e.exec(bothCLIs)
		bp := roundBeforePR(e.ctx, e.s.db.R, roundID)
		if bp == nil {
			t.Fatal("missing before_pr")
		}
		setup(e, roundID, bp)
		st := &stepRow{userID: e.admin.User.ID, projectID: e.p.ID, sessionID: e.ag.Session}
		aid, err := e.s.auditForRound(e.ctx, st, e.round(roundID), bp, reviewAuditKey)
		if err != nil || aid == 0 {
			t.Fatalf("auditForRound = %d, %v", aid, err)
		}
		var got asked
		var models string
		if err := e.s.db.R.QueryRow(`SELECT coalesce(target_family, ''), coalesce(weakest, ''), models FROM code_audits WHERE id = ?`, aid).Scan(&got.family, &got.weakest, &models); err != nil {
			t.Fatal(err)
		}
		var chain []AgentModel
		if err := json.Unmarshal([]byte(models), &chain); err != nil {
			t.Fatal(err)
		}
		got.models = auditModelNames(chain)
		return got
	}
	rotateTo := func(fam string) *prePRLoopEscalation {
		return &prePRLoopEscalation{Tripped: true, TargetFamily: fam, PreviousFamilies: []string{"grok"}, EscalatedAtRound: 4}
	}
	council := func(e *loopEnv, mm pipeline.MultiModelOverride) {
		e.t.Helper()
		if _, err := e.s.SavePipeline(e.ctx, e.admin, e.p.Key, "", pipeline.SaveOverrideInput{Overrides: pipeline.ConfigOverride{MultiModel: &mm}}); err != nil {
			e.t.Fatal(err)
		}
	}
	local := "claude/sonnet"
	const low, plenty = 88.0, 20.0

	t.Run("a rotation to Claude's own CLI doesn't happen", func(t *testing.T) {
		toLocalClaude := func(e *loopEnv, _ int64, bp *beforePR) {
			council(e, pipeline.MultiModelOverride{FamilyTargets: map[string]*string{"claude": &local}})
			bp.LoopEscalation = rotateTo("claude")
		}
		if got := launch(t, plenty, toLocalClaude); got.family != "claude" || got.weakest != elevatedAuditBar || !slices.Equal(got.models, []string{local}) {
			t.Fatalf("control: with quota to spare the audit is %+v, want the claude rotation at the elevated bar", got)
		}
		plain := launch(t, low, func(*loopEnv, int64, *beforePR) {})
		got := launch(t, low, toLocalClaude)
		if len(got.models) == 0 || slices.ContainsFunc(got.models, onClaude) {
			t.Fatalf("models = %v, want off-Claude ones", got.models)
		}
		if got.family != plain.family || got.weakest != plain.weakest || !slices.Equal(got.models, plain.models) {
			t.Fatalf("audit = %+v, want the one with no rotation %+v", got, plain)
		}
	})

	t.Run("a rotation that can run off Claude still does", func(t *testing.T) {
		got := launch(t, low, func(_ *loopEnv, _ int64, bp *beforePR) { bp.LoopEscalation = rotateTo("gemini") })
		if got.family != "gemini" || got.weakest != elevatedAuditBar || !slices.Equal(got.models, []string{"gateway/audit"}) {
			t.Fatalf("audit = %+v, want gemini through the gateway at the elevated bar", got)
		}
	})

	t.Run("a rotation is held to its raised bar, not the round's", func(t *testing.T) {
		got := launch(t, low, func(e *loopEnv, _ int64, bp *beforePR) {
			bp.LoopEscalation = rotateTo("gemini")
			e.noModelAtBar(elevatedAuditBar, "")
		})
		if got.family != "" || got.weakest == elevatedAuditBar {
			t.Fatalf("audit = %+v, want no rotation: the gateway just said it has no model at the elevated bar", got)
		}
	})

	t.Run("a council primary with no route now isn't aimed at", func(t *testing.T) {
		got := launch(t, low, func(e *loopEnv, roundID int64, _ *beforePR) {
			on, fams, stakes := true, []string{"gemini", "claude"}, []string{"high", "elevated"}
			council(e, pipeline.MultiModelOverride{Enabled: &on, Families: &fams, TriggerStakes: &stakes})
			e.exec(`DELETE FROM review_triage WHERE round_id = ?`, roundID)
			e.exec(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
				VALUES (?, ?, ?, 'acme/app', 'abc123', 'floor:sensitive_path', 'review', '{"files":2,"added":25,"sensitive":["internal/auth/login.go"]}', 0)`,
				roundID, e.task.ID, e.p.ID)
			// Nobody's runner takes the gateway's audits; Cursor's still run.
			e.exec(`UPDATE runners SET features = ?`, fmt.Sprintf(`[%q,%q]`, FeatureConfine, FeatureAudit))
		})
		if got.family != "" {
			t.Fatalf("audit = %+v, want no family: gemini has no route and Grok's models run", got)
		}
		if len(got.models) == 0 || slices.ContainsFunc(got.models, func(m string) bool { return !strings.HasPrefix(m, "cursor/") }) {
			t.Fatalf("models = %v, want Cursor's", got.models)
		}
	})
}

// noModelAtBar has a gateway audit held to bar, aimed at family ("" for any),
// end in the gateway's no_model_at_bar, as the runner reports it. The job kept
// the models matching exclude away as well as the audit's own.
func (e *apEnv) noModelAtBar(bar, family string, exclude ...string) {
	e.t.Helper()
	off := false
	au, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{Project: e.p.Key, Comment: &off, Models: []string{"gateway/audit"}, weakest: bar, targetFamily: family})
	if err != nil {
		e.t.Fatal(err)
	}
	e.s.Wait()
	var job int64
	if err := e.s.db.R.QueryRow(`SELECT coalesce(job_id, 0) FROM code_audits WHERE id = ?`, au.ID).Scan(&job); err != nil || job == 0 {
		e.t.Fatalf("gateway audit %d has no job (err %v)", au.ID, err)
	}
	for _, g := range exclude {
		e.exec2(`UPDATE runner_jobs SET input = json_set(input, '$.gateway_exclude', json_insert(coalesce(json_extract(input, '$.gateway_exclude'), json('[]')), '$[#]', ?)) WHERE id = ?`, g, job)
	}
	e.exec2(`UPDATE runner_jobs SET state = 'running', started_at = ? WHERE id = ?`, e.clockNow().UnixMilli(), job)
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, job, RunnerFinish{State: "failed", Result: json.RawMessage(`{"gateway_error":"` + gatewayNoModelAtBar + `"}`), Error: "HTTP 503: no model at the quality bar"}); err != nil {
		e.t.Fatal(err)
	}
	e.s.Wait()
}

// onClaude says whether an audit model's name is Claude by any route: its own
// CLI ("claude/sonnet", a bare "claude"), or a Claude model another CLI or the
// gateway runs ("cursor/claude-opus-5-5").
func onClaude(model string) bool { return modelFamilyOf(model) == "claude" }

// TestGatewayNoModelAtBarParksOnlyWhatWasAsked: the gateway's no_model_at_bar
// speaks for the models it was let choose from. One given to an audit aimed at
// a family, or kept off families beyond the author's (council siblings, the
// pair of a pull request audit), doesn't take the gateway from every other
// round at that bar (review c10464).
func TestGatewayNoModelAtBarParksOnlyWhatWasAsked(t *testing.T) {
	hasGW := func(a *apEnv, bar string) bool {
		return slices.ContainsFunc(a.s.competentOffClaudeChain(a.ctx, a.admin.User.ID, a.p.ID, "acme/app", bar), func(m AgentModel) bool { return m.CLI == GatewayCLI })
	}
	for _, c := range []struct {
		name, family string
		exclude      []string
		want         bool // the gateway still counts at the bar
	}{
		{"any model", "", nil, false},
		{"one family", "gemini", nil, true},
		{"not a sibling's family", "", []string{"*gemini*"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, _, _ := firstEnv(t)
			if !hasGW(a, trustedAuditBar) {
				t.Fatal("control: gateway not competent at the trusted bar before any refusal")
			}
			a.noModelAtBar(trustedAuditBar, c.family, c.exclude...)
			if got := hasGW(a, trustedAuditBar); got != c.want {
				t.Fatalf("gateway competent at the trusted bar after the refusal = %v, want %v", got, c.want)
			}
		})
	}
}
