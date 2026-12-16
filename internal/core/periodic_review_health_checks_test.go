package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

func hasAnomalyCode(anoms []periodicreview.Anomaly, code string) bool {
	return slices.ContainsFunc(anoms, func(a periodicreview.Anomaly) bool { return a.Code == code })
}

type fakeTriageLLM struct {
	calls  int
	models []string
	resp   string
	err    error
}

func (f *fakeTriageLLM) Models(_ context.Context, _ *AIProvider) ([]AIModel, error) {
	return []AIModel{{ID: "free/triage-model"}, {ID: "paid/expensive"}}, nil
}

func (f *fakeTriageLLM) Complete(_ context.Context, _ *AIProvider, model, _, _ string, _ map[string]any) (json.RawMessage, string, error) {
	f.calls++
	f.models = append(f.models, model)
	if f.err != nil {
		return nil, "", f.err
	}
	return json.RawMessage(f.resp), model, nil
}

func TestPeriodicReviewDeterministicFirstAndFreeTriage(t *testing.T) {
	// 1. DefaultConfig must be deterministic-first (WakeOnlyOnChange=true on all
	// cadences) so healthy ticks burn zero LLM quota out of the box.
	def := periodicreview.DefaultConfig()
	if !def.Daily.WakeOnlyOnChange || !def.Weekly.WakeOnlyOnChange || !def.Monthly.WakeOnlyOnChange {
		t.Fatalf("expected WakeOnlyOnChange=true by default on all cadences, got daily=%t weekly=%t monthly=%t",
			def.Daily.WakeOnlyOnChange, def.Weekly.WakeOnlyOnChange, def.Monthly.WakeOnlyOnChange)
	}
	if !def.AutoFixSafe {
		t.Fatal("expected AutoFixSafe=true by default")
	}
	if def.AllowServerWideAutoFile {
		t.Fatal("expected AllowServerWideAutoFile=false by default")
	}

	// 2. Clean scheduled tick with defaults records quiet run and zero runner/LLM calls.
	t.Run("default_healthy_tick_burns_zero_llm", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		fake := &fakeTriageLLM{resp: `{"escalate":true,"reason":"should not be called","signals":[]}`}
		ae.s.LLM = fake
		ae.setClock(time.Date(2026, 10, 5, 7, 5, 0, 0, time.UTC))

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = true
		cfg.Weekly.Enabled = false
		cfg.Monthly.Enabled = false
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}

		ae.s.CheckPeriodicReviews(ae.ctx)

		runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
		if err != nil || len(runs) != 1 || runs[0].Status != periodicreview.StatusQuiet {
			t.Fatalf("expected 1 quiet run, got runs=%+v err=%v", runs, err)
		}
		if fake.calls != 0 {
			t.Fatalf("expected 0 LLM calls when TriageOnQuiet=false, got %d", fake.calls)
		}
		var jobs int
		if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = ?`, periodicReviewSource).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		if jobs != 0 {
			t.Fatalf("expected 0 runner jobs on healthy tick, got %d", jobs)
		}
	})

	// 3. Optional free-only triage gate: skips Paid entries, stays quiet on escalate=false,
	// and wakes the primary supervisor with cheap_triage_escalation when free model flags an issue.
	t.Run("triage_on_quiet_free_only_and_escalation", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		ae.setClock(time.Date(2026, 10, 5, 7, 5, 0, 0, time.UTC))

		kind, name, baseURL, apiKey := "openai", "openllms", "http://openllms.test", "k"
		prov, err := ae.s.CreateAIProvider(ae.ctx, ae.admin, AIProviderInput{
			Kind: &kind, Name: &name, BaseURL: &baseURL, APIKey: &apiKey,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Configure a PAID model directly in the primary slot (ai_tasks has no paid column for primary!)
		// plus a paid fallback -> free triage MUST reject BOTH and make zero LLM calls (4826.1).
		if _, err := ae.s.db.W.Exec(`DELETE FROM ai_tasks WHERE task IN ('automation', 'review')`); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.Exec(`INSERT INTO ai_tasks(task, provider_id, model, fallbacks) VALUES ('automation', ?, 'claude-sonnet-5-5', ?)`,
			prov.ID, `[{"provider_id":`+jsonInt(prov.ID)+`,"model":"paid/expensive","paid":true}]`); err != nil {
			t.Fatal(err)
		}

		fake := &fakeTriageLLM{resp: `{"escalate":true,"reason":"should not run paid","signals":["paid"]}`}
		ae.s.LLM = fake

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = true
		cfg.Daily.TriageOnQuiet = true
		cfg.Weekly.Enabled = false
		cfg.Monthly.Enabled = false
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}

		// Paid primary + paid fallback -> zero LLM calls, status=skipped.
		if tRes := ae.s.runQuietTriage(ae.ctx, ae.p.Key, periodicreview.CadenceDaily, periodicreview.Snapshot{}, periodicreview.Delta{}); tRes.escalate || tRes.status != "skipped" {
			t.Fatalf("expected skipped triage when only paid models exist, got %+v", tRes)
		}
		if fake.calls != 0 {
			t.Fatalf("paid primary model was called during quiet triage! calls=%d models=%v", fake.calls, fake.models)
		}

		// Now configure a verifiably free model on automation and verify escalate=false stays quiet
		// AND records the quiet_triage outcome/model on the run for observability (4826.10, 4826.11).
		if err := ae.s.SetAITask(ae.ctx, ae.admin, "automation", prov.ID, "free/triage-model", nil); err != nil {
			t.Fatal(err)
		}
		fake.resp = `{"escalate":false,"reason":"All metrics steady.","signals":[]}`
		ae.s.CheckPeriodicReviews(ae.ctx)

		runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
		if err != nil || len(runs) != 1 || runs[0].Status != periodicreview.StatusQuiet {
			t.Fatalf("expected quiet run when free triage says escalate=false, got runs=%+v err=%v", runs, err)
		}
		if fake.calls != 1 {
			t.Fatalf("expected 1 free triage call, got %d", fake.calls)
		}
		quietDetail, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, runs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(quietDetail.Model, "free/triage-model") || quietDetail.Report == nil || len(quietDetail.Report.CheckResults) != 1 || quietDetail.Report.CheckResults[0].CheckID != "quiet_triage" || quietDetail.Report.CheckResults[0].Status != "ok" {
			t.Fatalf("expected recorded quiet_triage verdict on quiet run, got model=%q report=%+v", quietDetail.Model, quietDetail.Report)
		}

		// Next day: keep runner online and mark day-1 mock call tokens non-zero (fakeTriageLLM doesn't report HTTP token usage);
		// free triage returns escalate=true -> wakes supervisor runner job with cheap_triage_escalation anomaly!
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE ai_calls SET tokens_in = 120, tokens_out = 30 WHERE tokens_in = 0`); err != nil {
			t.Fatal(err)
		}
		ae.setClock(time.Date(2026, 10, 6, 7, 5, 0, 0, time.UTC))
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET last_seen_at = ?`, ae.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		fake.resp = `{"escalate":true,"reason":"Subtle cross-metric drift in review queue.","signals":["queue_drift"]}`
		ae.s.CheckPeriodicReviews(ae.ctx)

		runs2, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
		if err != nil || len(runs2) != 2 {
			t.Fatalf("expected 2 runs across 2 days, got runs=%+v err=%v", runs2, err)
		}
		if runs2[0].Status != periodicreview.StatusRunning {
			t.Fatalf("expected escalated run status=running, got %q", runs2[0].Status)
		}
		full, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, runs2[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if !hasAnomalyCode(full.Snapshot.Anomalies, "cheap_triage_escalation") {
			t.Fatalf("expected cheap_triage_escalation anomaly, got %+v", full.Snapshot.Anomalies)
		}
		// The triage itself is on record too, not only what it led to (4832.4).
		if tr := full.Snapshot.Triage; tr == nil || tr.Status != "finding" || !strings.Contains(tr.Evidence, "free/triage-model") {
			t.Fatalf("escalated run should record its triage and model, got %+v", tr)
		}
	})
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestPeriodicReviewForgeSyncHealth(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	nonAdmin := ae.user("viewer_fs", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "viewer_fs", "viewer"); err != nil {
		t.Fatal(err)
	}
	now := ae.clockNow()
	nowMS := now.UnixMilli()

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	repo := "me/app"

	// PR #101 halted on gitleaks fake exposed-secret false positive (commit status).
	// PR #102 halted on non-secret sync divergence (commit status).
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_sha, created_at, updated_at) VALUES
		(?, ?, 101, 'Add test fixture', 'https://git.example.com/me/app/pulls/101', 'open', 'sha101', ?, ?),
		(?, ?, 102, 'Diverged branch', 'https://git.example.com/me/app/pulls/102', 'open', 'sha102', ?, ?)`,
		forgeID, repo, nowMS-3600_000, nowMS,
		forgeID, repo, nowMS-3600_000, nowMS,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO ci_heads(id, forge_id, repo, sha, state, seen_at, checked_at) VALUES
		(501, ?, ?, 'sha101', 'failed', ?, ?),
		(502, ?, ?, 'sha102', 'failed', ?, ?)`,
		forgeID, repo, nowMS, nowMS,
		forgeID, repo, nowMS, nowMS,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO ci_checks(head_id, name, state, description, updated_at) VALUES
		(501, 'forge-sync', 'failed', 'gitleaks found what looks like a secret in commits bound for GitHub', ?),
		(502, 'forge-sync', 'failed', 'refs/heads/feat has unrelated histories on the two hosts', ?)`,
		nowMS, nowMS,
	); err != nil {
		t.Fatal(err)
	}

	// Mock live forge-sync /healthz returning HTTP 401 (like a daemon that guards it).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	ae.s.SetForgeSyncHealthURL(srv.URL+"/healthz", srv.Client())

	adminSnap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 7)
	if err != nil {
		t.Fatal(err)
	}
	fs := adminSnap.Snapshot.ForgeSync
	if fs.HaltedPRCount != 2 || fs.SecretBlockPRCount != 1 {
		t.Fatalf("ForgeSync halts = %+v, want halted=2 secret=1", fs)
	}
	if fs.DaemonProbeStatus != "auth_error" {
		t.Fatalf("DaemonProbeStatus = %q, want auth_error", fs.DaemonProbeStatus)
	}
	for _, code := range []string{"forge_sync_secret_block", "forge_sync_halted", "forge_sync_daemon_unhealthy"} {
		if !hasAnomalyCode(adminSnap.Snapshot.Anomalies, code) {
			t.Errorf("expected anomaly %q, got %+v", code, adminSnap.Snapshot.Anomalies)
		}
	}

	// Non-admin snapshot sees project PR halts, never internal daemon probe details.
	viewerSnap, err := ae.s.HealthSnapshot(ae.ctx, nonAdmin, ae.p.Key, 7)
	if err != nil {
		t.Fatal(err)
	}
	if viewerSnap.Snapshot.ForgeSync.DaemonProbeStatus != "" {
		t.Fatalf("non-admin should not see daemon probe status, got %+v", viewerSnap.Snapshot.ForgeSync)
	}
	if !hasAnomalyCode(viewerSnap.Snapshot.Anomalies, "forge_sync_secret_block") {
		t.Errorf("non-admin should still see project-scoped forge_sync_secret_block")
	}
}

