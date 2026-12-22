package core

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// DiscoveredModel is one concrete model reported by a runner (T3 manifest or
// CLI probe) or an LLM gateway (/v1/models).
type DiscoveredModel struct {
	Surface       string    `json:"surface"`  // "t3", "cli", "gateway"
	Provider      string    `json:"provider"` // "claudeAgent", "antigravity", "claude", "gateway", ...
	ModelID       string    `json:"model_id"`
	Label         string    `json:"label,omitempty"`
	Default       bool      `json:"default,omitempty"`
	Free          bool      `json:"free,omitempty"`
	ContextLength int       `json:"context_length,omitempty"`
	RunnerID      int64     `json:"runner_id,omitempty"`
	FirstSeenAt   time.Time `json:"first_seen_at"`
	LastSeenAt    time.Time `json:"last_seen_at"`
}

// ModelCatalog is the live catalog of discovered models and resolved family
// aliases exposed to the web UI and CLI (WP-2677).
type ModelCatalog struct {
	Aliases map[string]string `json:"aliases"`
	T3      []DiscoveredModel `json:"t3"`
	CLI     []DiscoveredModel `json:"cli"`
	Gateway []DiscoveredModel `json:"gateway"`
}

// RunnerModel is one concrete model reported by a runner's CLI probe (e.g.
// `agy models`).
type RunnerModel struct {
	ID      string `json:"id"`
	Label   string `json:"label,omitempty"`
	Default bool   `json:"default,omitempty"`
}

// RunnerT3Model is one concrete model reported from a runner's live T3 Code
// model manifest.
type RunnerT3Model struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Default  bool   `json:"default,omitempty"`
}

type modelAliasRow struct {
	Alias       string
	Model       string
	FirstSeenAt int64
	LastSeenAt  int64
	Source      string
}

type modelRegistryState struct {
	mu      sync.RWMutex
	loaded  bool
	aliases map[string][]modelAliasRow
}

// defaultAliasFallbacks is the pre-tracking baseline used only when the DB is
// unavailable (e.g., nil Service in pure unit tests).
var defaultAliasFallbacks = map[string]string{
	"opus":         "claude-opus-5-5",
	"sonnet":       "claude-sonnet-5-5",
	"haiku":        "claude-haiku-5-5",
	"fable":        "claude-fable-5-2",
	"mythos":       "claude-mythos-5-2",
	"neon":         "gemini-4-neon",
	"hydrogen":     "gemini-4-hydrogen",
	"carbon":       "gemini-4-carbon",
	"argon":        "gemini-4-argon",
	"orchestrator": "gemini-pro-orchestrator",
}

var aliasDateSuffixRE = lazyre.New(`[-_.]\d{8}$`)

func normalizeAliasKey(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "opus":
		return "opus"
	case "sonnet":
		return "sonnet"
	case "haiku":
		return "haiku"
	case "fable":
		return "fable"
	case "mythos":
		return "mythos"
	case "neon", "gemini-neon":
		return "neon"
	case "hydrogen", "gemini-hydrogen":
		return "hydrogen"
	case "carbon", "gemini-carbon":
		return "carbon"
	case "argon", "gemini-argon":
		return "argon"
	case "orchestrator", "gemini-orchestrator":
		return "orchestrator"
	default:
		return ""
	}
}

// canonicalObservedAliasModel extracts the family alias key and canonical
// versioned concrete model ID from a raw model string. Bare aliases (Major == 0)
// and unranked models return ok=false so they never pollute alias history.
func canonicalObservedAliasModel(raw string) (alias, concrete string, ok bool) {
	s := strings.TrimSpace(strength.StripProviderPrefixes(raw))
	if s == "" {
		return "", "", false
	}
	base, _ := strength.SplitEffort(s)
	base = strings.TrimSpace(aliasDateSuffixRE.ReplaceAllString(base, ""))
	// Strip Bedrock suffixes like "-v1:0".
	if idx := strings.Index(base, "-v"); idx > 0 && strings.Contains(base[idx:], ":") {
		base = base[:idx]
	}
	if i := strings.Index(base, ".claude-"); i >= 0 {
		base = base[i+1:]
	}
	if base == "" || !modelRE.MatchString(base) {
		return "", "", false
	}
	m := strength.Parse(base, "")
	if !m.Known() || m.Major <= 0 {
		return "", "", false
	}
	key := normalizeAliasKey(m.Family)
	if key == "" {
		return "", "", false
	}
	return key, base, true
}

