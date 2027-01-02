package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/auditreject"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

func configureRejectionGateway(t *testing.T, re *rejectionEnv, g http.Handler) {
	t.Helper()
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	re.s.LLM = gatewayClient()
	if err := re.s.EnsureLLMGateway(re.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	pid := re.s.gatewayID(re.ctx)
	if err := re.s.SetAITask(re.ctx, re.admin, "review", pid, "review", nil); err != nil {
		t.Fatalf("SetAITask review: %v", err)
	}
}

func TestUnrankedGatewayFreeAndBarModelsRejectedByTrustedModels(t *testing.T) {
	// 1. Exact WP:R-687 / Audit #4963 scenario: free OpenLLMs gateway model under floor bar.
	re := newRejectionEnv(t, "gateway/crowllm/muse-ember-1-1:free")
	re.exec(`UPDATE code_audits SET weakest = ? WHERE id = ?`, reviewFloorBar, re.audit)

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "ci_doctor_pulls.go:678 fence skip runs before regex"); err != nil {
		t.Fatalf("gemini-4-neon against free unranked gateway finder: %v", err)
	}
	f1 := re.finding(1)
	if f1.State != "rejected" || f1.DecidedModel != "gemini-4-neon-high" || !strings.HasPrefix(f1.DecidedStrength, "at_least: ") {
		t.Fatalf("finding 1 = %+v", f1)
	}
	var decidedBy sql.NullInt64
	if err := re.s.db.R.QueryRow(`SELECT decided_by FROM code_audit_findings WHERE audit_id = ? AND ordinal = 1`, re.audit).Scan(&decidedBy); err != nil {
		t.Fatal(err)
	}
	if decidedBy.Valid {
		t.Fatalf("agent rejection set human decided_by = %d", decidedBy.Int64)
	}

	if err := re.reject(re.session("claude-opus-5-5", "high"), 2, "ci_doctor_pulls.go:701 returns (false, nil)"); err != nil {
		t.Fatalf("opus against free unranked gateway finder: %v", err)
	}
	if err := re.reject(re.session("claude-sonnet-5-5", "high"), 3, "c.go:3 verified"); err != nil {
		t.Fatalf("sonnet against free unranked gateway finder: %v", err)
	}

	// 2. Non-free opencode/openllms unranked model with a recorded floor bar:
	// Tier 2+ may reject directly; Tier 1 (haiku) is still refused without a verifier
	// and never nudged to ask a person or fable/mythos.
	re2 := newRejectionEnv(t, "opencode/openllms/crowllm/muse-ember-1-1")
	re2.exec(`UPDATE code_audits SET weakest = ? WHERE id = ?`, reviewFloorBar, re2.audit)
	if err := re2.reject(re2.session("claude-haiku-5-5", "high"), 1, "a.go:1"); err == nil {
		t.Fatal("haiku unilaterally rejected unranked openllms finder without verifier")
	} else if strings.Contains(err.Error(), "only fable or mythos") || strings.Contains(err.Error(), "or a person") {
		t.Fatalf("refusal still contains old fable/person nudge: %v", err)
	}
	if err := re2.reject(re2.session("claude-sonnet-5-5", ""), 1, "a.go:1"); err != nil {
		t.Fatalf("sonnet against bar-bounded openllms unranked finder: %v", err)
	}
	if err := re2.reject(re2.session("gpt-5.2-codex", ""), 2, "b.go:2"); err != nil {
		t.Fatalf("gpt-5.2-codex against bar-bounded openllms unranked finder: %v", err)
	}

	// 3. Free unranked model with an explicit Tier 3 flagship bar still holds Tier 2 out.
	re3 := newRejectionEnv(t, "gateway/crowllm/muse-ember-1-1:free")
	re3.exec(`UPDATE code_audits SET weakest = 'gemini-4-neon' WHERE id = ?`, re3.audit)
	if err := re3.reject(re3.session("claude-sonnet-5-5", "high"), 1, "a.go:1"); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "audit bar") {
		t.Fatalf("sonnet bypassed flagship audit bar: err = %v", err)
	}
	if err := re3.reject(re3.session("gemini-4-neon-high", ""), 1, "a.go:1"); err != nil {
		t.Fatalf("gemini-4-neon against flagship audit bar: %v", err)
	}
}

func setRejectionFile(re *rejectionEnv, path, content string) {
	re.sg.sm.Lock()
	defer re.sg.sm.Unlock()
	if re.sg.fileAt == nil {
		re.sg.fileAt = map[string]string{}
	}
	re.sg.fileAt["abc1234def:"+path] = content
}

func TestCrossFamilyVerificationApprovesValidRejectionWithHonestProvenance(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")

	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"a.go:4 acquires mu.Lock() before state mutation"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	haiku := re.session("claude-haiku-5-5", "high")
	if err := re.reject(haiku, 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("cross-family verified rejection failed: %v", err)
	}

	// Verify honest provenance: proposing agent + model recorded, human decided_by is NULL,
	// and decided_strength records the cross-family verifier and verdict.
	f := re.finding(1)
	if f.State != "rejected" {
		t.Fatalf("state = %q, want rejected", f.State)
	}
	if f.DecidedAgent != "claude" || f.DecidedModel != "claude-haiku-5-5" || f.DecidedEffort != "high" {
		t.Fatalf("proposing provenance = agent:%q model:%q effort:%q", f.DecidedAgent, f.DecidedModel, f.DecidedEffort)
	}
	if !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gemini-4-neon") {
		t.Fatalf("decided_strength = %q", f.DecidedStrength)
	}
	var decidedBy sql.NullInt64
	if err := re.s.db.R.QueryRow(`SELECT decided_by FROM code_audit_findings WHERE audit_id = ? AND ordinal = 1`, re.audit).Scan(&decidedBy); err != nil {
		t.Fatal(err)
	}
	if decidedBy.Valid {
		t.Fatalf("cross-family verified rejection falsified decided_by = %d", decidedBy.Int64)
	}

	// Verify gateway request enforced cross-family exclusion, trusted bar, and anti-passing-tests prompt.
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(g.bodies))
	}
	body := g.bodies[0]
	rt, _ := body["routing"].(map[string]any)
	if rt["paid"] != "allowed" || !weakestMatches(rt["weakest"], trustedAuditBar) {
		t.Fatalf("gateway routing = %+v, want paid=allowed weakest=%q", rt, trustedAuditBar)
	}
	var excludes []string
	for _, raw := range sliceAny(body["exclude"]) {
		if s, ok := raw.(string); ok {
			excludes = append(excludes, s)
		}
	}
	if !slices.Contains(excludes, "*claude*") {
		t.Fatalf("gateway exclude = %v, want *claude*", excludes)
	}
	msgs := sliceAny(body["messages"])
	var sysText, userText string
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		role, _ := mm["role"].(string)
		content, _ := mm["content"].(string)
		switch role {
		case "system":
			sysText += content
		case "user":
			userText += content
		}
	}
	if !strings.Contains(sysText, "covered by passing tests") {
		t.Fatalf("verifier system prompt missing anti-passing-tests rule: %q", sysText)
	}
	if !strings.Contains(userText, "mu.Lock()") {
		t.Fatalf("verifier prompt missing pre-read code snippet from a.go: %q", userText)
	}
}

func sliceAny(v any) []any {
	s, _ := v.([]any)
	return s
}

// A rejecter stronger than the finder no longer succeeds unilaterally when
// an eligible cross-family verifier disagrees (WP-2829): routing the same
// claim through a stronger agent must not bypass verification.
func TestCrossFamilyVerificationStrongRejecterDisagreementRefuses(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	configureRejectionGateway(t, re, &fakeGateway{
		answer: `{"accept_rejection":false,"claims_verified":true,"finding_valid":true,"tests_checked":true,"reason":"error return at a.go:12 leaks lock"}`,
		served: "gemini-4-neon",
	})

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:4 holds lock")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "disagreed") || !strings.Contains(err.Error(), "error return at a.go:12 leaks lock") {
		t.Fatalf("strong rejecter with disagreeing verifier: err = %v", err)
	}
	if strings.Contains(err.Error(), "stronger agent") {
		t.Fatalf("refusal still nudges routing through a stronger agent: %v", err)
	}
	if strings.Contains(err.Error(), "stronger family") {
		t.Fatalf("refusal cites the AtLeast strength reason as the can't-reject cause: %v", err)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
}

