package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"strings"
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

// defaultAliasFallbacks is the pre-tracking baseline, used when the history
// can't be read or has no row for a family.
var defaultAliasFallbacks = map[string]string{
	"opus":         "claude-opus-5-5",
	"sonnet":       "claude-sonnet-5-5",
	"haiku":        "claude-haiku-5-5",
	"fable":        "claude-fable-5-2",
	"mythos":       "claude-mythos-5-2",
	"neon":         "gemini-4-neon",
	"hydrogen":     "gemini-4-hydrogen",
	"carbon":       "gemini-4-carbon",
	"helium":       "gemini-helium",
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
	case "helium", "gemini-helium":
		return "helium"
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

// canonicalClaudeRE and canonicalGeminiRE are the only shapes of a concrete id
// that the alias history keeps: a variant (-thinking, -fast, :free, @date) is
// not what a bare family name stands for.
var (
	canonicalClaudeRE = lazyre.New(`^claude-(?:opus|sonnet|haiku|fable|mythos)-\d{1,2}(?:-\d{1,2})?$`)
	canonicalGeminiRE = lazyre.New(`^gemini-\d{1,2}(?:\.\d{1,2})?-(?:neon|hydrogen|helium|carbon|argon|orchestrator)$`)
	bedrockVersionRE  = lazyre.New(`-v\d+:\d+$`)
)

// canonicalObservedAliasModel extracts the family alias key and canonical
// versioned concrete model ID from a raw model string: provider and Bedrock
// prefixes, effort and date suffixes are dropped and Claude's dot spelling
// ("5.6") reads as "5-6". Bare aliases, variants and unranked models return
// ok=false so they never pollute alias history.
func canonicalObservedAliasModel(raw string) (alias, concrete string, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.Index(s, ".claude-"); i >= 0 {
		s = s[i+1:]
	}
	s = bedrockVersionRE.ReplaceAllString(s, "")
	// SplitEffort would also drop a context bracket, which marks a variant.
	if strings.ContainsAny(s, "[:@") {
		return "", "", false
	}
	base, _ := strength.SplitEffort(s)
	base = aliasDateSuffixRE.ReplaceAllString(base, "")
	if strings.HasPrefix(base, "claude-") {
		base = strings.ReplaceAll(base, ".", "-")
	}
	if !canonicalClaudeRE.MatchString(base) && !canonicalGeminiRE.MatchString(base) {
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

// The alias history and the price table are shared by every user, so only an
// administrator's sessions, uploads and runners (and the configured gateway,
// for prices) change them. A job's scoped token is never an administrator.
func (s *Service) ownerSharesModels(ctx context.Context, userID int64) bool {
	var admin bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT is_admin FROM users WHERE id = ?`, userID).Scan(&admin); err != nil {
		return false
	}
	return admin
}

// aliasRecorded reports whether the history already holds (alias, model) as
// seen by atMS and recently, so hot paths need no write.
func (s *Service) aliasRecorded(ctx context.Context, alias, model string, atMS int64) bool {
	var first, last int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT first_seen_at, last_seen_at FROM model_alias_history WHERE alias = ? AND model = ?`,
		alias, model).Scan(&first, &last); err != nil {
		return false
	}
	return (first == 0 || atMS >= first) && atMS-last <= int64(time.Hour/time.Millisecond)
}

// observeModel records that a concrete versioned model was observed at atTime
// (defaulting to s.now()), keeping model_alias_history current as new versions
// appear in sessions, usage and jobs (WP-2677). The caller decides whether the
// observer may change what every user's bare alias means.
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
	if s.aliasRecorded(ctx, alias, concrete, atMS) {
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		return observeModelTx(ctx, t, alias, concrete, source, atMS)
	}); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "record observed model", "model", concrete, "source", source, "err", err)
	}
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
	var atMS int64
	if !atTime.IsZero() {
		atMS = atTime.UnixMilli()
	}
	if s != nil && s.db != nil {
		if model := recordedAliasModel(ctx, s.db.R, key, atMS); model != "" {
			return model
		}
	}
	return defaultAliasFallbacks[key]
}

