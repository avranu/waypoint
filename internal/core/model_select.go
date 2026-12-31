package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/modelselect"
	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// The model selector's types, as package core names them: internal/api may not
// import internal/core/modelselect itself (WP-2722, WP-ADR151).
type (
	ModelSelectPolicy        = modelselect.Policy
	ModelSelectRoleConfig    = modelselect.RoleConfig
	ModelSelectCandidateSpec = modelselect.CandidateSpec
	ModelSelectExclusionRule = modelselect.ExclusionRule
	ModelSelectCandidate     = modelselect.Candidate
	ModelSelectResult        = modelselect.ResolveResult
	ModelSelectPoolState     = modelselect.PoolState
	ModelSelectCatalog       = modelselect.ModelCatalog
	ModelSelectModelEntry    = modelselect.ModelEntry
)

// modelSelectPolicySettingKey is the server_settings row that keeps the
// selector's policy; no row means modelselect.DefaultPolicy.
const modelSelectPolicySettingKey = "model_select_policy"

// ModelSelectRequest asks which models may take a piece of work now.
type ModelSelectRequest struct {
	// Role is a built-in role (scout, worker, reasoning, background) or any
	// custom role configured in model_select_policy.
	Role string
	// Surface is "cli" (the default) or "t3".
	Surface string
	// Project, when given, is the project whose autopilot limits apply on top
	// of the person's own (by key, id, name, path, or attached repo reference);
	// the caller needs to be able to see it.
	Project string
	// Repo, when Project is empty, resolves to a uniquely matched visible
	// project so callers inside a checkout apply project limits in one request.
	Repo string
	// Confined keeps only models whose CLI can be confined.
	Confined bool
	// ParentModel's family is softly deprioritized for a cross-family opinion
	// (falling back to it if no other family is eligible); ExcludeFamily names
	// the family or comma-separated families to softly deprioritize instead.
	ParentModel   string
	ExcludeFamily string
	// Count caps returned candidates (0 returns all eligible; max modelselect.MaxResolveCount).
	Count int
	// DistinctFamilies keeps at most one candidate per distinct model family,
	// never padding with duplicate families.
	DistinctFamilies bool
}

// ModelSelectPolicyUpdate is what an admin saves: a whole policy (so that the
// output of a read can be sent back as it is), or Reset to go back to the
// default.
type ModelSelectPolicyUpdate struct {
	ModelSelectPolicy
	Reset bool `json:"reset,omitempty"`
}

// loadModelSelectPolicy is the saved policy, or the default when none is.
func loadModelSelectPolicy(ctx context.Context, q queryer) (modelselect.Policy, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, modelSelectPolicySettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return modelselect.DefaultPolicy(), nil
	}
	if err != nil {
		return modelselect.Policy{}, err
	}
	var p modelselect.Policy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return modelselect.Policy{}, err
	}
	return modelselect.NormalizePolicy(p), nil
}

// GetModelSelectPolicy shows the model selector's policy to an admin.
func (s *Service) GetModelSelectPolicy(ctx context.Context, actor *Actor) (*ModelSelectPolicy, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can see the model selection policy")
	}
	p, err := loadModelSelectPolicy(ctx, s.db.R)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// SetModelSelectPolicy saves the model selector's policy, or with in.Reset
// goes back to the default (admins, people only).
func (s *Service) SetModelSelectPolicy(ctx context.Context, actor *Actor, in ModelSelectPolicyUpdate) (*ModelSelectPolicy, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can change the model selection policy")
	}
	if err := actor.RequireHuman("changing the model selection policy"); err != nil {
		return nil, err
	}
	if in.Reset {
		err := s.write(ctx, actor, func(t *tx) error {
			if _, err := t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, modelSelectPolicySettingKey); err != nil {
				return err
			}
			t.audit(AuditEntry{Action: "settings.model_select_policy", Category: AuditSettings, TargetType: "setting",
				Target: "Model selection policy", URL: "/admin?tab=ai", Detail: "reset to the default policy"})
			return nil
		})
		if err != nil {
			return nil, err
		}
		def := modelselect.DefaultPolicy()
		return &def, nil
	}
	p := modelselect.NormalizePolicy(in.ModelSelectPolicy)
	if err := modelselect.ValidatePolicy(p); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	err = s.write(ctx, actor, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, modelSelectPolicySettingKey, string(raw)); err != nil {
			return err
		}
		t.audit(AuditEntry{Action: "settings.model_select_policy", Category: AuditSettings, TargetType: "setting",
			Target: "Model selection policy", URL: "/admin?tab=ai", Detail: "saved a custom policy"})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// modelSelectCatalog describes the models Waypoint knows for uid: discovered