// The same strong rejecter is accepted when the verifier agrees, recorded
// with cross-family provenance naming the proposer as decided model.
func TestCrossFamilyVerificationStrongRejecterAgreedAccepted(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	configureRejectionGateway(t, re, &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"a.go:4 acquires mu.Lock() before state mutation"}`,
		served: "gemini-4-neon",
	})

	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("strong rejecter with agreeing verifier: %v", err)
	}
	f := re.finding(1)
	if !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gemini-4-neon") {
		t.Fatalf("decided_strength = %q, want verified_cross_family prefix", f.DecidedStrength)
	}
	if f.DecidedModel != "claude-opus-5-5" {
		t.Fatalf("decided_model = %q, want proposer claude-opus-5-5", f.DecidedModel)
	}
}

// 6053.1: a runtime verifier failure (gateway unreachable) fails closed even
// for a rejecter stronger than the finder — no strength fallback during an
// outage window.
func TestCrossFamilyVerificationStrongRejecterTransientErrorRefuses(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	configureRejectionGateway(t, re, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
	}))

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds lock")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "temporarily unavailable") {
		t.Fatalf("strong rejecter with transient verifier error: err = %v", err)
	}
	if strings.Contains(err.Error(), "stronger family") {
		t.Fatalf("runtime refusal cites the AtLeast strength reason as the can't-reject cause: %v", err)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
}

// 6053.1: a verifier answering from the rejecter's own family is a runtime
// failure, refused fail-closed for a strong rejecter too.
func TestCrossFamilyVerificationStrongRejecterSameFamilyRefuses(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	configureRejectionGateway(t, re, &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
		served: "claude-opus-5-5",
	})

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds lock")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "own model family") {
		t.Fatalf("strong rejecter with same-family verifier: err = %v", err)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
}

// 6053.1: no repository access is a runtime failure for a strong rejecter —
// refused without burning a verifier call.
func TestCrossFamilyVerificationStrongRejecterNoRepoRefuses(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"should never run without repo access"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)
	re.s.Forges = nil

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds lock")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "read access to the repository") {
		t.Fatalf("strong rejecter with no repo access: err = %v", err)
	}
	g.mu.Lock()
	calls := len(g.bodies)
	g.mu.Unlock()
	if calls != 0 {
		t.Fatalf("verifier burned %d paid LLM call(s) with no repo access", calls)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
}

// 6053.2: the audit author's family is excluded from verification alongside
// the rejecter's, so a verified record never names the author's own family
// as verifier (which isVerifiedIndependentStageRejection would reject).
func TestCrossFamilyVerificationExcludesStageAuthorFamily(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	re.exec(`UPDATE code_audits SET author_model = 'gemini-4-neon-high' WHERE id = ?`, re.audit)
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds lock")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "audit author's model family") {
		t.Fatalf("author-family verifier not refused fail-closed: err = %v", err)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(g.bodies))
	}
	var excludes []string
	for _, raw := range sliceAny(g.bodies[0]["exclude"]) {
		if s, ok := raw.(string); ok {
			excludes = append(excludes, s)
		}
	}
	if !slices.Contains(excludes, "*claude*") || !slices.Contains(excludes, "*gemini*") {
		t.Fatalf("gateway exclude = %v, want *claude* and *gemini*", excludes)
	}
}

func gatewayExcludeList(g *fakeGateway) []string {
	var excludes []string
	for _, raw := range sliceAny(g.bodies[0]["exclude"]) {
		if s, ok := raw.(string); ok {
			excludes = append(excludes, s)
		}
	}
	return excludes
}

// 6055.2: an author in the gpt family also excludes the OpenAI o-series
// globs (as a gpt rejecter would), not just *gpt*/*codex*.
func TestCrossFamilyVerificationAuthorGPTExcludesOSeries(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	re.exec(`UPDATE code_audits SET author_model = 'gpt-5.2-codex' WHERE id = ?`, re.audit)
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds lock"); err != nil {
		t.Fatalf("verified rejection with gpt author: %v", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(g.bodies))
	}
	excludes := gatewayExcludeList(g)
	if !slices.Contains(excludes, "*claude*") || !slices.Contains(excludes, "*gpt*") || !slices.Contains(excludes, "*openai/o3*") {
		t.Fatalf("gateway exclude = %v, want *claude*, *gpt* and *openai/o3*", excludes)
	}
}

// 6055.1: for a stage-review audit whose author_model snapshot is empty,
// the author family is resolved live at rejection time from the stage's
// session (and issue claimed-by), as settleStageFromAudit resolves it.
func TestCrossFamilyVerificationLiveStageAuthorExcluded(t *testing.T) {
	// 6066.1: the live author resolves for a settled run too (revising/failed
	// after settle, audit_id retained), not only while reviewing — agents are
	// told to reject findings in exactly those states.
	for _, state := range []string{"reviewing", "revising", "failed"} {
		t.Run(state, func(t *testing.T) {
			re := newRejectionEnv(t, "claude/sonnet")
			re.exec(`UPDATE code_audits SET purpose = ? WHERE id = ?`, AuditStageReview, re.audit)

			author := re.session("gemini-4-neon-high", "")
			var projectKey string
			var projectID int64
			if err := re.s.db.R.QueryRow(`SELECT key, id FROM projects LIMIT 1`).Scan(&projectKey, &projectID); err != nil {
				t.Fatal(err)
			}
			task := re.issue(re.admin, IssueInput{Project: projectKey, Title: "The stage task"})
			if _, err := re.s.db.W.Exec(`INSERT INTO structured_stage_runs(project_id, issue_id, repo, stage_index, stage_id, stage_name, state, audit_id, session_id, updated_at)
				VALUES (?, ?, 'me/app', 0, 'plan', '1. Plan', ?, ?, ?, 0)`,
				projectID, task.ID, state, re.audit, author.Session); err != nil {
				t.Fatal(err)
			}

			g := &fakeGateway{
				answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
				served: "gemini-4-neon",
			}
			configureRejectionGateway(t, re, g)

			err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds lock")
			if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "audit author's model family") {
				t.Fatalf("live-resolved author-family verifier not refused fail-closed: err = %v", err)
			}
			if f := re.finding(1); f.State != "open" {
				t.Fatalf("state = %q, want open", f.State)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if len(g.bodies) != 1 {
				t.Fatalf("gateway calls = %d, want 1", len(g.bodies))
			}
			excludes := gatewayExcludeList(g)
			if !slices.Contains(excludes, "*claude*") || !slices.Contains(excludes, "*gemini*") {
				t.Fatalf("gateway exclude = %v, want *claude* and *gemini*", excludes)
			}
		})
	}
}

// 6066.2: a composite author_model naming two families excludes both.
func TestCrossFamilyVerificationCompositeAuthorFamiliesExcluded(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	re.exec(`UPDATE code_audits SET author_model = 'gemini-4-neon-high claude' WHERE id = ?`, re.audit)
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds lock")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "audit author's model family") {
		t.Fatalf("composite-author gemini verifier not refused fail-closed: err = %v", err)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(g.bodies))
	}
	excludes := gatewayExcludeList(g)
	if !slices.Contains(excludes, "*gemini*") || !slices.Contains(excludes, "*claude*") {
		t.Fatalf("gateway exclude = %v, want *gemini* and *claude*", excludes)
	}
}

// rejectionEchoMockLLM answers every call with itself as the served model.
type rejectionEchoMockLLM struct {
	mu         sync.Mutex
	seenModels []string
}

func (m *rejectionEchoMockLLM) seen() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.seenModels)
}

func (m *rejectionEchoMockLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return []AIModel{
		{ID: "gemini-4-neon", Name: "Gemini 4 Neon"},
		{ID: "gpt-5.2-codex", Name: "GPT 5.2 Codex"},
	}, nil
}

const rejectionEchoAnswer = `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`

func (m *rejectionEchoMockLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	m.mu.Lock()
	m.seenModels = append(m.seenModels, model)
	m.mu.Unlock()
	return json.RawMessage(rejectionEchoAnswer), model, nil
}

func (m *rejectionEchoMockLLM) CompleteWithTools(ctx context.Context, p *AIProvider, model string, fallbacks []string, system, prompt string, schema map[string]any, tools []ToolDef, exec ToolExec) (json.RawMessage, string, error) {
	m.mu.Lock()
	m.seenModels = append(m.seenModels, model)
	m.mu.Unlock()
	return json.RawMessage(rejectionEchoAnswer), model, nil
}

// 6060.1: a concrete gateway-provider chain entry in the audit author's
// family is dropped from the item chain like any other entry, so
// verification falls through to the next eligible fallback instead of
// failing closed on the author's own family.
func TestCrossFamilyVerificationGatewayAuthorFamilyFallsThrough(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
	re.exec(`UPDATE code_audits SET author_model = 'gemini-4-neon-high' WHERE id = ?`, re.audit)

	configureRejectionGateway(t, re, &fakeGateway{
		answer: rejectionEchoAnswer,
		served: "gemini-4-neon",
	})

	mock := &rejectionEchoMockLLM{}
	re.s.LLM = mock
	pid := re.s.gatewayID(re.ctx)
	if pid == 0 {
		t.Fatal("no gateway provider id")
	}
	if err := re.s.SetAITask(re.ctx, re.admin, "review", pid, "gemini-4-neon", []ChainModel{
		{ProviderID: pid, Model: "gemini-4-neon"},
		{ProviderID: pid, Model: "gpt-5.2-codex"},
	}); err != nil {
		t.Fatalf("SetAITask review: %v", err)
	}

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:4 acquires mu.Lock()")
	if err != nil {
		t.Fatalf("author-family gateway entry should fall through to the next eligible verifier: err = %v seenModels = %v", err, mock.seen())
	}
	if !slices.Equal(mock.seen(), []string{"gpt-5.2-codex"}) {
		t.Fatalf("seenModels = %v, want [gpt-5.2-codex] only", mock.seen())
	}
	if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gpt-5.2-codex") {
		t.Fatalf("finding = %+v", f)
	}
}

// configureEchoRejectionChain puts models (concrete, on the gateway
// provider) on the review chain and serves each call from an echo mock.
func configureEchoRejectionChain(t *testing.T, re *rejectionEnv, models []string) *rejectionEchoMockLLM {
	t.Helper()
	configureRejectionGateway(t, re, &fakeGateway{
		answer: rejectionEchoAnswer,
		served: models[0],
	})
	mock := &rejectionEchoMockLLM{}
	re.s.LLM = mock
	pid := re.s.gatewayID(re.ctx)
	if pid == 0 {
		t.Fatal("no gateway provider id")
	}
	var fallbacks []ChainModel
	for _, m := range models[1:] {
		fallbacks = append(fallbacks, ChainModel{ProviderID: pid, Model: m})
	}
	if err := re.s.SetAITask(re.ctx, re.admin, "review", pid, models[0], fallbacks); err != nil {
		t.Fatalf("SetAITask review: %v", err)
	}
	return mock
}

// 6066.3a: a concrete gateway entry below the verifier strength bar is
// skipped in favour of the next eligible fallback.
func TestCrossFamilyVerificationWeakGatewayEntryFallsThrough(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
	mock := configureEchoRejectionChain(t, re, []string{"grok-4.7-medium", "gpt-5.2-codex"})

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("weak gateway entry should fall through: err = %v seenModels = %v", err, mock.seen())
	}
	if !slices.Equal(mock.seen(), []string{"gpt-5.2-codex"}) {
		t.Fatalf("seenModels = %v, want [gpt-5.2-codex] only", mock.seen())
	}
	if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gpt-5.2-codex") {
		t.Fatalf("finding = %+v", f)
	}
}

// 6066.3b: a sole concrete gateway entry below the bar leaves no eligible
// verifier — structural fallback to the strength gate, no verifier call.
func TestCrossFamilyVerificationWeakGatewayEntryStructuralFallback(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
	mock := configureEchoRejectionChain(t, re, []string{"grok-4.7-medium"})

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("sole weak gateway entry should fall back structurally: err = %v seenModels = %v", err, mock.seen())
	}
	if seen := mock.seen(); len(seen) != 0 {
		t.Fatalf("seenModels = %v, want no verifier calls", seen)
	}
	if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, "at_least: ") {
		t.Fatalf("finding = %+v, want rejected with at_least record", f)
	}
}

// noModelAtBarGateway answers 503 no_model_at_bar (optionally only when the
// request excludes *claude*, optionally with Retry-After).
func noModelAtBarGateway(onlyWhenClaudeExcluded bool, retryAfter string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onlyWhenClaudeExcluded {
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Exclude []string `json:"exclude"`
			}
			_ = json.Unmarshal(body, &req)
			if !slices.Contains(req.Exclude, "*claude*") {
				http.Error(w, "unexpected unexcluded request", http.StatusTeapot)
				return
			}
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"no_model_at_bar","code":"no_model_at_bar","message":"no model at the quality bar"}}`))
	})
}