func TestPeriodicReviewCodeRabbitFairness(t *testing.T) {
	// Case A: Multiple fires on one PR when quota has room (no rate limits, no deferred/missing PRs)
	// MUST NOT flag quota starvation (no hardcoded fire count cap!).
	t.Run("multiple_fires_with_room_is_healthy", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		nowMS := ae.clockNow().UnixMilli()
		hourMS := time.Hour.Milliseconds()

		var forgeID int64
		if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		repo := "me/app"
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO pull_requests(id, forge_id, repo, number, title, url, state, opened_at, created_at, updated_at) VALUES
			(601, ?, ?, 201, 'Busy PR', 'https://git.example.com/me/app/pulls/201', 'open', ?, ?, ?)`,
			forgeID, repo, nowMS-2*hourMS, nowMS-2*hourMS, nowMS,
		); err != nil {
			t.Fatal(err)
		}
		// 6 CodeRabbit asks and 4 CodeRabbit reviews on PR #201, ZERO rate limits, ZERO starved PRs.
		for i := 1; i <= 6; i++ {
			if _, err := ae.s.db.W.ExecContext(ae.ctx, `
				INSERT INTO own_comments(pr_id, ext_id, automation_id, head_sha, body, created_at)
				VALUES (601, ?, 1, ?, '@coderabbitai review', ?)`,
				"ask-"+jsonInt(int64(i)), "sha"+jsonInt(int64(i)), nowMS-hourMS+int64(i)*1000,
			); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO review_comments(pr_id, kind, ext_id, author, bot, sha, body, created_at, updated_at, seen_at)
			VALUES (601, 'comment', 'cr-1', 'coderabbitai[bot]', 1, 'sha1', 'Looks good', ?, ?, ?)`,
			nowMS-hourMS, nowMS-hourMS, nowMS-hourMS,
		); err != nil {
			t.Fatal(err)
		}

		snap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 7)
		if err != nil {
			t.Fatal(err)
		}
		cr := snap.Snapshot.Reviews.CodeRabbit
		if !cr.Enabled || cr.TopPRFires < 6 {
			t.Fatalf("unexpected CodeRabbit snapshot: %+v", cr)
		}
		if cr.QuotaStarved || cr.SilentNonFiring {
			t.Fatalf("expected healthy CodeRabbit when quota has room, got %+v", cr)
		}
		if hasAnomalyCode(snap.Snapshot.Anomalies, "coderabbit_quota_starvation") || hasAnomalyCode(snap.Snapshot.Anomalies, "coderabbit_silent_non_firing") {
			t.Fatalf("unexpected CodeRabbit anomaly when quota has room: %+v", snap.Snapshot.Anomalies)
		}
	})

	// Case B: One PR monopolizing asks under tight quota while another PR sits deferred/missing
	// MUST trigger coderabbit_quota_starvation.
	t.Run("starvation_under_tight_quota_triggers_anomaly", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		nowMS := ae.clockNow().UnixMilli()
		hourMS := time.Hour.Milliseconds()

		var forgeID int64
		if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		repo := "me/app"
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO automations(id, project_id, name, enabled, rule, created_by, created_at, updated_at)
			VALUES (701, ?, 'cr-ask', 1, '{}', ?, ?, ?)`,
			ae.p.ID, ae.admin.ID(), nowMS, nowMS,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO pull_requests(id, forge_id, repo, number, title, url, state, opened_at, created_at, updated_at) VALUES
			(611, ?, ?, 211, 'Spammy PR', 'https://git.example.com/me/app/pulls/211', 'open', ?, ?, ?),
			(612, ?, ?, 212, 'Starved PR', 'https://git.example.com/me/app/pulls/212', 'open', ?, ?, ?)`,
			forgeID, repo, nowMS-4*hourMS, nowMS-4*hourMS, nowMS,
			forgeID, repo, nowMS-4*hourMS, nowMS-4*hourMS, nowMS,
		); err != nil {
			t.Fatal(err)
		}
		// PR #211 got 4 asks (one rate-limited) + review; PR #212 sits deferred with 0 reviews.
		for i := 1; i <= 4; i++ {
			var rl any
			if i == 4 {
				rl = nowMS - hourMS
			}
			if _, err := ae.s.db.W.ExecContext(ae.ctx, `
				INSERT INTO own_comments(pr_id, ext_id, automation_id, head_sha, body, created_at, rate_limited_at)
				VALUES (611, ?, 701, ?, '@coderabbitai review', ?, ?)`,
				"ask-s-"+jsonInt(int64(i)), "s"+jsonInt(int64(i)), nowMS-2*hourMS+int64(i)*1000, rl,
			); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO review_comments(pr_id, kind, ext_id, author, bot, sha, body, created_at, updated_at, seen_at)
			VALUES (611, 'comment', 'cr-s-1', 'coderabbitai[bot]', 1, 's1', 'Review', ?, ?, ?)`,
			nowMS-2*hourMS, nowMS-2*hourMS, nowMS-2*hourMS,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO coderabbit_deferred(pr_id, automation_id, forge_id, head_sha, reason, fail_count, next_attempt_at, created_at, updated_at)
			VALUES (612, 701, ?, 's212', 'rate_limited', 1, ?, ?, ?)`,
			forgeID, nowMS+hourMS, nowMS-2*hourMS, nowMS-hourMS,
		); err != nil {
			t.Fatal(err)
		}

		snap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 7)
		if err != nil {
			t.Fatal(err)
		}
		if !snap.Snapshot.Reviews.CodeRabbit.QuotaStarved {
			t.Fatalf("expected QuotaStarved=true, got %+v", snap.Snapshot.Reviews.CodeRabbit)
		}
		if !hasAnomalyCode(snap.Snapshot.Anomalies, "coderabbit_quota_starvation") {
			t.Fatalf("expected coderabbit_quota_starvation anomaly, got %+v", snap.Snapshot.Anomalies)
		}
	})

	// Case C: Silent non-firing (eligible PRs past 30m grace with 0 reviews and 0 rate limits).
	t.Run("silent_non_firing_triggers_anomaly", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		nowMS := ae.clockNow().UnixMilli()
		hourMS := time.Hour.Milliseconds()
		dayMS := 24 * hourMS

		var forgeID int64
		if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		repo := "me/app"
		// Historical reviewed PR (10 days ago, outside 7d window) proves CodeRabbit is enabled.
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO pull_requests(id, forge_id, repo, number, title, url, state, opened_at, created_at, updated_at) VALUES
			(620, ?, ?, 220, 'Old reviewed PR', 'https://git.example.com/me/app/pulls/220', 'merged', ?, ?, ?),
			(621, ?, ?, 221, 'New unreviewed 1', 'https://git.example.com/me/app/pulls/221', 'open', ?, ?, ?),
			(622, ?, ?, 222, 'New unreviewed 2', 'https://git.example.com/me/app/pulls/222', 'open', ?, ?, ?)`,
			forgeID, repo, nowMS-10*dayMS, nowMS-10*dayMS, nowMS-10*dayMS,
			forgeID, repo, nowMS-2*hourMS, nowMS-2*hourMS, nowMS,
			forgeID, repo, nowMS-2*hourMS, nowMS-2*hourMS, nowMS,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO review_comments(pr_id, kind, ext_id, author, bot, sha, body, created_at, updated_at, seen_at)
			VALUES (620, 'comment', 'cr-old', 'coderabbitai[bot]', 1, 'oldsha', 'Old review', ?, ?, ?)`,
			nowMS-10*dayMS, nowMS-10*dayMS, nowMS-10*dayMS,
		); err != nil {
			t.Fatal(err)
		}

		snap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 7)
		if err != nil {
			t.Fatal(err)
		}
		if !snap.Snapshot.Reviews.CodeRabbit.SilentNonFiring {
			t.Fatalf("expected SilentNonFiring=true, got %+v", snap.Snapshot.Reviews.CodeRabbit)
		}
		if !hasAnomalyCode(snap.Snapshot.Anomalies, "coderabbit_silent_non_firing") {
			t.Fatalf("expected coderabbit_silent_non_firing anomaly, got %+v", snap.Snapshot.Anomalies)
		}
	})
}