func (s *Service) invalidateAliasCache() {
	if s == nil {
		return
	}
	s.modelRegistry.mu.Lock()
	s.modelRegistry.loaded = false
	s.modelRegistry.aliases = nil
	s.modelRegistry.mu.Unlock()
}

func (s *Service) loadAliasHistory(ctx context.Context) map[string][]modelAliasRow {
	if s == nil || s.db == nil {
		return nil
	}
	s.modelRegistry.mu.RLock()
	if s.modelRegistry.loaded {
		got := s.modelRegistry.aliases
		s.modelRegistry.mu.RUnlock()
		return got
	}
	s.modelRegistry.mu.RUnlock()

	rows, err := s.db.R.QueryContext(ctx, `SELECT alias, model, first_seen_at, last_seen_at, source FROM model_alias_history`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string][]modelAliasRow{}
	for rows.Next() {
		var r modelAliasRow
		if err := rows.Scan(&r.Alias, &r.Model, &r.FirstSeenAt, &r.LastSeenAt, &r.Source); err != nil {
			return nil
		}
		out[r.Alias] = append(out[r.Alias], r)
	}
	if rows.Err() != nil {
		return nil
	}
	s.modelRegistry.mu.Lock()
	s.modelRegistry.aliases = out
	s.modelRegistry.loaded = true
	s.modelRegistry.mu.Unlock()
	return out
}

// aliasCacheCovers reports whether the in-memory cache already knows (alias,
// model) with an equally early first_seen_at and a recent last_seen_at, letting
// hot paths avoid redundant SQLite writes.
func (s *Service) aliasCacheCovers(alias, model string, atMS int64) bool {
	s.modelRegistry.mu.RLock()
	defer s.modelRegistry.mu.RUnlock()
	if !s.modelRegistry.loaded {
		return false
	}
	for _, r := range s.modelRegistry.aliases[alias] {
		if r.Model != model {
			continue
		}
		if r.FirstSeenAt > 0 && atMS > 0 && atMS < r.FirstSeenAt {
			return false
		}
		if atMS-r.LastSeenAt > int64(time.Hour/time.Millisecond) {
			return false
		}
		return true
	}
	return false
}

// observeModel records that a concrete versioned model was observed at atTime
// (defaulting to s.now()), keeping model_alias_history automatically current
// whenever new model versions appear on runners, in sessions, in usage, or in
// OpenLLMs (WP-2677).
func (s *Service) observeModel(ctx context.Context, rawModel, source string, atTime time.Time) {
	if s == nil || s.db == nil {
		return
	}
	alias, concrete, ok := canonicalObservedAliasModel(rawModel)
	if !ok {
		return
	}
	if atTime.IsZero() {
		atTime = s.now()
	}
	atMS := atTime.UnixMilli()
	if s.aliasCacheCovers(alias, concrete, atMS) {
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		return observeModelTx(ctx, t, alias, concrete, source, atMS)
	}); err != nil {
		return
	}
	s.invalidateAliasCache()
}

func observeModelTx(ctx context.Context, t *tx, alias, concrete, source string, atMS int64) error {
	_, err := t.ExecContext(ctx, `INSERT INTO model_alias_history(alias, model, first_seen_at, last_seen_at, source)
		VALUES (?,?,?,?,?)
		ON CONFLICT(alias, model) DO UPDATE SET
			first_seen_at = CASE
				WHEN first_seen_at = 0 THEN 0
				WHEN excluded.first_seen_at > 0 AND excluded.first_seen_at < first_seen_at THEN excluded.first_seen_at
				ELSE first_seen_at
			END,
			last_seen_at = MAX(last_seen_at, excluded.last_seen_at)`,
		alias, concrete, atMS, atMS, source)
	return err
}

// CurrentModelAlias returns the latest concrete model ID observed for family
// alias (e.g. "opus" -> "claude-opus-5-6" once 5.6 has been observed).
func (s *Service) CurrentModelAlias(ctx context.Context, alias string) string {
	return s.ResolveModelAliasAt(ctx, alias, time.Time{})
}