// 6118.1: ranked representative models map onto the gateway families the
// satisfiability check excludes by.
func TestRankedFamilyModelsGatewayFamilies(t *testing.T) {
	want := map[string]bool{"claude": false, "gpt": false, "gemini": false, "grok": false, "deepseek": false}
	for _, cand := range strength.RankedFamilyModels() {
		if fam := modelFamilyOf(cand.Name); fam != "" {
			if _, ok := want[fam]; ok {
				want[fam] = true
			}
		} else {
			t.Errorf("representative %q has no gateway family", cand.Name)
		}
	}
	for fam, seen := range want {
		if !seen {
			t.Errorf("no ranked representative in gateway family %s", fam)
		}
	}
}

// 6124.1: an OpenAI finder newer than the versioned gpt/o-series
// representatives must not make verification statically unsatisfiable —
// with claude and gemini excluded, a gpt verifier exists and runs.
func TestCrossFamilyVerificationGPTFinderVersionedCandidateSatisfiable(t *testing.T) {
	setup := func(t *testing.T, answer string) *rejectionEnv {
		t.Helper()
		re := newRejectionEnv(t, "gpt-5.2-codex")
		re.exec(`UPDATE code_audits SET author_model = 'claude-sonnet-5-5' WHERE id = ?`, re.audit)
		configureRejectionGateway(t, re, &fakeGateway{
			answer: answer,
			served: "gpt-5.2-codex",
		})
		return re
	}

	t.Run("verifier_disagrees_refuses", func(t *testing.T) {
		re := setup(t, `{"accept_rejection":false,"claims_verified":true,"finding_valid":true,"tests_checked":true,"reason":"real bug"}`)
		err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:1 holds lock")
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "disagreed") {
			t.Fatalf("gpt verifier should have run and disagreed: err = %v", err)
		}
		if f := re.finding(1); f.State != "open" {
			t.Fatalf("state = %q, want open", f.State)
		}
	})

	t.Run("verifier_agrees_accepts_verified", func(t *testing.T) {
		re := setup(t, `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`)
		if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:1 holds lock"); err != nil {
			t.Fatalf("gpt verifier agreeing: %v", err)
		}
		if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gpt-5.2-codex") {
			t.Fatalf("finding = %+v, want verified_cross_family by gpt-5.2-codex", f)
		}
	})
}

// 6118.1a: a Tier-4 finder with the claude family excluded has no satisfiable
// verifier — resolved statically in prepare, strength fallback accepts and
// the gateway is never called.
func TestCrossFamilyVerificationNoModelAtBarStructuralFallback(t *testing.T) {
	re := newRejectionEnv(t, "claude-fable-5-2")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
	var calls atomic.Int32
	inner := noModelAtBarGateway(false, "")
	configureRejectionGateway(t, re, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		inner.ServeHTTP(w, r)
	}))

	if err := re.reject(re.session("claude-fable-5-2", "high"), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("statically unsatisfiable verification should fall back structurally: %v (gateway calls=%d)", err, calls.Load())
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("gateway calls = %d, want 0 (static satisfiability should skip the attempt)", got)
	}
	if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, "at_least: ") {
		t.Fatalf("finding = %+v, want rejected with at_least record", f)
	}
}

// 6118.1b: same static skip when the gateway would have answered with a
// wrong-tier model — never attempted, strength fallback accepts.
func TestCrossFamilyVerificationUnsatisfiableSkipsWrongTierVerifier(t *testing.T) {
	re := newRejectionEnv(t, "claude-fable-5-2")
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	if err := re.reject(re.session("claude-fable-5-2", "high"), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("statically unsatisfiable verification should fall back structurally: %v", err)
	}
	if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, "at_least: ") {
		t.Fatalf("finding = %+v, want rejected with at_least record", f)
	}
}