func TestPeriodicReviewTokenBurnAndCacheGuard(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	nowMS := ae.clockNow().UnixMilli()
	hourMS := time.Hour.Milliseconds()
	dayMS := 24 * hourMS

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	repo := "me/app"

	// 1. Seed ai_calls: baseline (days -6..-2) 500k tokens/day; current 1d window spikes to 4M tokens + 50% review failure + 100% decision failure.
	for d := 2; d <= 5; d++ {
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO ai_calls(at, task, provider_id, model, outcome, tokens_in, tokens_out, ms, sent)
			VALUES (?, 'review', 1, 'm', 'ok', 450000, 50000, 1000, 1)`,
			nowMS-int64(d)*dayMS,
		); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		outcome := "ok"
		if i < 5 {
			outcome = "error"
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO ai_calls(at, task, provider_id, model, outcome, tokens_in, tokens_out, ms, sent)
			VALUES (?, 'review', 1, 'm', ?, 350000, 50000, 1000, 1)`,
			nowMS-hourMS-int64(i)*1000, outcome,
		); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 6; i++ {
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO ai_calls(at, task, provider_id, model, outcome, tokens_in, tokens_out, ms, sent)
			VALUES (?, 'task_safety/decision', 1, 'm', 'error', 0, 0, 100, 1)`,
			nowMS-hourMS-int64(i)*1000,
		); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Seed usage_hours: trailing baseline had 90% cache hit; current 1d window regressed to 40% cache hit.
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, kind, messages, input, output, cache_write_5m, cache_write_1h, cache_read) VALUES
		(?, ?, 'm1', 'base-s', ?, 'claude-sonnet-5-5', 'main', 10, 50000, 10000, 50000, 0, 900000),
		(?, ?, 'm1', 'curr-s', ?, 'claude-sonnet-5-5', 'main', 10, 100000, 10000, 500000, 0, 400000)`,
		ae.admin.ID(), nowMS-3*dayMS, repo,
		ae.admin.ID(), nowMS-2*hourMS, repo,
	); err != nil {
		t.Fatal(err)
	}

	// 3. Seed 6 code_audits on a single PR (#333) -> review_loop_storm.
	for i := 0; i < 6; i++ {
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO code_audits(project_id, forge_id, repo, target, pr_number, title, status, owner_id, created_at)
			VALUES (?, ?, ?, 'pr', 333, 'Looping PR', 'done', ?, ?)`,
			ae.p.ID, forgeID, repo, ae.admin.ID(), nowMS-hourMS-int64(i)*1000,
		); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 1)
	if err != nil {
		t.Fatal(err)
	}
	tb := snap.Snapshot.Usage.TokenBurn
	if tb.ReviewTokenSpikeRatio < 2.5 || tb.ReviewFailureRatePct < 40 {
		t.Fatalf("unexpected review token burn: %+v", tb)
	}
	if tb.CacheHitDropPct < 40 {
		t.Fatalf("expected cache hit regression drop >= 40pp, got %+v", tb)
	}
	if !tb.LoopStormDetected {
		t.Fatalf("expected LoopStormDetected=true, got %+v", tb)
	}
	for _, code := range []string{
		"review_token_burn_spike",
		"review_ai_failure_spike",
		"decision_ai_failure_spike",
		"cache_hit_regression",
		"review_loop_storm",
	} {
		if !hasAnomalyCode(snap.Snapshot.Anomalies, code) {
			t.Errorf("expected anomaly %q, got %+v", code, snap.Snapshot.Anomalies)
		}
	}

	// StripServerWide must remove server-wide burn/cache anomalies while preserving project-scoped review_loop_storm.
	stripped := snap.Snapshot
	periodicreview.StripServerWide(&stripped)
	if hasAnomalyCode(stripped.Anomalies, "review_token_burn_spike") || hasAnomalyCode(stripped.Anomalies, "cache_hit_regression") {
		t.Fatalf("StripServerWide leaked server-wide burn anomalies: %+v", stripped.Anomalies)
	}
	if !hasAnomalyCode(stripped.Anomalies, "review_loop_storm") {
		t.Fatalf("StripServerWide should preserve project-scoped review_loop_storm: %+v", stripped.Anomalies)
	}
}

func TestPeriodicReviewAdversarialTriggerAndLoops(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	nowMS := ae.clockNow().UnixMilli()
	hourMS := time.Hour.Milliseconds()

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	repo := "me/app"

	// 2 merged PRs with zero audits/review rounds -> trigger gap.
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO pull_requests(forge_id, repo, number, title, url, state, merged_at, created_at, updated_at) VALUES
		(?, ?, 401, 'Unreviewed merge 1', 'https://git.example.com/me/app/pulls/401', 'merged', ?, ?, ?),
		(?, ?, 402, 'Unreviewed merge 2', 'https://git.example.com/me/app/pulls/402', 'merged', ?, ?, ?)`,
		forgeID, repo, nowMS-hourMS, nowMS-2*hourMS, nowMS-hourMS,
		forgeID, repo, nowMS-hourMS, nowMS-2*hourMS, nowMS-hourMS,
	); err != nil {
		t.Fatal(err)
	}

	// 6 work_log review rounds: 3 running/interrupted (50% completion -> drop!), and of 3 finished rounds + 2 more finished uncounted:
	// Let's seed 10 rounds: 5 finished (3 with found=NULL -> 60% uncounted!), 5 interrupted (50% completion -> drop!).
	for i := 0; i < 5; i++ {
		var found any
		if i < 2 {
			found = 3
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO work_log(project_id, kind, state, found, started_at, ended_at, created_at, updated_at)
			VALUES (?, 'review', 'done', ?, ?, ?, ?, ?)`,
			ae.p.ID, found, nowMS-2*hourMS, nowMS-hourMS, nowMS-2*hourMS, nowMS-hourMS,
		); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO work_log(project_id, kind, state, started_at, created_at, updated_at)
			VALUES (?, 'review', 'interrupted', ?, ?, ?)`,
			ae.p.ID, nowMS-2*hourMS, nowMS-2*hourMS, nowMS-hourMS,
		); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 7)
	if err != nil {
		t.Fatal(err)
	}
	adv := snap.Snapshot.Reviews.Adversarial
	if adv.MergedPRs != 2 || adv.MergedPRsReviewed != 0 {
		t.Fatalf("unexpected merged PR review coverage: %+v", adv)
	}
	if adv.TotalRounds != 10 || adv.FinishedRounds != 5 || adv.UncountedRounds != 3 {
		t.Fatalf("unexpected adversarial rounds: %+v", adv)
	}
	for _, code := range []string{"adversarial_trigger_gap", "adversarial_completion_drop", "adversarial_uncounted_rounds"} {
		if !hasAnomalyCode(snap.Snapshot.Anomalies, code) {
			t.Errorf("expected anomaly %q, got %+v", code, snap.Snapshot.Anomalies)
		}
	}
}