// recordedAliasModel is the highest version the history holds for key as of
// atMS (any time when atMS <= 0), "" when none or unreadable.
func recordedAliasModel(ctx context.Context, q queryer, key string, atMS int64) string {
	rows, err := q.QueryContext(ctx, `SELECT model, first_seen_at, last_seen_at FROM model_alias_history WHERE alias = ?`, key)
	if err != nil {
		return ""
	}
	defer rows.Close()
	bestModel := ""
	bestVer := -1
	bestSeen := int64(-1)
	for rows.Next() {
		var model string
		var firstMS, lastMS int64
		if err := rows.Scan(&model, &firstMS, &lastMS); err != nil {
			return ""
		}
		if atMS > 0 && firstMS > atMS {
			continue
		}
		m := strength.Parse(model, "")
		ver := m.Major*100 + m.Minor
		if bestModel == "" || ver > bestVer || (ver == bestVer && lastMS > bestSeen) || (ver == bestVer && lastMS == bestSeen && model > bestModel) {
			bestModel, bestVer, bestSeen = model, ver, lastMS
		}
	}
	if rows.Err() != nil {
		return ""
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
	full := recordedAliasModel(ctx, q, key, atMS)
	if full == "" {
		return currentVersion(m)
	}
	a := strength.Parse(full, m.Effort)
	a.Name = m.Name
	return a
}

// recordRunnerDiscoveryTx brings a runner's rows in discovered_models to what
// it now reports: its CLIs' models when clis is non-nil (a CLI reporting none
// while signed out or absent loses its rows; an unfinished probe with
// SignedIn == nil preserves its last rows) and its full T3 model-manifest.json
// snapshot when t3Models is non-nil (pruning models no longer in that runner's
// manifest). An administrator's runner also advances the shared alias history.
func (s *Service) recordRunnerDiscoveryTx(ctx context.Context, t *tx, runnerID int64, clis []RunnerCLI, t3Models *[]RunnerT3Model, nowMS int64) error {
	if runnerID <= 0 {
		return nil
	}
	advance := t.Actor.IsAdmin()
	upsert := func(surface, provider, id, label string, isDefault bool) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO discovered_models(surface, provider, model_id, label, is_default, free, context_len, runner_id, first_seen_at, last_seen_at)
			VALUES (?, ?, ?, ?, ?, 0, 0, ?, ?, ?)
			ON CONFLICT(surface, provider, model_id, runner_id) DO UPDATE SET
				label = excluded.label, is_default = excluded.is_default, last_seen_at = excluded.last_seen_at`,
			surface, provider, id, strings.TrimSpace(label), boolInt(isDefault), runnerID, nowMS, nowMS); err != nil {
			return err
		}
		if alias, concrete, ok := canonicalObservedAliasModel(id); ok && advance {
			return observeModelTx(ctx, t, alias, concrete, surface, nowMS)
		}
		return nil
	}
	// prune drops the surface's rows that are not in kept ("provider id"),
	// leaving intact any providers whose probe state was unknown (preserve).
	prune := func(surface string, kept, preserve []string) error {
		b, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		if len(preserve) > 0 {
			pb, err := json.Marshal(preserve)
			if err != nil {
				return err
			}
			_, err = t.ExecContext(ctx, `DELETE FROM discovered_models WHERE surface = ? AND runner_id = ?
				AND provider NOT IN (SELECT value FROM json_each(?))
				AND provider || ' ' || model_id NOT IN (SELECT value FROM json_each(?))`, surface, runnerID, string(pb), string(b))
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM discovered_models WHERE surface = ? AND runner_id = ?
			AND provider || ' ' || model_id NOT IN (SELECT value FROM json_each(?))`, surface, runnerID, string(b))
		return err
	}
	if clis != nil {
		kept := []string{}
		preserve := []string{}
		for _, c := range clis {
			// When a CLI probe returned unknown sign-in (SignedIn == nil) and no
			// models (e.g. an unparsed or unfinished `agy models`), keep the
			// runner's last discovered models rather than wiping them (Audit #5691.2).
			// An explicit sign-out (SignedIn == false) or a signed-in probe with
			// zero models still prunes stale rows.
			if len(c.Models) == 0 && c.SignedIn == nil && c.Name != "" {
				preserve = append(preserve, c.Name)
				continue
			}
			for _, m := range c.Models {
				id := strings.TrimSpace(m.ID)
				if id == "" || len(id) > 120 || !modelRE.MatchString(id) {
					continue
				}
				if err := upsert("cli", c.Name, id, m.Label, m.Default); err != nil {
					return err
				}
				kept = append(kept, c.Name+" "+id)
			}
		}
		if err := prune("cli", kept, preserve); err != nil {
			return err
		}
	}
	if t3Models != nil {
		kept := []string{}
		for _, m := range *t3Models {
			_, canonProv, _, perr := t3ProviderInfo(m.Provider)
			if perr != nil {
				continue
			}
			id := strings.TrimSpace(m.ID)
			if id == "" || len(id) > 120 || !modelRE.MatchString(id) {
				continue
			}
			if err := upsert("t3", canonProv, id, m.Label, m.Default); err != nil {
				return err
			}
			kept = append(kept, canonProv+" "+id)
		}
		if err := prune("t3", kept, nil); err != nil {
			return err
		}
	}
	return nil
}