// 6118.1c: a satisfiable request whose verifier run fails transiently
// (no_model_at_bar + Retry-After) fails closed — no strength bypass.
func TestCrossFamilyVerificationSatisfiableNoModelAtBarRefuses(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
	configureRejectionGateway(t, re, noModelAtBarGateway(false, "600"))

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:4 acquires mu.Lock()")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "temporarily unavailable") {
		t.Fatalf("satisfiable verification with transient no_model_at_bar: err = %v", err)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
}

// 6097.3 preserved (6118.1d): the runtime no_model_at_bar refusal above must
// not park the shared gateway route for unrelated work.
func TestCrossFamilyVerificationNoModelAtBarDoesNotParkGateway(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")
	configureRejectionGateway(t, re, noModelAtBarGateway(true, "600"))

	err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:4 acquires mu.Lock()")
	pid := re.s.gatewayID(re.ctx)
	parked := re.s.askParked(pid, "review", "")
	parkedRoute := re.s.askParked(pid, "review,free", "")
	waits := re.s.normalWaits(pid)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "temporarily unavailable") {
		t.Fatalf("satisfiable verification with transient no_model_at_bar: err = %v parked(review)=%v parked(review,free)=%v normalWaits=%v", err, parked, parkedRoute, waits)
	}
	if parked != nil || parkedRoute != nil || waits {
		t.Fatalf("constrained no_model_at_bar parked the shared route: parked(review)=%v parked(review,free)=%v normalWaits=%v", parked, parkedRoute, waits)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
}

// 6118.1e: Tier-3 finder with claude (rejecter), claude and gpt (author)
// excluded leaves no Tier-3+ candidate — static fallback accepts.
func TestCrossFamilyVerificationTier3AllExcludedStaticFallback(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	re.exec(`UPDATE code_audits SET author_model = 'claude gpt' WHERE id = ?`, re.audit)
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
		served: "gpt-5.2-codex",
	}
	configureRejectionGateway(t, re, g)

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:1 holds lock"); err != nil {
		t.Fatalf("all-Tier-3-excluded verification should fall back structurally: %v", err)
	}
	if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, "at_least: ") {
		t.Fatalf("finding = %+v, want rejected with at_least record", f)
	}
}

// 6053.3 + 6097.4: at weigh time a non-own rejection with neither a bound
// verified record nor a bound structural unavailable note fails closed;
// with a bound unavailable note the strength fallback still accepts a
// strong rejecter, but a binding mismatch (rejecter/finder changed since
// prepare) fails closed even though a note is present.
func TestWeighRejectionsIncompleteVerificationFailsClosed(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	actor := re.session("claude-opus-5-5", "high")
	ref := findingRef{audit: re.audit, n: 1}

	_, err := weighRejections(re.ctx, re.s.db.R, actor, "a.go:1 holds lock", []findingRef{ref}, nil, nil)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "didn't complete") {
		t.Fatalf("incomplete verification at weigh: err = %v", err)
	}

	finder, bar, ferr := findingFinder(re.ctx, re.s.db.R, re.audit, 1)
	if ferr != nil {
		t.Fatal(ferr)
	}
	rejecter, rerr := rejecterModel(re.ctx, re.s.db.R, actor)
	if rerr != nil {
		t.Fatal(rerr)
	}
	bound := unavailableRejection{
		note:           "x",
		rejecterName:   rejecter.Name,
		rejecterEffort: rejecter.Effort,
		finderName:     finder.Name,
		barName:        bar.Name,
	}

	out, err := weighRejections(re.ctx, re.s.db.R, actor, "a.go:1 holds lock", []findingRef{ref}, nil, map[findingRef]unavailableRejection{ref: bound})
	if err != nil {
		t.Fatalf("bound structural unavailable fallback at weigh: %v", err)
	}
	if rec := out[ref]; !strings.HasPrefix(rec.strength, "at_least: ") {
		t.Fatalf("fallback record = %+v, want at_least", rec)
	}

	// Binding mismatch: the note was captured for an unknown session model
	// at prepare time; the session now reads as opus. Fail closed.
	mismatched := bound
	mismatched.rejecterName = ""
	mismatched.rejecterEffort = ""
	_, err = weighRejections(re.ctx, re.s.db.R, actor, "a.go:1 holds lock", []findingRef{ref}, nil, map[findingRef]unavailableRejection{ref: mismatched})
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "didn't complete") {
		t.Fatalf("binding-mismatched unavailable at weigh: err = %v", err)
	}
}

// 6097.4 (behavioral): prepare captures the unavailable binding for the
// models observed then; a session whose model is populated afterwards does
// not inherit the strength fallback at weigh time.
func TestPrepareThenWeighUnavailableBindingMismatchRefuses(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	configureRejectionGateway(t, re, &fakeGateway{
		answer: rejectionEchoAnswer,
		served: "gemini-4-neon",
	})
	actor := re.session("", "")
	ref := findingRef{audit: re.audit, n: 1}

	verified, unavailable, _, err := re.s.prepareAgentRejections(re.ctx, actor, []findingRef{ref}, "wrong", "a.go:1 holds lock")
	if err != nil {
		t.Fatalf("prepare with unknown session model: %v", err)
	}
	entry, ok := unavailable[ref]
	if !ok || entry.note == "" {
		t.Fatalf("prepare should record structural unavailable for unknown rejecter, got %v", unavailable)
	}
	if entry.rejecterName != "" {
		t.Fatalf("unavailable binding rejecterName = %q, want empty (unknown at prepare)", entry.rejecterName)
	}

	re.exec(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, actor.Session)

	_, err = weighRejections(re.ctx, re.s.db.R, actor, "a.go:1 holds lock", []findingRef{ref}, verified, unavailable)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "didn't complete") {
		t.Fatalf("weigh after session model populated post-prepare: err = %v", err)
	}
}