func TestPeriodicReviewServerWideReadOnlyTokenAndPinnedOwner(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	ae.setClock(time.Date(2026, 10, 5, 7, 5, 0, 0, time.UTC))

	// Admin-only project + server-wide problem -> scheduled run is server-wide.
	// With default AllowServerWideAutoFile=false, the job token MUST be structurally read-only!
	nowMS := ae.clockNow().UnixMilli()
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('secret-host', 'disk fail', 'host-1', 'error', ?, ?, 3, ?, 3)`,
		nowMS-3600_000, nowMS, nowMS-3600_000); err != nil {
		t.Fatal(err)
	}

	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	cfg.VerifyCoverage = true
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	ae.s.CheckPeriodicReviews(ae.ctx)
	claim := ae.take()
	reviewer, err := ae.s.TokenActor(ae.ctx, claim.Token)
	if err != nil {
		t.Fatalf("TokenActor: %v", err)
	}
	if !reviewer.ReadOnly {
		t.Fatalf("expected read-only token for server-wide run with AllowServerWideAutoFile=false")
	}
	if _, err := ae.s.CreateIssue(ae.ctx, reviewer, IssueInput{Project: ae.p.Key, Title: "Should be blocked"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on CreateIssue with server-wide read-only token, got %v", err)
	}

	// WP-2388: Add a second admin who saves config while the run is in flight;
	// verify job MUST stay pinned to the original run owner (ae.admin), NOT the new saver.
	admin2 := ae.user("admin2", true)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "admin2", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, admin2, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}
	// Finish primary review -> enqueues verify job, which must belong to ae.admin (not admin2).
	ae.finish(claim.ID, "done", map[string]any{
		"answer": "Done.",
		"structured": map[string]any{
			"summary":        "Found secret-host issue.",
			"overall_status": "attention",
			"check_results":  []map[string]any{},
			"findings":       []map[string]any{},
		},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)

	var verifyOwner int64
	if err := ae.s.db.R.QueryRow(`SELECT owner_id FROM runner_jobs WHERE source = ? ORDER BY id DESC LIMIT 1`, periodicReviewVerifySrc).Scan(&verifyOwner); err != nil {
		t.Fatalf("read verify job owner: %v", err)
	}
	if verifyOwner != ae.admin.ID() {
		t.Fatalf("verify job owner = %d, want pinned run owner %d (not new config saver %d)", verifyOwner, ae.admin.ID(), admin2.ID())
	}

	// Nil rec guard must return (0, nil) without panicking (4826.21).
	if nilOwner, nilErr := ae.s.pinnedPeriodicRunOwner(ae.ctx, nil, 0); nilOwner != 0 || nilErr != nil {
		t.Fatalf("pinnedPeriodicRunOwner(nil) = (%d, %v), want (0, nil)", nilOwner, nilErr)
	}
}

// A server-wide run whose stored snapshot can't be decoded must not fall back
// to another model: the read-only token guard depends on that snapshot, so the
// fallback fails closed instead of minting a full-permission token.
func TestPeriodicReviewFallbackFailsClosedOnUnreadableSnapshot(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	ae.setClock(time.Date(2026, 10, 5, 7, 5, 0, 0, time.UTC))

	nowMS := ae.clockNow().UnixMilli()
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('secret-host', 'disk fail', 'host-1', 'error', ?, ?, 3, ?, 3)`,
		nowMS-3600_000, nowMS, nowMS-3600_000); err != nil {
		t.Fatal(err)
	}
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}
	ae.s.CheckPeriodicReviews(ae.ctx)
	_ = ae.take()

	var runID int64
	if err := ae.s.db.R.QueryRow(`SELECT id FROM periodic_review_runs ORDER BY id DESC LIMIT 1`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE periodic_review_runs SET snapshot_json = 'not json' WHERE id = ?`, runID); err != nil {
		t.Fatal(err)
	}
	rec, err := ae.s.periodicRunRow(ae.ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var before int
	_ = ae.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs`).Scan(&before)
	if ae.s.tryFallbackPeriodicModel(ae.ctx, rec, cfg, ae.admin.ID()) {
		t.Fatal("fallback must not dispatch when the stored snapshot is unreadable")
	}
	var after int
	_ = ae.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs`).Scan(&after)
	if after != before {
		t.Fatalf("runner jobs %d -> %d, want no new job", before, after)
	}
}

func TestQuotaSkipReportHandlesNullWorkLogCounts(t *testing.T) {
	ae := newAgentEnv(t)
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	ae.setClock(now)

	resAt := now.Add(-6 * time.Hour).UnixMilli()
	eventAt := now.Add(-12 * time.Hour).UnixMilli()

	// Insert a mid-turn exhaustion event with reset_at in the past and a post-reset work_log review
	// whose found/fixed/rejected are NULL (the exact live condition causing HTTP 500).
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO review_quota_events(project_id, user_id, strategy, exhausted_at, reset_at, created_at)
		VALUES (?, ?, 'exhausted_mid_turn', ?, ?, ?)`,
		ae.p.ID, ae.admin.ID(), eventAt, resAt, eventAt,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO work_log(project_id, user_id, kind, state, found, fixed, rejected, started_at, ended_at, created_at, updated_at)
		VALUES (?, ?, 'review', 'done', NULL, NULL, NULL, ?, ?, ?, ?)`,
		ae.p.ID, ae.admin.ID(), resAt+1000, resAt+2000, resAt+1000, resAt+2000,
	); err != nil {
		t.Fatal(err)
	}

	rep, err := ae.s.GetReviewQuotaStats(ae.ctx, ae.admin, ae.p.Key, 7, true)
	if err != nil {
		t.Fatalf("GetReviewQuotaStats failed on NULL work_log counts: %v", err)
	}
	if len(rep.Rows) != 1 {
		t.Fatalf("expected 1 quota event row, got %d", len(rep.Rows))
	}
	if rep.Rows[0].PostResetReviewFindings != 0 || rep.Rows[0].PostResetReviewFixed != 0 || rep.Rows[0].PostResetReviewRejected != 0 {
		t.Fatalf("unexpected post-reset counts: %+v", rep.Rows[0])
	}
}

func TestPeriodicReviewPromptAutoFixAndReadOnlySections(t *testing.T) {
	cfg := periodicreview.DefaultConfig()
	snap := periodicreview.Snapshot{ProjectKey: "WP", ServerWide: false}
	pWrite := periodicreview.BuildReviewPrompt("WP", "Waypoint", periodicreview.CadenceDaily, cfg, snap, periodicreview.Delta{})
	if !strings.Contains(pWrite, "Safely auto-fix routine operational issues") || !strings.Contains(pWrite, "`auto_fixes`") {
		t.Errorf("expected AutoFixSafe guidance and auto_fixes schema reference in project-scoped prompt")
	}

	snapSW := periodicreview.Snapshot{ProjectKey: "WP", ServerWide: true}
	pSW := periodicreview.BuildReviewPrompt("WP", "Waypoint", periodicreview.CadenceDaily, cfg, snapSW, periodicreview.Delta{})
	if !strings.Contains(pSW, "read-only Waypoint token") {
		t.Errorf("expected structural read-only token notice when ServerWide=true and AllowServerWideAutoFile=false")
	}
}

// serverWideRun dispatches a scheduled daily run collected with server-wide
// telemetry on an admin-only project, and returns its id.
func serverWideRun(t *testing.T, ae *agentEnv, cfg periodicreview.Config) int64 {
	t.Helper()
	ae.s.diskSpace = healthyDiskSpace
	ae.setClock(time.Date(2026, 10, 5, 7, 5, 0, 0, time.UTC))
	nowMS := ae.clockNow().UnixMilli()
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('secret-host', 'disk fail', 'host-1', 'error', ?, ?, 3, ?, 3)`,
		nowMS-3600_000, nowMS, nowMS-3600_000); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil || len(runs) != 1 || runs[0].Status != periodicreview.StatusRunning {
		t.Fatalf("want one running server-wide run, got %+v err=%v", runs, err)
	}
	return runs[0].ID
}