// ResolveModelAliasAt returns what family alias (e.g. "opus", "sonnet",
// "haiku") resolved to at atTime: the highest-version concrete model whose
// first_seen_at <= atTime (or the highest version overall when atTime is zero).
func (s *Service) ResolveModelAliasAt(ctx context.Context, alias string, atTime time.Time) string {
	key := normalizeAliasKey(alias)
	if key == "" {
		return ""
	}
	byAlias := s.loadAliasHistory(ctx)
	rows := byAlias[key]
	if len(rows) == 0 {
		return defaultAliasFallbacks[key]
	}
	var atMS int64
	if !atTime.IsZero() {
		atMS = atTime.UnixMilli()
	}
	bestModel := ""
	bestVer := -1
	bestSeen := int64(-1)
	for _, r := range rows {
		if atMS > 0 && r.FirstSeenAt > atMS {
			continue
		}
		m := strength.Parse(r.Model, "")
		ver := m.Major*100 + m.Minor
		if bestModel == "" || ver > bestVer || (ver == bestVer && r.LastSeenAt > bestSeen) || (ver == bestVer && r.LastSeenAt == bestSeen && r.Model > bestModel) {
			bestModel = r.Model
			bestVer = ver
			bestSeen = r.LastSeenAt
		}
	}
	if bestModel == "" {
		return defaultAliasFallbacks[key]
	}
	return bestModel
}

// resolveStrengthAt fills in a bare family alias's version using
// model_alias_history as of atTime (or latest when atTime is zero).
func (s *Service) resolveStrengthAt(ctx context.Context, m strength.Model, atTime time.Time) strength.Model {
	if m.Major > 0 || !m.Known() {
		return m
	}
	if full := s.ResolveModelAliasAt(ctx, m.Family, atTime); full != "" {
		a := strength.Parse(full, m.Effort)
		a.Name = m.Name
		return a
	}
	return m
}

// resolveStrengthAtQ resolves a bare family alias against model_alias_history
// using queryer q as of atMS (or latest when atMS <= 0). Falls back to
// currentVersion when q is nil or the table has no matching row.
func resolveStrengthAtQ(ctx context.Context, q queryer, m strength.Model, atMS int64) strength.Model {
	if m.Major > 0 || !m.Known() {
		return m
	}
	key := normalizeAliasKey(m.Family)
	if key == "" || q == nil {
		return currentVersion(m)
	}
	rows, err := q.QueryContext(ctx, `SELECT model, first_seen_at, last_seen_at FROM model_alias_history WHERE alias = ?`, key)
	if err != nil {
		return currentVersion(m)
	}
	defer rows.Close()
	bestModel := ""
	bestVer := -1
	bestSeen := int64(-1)
	for rows.Next() {
		var model string
		var firstMS, lastMS int64
		if err := rows.Scan(&model, &firstMS, &lastMS); err != nil {
			return currentVersion(m)
		}
		if atMS > 0 && firstMS > atMS {
			continue
		}
		pm := strength.Parse(model, "")
		ver := pm.Major*100 + pm.Minor
		if bestModel == "" || ver > bestVer || (ver == bestVer && lastMS > bestSeen) || (ver == bestVer && lastMS == bestSeen && model > bestModel) {
			bestModel = model
			bestVer = ver
			bestSeen = lastMS
		}
	}
	if bestModel == "" {
		return currentVersion(m)
	}
	a := strength.Parse(bestModel, m.Effort)
	a.Name = m.Name
	return a
}