func TestCrossFamilyVerificationDisagreesAndFailsClosed(t *testing.T) {
	t.Run("verifier_disagrees_finding_valid", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		configureRejectionGateway(t, re, &fakeGateway{
			answer: `{"accept_rejection":false,"claims_verified":true,"finding_valid":true,"tests_checked":true,"reason":"error return at a.go:12 leaks lock"}`,
			served: "gemini-4-neon",
		})
		err := re.reject(re.session("claude-haiku-5-5", "high"), 1, "a.go:4 holds lock")
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "disagreed") || !strings.Contains(err.Error(), "error return at a.go:12 leaks lock") {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(err.Error(), "leave it for a stronger agent or a person") {
			t.Fatalf("refusal nudged human escalation: %v", err)
		}
		if f := re.finding(1); f.State != "open" {
			t.Fatalf("state = %q, want open", f.State)
		}
	})

	t.Run("unverified_claims_fails_closed", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		configureRejectionGateway(t, re, &fakeGateway{
			answer: `{"accept_rejection":true,"claims_verified":false,"finding_valid":false,"tests_checked":false,"reason":"file unreadable"}`,
			served: "gemini-4-neon",
		})
		err := re.reject(re.session("claude-haiku-5-5", "high"), 1, "a.go:1")
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "could not verify") {
			t.Fatalf("err = %v", err)
		}
		if f := re.finding(1); f.State != "open" {
			t.Fatalf("state = %q, want open", f.State)
		}
	})

	t.Run("same_family_verifier_fails_closed", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		configureRejectionGateway(t, re, &fakeGateway{
			answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
			served: "claude-opus-5-5",
		})
		err := re.reject(re.session("claude-haiku-5-5", "high"), 1, "a.go:1")
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "own model family") {
			t.Fatalf("err = %v", err)
		}
		if f := re.finding(1); f.State != "open" {
			t.Fatalf("state = %q, want open", f.State)
		}
	})

	t.Run("weaker_verifier_fails_closed", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/opus")
		configureRejectionGateway(t, re, &fakeGateway{
			answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"ok"}`,
			served: "grok-4.7-medium",
		})
		err := re.reject(re.session("claude-sonnet-5-5", "high"), 1, "a.go:1")
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "failed strength check") {
			t.Fatalf("err = %v", err)
		}
		if f := re.finding(1); f.State != "open" {
			t.Fatalf("state = %q, want open", f.State)
		}
	})

	t.Run("verifier_transient_error_fails_closed", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/sonnet")
		configureRejectionGateway(t, re, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
		}))
		err := re.reject(re.session("claude-haiku-5-5", "high"), 1, "a.go:1")
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "temporarily unavailable") || !strings.Contains(err.Error(), "do not ask a person") {
			t.Fatalf("err = %v", err)
		}
		if f := re.finding(1); f.State != "open" {
			t.Fatalf("state = %q, want open", f.State)
		}
	})

	t.Run("mixed_batch_atomic_on_verifier_disagreement", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/opus")
		// Finding 1 is a panel (haiku) finding so sonnet can reject directly;
		// Finding 2 is an opus finding so sonnet needs cross-family verification.
		re.exec(`UPDATE code_audit_findings SET lead = 'tests.1' WHERE audit_id = ? AND ordinal = 1`, re.audit)
		configureRejectionGateway(t, re, &fakeGateway{
			answer: `{"accept_rejection":false,"claims_verified":true,"finding_valid":true,"tests_checked":true,"reason":"real bug"}`,
			served: "gemini-4-neon",
		})
		_, err := re.s.MarkAuditFindings(re.ctx, re.session("claude-sonnet-5-5", "high"), MarkFindings{
			IDs:      []string{re.id(1), re.id(2)},
			State:    "rejected",
			Note:     "wrong",
			Evidence: "a.go:1 and b.go:2",
		})
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("mixed batch err = %v", err)
		}
		if f1, f2 := re.finding(1), re.finding(2); f1.State != "open" || f2.State != "open" {
			t.Fatalf("mixed batch mutated findings: f1=%s f2=%s", f1.State, f2.State)
		}
	})
}

type rejectionToolMockLLM struct {
	mu          sync.Mutex
	served      string
	answer      string
	toolCalled  bool
	toolContent string
	seenSystem  string
	seenModels  []string
}

func (m *rejectionToolMockLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return []AIModel{
		{ID: "claude-haiku-5-5", Name: "Claude Haiku"},
		{ID: "gemini-4-neon", Name: "Gemini 4 Neon"},
		{ID: "gpt-5.2-codex", Name: "GPT 5.2 Codex"},
	}, nil
}

func (m *rejectionToolMockLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seenModels = append(m.seenModels, model)
	m.seenSystem = system
	return json.RawMessage(m.answer), m.served, nil
}

func (m *rejectionToolMockLLM) CompleteWithTools(ctx context.Context, p *AIProvider, model string, fallbacks []string, system, prompt string, schema map[string]any, tools []ToolDef, exec ToolExec) (json.RawMessage, string, error) {
	m.mu.Lock()
	m.seenModels = append(m.seenModels, model)
	m.seenSystem = system
	m.mu.Unlock()
	// Exercise the read_file tool pinned to the audited commit.
	out := exec(ctx, "read_file", json.RawMessage(`{"path":"a.go","start_line":1,"end_line":20}`))
	m.mu.Lock()
	m.toolCalled = true
	m.toolContent = out
	m.mu.Unlock()
	return json.RawMessage(m.answer), m.served, nil
}

func TestCrossFamilyVerificationUsesRepoToolsAndWorksWithoutClaude(t *testing.T) {
	re := newRejectionEnv(t, "cursor/grok-4.7-high")
	setRejectionFile(re, "a.go", "package app\n\nfunc guarded() bool {\n\treturn true // fence check runs first\n}\n")

	mock := &rejectionToolMockLLM{
		served: "gpt-5.2-codex",
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"read a.go directly via read_file; fence check runs first"}`,
	}
	re.s.LLM = mock
	name, kind, baseURL, apiKey := "OpenLLMs Mock", "openai", "http://127.0.0.1:1/v1", "k"
	p, err := re.s.CreateAIProvider(re.ctx, re.admin, AIProviderInput{
		Name: &name, Kind: &kind, BaseURL: &baseURL, APIKey: &apiKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Configure review chain with same-family (gemini-4-neon), weak (claude-haiku-5-5),
	// and non-gateway unranked (vendor/kimi-k2) entries ahead of gpt-5.2-codex:
	// all ineligible entries must be skipped before calling gpt-5.2-codex.
	if err := re.s.SetAITask(re.ctx, re.admin, "review", p.ID, "gemini-4-neon", []ChainModel{
		{ProviderID: p.ID, Model: "claude-haiku-5-5"},
		{ProviderID: p.ID, Model: "vendor/kimi-k2"},
		{ProviderID: p.ID, Model: "gpt-5.2-codex"},
	}); err != nil {
		t.Fatal(err)
	}

	// gemini-4-carbon-low (Tier 2 low) is weaker than grok-4.7-high (Tier 2 high) ->
	// must route through cross-family tool-using verifier (gpt-5.2-codex, non-Gemini, non-Claude).
	if err := re.reject(re.session("gemini-4-carbon-low", ""), 1, "a.go:4 returns true"); err != nil {
		t.Fatalf("cross-family tool verification failed: %v", err)
	}
	if !slices.Equal(mock.seenModels, []string{"gpt-5.2-codex"}) {
		t.Fatalf("seenModels = %v, want [gpt-5.2-codex] (same-family and known-weak entries must be skipped)", mock.seenModels)
	}
	if !mock.toolCalled || !strings.Contains(mock.toolContent, "fence check runs first") {
		t.Fatalf("repo tool read_file not exercised properly: called=%v content=%q", mock.toolCalled, mock.toolContent)
	}
	if !strings.Contains(mock.seenSystem, "read_file") || !strings.Contains(mock.seenSystem, "covered by passing tests") {
		t.Fatalf("tool system prompt missing expected instructions: %q", mock.seenSystem)
	}
	f := re.finding(1)
	if f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gpt-5.2-codex") {
		t.Fatalf("finding = %+v", f)
	}
}

func TestCrossFamilyVerificationResolvesUnrecordedFinderWithFlagshipVerifier(t *testing.T) {
	re := newRejectionEnv(t, ownReportModel)
	re.exec(`UPDATE code_audits SET request_key = 'review-round:999999:own' WHERE id = ?`, re.audit)

	// Tier 2 verifier cannot override an unrecorded finder even cross-family.
	configureRejectionGateway(t, re, &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"verified"}`,
		served: "grok-4.7-medium",
	})
	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:1"); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "below flagship tier") {
		t.Fatalf("tier 2 verifier accepted unrecorded finder: err = %v", err)
	}

	// Tier 3 flagship cross-family verifier (gpt-5.2-codex, separate from Gemini) CAN verify it.
	configureRejectionGateway(t, re, &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"verified implementation directly"}`,
		served: "gpt-5.2-codex",
	})
	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:1"); err != nil {
		t.Fatalf("flagship cross-family verifier for unrecorded finder: %v", err)
	}
	if f := re.finding(1); f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gpt-5.2-codex") {
		t.Fatalf("finding = %+v", f)
	}
}

func TestCrossFamilyVerificationFailsClosedWithoutRepoAccess(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	g := &fakeGateway{
		answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"should never run without repo access"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)
	// Remove forge client so neither repo tools nor file snippets can be read.
	re.s.Forges = nil

	err := re.reject(re.session("claude-haiku-5-5", "high"), 1, "a.go:1 holds lock")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "read access to the repository") {
		t.Fatalf("expected fail-closed no-repo-access refusal, got %v", err)
	}
	g.mu.Lock()
	calls := len(g.bodies)
	g.mu.Unlock()
	if calls != 0 {
		t.Fatalf("verifier burned %d paid LLM call(s) with no repo access", calls)
	}
	if f := re.finding(1); f.State != "open" {
		t.Fatalf("state = %q, want open", f.State)
	}
}

func TestCrossFamilyVerificationNormalizesPrivatePathsBeforeSnippetRead(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	setRejectionFile(re, ".forgejo/sync.toml", "private = [\"secrets/**\"]\n")
	setRejectionFile(re, "secrets/prod.env", "SUPER_SECRET_TOKEN=leaked-value\n")
	setRejectionFile(re, "./secrets/prod.env", "SUPER_SECRET_TOKEN=leaked-value\n")
	re.exec(`UPDATE code_audit_findings SET path = './secrets/prod.env', line = 1 WHERE audit_id = ? AND ordinal = 1`, re.audit)

	g := &fakeGateway{
		answer: `{"accept_rejection":false,"claims_verified":false,"finding_valid":true,"tests_checked":false,"reason":"cannot read private file"}`,
		served: "gemini-4-neon",
	}
	configureRejectionGateway(t, re, g)

	_ = re.reject(re.session("claude-haiku-5-5", "high"), 1, "not a bug")
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, body := range g.bodies {
		b, _ := json.Marshal(body)
		if strings.Contains(string(b), "SUPER_SECRET_TOKEN") {
			t.Fatalf("private file leaked into verifier prompt via unnormalized path")
		}
	}
}