func dailyOnlyConfig() periodicreview.Config {
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	return cfg
}

// A queued run whose stored snapshot can't be read has nothing to review and
// is failed: it is never dispatched, least of all with a token that may write
// (c10497).
func TestPeriodicReviewQueuedRunWithUnreadableSnapshotIsNotDispatched(t *testing.T) {
	for _, stored := range []string{"not json", "{}", ""} {
		ae := newAgentEnv(t)
		runID := serverWideRun(t, ae, dailyOnlyConfig())
		_ = ae.take()
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE periodic_review_runs
			SET status = 'queued', runner_job_id = NULL, snapshot_json = ? WHERE id = ?`, stored, runID); err != nil {
			t.Fatal(err)
		}
		jobs := func() (n int) {
			if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := jobs()
		ae.s.CheckPeriodicReviews(ae.ctx)
		if after := jobs(); after != before {
			t.Errorf("snapshot %q: runner jobs %d -> %d, want none added", stored, before, after)
		}
		run, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != periodicreview.StatusFailed || !strings.Contains(run.Error, "snapshot") {
			t.Errorf("snapshot %q: run is %s (%q), want failed because of its snapshot", stored, run.Status, run.Error)
		}
	}
}

// The list, the run and the notice withhold the same things of a server-wide
// run from a non-admin, whether or not its stored snapshot can be read
// (c10498, c10499, 4832.2).
func TestPeriodicReviewServerWideRunIsWithheldEverywhere(t *testing.T) {
	for _, stored := range []string{"", "not json"} {
		ae := newAgentEnv(t)
		runID := serverWideRun(t, ae, dailyOnlyConfig())
		_ = ae.take()
		viewer := ae.user("viewer_w", false)
		if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "viewer_w", "viewer"); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE periodic_review_runs SET
			snapshot_json = CASE WHEN ? = '' THEN snapshot_json ELSE ? END,
			status = 'failed', finished_at = started_at, error = 'secret-host is full', findings_count = 7, coverage_verified = 0,
			report_json = '{"summary":"secret-host summary","overall_status":"attention"}', report_text = 'secret-host text',
			verification_json = '{"summary":"secret-host coverage","checks":[{"check_id":"a","status":"missed","evidence":"secret-host"}],"coverage_pct":41}',
			filed_issues_json = '[{"kind":"task","key":"X-1","title":"secret-host task"}]'
			WHERE id = ?`, stored, stored, runID); err != nil {
			t.Fatal(err)
		}

		run, err := ae.s.GetPeriodicReviewRun(ae.ctx, viewer, runID)
		if err != nil {
			t.Fatal(err)
		}
		list, err := ae.s.ListPeriodicReviewRuns(ae.ctx, viewer, ae.p.Key, "", 10)
		if err != nil || len(list) != 1 {
			t.Fatalf("viewer list = %+v err=%v", list, err)
		}
		for what, v := range map[string]any{"run": run, "list": list[0]} {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), "secret-host") || m["findings_count"] != 0.0 || m["report_withheld"] != true {
				t.Errorf("%s (snapshot %q) leaks to a non-admin: %s", what, stored, b)
			}
			for _, k := range []string{"coverage_verified", "coverage_pct", "coverage_checked", "coverage_total", "snapshot", "delta", "report", "verification", "summary"} {
				if _, ok := m[k]; ok {
					t.Errorf("%s (snapshot %q) sends a non-admin %s: %s", what, stored, k, b)
				}
			}
			if m["status"] != "failed" || m["error"] == nil {
				t.Errorf("%s should still say the run failed: %s", what, b)
			}
		}

		asAdmin, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 10)
		if err != nil || len(asAdmin) != 1 || asAdmin[0].FindingsCount != 7 || asAdmin[0].CoverageTotal != 1 || asAdmin[0].Summary == "" || asAdmin[0].Error != "secret-host is full" {
			t.Errorf("admin list should be whole: %+v err=%v", asAdmin, err)
		}
	}
}