// recordRunnerDiscoveryTx persists a runner's reported CLI models and T3
// manifest models into discovered_models and observes every concrete model ID
// into model_alias_history.
func (s *Service) recordRunnerDiscoveryTx(ctx context.Context, t *tx, runnerID int64, clis []RunnerCLI, t3Models *[]RunnerT3Model, nowMS int64) (aliasChanged bool, err error) {
	if runnerID <= 0 {
		return false, nil
	}
	// Persist CLI-probed models (e.g. `agy models`).
	for _, c := range clis {
		if len(c.Models) == 0 {
			continue
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM discovered_models WHERE surface = 'cli' AND provider = ? AND runner_id = ?`, c.Name, runnerID); err != nil {
			return aliasChanged, err
		}
		for _, m := range c.Models {
			id := strings.TrimSpace(m.ID)
			if id == "" || len(id) > 120 || !modelRE.MatchString(id) {
				continue
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO discovered_models(surface, provider, model_id, label, is_default, free, context_len, runner_id, first_seen_at, last_seen_at)
				VALUES ('cli', ?, ?, ?, ?, 0, 0, ?, ?, ?)
				ON CONFLICT(surface, provider, model_id, runner_id) DO UPDATE SET
					label = excluded.label, is_default = excluded.is_default, last_seen_at = excluded.last_seen_at`,
				c.Name, id, strings.TrimSpace(m.Label), boolInt(m.Default), runnerID, nowMS, nowMS); err != nil {
				return aliasChanged, err
			}
			if alias, concrete, ok := canonicalObservedAliasModel(id); ok {
				if err := observeModelTx(ctx, t, alias, concrete, "cli", nowMS); err != nil {
					return aliasChanged, err
				}
				aliasChanged = true
			}
		}
	}
	// Persist T3 Code manifest models when reported.
	if t3Models != nil {
		if _, err := t.ExecContext(ctx, `DELETE FROM discovered_models WHERE surface = 't3' AND runner_id = ?`, runnerID); err != nil {
			return aliasChanged, err
		}
		for _, m := range *t3Models {
			_, canonProv, _, perr := t3ProviderInfo(m.Provider)
			if perr != nil {
				continue
			}
			id := strings.TrimSpace(m.ID)
			if id == "" || len(id) > 120 || !modelRE.MatchString(id) {
				continue
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO discovered_models(surface, provider, model_id, label, is_default, free, context_len, runner_id, first_seen_at, last_seen_at)
				VALUES ('t3', ?, ?, ?, ?, 0, 0, ?, ?, ?)
				ON CONFLICT(surface, provider, model_id, runner_id) DO UPDATE SET
					label = excluded.label, is_default = excluded.is_default, last_seen_at = excluded.last_seen_at`,
				canonProv, id, strings.TrimSpace(m.Label), boolInt(m.Default), runnerID, nowMS, nowMS); err != nil {
				return aliasChanged, err
			}
			if alias, concrete, ok := canonicalObservedAliasModel(id); ok {
				if err := observeModelTx(ctx, t, alias, concrete, "t3", nowMS); err != nil {
					return aliasChanged, err
				}
				aliasChanged = true
			}
		}
	}
	return aliasChanged, nil
}

// SyncGatewayCatalog fetches /v1/models from the configured LLM gateway
// (OpenLLMs), persists discovered gateway models, observes concrete model
// versions into model_alias_history, and upserts any newly published model
// prices into model_prices (never overwriting admin edits or verified seeds).
func (s *Service) SyncGatewayCatalog(ctx context.Context) {
	if s == nil || s.db == nil || s.LLM == nil {
		return
	}
	gid := s.gatewayID(ctx)
	if gid == 0 {
		return
	}
	p, err := s.aiProvider(ctx, gid)
	if err != nil {
		return
	}
	ms, err := s.refreshProviderModels(ctx, p)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "sync model catalog from gateway", "err", err)
		}
		return
	}
	nowMS := s.nowMS()
	var prices []ModelPrice
	aliasChanged := false
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM discovered_models WHERE surface = 'gateway' AND provider = 'gateway' AND runner_id = 0`); err != nil {
			return err
		}
		for _, m := range ms {
			id := strings.TrimSpace(m.ID)
			if id == "" || len(id) > 120 {
				continue
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO discovered_models(surface, provider, model_id, label, is_default, free, context_len, runner_id, first_seen_at, last_seen_at)
				VALUES ('gateway', 'gateway', ?, ?, 0, ?, ?, 0, ?, ?)
				ON CONFLICT(surface, provider, model_id, runner_id) DO UPDATE SET
					label = excluded.label, free = excluded.free, context_len = excluded.context_len, last_seen_at = excluded.last_seen_at`,
				id, strings.TrimSpace(m.Name), boolInt(m.Free), m.ContextLength, nowMS, nowMS); err != nil {
				return err
			}
			if alias, concrete, ok := canonicalObservedAliasModel(id); ok {
				if err := observeModelTx(ctx, t, alias, concrete, "gateway", nowMS); err != nil {
					return err
				}
				aliasChanged = true
			}
			if m.Price != nil && !m.Free {
				prices = append(prices, *m.Price)
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "persist gateway model catalog", "err", err)
	}
	if aliasChanged {
		s.invalidateAliasCache()
	}
	if len(prices) > 0 {
		if n, err := s.upsertAutoModelPrices(ctx, "gateway", prices); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "sync gateway model prices", "err", err)
		} else if n > 0 {
			s.log.InfoContext(ctx, "synced model prices from gateway", "updated", n)
		}
	}
}

// verifyAndLearnClaudePrice checks whether a Claude headless job's reported
// modelUsage costUSD empirically confirms our same-family inherited price for
// an unlisted model ID (within 2% tolerance) and, if so, records an exact row
// in model_prices (source='observed') so reports and CLI hooks immediately have
// an exact price row even before external catalogs update (WP-2677).
func (s *Service) verifyAndLearnClaudePrice(ctx context.Context, model string, inTok, outTok, cw5Tok, cw1Tok, crTok int64, costUSD float64) {
	if s == nil || s.db == nil || costUSD < 0.001 || (inTok+outTok+cw5Tok+cw1Tok+crTok) <= 0 {
		return
	}
	canon := canonicalPriceModelID(model)
	if canon == "" {
		return
	}
	_, list, err := s.loadPrices(ctx)
	if err != nil {
		return
	}
	matched, exact, ok := MatchModelPrice(list, canon)
	if exact || !ok {
		return
	}
	est := matched.Cost(inTok, outTok, cw5Tok, cw1Tok, crTok)
	if est <= 0 {
		return
	}
	if math.Abs(est-costUSD)/costUSD > 0.02 {
		return
	}
	learned := matched
	learned.Model = canon
	if _, err := s.upsertAutoModelPrices(ctx, "observed", []ModelPrice{learned}); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "record learned model price", "model", canon, "err", err)
	}
}

// discoveredModelsForOwner returns discovered models for surface across
// runnerIDs (or runner_id = 0 for gateway).
func (s *Service) discoveredModelsForRunners(ctx context.Context, surface string, runnerIDs []int64) ([]DiscoveredModel, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var rows *sql.Rows
	var err error
	if surface == "gateway" {
		rows, err = s.db.R.QueryContext(ctx, `SELECT surface, provider, model_id, label, is_default, free, context_len, runner_id, first_seen_at, last_seen_at
			FROM discovered_models WHERE surface = 'gateway' ORDER BY provider, model_id`)
	} else {
		if len(runnerIDs) == 0 {
			return nil, nil
		}
		ph := make([]string, len(runnerIDs))
		args := make([]any, 0, len(runnerIDs)+1)
		args = append(args, surface)
		for i, id := range runnerIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		// #nosec G202 -- placeholder list contains only "?"
		rows, err = s.db.R.QueryContext(ctx, `SELECT surface, provider, model_id, label, is_default, free, context_len, runner_id, first_seen_at, last_seen_at
			FROM discovered_models WHERE surface = ? AND runner_id IN (`+strings.Join(ph, ",")+`) ORDER BY provider, is_default DESC, model_id`, args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DiscoveredModel
	for rows.Next() {
		var m DiscoveredModel
		var isDef, isFree int
		var firstMS, lastMS int64
		if err := rows.Scan(&m.Surface, &m.Provider, &m.ModelID, &m.Label, &isDef, &isFree, &m.ContextLength, &m.RunnerID, &firstMS, &lastMS); err != nil {
			return nil, err
		}
		m.Default = isDef != 0
		m.Free = isFree != 0
		m.FirstSeenAt = msTime(firstMS)
		m.LastSeenAt = msTime(lastMS)
		out = append(out, m)
	}
	return out, rows.Err()
}

// dedupeDiscoveredModels merges identical (surface, provider, model_id) rows
// across multiple runners, preferring default=true, non-empty labels, and newest
// last_seen_at.
func dedupeDiscoveredModels(in []DiscoveredModel) []DiscoveredModel {
	type key struct{ surface, provider, modelID string }
	idx := map[key]int{}
	out := make([]DiscoveredModel, 0, len(in))
	for _, m := range in {
		k := key{m.Surface, m.Provider, m.ModelID}
		if i, ok := idx[k]; ok {
			if m.Default {
				out[i].Default = true
			}
			if out[i].Label == "" && m.Label != "" {
				out[i].Label = m.Label
			}
			if m.LastSeenAt.After(out[i].LastSeenAt) {
				out[i].LastSeenAt = m.LastSeenAt
			}
			continue
		}
		idx[k] = len(out)
		m.RunnerID = 0
		out = append(out, m)
	}
	return out
}

// latestDiscoveredModelForProvider picks the highest-version discovered model
// for (surface, provider) matching family (e.g. "opus", "sonnet", "haiku",
// "fable", "gemini-neon"), returning "" when none is discovered.
func (s *Service) latestDiscoveredModelForProvider(ctx context.Context, ownerID int64, surface, provider, family string) string {
	if s == nil || s.db == nil {
		return ""
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT d.model_id FROM discovered_models d
		JOIN runners r ON r.id = d.runner_id
		WHERE d.surface = ? AND d.provider = ? AND r.owner_id = ?`, surface, provider, ownerID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	wantFam := family
	if parsed := strength.Parse(family, ""); parsed.Known() {
		wantFam = parsed.Family
	}
	bestID := ""
	bestVer := -1
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return ""
		}
		pm := strength.Parse(id, "")
		if !pm.Known() || pm.Family != wantFam {
			continue
		}
		ver := pm.Major*100 + pm.Minor
		if bestID == "" || ver > bestVer || (ver == bestVer && id > bestID) {
			bestID, bestVer = id, ver
		}
	}
	return bestID
}

// ModelCatalog returns the live discovered models (T3, CLI, gateway) and
// currently resolved family aliases visible to actor.
func (s *Service) ModelCatalog(ctx context.Context, actor *Actor) (*ModelCatalog, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	runners, err := s.ListRunners(ctx, actor, false)
	if err != nil {
		return nil, err
	}
	var runnerIDs []int64
	for _, r := range runners {
		if r.Owner.ID == actor.ID() {
			runnerIDs = append(runnerIDs, r.ID)
		}
	}
	t3, err := s.discoveredModelsForRunners(ctx, "t3", runnerIDs)
	if err != nil {
		return nil, err
	}
	cli, err := s.discoveredModelsForRunners(ctx, "cli", runnerIDs)
	if err != nil {
		return nil, err
	}
	gw, err := s.discoveredModelsForRunners(ctx, "gateway", nil)
	if err != nil {
		return nil, err
	}
	aliases := map[string]string{}
	for _, k := range []string{"opus", "sonnet", "haiku", "fable", "mythos", "neon", "hydrogen", "carbon", "argon", "orchestrator"} {
		if v := s.CurrentModelAlias(ctx, k); v != "" {
			aliases[k] = v
		}
	}
	t3 = dedupeDiscoveredModels(t3)
	cli = dedupeDiscoveredModels(cli)
	gw = dedupeDiscoveredModels(gw)
	slices.SortFunc(t3, compareDiscoveredModel)
	slices.SortFunc(cli, compareDiscoveredModel)
	return &ModelCatalog{
		Aliases: aliases,
		T3:      t3,
		CLI:     cli,
		Gateway: gw,
	}, nil
}

func compareDiscoveredModel(a, b DiscoveredModel) int {
	if a.Provider != b.Provider {
		return strings.Compare(a.Provider, b.Provider)
	}
	if a.Default != b.Default {
		if a.Default {
			return -1
		}
		return 1
	}
	am, bm := strength.Parse(a.ModelID, ""), strength.Parse(b.ModelID, "")
	if am.Tier() != bm.Tier() {
		return bm.Tier() - am.Tier()
	}
	if am.Family == bm.Family && am.Major != bm.Major || (am.Family == bm.Family && am.Minor != bm.Minor) {
		return (bm.Major*100 + bm.Minor) - (am.Major*100 + am.Minor)
	}
	return strings.Compare(a.ModelID, b.ModelID)
}

func anyInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	default:
		return 0
	}
}

func anyFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	default:
		return 0
	}
}