func TestIsVerifiedIndependentStageRejectionChecksCrossFamilyVerifier(t *testing.T) {
	base := CodeAuditFinding{
		Evidence:     "a.go:1 checked",
		DecidedAgent: "claude",
		DecidedModel: "claude-haiku-5-5",
	}
	// Stage authored by gemini-4-neon; weak Claude agent proposed rejection and
	// gemini-4-neon (the stage author's own family!) verified it -> MUST be rejected.
	sameAuthorVerifier := base
	sameAuthorVerifier.DecidedStrength = "verified_cross_family: verified by gemini-4-neon — looks fine"
	if isVerifiedIndependentStageRejection(sameAuthorVerifier, "google/antigravity", "gemini-4-neon-high", "google/antigravity") {
		t.Fatal("accepted cross-family rejection verified by the stage author's own model family")
	}
	// Missing/generic verifier model -> MUST fail closed.
	missingVerifier := base
	missingVerifier.DecidedStrength = "verified_cross_family: verified by cross-family verifier — looks fine"
	if isVerifiedIndependentStageRejection(missingVerifier, "google/antigravity", "gemini-4-neon-high", "google/antigravity") {
		t.Fatal("accepted cross-family rejection without a concrete verifier model")
	}
	// Verified by a third independent family (gpt-5.2-codex) -> allowed.
	independentVerifier := base
	independentVerifier.DecidedStrength = "verified_cross_family: verified by gpt-5.2-codex — verified against code"
	if !isVerifiedIndependentStageRejection(independentVerifier, "google/antigravity", "gemini-4-neon-high", "google/antigravity") {
		t.Fatal("rejected cross-family rejection verified by a genuinely independent third family")
	}
}

func TestCrossFamilyVerificationMissingDirectFindingReturnsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  func(re *rejectionEnv) []string
	}{
		{"valid_then_missing", func(re *rejectionEnv) []string { return []string{re.id(1), re.id(99)} }},
		{"missing_then_valid", func(re *rejectionEnv) []string { return []string{re.id(99), re.id(1)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			re := newRejectionEnv(t, "claude/sonnet")
			g := &fakeGateway{
				answer: `{"accept_rejection":true,"claims_verified":true,"finding_valid":false,"tests_checked":true,"reason":"verified"}`,
				served: "gemini-4-neon",
			}
			configureRejectionGateway(t, re, g)

			_, err := re.s.MarkAuditFindings(re.ctx, re.session("claude-haiku-5-5", "high"), MarkFindings{
				IDs:      tc.ids(re),
				State:    "rejected",
				Note:     "false positive",
				Evidence: "a.go:4 acquires mu.Lock()",
			})
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected ErrNotFound for missing direct ref, got %v", err)
			}
			g.mu.Lock()
			calls := len(g.bodies)
			g.mu.Unlock()
			if calls != 0 {
				t.Fatalf("expected 0 verifier LLM calls when direct ref is missing, got %d", calls)
			}
			if f := re.finding(1); f.State != "open" {
				t.Fatalf("valid finding mutated on missing-ref batch: state=%q", f.State)
			}
		})
	}
}

// WP-3014: when the gateway returns an under-bar model (e.g. sonnet 5.5 medium
// for a sonnet 5.6 high or flagship finder), cross-family rejection
// verification excludes it and retries instead of immediately failing closed.
func TestCrossFamilyVerificationUnderBarRetryAndEffortWP3014(t *testing.T) {
	re := newRejectionEnv(t, "claude-sonnet-5-6-high")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")

	var mu sync.Mutex
	var bodies []map[string]any
	configureRejectionGateway(t, re, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		attempt := len(bodies)
		mu.Unlock()

		mod := "antigravity-claude/claude-sonnet-5-5-medium"
		if attempt >= 2 {
			mod = "gpt-5.2-codex"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, mod)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-wp3014-reject",
			"model": mod,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": rejectionEchoAnswer},
			}},
		})
	}))

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("cross-family rejection failed after under-bar first reply: %v", err)
	}
	f := re.finding(1)
	if f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gpt-5.2-codex") {
		t.Fatalf("finding = %+v, want verified by gpt-5.2-codex", f)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("gateway attempts = %d, want 2", len(bodies))
	}
	rt, _ := bodies[0]["routing"].(map[string]any)
	if rt["weakest"] != "claude-sonnet-5-6-high" {
		t.Fatalf("attempt 1 weakest = %v, want claude-sonnet-5-6-high", rt["weakest"])
	}
	var ex2 []string
	for _, raw := range sliceAny(bodies[1]["exclude"]) {
		if s, ok := raw.(string); ok {
			ex2 = append(ex2, s)
		}
	}
	if !slices.Contains(ex2, "antigravity-claude/claude-sonnet-5-5-medium") || !slices.Contains(ex2, "*sonnet-5-5*") {
		t.Fatalf("attempt 2 excludes = %v, want rejected sonnet-5-5-medium and *sonnet-5-5*", ex2)
	}
}

// WP-3014: when the audit's recorded bar differs from the finder, the
// same-lineage retry exclusion must apply against the bar as well as the
// finder — an older same-lineage model of the bar would otherwise keep being
// served on retries. Here the finder is unranked, so the recorded bar is the
// only usable reference.
func TestCrossFamilyVerificationUnderBarRetryAgainstAuditBarWP3014(t *testing.T) {
	re := newRejectionEnv(t, "opencode/muse-spark-9-ultra")
	re.exec(`UPDATE code_audits SET weakest = ? WHERE id = ?`, "claude-sonnet-5-6-high", re.audit)
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")

	var mu sync.Mutex
	var bodies []map[string]any
	configureRejectionGateway(t, re, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		attempt := len(bodies)
		mu.Unlock()

		mod := "antigravity-claude/claude-sonnet-5-5-medium"
		if attempt >= 2 {
			mod = "gpt-5.2-codex"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, mod)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-wp3014-rejbar",
			"model": mod,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": rejectionEchoAnswer},
			}},
		})
	}))

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("cross-family rejection failed after under-bar first reply: %v", err)
	}
	f := re.finding(1)
	if f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by gpt-5.2-codex") {
		t.Fatalf("finding = %+v, want verified by gpt-5.2-codex", f)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("gateway attempts = %d, want 2", len(bodies))
	}
	var ex2 []string
	for _, raw := range sliceAny(bodies[1]["exclude"]) {
		if s, ok := raw.(string); ok {
			ex2 = append(ex2, s)
		}
	}
	if !slices.Contains(ex2, "antigravity-claude/claude-sonnet-5-5-medium") || !slices.Contains(ex2, "*sonnet-5-5*") {
		t.Fatalf("attempt 2 excludes = %v, want rejected sonnet-5-5-medium and *sonnet-5-5* (older same-lineage bar model)", ex2)
	}
}