// SyncGatewayCatalog fetches /v1/models from the configured LLM gateway
// (OpenLLMs), persists discovered gateway models and upserts any newly
// published model prices into model_prices (never overwriting admin edits or
// verified seeds). A listing there does not move a bare alias: it says nothing
// of what an agent CLI can run.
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
	ms, _, err := s.refreshProviderModels(ctx, p)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "sync model catalog from gateway", "err", err)
		}
		return
	}
	// A transient empty listing (HTTP 200 {"data":[]}) must not wipe the stored
	// gateway catalog (Audit #5691.4).
	if len(ms) == 0 {
		s.log.WarnContext(ctx, "gateway returned empty model catalog; keeping existing gateway models")
		return
	}
	nowMS := s.nowMS()
	var prices []ModelPrice
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		kept := []string{}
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
			kept = append(kept, id)
			if m.Price != nil && !m.Free {
				prices = append(prices, *m.Price)
			}
		}
		if len(kept) == 0 {
			return nil
		}
		b, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM discovered_models WHERE surface = 'gateway' AND runner_id = 0
			AND model_id NOT IN (SELECT value FROM json_each(?))`, string(b))
		return err
	})
	if err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "persist gateway model catalog", "err", err)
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
	pb, list, err := s.loadPrices(ctx)
	if err != nil || pb.isDeleted(canon) {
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
		s.log.WarnContext(ctx, "a run's billed cost differs from the inherited price", "model", canon, "priced_as", matched.Model, "billed", costUSD, "estimated", est)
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

// latestDiscoveredModelForProvider picks the highest-version model of family
// (e.g. "opus", "sonnet", "gemini-neon") that ownerID's online runners report
// for (surface, provider), without its effort suffix, so a caller chooses the
// effort. Variants (-thinking, -fast) don't stand for the family. "" when none.
func (s *Service) latestDiscoveredModelForProvider(ctx context.Context, ownerID int64, surface, provider, family string) string {
	if s == nil || s.db == nil {
		return ""
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT d.model_id FROM discovered_models d
		JOIN runners r ON r.id = d.runner_id
		WHERE d.surface = ? AND d.provider = ? AND r.owner_id = ? AND r.online = 1`, surface, provider, ownerID)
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
		if !pm.Known() || pm.Family != wantFam || strength.IsVariant(id) {
			continue
		}
		base, _ := strength.SplitEffort(id)
		ver := pm.Major*100 + pm.Minor
		if bestID == "" || ver > bestVer || (ver == bestVer && strength.BetterStandIn(base, bestID)) {
			bestID, bestVer = base, ver
		}
	}
	if rows.Err() != nil {
		return ""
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
	for _, k := range []string{"opus", "sonnet", "haiku", "fable", "mythos", "neon", "hydrogen", "helium", "carbon", "argon", "orchestrator"} {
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