// slowTriageLLM answers like a stuck gateway: each call takes a minute of the
// service's clock.
type slowTriageLLM struct {
	fakeTriageLLM
	ae *agentEnv
}

func (f *slowTriageLLM) Complete(ctx context.Context, p *AIProvider, model, a, b string, schema map[string]any) (json.RawMessage, string, error) {
	f.ae.setClock(f.ae.clockNow().Add(time.Minute))
	return f.fakeTriageLLM.Complete(ctx, p, model, a, b, schema)
}

// One slow triage uses up a tick's budget: the other due runs stay due for the
// next tick rather than each adding its own wait (4832.3).
func TestPeriodicReviewSlowTriageDoesNotStallTick(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	ae.setClock(time.Date(2026, 10, 5, 8, 5, 0, 0, time.UTC)) // a Monday: daily and weekly are due
	kind, name, baseURL, apiKey := "openai", "openllms", "http://openllms.test", "k"
	prov, err := ae.s.CreateAIProvider(ae.ctx, ae.admin, AIProviderInput{Kind: &kind, Name: &name, BaseURL: &baseURL, APIKey: &apiKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := ae.s.SetAITask(ae.ctx, ae.admin, "automation", prov.ID, "free/triage-model", nil); err != nil {
		t.Fatal(err)
	}
	// The fake reports no token counts, which is an anomaly of its own.
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `CREATE TRIGGER test_tokens AFTER INSERT ON ai_calls
		BEGIN UPDATE ai_calls SET tokens_in = 120, tokens_out = 30 WHERE id = NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	slow := &slowTriageLLM{ae: ae, fakeTriageLLM: fakeTriageLLM{resp: `{"escalate":false,"reason":"steady","signals":[]}`}}
	ae.s.LLM = slow
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.Daily.At, cfg.Weekly.At = "07:00", "07:00"
	cfg.Daily.TriageOnQuiet, cfg.Weekly.TriageOnQuiet = true, true
	cfg.Monthly.Enabled = false
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}
	for tick := 1; tick <= 2; tick++ {
		ae.s.CheckPeriodicReviews(ae.ctx)
		runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 10)
		if err != nil || len(runs) != tick || slow.calls != tick {
			t.Fatalf("after tick %d: %d runs, %d triage calls (err %v), want %d of each", tick, len(runs), slow.calls, err, tick)
		}
	}
}

// What the reviewer says it fixed itself is checked against the settings, as
// what it filed is (4832.1).
func TestCheckAutoFixes(t *testing.T) {
	fixes := []periodicreview.AutoFixAction{
		{Action: "arm", Target: "me/app#4", Outcome: "fixed"},
		{Action: "cancel audit", Target: "12", Outcome: "skipped"},
	}
	for _, c := range []struct {
		name              string
		allowed, server   bool
		fixes             []periodicreview.AutoFixAction
		wantFinding       bool
		wantEvidence, not string
	}{
		{"allowed", true, false, fixes, false, "", ""},
		{"off", false, false, fixes, true, "arm me/app#4", "cancel audit"},
		{"server-wide run is read-only", true, true, fixes, true, "arm me/app#4", "cancel audit"},
		{"off, only skipped", false, false, fixes[1:], false, "", ""},
		{"off, none", false, false, nil, false, "", ""},
	} {
		cfg := periodicreview.DefaultConfig()
		cfg.AutoFixSafe = c.allowed
		rep := periodicreview.ReviewReport{AutoFixes: c.fixes}
		checkAutoFixes(&periodicRunRecord{ServerWide: c.server}, cfg, &rep)
		if !c.wantFinding {
			if len(rep.Findings) != 0 {
				t.Errorf("%s: unexpected finding %+v", c.name, rep.Findings)
			}
			continue
		}
		if len(rep.Findings) != 1 || rep.Findings[0].CheckID != "auto_fix_policy" || rep.Findings[0].Severity != "high" ||
			rep.Findings[0].Evidence != c.wantEvidence || strings.Contains(rep.Findings[0].Evidence, c.not) {
			t.Errorf("%s: findings = %+v", c.name, rep.Findings)
		}
	}
	body := renderPeriodicReviewPageBody(&periodicRunRecord{}, periodicreview.ReviewReport{AutoFixes: fixes}, nil, nil)
	if !strings.Contains(body, "## Automatic Fixes") || !strings.Contains(body, "me/app#4") {
		t.Errorf("the report page doesn't list the fixes:\n%s", body)
	}
}

// A server-wide run's failure text reaches admins only, in the notice as in
// the run.
func TestPeriodicReviewFailureNoticeWithheldFromNonAdmin(t *testing.T) {
	ae := newAgentEnv(t)
	runID := serverWideRun(t, ae, dailyOnlyConfig())
	owner := ae.user("late_owner", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "late_owner", "owner"); err != nil {
		t.Fatal(err)
	}
	rec, err := ae.s.periodicRunRow(ae.ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	ae.s.failPeriodicReviewRun(ae.ctx, rec, ae.admin.ID(), "secret-host is full")
	for _, c := range []struct {
		who  *Actor
		sees bool
	}{{ae.admin, true}, {owner, false}} {
		ns, _, err := ae.s.ListNotifications(ae.ctx, c.who, false, 20)
		if err != nil {
			t.Fatal(err)
		}
		var got []Notification
		for _, n := range ns {
			if strings.Contains(n.Title, "daily health review") {
				got = append(got, n)
			}
		}
		if len(got) != 1 || strings.Contains(got[0].Body, "secret-host") != c.sees {
			t.Errorf("notice to admin=%t: %+v", c.sees, got)
		}
	}
}