// Audit #7663.2: when item.finder is a known model older than item.bar in the
// same lineage (e.g. finder=sonnet 5.5 high, bar=sonnet 5.6), CompareWithBar
// ignores item.bar. An effort-only retry after sonnet 5.5 medium must NOT emit
// *sonnet-5-5* / *sonnet-5.5* and must keep sonnet 5.5 high eligible.
func TestCrossFamilyVerificationKnownFinderIgnoresAuditBarForRetryExcludes(t *testing.T) {
	re := newRejectionEnv(t, "claude-sonnet-5-5-high")
	re.exec(`UPDATE code_audits SET weakest = ? WHERE id = ?`, "claude-sonnet-5-6", re.audit)
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")

	var mu sync.Mutex
	var bodies []map[string]any
	configureRejectionGateway(t, re, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		attempt := len(bodies)
		mu.Unlock()

		mod := "antigravity-claude/claude-sonnet-5-5-medium"
		if attempt >= 2 {
			mod = "anthropic/claude-sonnet-5-5-high"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, mod)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-7663-2",
			"model": mod,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": rejectionEchoAnswer},
			}},
		})
	}))

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("cross-family rejection failed on effort-only retry: %v", err)
	}
	f := re.finding(1)
	if f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by anthropic/claude-sonnet-5-5-high") {
		t.Fatalf("finding = %+v, want verified by anthropic/claude-sonnet-5-5-high", f)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("gateway attempts = %d, want 2", len(bodies))
	}
	var ex2 []string
	for _, raw := range sliceAny(bodies[1]["exclude"]) {
		if s, ok := raw.(string); ok {
			ex2 = append(ex2, s)
		}
	}
	if !slices.Contains(ex2, "antigravity-claude/claude-sonnet-5-5-medium") {
		t.Fatalf("attempt 2 excludes = %v, want exact medium model excluded", ex2)
	}
	if slices.Contains(ex2, "*sonnet-5-5*") || slices.Contains(ex2, "*sonnet-5.5*") {
		t.Fatalf("attempt 2 excludes = %v, must NOT over-exclude *sonnet-5-5*/*sonnet-5.5* when known finder is sonnet 5.5 high", ex2)
	}
}

// Audit #7663.1: serving a -minimal effort Tier-3 model (gpt-5.2-minimal)
// against a Tier-3 high-effort finder must NOT match any pre-emptive sub-tier
// glob in alreadyExcluded — runQualifyingChain must exclude gpt-5.2-minimal
// and retry for a higher-effort model.
func TestCrossFamilyVerificationMinimalEffortModelRetriesCleanly(t *testing.T) {
	re := newRejectionEnv(t, "gemini-4-neon-high")
	setRejectionFile(re, "a.go", "package app\n\nfunc update() {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n")

	var mu sync.Mutex
	var bodies []map[string]any
	configureRejectionGateway(t, re, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		attempt := len(bodies)
		mu.Unlock()

		mod := "openai/gpt-5.2-minimal"
		if attempt >= 2 {
			mod = "openai/gpt-5.2-high"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, mod)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-7663-1",
			"model": mod,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": rejectionEchoAnswer},
			}},
		})
	}))

	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:4 acquires mu.Lock()"); err != nil {
		t.Fatalf("cross-family rejection failed after gpt-5.2-minimal reply: %v", err)
	}
	f := re.finding(1)
	if f.State != "rejected" || !strings.HasPrefix(f.DecidedStrength, auditreject.VerdictVerifiedCrossFamily+": verified by openai/gpt-5.2-high") {
		t.Fatalf("finding = %+v, want verified by openai/gpt-5.2-high", f)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("gateway attempts = %d, want 2 (must not abort on alreadyExcluded)", len(bodies))
	}
	var ex2 []string
	for _, raw := range sliceAny(bodies[1]["exclude"]) {
		if s, ok := raw.(string); ok {
			ex2 = append(ex2, s)
		}
	}
	if !slices.Contains(ex2, "openai/gpt-5.2-minimal") {
		t.Fatalf("attempt 2 excludes = %v, want openai/gpt-5.2-minimal", ex2)
	}
}