// T3 and CLI models from uid's runners (WP-2677) take precedence, with the
// curated autopilot lists filling in any entries not yet reported so fresh
// installs keep working. Every metered model carries its explicit quota pool
// (an empty pool is unmetered to the selector). Entries carry no roles: the
// policy alone decides who takes what.
func (s *Service) modelSelectCatalog(ctx context.Context, uid int64) (modelselect.StaticCatalog, error) {
	type catalogKey struct{ cli, provider, model string }
	var out modelselect.StaticCatalog
	byKey := map[catalogKey]int{}
	addEntry := func(e modelselect.ModelEntry) {
		k := catalogKey{
			cli:      strings.ToLower(strings.TrimSpace(e.CLI)),
			provider: strings.ToLower(strings.TrimSpace(e.ProviderInstanceID)),
			model:    strings.ToLower(strings.TrimSpace(e.Model)),
		}
		if k.cli == "" || k.model == "" {
			return
		}
		if idx, ok := byKey[k]; ok {
			for _, surf := range e.Surfaces {
				if !slices.Contains(out[idx].Surfaces, surf) {
					out[idx].Surfaces = append(out[idx].Surfaces, surf)
				}
			}
			if out[idx].DisplayName == "" && e.DisplayName != "" {
				out[idx].DisplayName = e.DisplayName
			}
			if out[idx].Pool == "" && e.Pool != "" {
				out[idx].Pool = e.Pool
			}
			if out[idx].Family == "" && e.Family != "" {
				out[idx].Family = e.Family
			}
			return
		}
		byKey[k] = len(out)
		out = append(out, e)
	}

	if s != nil && s.db != nil && uid > 0 {
		rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM runners WHERE owner_id = ?`, uid)
		if err != nil {
			return nil, err
		}
		var runnerIDs []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			runnerIDs = append(runnerIDs, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(runnerIDs) > 0 {
			rawT3, err := s.discoveredModelsForRunners(ctx, "t3", runnerIDs)
			if err != nil {
				return nil, err
			}
			t3 := dedupeDiscoveredModels(rawT3)
			slices.SortFunc(t3, compareDiscoveredModel)
			for _, dm := range t3 {
				spec, err := ParseAutopilotModel("t3/" + dm.Provider + "/" + dm.ModelID)
				if err != nil {
					continue
				}
				pool := cmp(spec.QuotaPool, modelselect.DefaultPool(spec.CLI, spec.Provider, spec.Model))
				addEntry(modelselect.ModelEntry{
					CLI:                spec.CLI,
					ProviderInstanceID: spec.Provider,
					Model:              spec.Model,
					Pool:               pool,
					Family:             modelselect.FamilyOf(spec.Model),
					DisplayName:        strings.TrimSpace(dm.Label),
					Surfaces:           []string{modelselect.SurfaceT3},
					Confinable:         modelselect.DefaultConfinable(spec.CLI),
				})
			}

			rawCLI, err := s.discoveredModelsForRunners(ctx, "cli", runnerIDs)
			if err != nil {
				return nil, err
			}
			cliModels := dedupeDiscoveredModels(rawCLI)
			slices.SortFunc(cliModels, compareDiscoveredModel)
			for _, dm := range cliModels {
				cliName := strings.ToLower(strings.TrimSpace(dm.Provider))
				model := strings.TrimSpace(dm.ModelID)
				if cliName == "" || model == "" {
					continue
				}
				provider := cliName
				if cliName == claudeCLI {
					provider = "claudeAgent"
				}
				pool := modelselect.DefaultPool(cliName, provider, model)
				addEntry(modelselect.ModelEntry{
					CLI:                cliName,
					ProviderInstanceID: provider,
					Model:              model,
					Pool:               pool,
					Family:             modelselect.FamilyOf(model),
					DisplayName:        strings.TrimSpace(dm.Label),
					Surfaces:           []string{modelselect.SurfaceCLI},
					Confinable:         modelselect.DefaultConfinable(cliName),
				})
			}
		}
	}

	addCurated := func(value, label string) {
		spec, err := ParseAutopilotModel(value)
		if err != nil {
			return
		}
		surface := modelselect.SurfaceT3
		if spec.Surface != "t3" {
			surface = modelselect.SurfaceCLI
		}
		provider := spec.Provider
		if provider == "" && spec.CLI == "claude" {
			provider = "claudeAgent" // Claude Code in tmux runs under the same instance
		}
		pool := cmp(spec.QuotaPool, modelselect.DefaultPool(spec.CLI, provider, spec.Model))
		addEntry(modelselect.ModelEntry{
			CLI: spec.CLI, ProviderInstanceID: provider, Model: spec.Model, Pool: pool,
			Family: modelselect.FamilyOf(spec.Model), DisplayName: label,
			Surfaces: []string{surface}, Confinable: modelselect.DefaultConfinable(spec.CLI),
		})
	}
	for _, m := range curatedT3AutopilotModels {
		addCurated(m.value, m.label)
	}
	for _, m := range curatedTmuxAutopilotModels {
		if spec, err := ParseAutopilotModel(m.value); err == nil && spec.Model != "" {
			addCurated(m.value, m.label)
		}
	}
	return out, nil
}

// modelSelectPools are the pools whose state a selection needs: those the
// policy and the catalog name, and every pool with its own meter.
func modelSelectPools(policy modelselect.Policy, catalog modelselect.StaticCatalog) []string {
	pools := []string{QuotaPoolClaude, QuotaPoolAntigravityGemini, QuotaPoolAntigravity3P, QuotaPoolCursor}
	add := func(p string) {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" && !slices.Contains(pools, p) {
			pools = append(pools, p)
		}
	}
	for _, cfg := range policy.Roles {
		for _, c := range cfg.Candidates {
			add(c.Pool)
			add(modelselect.DefaultPool(c.CLI, c.ProviderInstanceID, c.Model))
		}
	}
	for _, m := range catalog {
		add(m.Pool)
	}
	return pools
}

// babysitLimitedPools are the quota pools the owner's pull request babysits
// are backing off from now, by a usage limit one of their rounds hit.
func (s *Service) babysitLimitedPools(ctx context.Context, uid int64, now time.Time) (map[string]bool, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT cli_limits FROM babysits
		WHERE owner_id = ? AND ended_at IS NULL AND cli_limits != '' AND cli_limits != '{}'`, uid)
	if err != nil {
		return nil, err
	}
	type poolLimit struct {
		pool  string
		limit cliLimit
	}
	var active []poolLimit
	nowMS := now.UnixMilli()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		var limits map[string]cliLimit
		if json.Unmarshal([]byte(raw), &limits) != nil {
			continue
		}
		for key, l := range limits {
			if l.Until <= nowMS {
				continue
			}
			var pool string
			switch strings.ToLower(strings.TrimSpace(key)) {
			case claudeCLI:
				pool = QuotaPoolClaude
			case assessorCLI, QuotaPoolAntigravityGemini:
				pool = QuotaPoolAntigravityGemini
			case QuotaPoolAntigravity3P:
				pool = QuotaPoolAntigravity3P
			case "cursor":
				pool = QuotaPoolCursor
			case modelselect.PoolOpenCodeGo:
				pool = modelselect.PoolOpenCodeGo
			default:
				continue
			}
			active = append(active, poolLimit{pool: pool, limit: l})
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, pl := range active {
		if held[pl.pool] {
			continue
		}
		if knownQuotaPool(pl.pool) && s.limitWasResetForPool(ctx, s.db.R, uid, pl.pool, pl.limit, now) {
			continue
		}
		held[pl.pool] = true
	}
	return held, nil
}

// ResolveModelSelect lists the models that may take work of the request's role
// now, best first (WP-2722). Whether a pool may be used is decided as autopilot
// decides it (autopilotPaused), by the person's own limits and meters. The
// result carries no quota figures.
func (s *Service) ResolveModelSelect(ctx context.Context, actor *Actor, req ModelSelectRequest) (*ModelSelectResult, error) {
	if actor == nil || actor.ID() == 0 {
		return nil, ErrUnauthorized
	}
	projectID, err := s.resolveModelSelectProject(ctx, actor, req.Project, req.Repo)
	if err != nil {
		return nil, err
	}
	uid, now := actor.ID(), s.now()

	rows, err := s.autopilotRows(ctx, s.db.R, uid)
	if err != nil {
		return nil, err
	}
	lim := waypointAutopilotDefaults().over(rows[0].limits)
	var explicitModel string
	if rows[0].limits.Model != nil {
		explicitModel = *rows[0].limits.Model
	}
	if projectID != 0 {
		lim = lim.over(rows[projectID].limits)
		if rows[projectID].limits.Model != nil && *rows[projectID].limits.Model != "" {
			explicitModel = *rows[projectID].limits.Model
		}
	}
	// Only override the policy's default primary reasoning pool when the
	// person (or project) explicitly configured an autopilot model; otherwise
	// let modelselect derive it from the editable model_select_policy.
	var primaryPool string
	if explicitModel != "" {
		if spec, err := ParseAutopilotModel(explicitModel); err == nil {
			primaryPool = spec.QuotaPool
		}
	}

	usd, err := s.lastHourSpend(ctx, uid, now)
	if err != nil {
		return nil, err
	}
	hourly := math.Round(usd*100) / 100
	var quotaOff *time.Time
	if off := rows[0].quotaOffUntil; off > now.UnixMilli() {
		quotaOff = ptrOf(msTime(off))
	}
	guardHold := s.guardHoldFor(ctx, uid)
	backoff, err := s.babysitLimitedPools(ctx, uid, now)
	if err != nil {
		return nil, err
	}
	inFlight, err := s.inFlightQuotaPools(ctx, uid, now)
	if err != nil {
		return nil, err
	}
	policy, err := loadModelSelectPolicy(ctx, s.db.R)
	if err != nil {
		return nil, err
	}
	catalog, err := s.modelSelectCatalog(ctx, uid)
	if err != nil {
		return nil, err
	}

	var states []modelselect.PoolState
	for _, pool := range modelSelectPools(policy, catalog) {
		if modelselect.IsUnmeteredPool(pool) {
			held := s.auditSpent.poolUntil(now, uid, pool).After(now) || backoff[pool]
			states = append(states, modelselect.PoolState{
				Pool: pool, Held: held, Unknown: false, InFlight: inFlight[pool],
			})
			continue
		}
		p, err := s.readQuotaPool(ctx, uid, pool, now)
		if err != nil {
			return nil, err
		}
		m := &AutopilotMeter{
			MeasuredAt: now, ActivePool: pool, HourlyUSD: hourly, QuotaOffUntil: quotaOff,
			WeekPercent: p.WeekPercent, WeekEven: p.WeekEven, WeekResetsAt: p.WeekResetsAt,
			WeekReset: p.WeekReset, WeekResetWas: p.WeekResetWas, FiveHour: p.FiveHour,
			FiveResetsAt: p.FiveResetsAt, QuotaSampled: p.QuotaSampled, FiveSampled: p.FiveSampled,
			QuotaUnknown: p.QuotaUnknown,
		}
		if pool == QuotaPoolClaude {
			m.GuardHold = guardHold
		}
		why, _ := autopilotPaused(m, lim, now)
		held := why != "" || s.auditSpentPoolUntil(ctx, uid, pool, now).After(now) || backoff[pool]
		// A missing or old meter says nothing of the pool's room. A hold from
		// it (over the cap when last read) still stands: autopilotPaused ran
		// first, and an old reading of a week's window only grows.
		unknown := p.QuotaUnknown || p.QuotaSampled == nil || now.Sub(*p.QuotaSampled) >= quota.Fresh
		headroom := 0.0
		if p.WeekPercent != nil && p.WeekEven != nil {
			headroom = *p.WeekEven - *p.WeekPercent
		}
		states = append(states, modelselect.PoolState{
			Pool: pool, Held: held, Headroom: headroom, Unknown: unknown, InFlight: inFlight[pool],
		})
	}

	res, err := modelselect.Resolve(modelselect.ResolveInput{
		Role: req.Role, Surface: req.Surface, ParentModel: req.ParentModel, ExcludeFamily: req.ExcludeFamily,
		PrimaryPool: primaryPool, Confined: req.Confined, Count: req.Count, DistinctFamilies: req.DistinctFamilies,
		Pools: states, Policy: &policy, Catalog: catalog,
	})
	if err != nil {
		return nil, err
	}
	s.log.DebugContext(ctx, "modelselect: resolved",
		"role", req.Role, "surface", res.Surface, "reason", res.ReasonCode, "candidates", len(res.Candidates))
	return &res, nil
}

// inFlightSessionTTL bounds how old a working session's last_seen_at may be
// and still count as actively occupying a quota pool.
const inFlightSessionTTL = 15 * time.Minute

// inFlightQuotaPools counts currently working sessions and running runner jobs
// per quota pool for uid so concurrent callers spread across pools.
func (s *Service) inFlightQuotaPools(ctx context.Context, uid int64, now time.Time) (map[string]int, error) {
	counts := map[string]int{}
	cutoff := now.Add(-inFlightSessionTTL).UnixMilli()
	rows, err := s.db.R.QueryContext(ctx, `SELECT coalesce(cli, ''), coalesce(model, '') FROM agent_sessions
		WHERE user_id = ? AND ended_at IS NULL AND state = 'working' AND last_seen_at >= ?`, uid, cutoff)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var cliName, model string
		if err := rows.Scan(&cliName, &model); err != nil {
			rows.Close()
			return nil, err
		}
		if pool := inferInFlightPool(cmp(cliName, claudeCLI), model); pool != "" {
			counts[pool]++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Also count running agent runner jobs that do not have a linked working
	// session row yet (e.g. non-Claude CLI jobs or freshly started dispatches).
	jrows, err := s.db.R.QueryContext(ctx, `SELECT coalesce(j.cli, ''), coalesce(j.input, '') FROM runner_jobs j
		WHERE j.owner_id = ? AND j.state = 'running' AND j.cli != ''
		AND NOT EXISTS (SELECT 1 FROM agent_sessions s WHERE s.runner_job = j.id AND s.ended_at IS NULL AND s.state = 'working' AND s.last_seen_at >= ?)`, uid, cutoff)
	if err != nil {
		return nil, err
	}
	defer jrows.Close()
	for jrows.Next() {
		var cliName, rawInput string
		if err := jrows.Scan(&cliName, &rawInput); err != nil {
			return nil, err
		}
		var in struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal([]byte(rawInput), &in)
		if pool := inferInFlightPool(cliName, in.Model); pool != "" {
			counts[pool]++
		}
	}
	return counts, jrows.Err()
}

// resolveModelSelectProject resolves req.Project (key, id, name, path, or
// attached repo reference matching wp scope) or req.Repo to a single visible
// project ID whose autopilot limits apply. Returning 0 with nil error means
// route on the caller's own quota.
func (s *Service) resolveModelSelectProject(ctx context.Context, actor *Actor, projectRef, repoRef string) (int64, error) {
	if ref := strings.TrimSpace(projectRef); ref != "" {
		p, err := s.GetProject(ctx, actor, ref)
		if err == nil {
			return p.ID, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return 0, err
		}
		ps, ferr := s.FindProjects(ctx, actor, ref, false)
		if ferr != nil {
			return 0, ferr
		}
		var direct []*Project
		for _, cand := range ps {
			if cand.MatchedBy != "" && cand.MatchedBy != "sub-project" {
				direct = append(direct, cand)
			}
		}
		switch len(direct) {
		case 0:
			return 0, err
		case 1:
			return direct[0].ID, nil
		default:
			if direct[0].MatchedBy == "repo" {
				return 0, nil
			}
			opts := make([]string, 0, len(direct))
			for _, cand := range direct {
				opts = append(opts, fmt.Sprintf("%s (%s)", cand.Key, cand.Name))
			}
			return 0, &InvalidError{Msg: fmt.Sprintf("%q could be %s; use the key", ref, strings.Join(opts, " or "))}
		}
	}
	if repo := strings.TrimSpace(repoRef); repo != "" {
		ps, err := s.FindProjects(ctx, actor, repo, true)
		if err != nil {
			return 0, err
		}
		var direct []*Project
		for _, p := range ps {
			if p.MatchedBy != "" && p.MatchedBy != "sub-project" {
				direct = append(direct, p)
			}
		}
		if len(direct) == 1 {
			return direct[0].ID, nil
		}
	}
	return 0, nil
}

// inferInFlightPool resolves a working session or runner job's CLI and model
// string (including t3/<provider>/<model> and <provider>/<model> forms) to its
// canonical modelselect quota pool.
func inferInFlightPool(cliName, model string) string {
	c := strings.ToLower(strings.TrimSpace(cliName))
	m := strings.TrimSpace(model)
	var provider string
	if c == "t3" || strings.HasPrefix(strings.ToLower(m), "t3/") {
		if m == "" {
			return ""
		}
		raw := m
		if !strings.HasPrefix(strings.ToLower(raw), "t3/") {
			raw = "t3/" + raw
		}
		if spec, err := ParseAutopilotModel(raw); err == nil {
			if spec.QuotaPool != "" {
				return spec.QuotaPool
			}
			c, provider, m = spec.CLI, spec.Provider, spec.Model
		} else if rest, ok := strings.CutPrefix(strings.ToLower(raw), "t3/"); ok {
			if pref, tail, hasSlash := strings.Cut(rest, "/"); hasSlash && tail != "" {
				provider = strings.TrimSpace(pref)
				m = strings.TrimSpace(tail)
			}
		}
	}
	if provider == "" {
		if pref, rest, ok := strings.Cut(m, "/"); ok && rest != "" {
			lowPref := strings.ToLower(strings.TrimSpace(pref))
			switch lowPref {
			case "claudeagent", "antigravity", "cursor", "opencode":
				provider = lowPref
				m = strings.TrimSpace(rest)
			case modelselect.PoolOpenCodeGo:
				provider = lowPref
			}
		}
	}
	return modelselect.DefaultPool(c, provider, m)
}