// Audit #7663.3 and #7663.5: runQualifyingChain enforces opts.overallTimeout
// across retries and logs every eligibility rejection via slog (both action=retry
// and action=prune).
func TestRunQualifyingChainOverallTimeoutAndPruneLogging(t *testing.T) {
	re := newRejectionEnv(t, "gemini-4-neon-high")
	var logBuf bytes.Buffer
	prevLog := re.s.log
	re.s.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	t.Cleanup(func() { re.s.log = prevLog })

	// 1. Overall timeout caps retry duration cleanly.
	var slowCalls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowCalls.Add(1)
		select {
		case <-time.After(150 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, "claude-sonnet-5-5-medium")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-slow",
			"model": "claude-sonnet-5-5-medium",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": rejectionEchoAnswer},
			}},
		})
	}))
	t.Cleanup(slow.Close)
	re.s.LLM = gatewayClient()
	p, err := re.s.CreateAIProvider(re.ctx, re.admin, AIProviderInput{
		Name: ptr("slow-direct"), Kind: ptr("openai"), BaseURL: ptr(slow.URL), APIKey: ptr("sk-slow"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var ans auditreject.Answer
	_, _, err = re.s.runQualifyingChain(aiContext(re.ctx, "rejection_verify"), rejectionVerifySchema, qualifyChainOpts{
		chain: []ChainModel{
			{ProviderID: p.ID, Model: "gpt-5.2"},
			{ProviderID: p.ID, Model: "claude-opus-5-5"},
		},
		system:         auditreject.SystemPrompt,
		prompt:         "check",
		perCall:        time.Second,
		overallTimeout: 80 * time.Millisecond,
		minTier:        strength.TierFlagship,
		logMsg:         "test verifier failed eligibility check",
		logKey:         "finding",
		logVal:         "1.1",
		resetOut:       func() any { ans = auditreject.Answer{}; return &ans },
		check: func(used ChainModel) (strength.Model, bool, string) {
			return strength.Parse(used.Model, ""), false, "below bar"
		},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("overallTimeout err = %v, want context.DeadlineExceeded", err)
	}

	// 2. Non-retry prune path (direct provider) emits slog with action=prune.
	logBuf.Reset()
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, "claude-sonnet-5-5-medium")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-prune",
			"model": "claude-sonnet-5-5-medium",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": rejectionEchoAnswer},
			}},
		})
	}))
	t.Cleanup(fast.Close)
	pf, err := re.s.CreateAIProvider(re.ctx, re.admin, AIProviderInput{
		Name: ptr("fast-direct"), Kind: ptr("openai"), BaseURL: ptr(fast.URL), APIKey: ptr("sk-fast"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, why, err := re.s.runQualifyingChain(aiContext(re.ctx, "rejection_verify"), rejectionVerifySchema, qualifyChainOpts{
		chain:          []ChainModel{{ProviderID: pf.ID, Model: "gpt-5.2"}},
		system:         auditreject.SystemPrompt,
		prompt:         "check",
		perCall:        5 * time.Second,
		overallTimeout: 10 * time.Second,
		minTier:        strength.TierFlagship,
		logMsg:         "test verifier failed eligibility check",
		logKey:         "finding",
		logVal:         "1.1",
		resetOut:       func() any { ans = auditreject.Answer{}; return &ans },
		check: func(used ChainModel) (strength.Model, bool, string) {
			return strength.Parse(used.Model, ""), false, "below flagship tier"
		},
	})
	if err != nil || why != "below flagship tier" {
		t.Fatalf("prune result = (why=%q, err=%v), want (below flagship tier, nil)", why, err)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "test verifier failed eligibility check") ||
		!strings.Contains(logs, "action=prune") ||
		!strings.Contains(logs, "claude-sonnet-5-5-medium") {
		t.Fatalf("prune slog output = %q, want eligibility rejection log with action=prune and model", logs)
	}
}

// Audit #7331.4, #7331.7, #7331.8, #7331.10, #7663.1: verify subTierFamilyGlobs
// and subTierGatewayExcludes stay synchronized with strength.RankedFamilyModels,
// never emit overly broad *flash* or *mini* globs, and never exclude qualifying
// models at >= minTier (including composite Tier-3 names and -minimal effort models).
func TestSubTierGatewayExcludesInvariants(t *testing.T) {
	// Families intentionally left without wildcard globs because their tokens
	// collide under OpenLLMs substring globbing with higher-tier composite
	// model names ("gemini-pro-orchestrator-neon") or reasoning effort suffixes
	// ("-minimal" in gpt-5.2-minimal, o3-minimal, grok-4.7-minimal).
	unscopedAmbiguous := map[string]bool{
		"gemini-orchestrator": true,
		"gemini-pro":          true,
		"grok-mini":           true,
		"gpt-mini":            true,
		"o-mini":              true,
	}
	for _, rep := range strength.RankedFamilyModels() {
		if rep.Tier() >= strength.TierApex {
			continue
		}
		globs := subTierFamilyGlobs(rep.Family)
		if unscopedAmbiguous[rep.Family] {
			if len(globs) != 0 {
				t.Errorf("ambiguous family %q must return nil from subTierFamilyGlobs, got %v", rep.Family, globs)
			}
			continue
		}
		if len(globs) == 0 {
			t.Errorf("ranked family %q (tier %d) missing from subTierFamilyGlobs", rep.Family, rep.Tier())
			continue
		}
		if rep.Family != "o-series" && !slices.ContainsFunc(globs, func(g string) bool { return gatewayGlobMatch(g, rep.Name) }) {
			t.Errorf("subTierFamilyGlobs(%q) = %v does not match representative %q", rep.Family, globs, rep.Name)
		}
	}

	// Tier-1 globs catch unambiguous fast families without using overly broad
	// *flash* or *mini* globs.
	tierMidEx := subTierGatewayExcludes(strength.TierMid, nil)
	if slices.Contains(tierMidEx, "*flash*") {
		t.Fatalf("subTierGatewayExcludes(TierMid) emitted overly broad *flash*: %v", tierMidEx)
	}
	for _, sample := range []string{"deepseek-v4.1-flash", "gemini-3-flash", "claude-haiku-5-5", "gpt-oss-120b"} {
		if !slices.ContainsFunc(tierMidEx, func(g string) bool { return gatewayGlobMatch(g, sample) }) {
			t.Errorf("subTierGatewayExcludes(TierMid) = %v missed Tier-1 sample %q", tierMidEx, sample)
		}
	}
	// At TierFlagship, *grok* and *gpt-4* exclude all grok and gpt-4 variants
	// (including versioned grok-3-mini).
	tierFlagEx := subTierGatewayExcludes(strength.TierFlagship, nil)
	for _, sample := range []string{"grok-3-mini", "grok-4.7-high", "claude-sonnet-5-5-medium", "gpt-4.1"} {
		if !slices.ContainsFunc(tierFlagEx, func(g string) bool { return gatewayGlobMatch(g, sample) }) {
			t.Errorf("subTierGatewayExcludes(TierFlagship) = %v missed sub-flagship sample %q", tierFlagEx, sample)
		}
	}
	// Every member of the expanded multi-model trustedAuditBar (WP-3053) must
	// remain eligible under Tier-2 sub-tier excludes.
	trustedMembers, ok := opencode.ParseWeakest(trustedAuditBar)
	if !ok || len(trustedMembers) == 0 {
		t.Fatalf("opencode.ParseWeakest(trustedAuditBar=%q) failed", trustedAuditBar)
	}
	for _, member := range trustedMembers {
		for _, g := range tierMidEx {
			if gatewayGlobMatch(g, member) {
				t.Errorf("subTierGatewayExcludes(TierMid) glob %q wrongly excludes trustedAuditBar member %q", g, member)
			}
		}
	}

	// No sub-tier glob for minTier may exclude ANY qualifying model at >= minTier
	// at ANY reasoning effort (including -minimal, Audit #7663.1) or composite
	// Tier-3 names like gemini-pro-orchestrator-neon.
	extraQualifying := []string{
		"gemini-pro-orchestrator-neon",
		"gemini-4-neon",
		"gemini-4-hydrogen",
		"claude-opus-5-5",
		"gpt-5.2-codex",
		"gpt-5.2-minimal",
		"gpt-5.2-codex-minimal",
		"o3-minimal",
		"o4-minimal",
		"grok-4.7-minimal",
		"gpt-4.1-minimal",
		"claude-sonnet-5-6-high",
		"grok-4.7-high",
		"claude-fable-5-2",
	}
	for _, minTier := range []int{strength.TierMid, strength.TierFlagship, strength.TierApex} {
		globs := subTierGatewayExcludes(minTier, nil)
		if _, err := cleanGatewayExclude(globs); err != nil {
			t.Fatalf("cleanGatewayExclude(minTier=%d, %v): %v", minTier, globs, err)
		}
		for _, rep := range strength.RankedFamilyModels() {
			if rep.Tier() < minTier {
				continue
			}
			for _, eff := range append([]string{""}, strength.Efforts...) {
				sample := rep.Name
				if eff != "" {
					sample += "-" + eff
				}
				for _, g := range globs {
					if gatewayGlobMatch(g, sample) {
						t.Errorf("minTier=%d glob %q wrongly excludes qualifying %q (tier %d)", minTier, g, sample, rep.Tier())
					}
				}
			}
		}
		for _, sample := range extraQualifying {
			parsed := strength.Parse(sample, "")
			if parsed.Tier() < minTier {
				continue
			}
			for _, g := range globs {
				if gatewayGlobMatch(g, sample) {
					t.Errorf("minTier=%d glob %q wrongly excludes qualifying model %q (tier %d)", minTier, g, sample, parsed.Tier())
				}
			}
		}
	}
}

// Audit #7331.6 and #7331.11: verify all branches of pruneWeakChainSpan,
// including preserving untouched concrete siblings when a batched span
// contains only concrete models and none matched used's bare name.
func TestPruneWeakChainSpan(t *testing.T) {
	// 1. Single-entry span deletes that entry.
	got := pruneWeakChainSpan([]ChainModel{
		{ProviderID: 1, Model: "gpt-5.2"},
		{ProviderID: 2, Model: "claude-opus-5-5"},
	}, 0, 1, ChainModel{ProviderID: 1, Model: "gpt-5.2"})
	if len(got) != 1 || got[0].Model != "claude-opus-5-5" {
		t.Fatalf("single-entry prune = %+v, want [claude-opus-5-5]", got)
	}

	// 2. Mixed virtual + concrete span drops virtual routes and keeps untouched concrete models.
	got = pruneWeakChainSpan([]ChainModel{
		{ProviderID: 1, Model: "review"},
		{ProviderID: 1, Model: "free"},
		{ProviderID: 1, Model: "claude-opus-5-5"},
	}, 0, 3, ChainModel{ProviderID: 1, Model: "antigravity-claude/claude-sonnet-5-5-medium"})
	if len(got) != 1 || got[0].Model != "claude-opus-5-5" {
		t.Fatalf("mixed span prune = %+v, want [claude-opus-5-5]", got)
	}

	// 3. Matching concrete entry drops only the matching model.
	got = pruneWeakChainSpan([]ChainModel{
		{ProviderID: 1, Model: "claude-sonnet-5-5"},
		{ProviderID: 1, Model: "claude-opus-5-5"},
	}, 0, 2, ChainModel{ProviderID: 1, Model: "anthropic/claude-sonnet-5.5"})
	if len(got) != 1 || got[0].Model != "claude-opus-5-5" {
		t.Fatalf("matching concrete prune = %+v, want [claude-opus-5-5]", got)
	}

	// 4. All-concrete span where gateway remapped the served id (dropped == 0)
	// drops only chain[from] so remaining concrete siblings still get a turn.
	got = pruneWeakChainSpan([]ChainModel{
		{ProviderID: 1, Model: "gpt-5.2"},
		{ProviderID: 1, Model: "claude-opus-5-5"},
	}, 0, 2, ChainModel{ProviderID: 1, Model: "openai/gpt-5.2-2026-01-01"})
	if len(got) != 1 || got[0].Model != "claude-opus-5-5" {
		t.Fatalf("all-concrete remapped prune = %+v, want untouched sibling [claude-opus-5-5]", got)
	}
}

// Audit #7331.16: verify bracket stripping in arbiterWeakestModelName and
// stageArbiterBarWith handles context-window suffixes like [1m].
func TestArbiterWeakestModelNameBrackets(t *testing.T) {
	for in, want := range map[string]string{
		"claude-sonnet-5-6[1m]":          "claude-sonnet-5-6",
		"claude-sonnet-5-6[1m]-high":     "claude-sonnet-5-6-high",
		"[1m]claude-sonnet-5-6":          "claude-sonnet-5-6",
		"claude-sonnet-5-6[1m]-high[2m]": "claude-sonnet-5-6-high",
		"claude-sonnet-5-6[1m-high":      "", // unmatched bracket: rejected, never healed
	} {
		if got := arbiterWeakestModelName(in); got != want {
			t.Errorf("arbiterWeakestModelName(%q) = %q, want %q", in, got, want)
		}
	}
	bar := stageArbiterBarWith("claude-sonnet-5-6[1m]", func(m strength.Model) strength.Model {
		m.Effort = "high"
		return m
	})
	if bar != "claude-sonnet-5-6-high" {
		t.Fatalf("stageArbiterBarWith(claude-sonnet-5-6[1m], high) = %q, want claude-sonnet-5-6-high", bar)
	}
}
