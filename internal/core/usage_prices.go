package core

import (
	"context"
	"database/sql"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// ModelPrice is one row of the price table.
type ModelPrice struct {
	Model        string     `json:"model"` // an id prefix: claude-opus-5-5
	Input        float64    `json:"input"`
	Output       float64    `json:"output"`
	CacheWrite5m float64    `json:"cache_write_5m"`
	CacheWrite1h float64    `json:"cache_write_1h"`
	CacheRead    float64    `json:"cache_read"`
	Source       string     `json:"source,omitempty"`  // "", "admin", "gateway", "runner", "observed"
	UpdatedAt    *time.Time `json:"updated_at"`        // nil for the seeded prices
	Deleted      bool       `json:"deleted,omitempty"` // tombstone for admin-deleted rows (include_deleted=1)
}

// Cost is the API-equivalent cost of the tokens, in USD.
func (p ModelPrice) Cost(input, output, cw5, cw1, cr int64) float64 {
	return (float64(input)*p.Input + float64(output)*p.Output + float64(cw5)*p.CacheWrite5m +
		float64(cw1)*p.CacheWrite1h + float64(cr)*p.CacheRead) / 1e6
}

// priceBook finds the price of a model id.
type priceBook struct {
	list    []ModelPrice
	deleted []string
}

func newPriceBook(list []ModelPrice) *priceBook {
	b := &priceBook{list: slices.Clone(list)}
	slices.SortFunc(b.list, func(x, y ModelPrice) int { return len(y.Model) - len(x.Model) })
	return b
}

// normalizePriceModelID canonicalizes a price row's model identifier so
// Claude's dot and dash spellings ("claude-opus-5.5" / "claude-opus-5-5")
// and Bedrock Claude wrappers ("us.anthropic.claude-opus-5.5-v1:0") share one
// price identity, while preserving any explicit slash provider prefix or
// colon variant tag (such as ":free" or ":exacto").
func normalizePriceModelID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	prefix, tail := "", s
	if i := strings.LastIndex(s, "/"); i >= 0 {
		prefix, tail = s[:i+1], s[i+1:]
	}
	tail = strength.StripBedrockClaude(tail)
	tail = strength.NormalizeClaudeDots(tail)
	return prefix + tail
}

func priceKey(raw string) string {
	return strings.ToLower(normalizePriceModelID(raw))
}

// snapshotSuffixRE matches suffixes that identify a dated snapshot, Bedrock
// deployment, or -latest pointer of the same model rather than a distinct
// sub-model (such as -mini, -nano, -fast, or -codex).
var snapshotSuffixRE = lazyre.New(`^(?:[-_.]\d{8}|[-_.]\d{4}[-_.]\d{2}[-_.]\d{2}|-v\d+:\d+|-latest)$`)

// isSameModelSnapshot reports whether lowID names the same model as prefix (an
// exact match or a dated/deployment snapshot suffix such as -20261222,
// -2026-08-06, -v1:0, -latest, @date, or [1m]) rather than a distinct
// sub-model like gpt-5-mini, a different minor version like claude-opus-5-6,
// or a colon-tagged routing variant like :free or :exacto.
func isSameModelSnapshot(lowID, prefix string) bool {
	lowID = priceKey(lowID)
	prefix = priceKey(prefix)
	if !PriceIDMatches(lowID, prefix) {
		return false
	}
	rest := lowID[len(prefix):]
	if rest == "" {
		return true
	}
	if rest[0] == '@' || rest[0] == '[' {
		return true
	}
	return snapshotSuffixRE.MatchString(rest)
}

// isMinorVersionTail reports whether rest starts with a 1-2 digit minor version
// separator (such as "-6", ".6", "-6-20261222", or "-10-high") rather than an
// 8-digit dated snapshot (such as "-20260101") or a non-numeric suffix.
func isMinorVersionTail(rest string) bool {
	if len(rest) < 2 || (rest[0] != '-' && rest[0] != '.') {
		return false
	}
	digits := 0
	for i := 1; i < len(rest) && rest[i] >= '0' && rest[i] <= '9'; i++ {
		digits++
	}
	return digits == 1 || digits == 2
}

// PriceIDMatches reports whether a lowercased model id names the price row
// prefix: the id starts with it, where the row ends in a digit the id does not
// carry on the number (so claude-fable-5-20260101 stays on claude-fable-5
// instead of matching claude-fable-5-2), a major-only prefix ending in a
// digit does not match a different minor version (so claude-opus-5-6 does not
// falsely match claude-opus-5, WP-2677), a colon-tagged variant (:free,
// :exacto, :nitro) does not falsely match the bare parent row, and a free id
// (:free or -free) matches only a free row.
func PriceIDMatches(lowID, prefix string) bool {
	lowID = strength.NormalizeClaudeDots(lowID)
	prefix = strength.NormalizeClaudeDots(prefix)
	if prefix == "" || !strings.HasPrefix(lowID, prefix) {
		return false
	}
	rest := lowID[len(prefix):]
	if rest == "" {
		return true
	}
	if rest[0] == ':' || (strength.IsFreeModel(lowID) && !strength.IsFreeModel(prefix)) {
		return false
	}
	if prefix[len(prefix)-1] < '0' || prefix[len(prefix)-1] > '9' {
		return true
	}
	if rest[0] >= '0' && rest[0] <= '9' {
		return false
	}
	return !isMinorVersionTail(rest)
}

// priceLookupIDs returns the lowercased, canonicalized candidate ids for
// model, from full id down to the bare model id with provider and Bedrock
// prefixes stripped and Claude dot spellings mapped to dash.
func priceLookupIDs(model string) []string {
	id := strings.ToLower(strings.TrimSpace(model))
	if id == "" {
		return nil
	}
	var ids []string
	add := func(cand string) {
		if cand == "" {
			return
		}
		if !slices.Contains(ids, cand) {
			ids = append(ids, cand)
		}
	}
	add(priceKey(id))
	for {
		_, rest, ok := strings.Cut(id, "/")
		if !ok {
			break
		}
		id = rest
		add(priceKey(id))
	}
	return ids
}

// priceFamilyFallback matches an unlisted model id of a known family to the
// closest known priced row in the same family: for a versioned model (e.g.
// claude-opus-5-6 or claude-opus-5-7), the highest known version <= it (or
// lowest known version if all known rows are newer); for an unversioned alias
// (e.g. "opus", "sonnet", "haiku"), the highest known version in that family.
// Unlisted :free/-free models stay unpriced rather than inheriting paid rates,
// and non-variant base rows always take precedence over variant rows (-fast,
// :free) across versions.
func priceFamilyFallback(list []ModelPrice, bare string) (ModelPrice, bool) {
	want := strength.Parse(bare, "")
	if !want.Known() {
		return ModelPrice{}, false
	}
	pick := func(allowVariants bool) (ModelPrice, bool) {
		wantVer := want.Major*100 + want.Minor
		var bestLE, bestAny ModelPrice
		bestLEVer, bestAnyVer := -1, -1
		minVer := math.MaxInt
		var minRow ModelPrice
		for _, p := range list {
			if p.Deleted || (p.Input <= 0 && p.Output <= 0) {
				continue
			}
			if !allowVariants && strength.IsVariant(p.Model) {
				continue
			}
			pm := strength.Parse(p.Model, "")
			if !pm.Known() || pm.Family != want.Family {
				continue
			}
			// Among rows of one version the model's own row wins over a variant's
			// ("-fast", ":free"), so a new version never inherits a variant's rate.
			v := pm.Major*100 + pm.Minor
			if v > bestAnyVer || (v == bestAnyVer && strength.BetterStandIn(p.Model, bestAny.Model)) {
				bestAny, bestAnyVer = p, v
			}
			if v < minVer || (v == minVer && strength.BetterStandIn(p.Model, minRow.Model)) {
				minRow, minVer = p, v
			}
			if want.Major > 0 && v <= wantVer && (v > bestLEVer || (v == bestLEVer && strength.BetterStandIn(p.Model, bestLE.Model))) {
				bestLE, bestLEVer = p, v
			}
		}
		if want.Major == 0 {
			if bestAnyVer >= 0 {
				return bestAny, true
			}
			return ModelPrice{}, false
		}
		if bestLEVer >= 0 {
			return bestLE, true
		}
		if minVer < math.MaxInt {
			return minRow, true
		}
		return ModelPrice{}, false
	}
	if row, ok := pick(false); ok {
		return row, true
	}
	return pick(true)
}

// MatchModelPrice finds the price of model in list, returning the matched row,
// whether it was an exact prefix match (vs a same-family version fallback), and
// whether a positive price was found. Both live rows and admin deletion
// tombstones (Deleted: true) compete in the same longest-prefix space so a
// more specific live row (e.g. gpt-5-mini) beats a shorter deleted prefix
// (e.g. gpt-5), while a matching tombstone returns (row, true, false) without
// falling back to the family. An explicit zero-priced live row also returns
// (row, true, false) without falling back to the family.
func MatchModelPrice(list []ModelPrice, model string) (row ModelPrice, exact bool, ok bool) {
	ids := priceLookupIDs(model)
	if len(ids) == 0 {
		return ModelPrice{}, false, false
	}
	// Exact/prefix match first (longest prefix wins across live rows and
	// deletion tombstones; on equal length a tombstone wins over a fallback row).
	for _, id := range ids {
		var best ModelPrice
		bestLen := -1
		matched := false
		for _, p := range list {
			rowKey := priceKey(p.Model)
			if !PriceIDMatches(id, rowKey) {
				continue
			}
			if !matched || len(rowKey) > bestLen || (len(rowKey) == bestLen && p.Deleted && !best.Deleted) {
				best, bestLen, matched = p, len(rowKey), true
			}
		}
		if matched {
			if best.Deleted {
				return best, true, false
			}
			return best, true, best.Input > 0 || best.Output > 0
		}
	}
	bare := ids[len(ids)-1]
	if strength.IsFreeModel(bare) {
		return ModelPrice{}, false, false
	}
	if p, found := priceFamilyFallback(list, bare); found {
		return p, false, true
	}
	// No family to inherit from: a live row that prefixes the id still prices it
	// (kimi-k2 for kimi-k2-5) rather than the model costing nothing.
	for _, id := range ids {
		var best ModelPrice
		bestLen := 0
		for _, p := range list {
			if p.Deleted {
				continue
			}
			prefix := priceKey(p.Model)
			if len(prefix) <= bestLen || !strings.HasPrefix(id, prefix) {
				continue
			}
			if rest := id[len(prefix):]; rest != "" && (rest[0] == ':' || (rest[0] >= '0' && rest[0] <= '9')) {
				continue
			}
			best, bestLen = p, len(prefix)
		}
		if best.Model != "" {
			return best, true, best.Input > 0 || best.Output > 0
		}
	}
	return ModelPrice{}, false, false
}

// find returns the price for model, if there is a known one (exact prefix
// match, or version-aware same-family fallback for new versions/aliases).
// Admin deletion tombstones participate in the same longest-prefix match so
// deleted rows stay unknown without hiding more specific live rows.
func (b *priceBook) find(model string) (ModelPrice, bool) {
	if b == nil {
		return ModelPrice{}, false
	}
	p, _, ok := MatchModelPrice(b.list, model)
	if !ok {
		return ModelPrice{}, false
	}
	return p, true
}

func (s *Service) loadPrices(ctx context.Context) (*priceBook, []ModelPrice, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT model, input, output, cache_write_5m, cache_write_1h, cache_read, source, updated_at FROM model_prices ORDER BY model`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var list []ModelPrice
	for rows.Next() {
		var p ModelPrice
		var at int64
		if err := rows.Scan(&p.Model, &p.Input, &p.Output, &p.CacheWrite5m, &p.CacheWrite1h, &p.CacheRead, &p.Source, &at); err != nil {
			return nil, nil, err
		}
		if at > 0 {
			t := msTime(at)
			p.UpdatedAt = &t
		}
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	pb := newPriceBook(list)
	drows, err := s.db.R.QueryContext(ctx, `SELECT model FROM model_price_deletions`)
	if err != nil {
		return nil, nil, err
	}
	defer drows.Close()
	for drows.Next() {
		var m string
		if err := drows.Scan(&m); err != nil {
			return nil, nil, err
		}
		if m = priceKey(m); m != "" {
			pb.deleted = append(pb.deleted, m)
			pb.list = append(pb.list, ModelPrice{Model: m, Deleted: true})
		}
	}
	slices.SortFunc(pb.list, func(x, y ModelPrice) int { return len(y.Model) - len(x.Model) })
	return pb, list, drows.Err()
}

// ListModelPrices returns the price table.
func (s *Service) ListModelPrices(ctx context.Context, actor *Actor) ([]ModelPrice, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	_, list, err := s.loadPrices(ctx)
	if list == nil {
		list = []ModelPrice{}
	}
	return list, err
}

// ListModelPricesWithDeletions returns the price table plus tombstone entries
// (Deleted: true) for admin-deleted models so CLI/runner spend guards treat
// deleted rows as unknown instead of falling back to family or seed rates
// (Audit #5748.2).
func (s *Service) ListModelPricesWithDeletions(ctx context.Context, actor *Actor) ([]ModelPrice, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	pb, list, err := s.loadPrices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ModelPrice, 0, len(list)+len(pb.deleted))
	out = append(out, list...)
	for _, del := range pb.deleted {
		out = append(out, ModelPrice{Model: del, Deleted: true})
	}
	return out, nil
}

// SetModelPrice adds or changes a model's prices. Admins only, and not agents.
func (s *Service) SetModelPrice(ctx context.Context, actor *Actor, p ModelPrice) (*ModelPrice, error) {
	if err := requireUsageAdmin(actor); err != nil {
		return nil, err
	}
	p.Model = normalizePriceModelID(p.Model)
	if p.Model == "" || len(p.Model) > 100 || strings.ContainsAny(p.Model, " \t\n") {
		return nil, invalid("model is an id such as claude-opus-5-6")
	}
	for _, v := range []float64{p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100000 {
			return nil, invalid("prices are USD per million tokens, from 0 up")
		}
	}
	now := s.nowMS()
	p.Source = "admin"
	lowModel := priceKey(p.Model)
	err := s.write(ctx, actor, func(t *tx) error {
		if err := deleteCanonicalPriceMatches(ctx, t, "model_price_deletions", lowModel, ""); err != nil {
			return err
		}
		if err := deleteCanonicalPriceMatches(ctx, t, "model_prices", lowModel, p.Model); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `INSERT INTO model_prices(model, input, output, cache_write_5m, cache_write_1h, cache_read, source, updated_at, updated_by)
			VALUES (?,?,?,?,?,?,?,?,?)
			ON CONFLICT(model) DO UPDATE SET input = excluded.input, output = excluded.output, cache_write_5m = excluded.cache_write_5m,
				cache_write_1h = excluded.cache_write_1h, cache_read = excluded.cache_read, source = 'admin', updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			p.Model, p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead, p.Source, now, nullUser(actor.ID()))
		return err
	})
	if err != nil {
		return nil, err
	}
	at := msTime(now)
	p.UpdatedAt = &at
	return &p, nil
}

// deleteCanonicalPriceMatches deletes rows from model_prices or
// model_price_deletions whose canonical priceKey matches targetKey (skipping
// keepExact when non-empty), cleaning up legacy dot/dash or Bedrock aliases.
func deleteCanonicalPriceMatches(ctx context.Context, t *tx, table, targetKey, keepExact string) error {
	var q string
	switch table {
	case "model_prices":
		q = `SELECT model FROM model_prices`
	case "model_price_deletions":
		q = `SELECT model FROM model_price_deletions`
	default:
		return nil
	}
	rows, err := t.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	var toDelete []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			_ = rows.Close()
			return err
		}
		if m == keepExact {
			continue
		}
		if priceKey(m) == targetKey {
			toDelete = append(toDelete, m)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, m := range toDelete {
		if table == "model_prices" {
			if _, err := t.ExecContext(ctx, `DELETE FROM model_prices WHERE model = ?`, m); err != nil {
				return err
			}
		} else {
			if _, err := t.ExecContext(ctx, `DELETE FROM model_price_deletions WHERE model = ?`, m); err != nil {
				return err
			}
		}
	}
	return nil
}

// priceSourceRank defines upsert precedence for automatic price sync:
// admin (4) > seeded "" (3) > gateway (2) > observed (2) > runner (1).
// Automatic sync never overwrites admin edits or verified seeded rows.
func priceSourceRank(src string) int {
	switch src {
	case "admin":
		return 4
	case "":
		return 3
	case "gateway", "observed":
		return 2
	case "runner":
		return 1
	default:
		return 0
	}
}

// upsertAutoModelPrices records automatically discovered model prices (from
// OpenLLMs /v1/models, runner rate files, or verified runner cost reports)
// without ever overwriting admin-edited or seeded rows (or inserting snapshot
// suffixes that would override them or bypass an admin deletion).
//
// Cache-rate completion runs in two order-independent phases:
//  1. Canonicalize, filter, and deduplicate incoming rows, and scale any
//     omitted cache fields from each row's own prior DB row (maintaining
//     consistent rate/Input ratios before building the shared reference pool).
//  2. Resolve any still-omitted cache fields per field from the closest
//     same-family sibling in the complete reference pool (and finally vendor
//     defaults), then persist.
func (s *Service) upsertAutoModelPrices(ctx context.Context, source string, prices []ModelPrice) (int, error) {
	if len(prices) == 0 || source == "" || source == "admin" {
		return 0, nil
	}
	inRank := priceSourceRank(source)
	if inRank == 0 {
		return 0, nil
	}
	now := s.nowMS()
	changed := 0
	type existingRow struct {
		price        ModelPrice
		hasUpdatedBy bool
	}
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		rows, err := t.QueryContext(ctx, `SELECT model, input, output, cache_write_5m, cache_write_1h, cache_read, source, updated_by FROM model_prices`)
		if err != nil {
			return err
		}
		existingByLow := map[string]existingRow{}
		for rows.Next() {
			var p ModelPrice
			var updatedBy sql.NullInt64
			if err := rows.Scan(&p.Model, &p.Input, &p.Output, &p.CacheWrite5m, &p.CacheWrite1h, &p.CacheRead, &p.Source, &updatedBy); err != nil {
				_ = rows.Close()
				return err
			}
			if low := priceKey(p.Model); low != "" {
				cand := existingRow{price: p, hasUpdatedBy: updatedBy.Valid}
				cur, exists := existingByLow[low]
				if !exists || (!cur.hasUpdatedBy && cand.hasUpdatedBy) || (cur.hasUpdatedBy == cand.hasUpdatedBy && priceSourceRank(cand.price.Source) > priceSourceRank(cur.price.Source)) {
					existingByLow[low] = cand
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		drows, err := t.QueryContext(ctx, `SELECT model FROM model_price_deletions`)
		if err != nil {
			return err
		}
		var deletedModels []string
		for drows.Next() {
			var m string
			if err := drows.Scan(&m); err != nil {
				_ = drows.Close()
				return err
			}
			if m = priceKey(m); m != "" {
				deletedModels = append(deletedModels, m)
			}
		}
		if err := drows.Err(); err != nil {
			_ = drows.Close()
			return err
		}
		_ = drows.Close()

		blocked := func(lowModel string) bool {
			for _, del := range deletedModels {
				if isSameModelSnapshot(lowModel, del) {
					return true
				}
			}
			if ex, ok := existingByLow[lowModel]; ok && (ex.hasUpdatedBy || priceSourceRank(ex.price.Source) > inRank) {
				return true
			}
			for exLow, ex := range existingByLow {
				if (ex.hasUpdatedBy || priceSourceRank(ex.price.Source) > inRank) && isSameModelSnapshot(lowModel, exLow) {
					return true
				}
			}
			return false
		}

		// Phase 1: filter, canonicalize, and deduplicate accepted incoming rows,
		// scale each row's omitted cache fields from its own prior DB row, and
		// build one complete, order-independent reference pool with consistent
		// cache-to-input ratios.
		var incomingOrder []string
		incomingByLow := map[string]ModelPrice{}
		for _, p := range prices {
			model := canonicalPriceModelID(p.Model)
			if model == "" || len(model) > 100 || strings.ContainsAny(model, " \t\n") {
				continue
			}
			if !validAutoPrice(p) {
				continue
			}
			low := priceKey(model)
			if blocked(low) {
				continue
			}
			p.Model = model
			if cur, exists := incomingByLow[low]; exists {
				p = carryScaledCacheRates(p, cur)
				incomingByLow[low] = p
			} else {
				incomingOrder = append(incomingOrder, low)
				incomingByLow[low] = p
			}
		}
		if len(incomingOrder) == 0 {
			return nil
		}

		for _, low := range incomingOrder {
			p := incomingByLow[low]
			if ex, ok := existingByLow[low]; ok {
				p = carryScaledCacheRates(p, ex.price)
				incomingByLow[low] = p
			}
		}

		refByLow := make(map[string]ModelPrice, len(existingByLow)+len(incomingByLow))
		for low, ex := range existingByLow {
			refByLow[low] = ex.price
		}
		for _, low := range incomingOrder {
			refByLow[low] = incomingByLow[low]
		}
		refPool := make([]ModelPrice, 0, len(refByLow))
		for _, low := range slices.Sorted(maps.Keys(refByLow)) {
			refPool = append(refPool, refByLow[low])
		}

		// Phase 2: resolve any still-omitted cache rates for each incoming row
		// against same-family siblings in the complete reference pool, then
		// persist.
		for _, low := range incomingOrder {
			p := withCacheRates(incomingByLow[low], refPool)
			if ex, hasPrev := existingByLow[low]; hasPrev {
				if _, err := t.ExecContext(ctx, `UPDATE model_prices
					SET input = ?, output = ?, cache_write_5m = ?, cache_write_1h = ?, cache_read = ?, source = ?, updated_at = ?
					WHERE model = ? AND updated_by IS NULL`,
					p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead, source, now, ex.price.Model); err != nil {
					return err
				}
				changed++
				continue
			}
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO model_prices(model, input, output, cache_write_5m, cache_write_1h, cache_read, source, updated_at, updated_by)
				VALUES (?,?,?,?,?,?,?,?,NULL)`,
				p.Model, p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead, source, now); err != nil {
				return err
			}
			changed++
		}
		return nil
	})
	return changed, err
}

func scaleCacheRate(baseInput, targetInput, rate float64) float64 {
	if rate <= 0 || baseInput <= 0 || targetInput <= 0 {
		return 0
	}
	if baseInput == targetInput {
		return rate
	}
	return math.Round(rate*(targetInput/baseInput)*10000) / 10000
}

// carryScaledCacheRates copies any positive cache rates from src into omitted
// (<= 0) fields of dst, scaled proportionally by dst.Input / src.Input.
func carryScaledCacheRates(dst, src ModelPrice) ModelPrice {
	if dst.CacheRead <= 0 && src.CacheRead > 0 {
		dst.CacheRead = scaleCacheRate(src.Input, dst.Input, src.CacheRead)
	}
	if dst.CacheWrite5m <= 0 && src.CacheWrite5m > 0 {
		dst.CacheWrite5m = scaleCacheRate(src.Input, dst.Input, src.CacheWrite5m)
	}
	if dst.CacheWrite1h <= 0 && src.CacheWrite1h > 0 {
		dst.CacheWrite1h = scaleCacheRate(src.Input, dst.Input, src.CacheWrite1h)
	}
	return dst
}

// withCacheRates fills omitted cache rates on an automatically synced price row
// without overriding any explicit positive rate already present (including
// scaled prior-row rates carried in Phase 1):
//  1. For each missing field, scale proportionally from the closest same-family
//     sibling in pool (excluding p itself) that has a positive rate for that
//     field. Families with no write-billed sibling (such as Gemini) keep 0
//     cache-write rates (matching 0226_antigravity_model_prices.sql).
//  2. Otherwise, CacheRead defaults to Input, and Anthropic Claude models fill
//     Anthropic's 1.25x/2x cache-write multipliers.
func withCacheRates(p ModelPrice, pool []ModelPrice) ModelPrice {
	if p.Input <= 0 {
		return p
	}
	lowModel := priceKey(p.Model)
	siblings := make([]ModelPrice, 0, len(pool))
	for _, e := range pool {
		if !e.Deleted && priceKey(e.Model) != lowModel {
			siblings = append(siblings, e)
		}
	}
	siblingRate := func(field func(ModelPrice) float64) float64 {
		withField := make([]ModelPrice, 0, len(siblings))
		for _, s := range siblings {
			if field(s) > 0 {
				withField = append(withField, s)
			}
		}
		if len(withField) == 0 {
			return 0
		}
		fb, ok := priceFamilyFallback(withField, lowModel)
		if !ok {
			return 0
		}
		return scaleCacheRate(fb.Input, p.Input, field(fb))
	}
	if p.CacheRead <= 0 {
		p.CacheRead = siblingRate(func(m ModelPrice) float64 { return m.CacheRead })
		if p.CacheRead <= 0 {
			p.CacheRead = p.Input
		}
	}
	if p.CacheWrite5m <= 0 {
		p.CacheWrite5m = siblingRate(func(m ModelPrice) float64 { return m.CacheWrite5m })
		if p.CacheWrite5m <= 0 && strings.HasPrefix(lowModel, "claude-") {
			p.CacheWrite5m = p.Input * 1.25
		}
	}
	if p.CacheWrite1h <= 0 {
		p.CacheWrite1h = siblingRate(func(m ModelPrice) float64 { return m.CacheWrite1h })
		if p.CacheWrite1h <= 0 && strings.HasPrefix(lowModel, "claude-") {
			p.CacheWrite1h = max(p.Input*2, p.CacheWrite5m)
		}
	}
	return p
}

func validAutoPrice(p ModelPrice) bool {
	if p.Input <= 0 && p.Output <= 0 {
		return false
	}
	for _, v := range []float64{p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100000 {
			return false
		}
	}
	return true
}

func canonicalPriceModelID(raw string) string {
	s := strings.TrimSpace(raw)
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	s = strength.StripBedrockClaude(s)
	s, _ = strength.SplitEffort(s)
	s = strength.NormalizeClaudeDots(strings.TrimSpace(s))
	if s == "" || !modelRE.MatchString(s) || !namesOneModel(s) {
		return ""
	}
	return s
}

// namesOneModel refuses an id that, as a price row's prefix, would price a
// whole vendor or family ("g", "claude-", "claude-opus"): it ends in a letter
// or digit and carries a version number, or is a Gemini codename.
func namesOneModel(id string) bool {
	last := id[len(id)-1]
	isAlnum := (last >= 'a' && last <= 'z') || (last >= 'A' && last <= 'Z') || (last >= '0' && last <= '9')
	if !isAlnum {
		return false
	}
	if strings.ContainsAny(id, "0123456789") {
		return true
	}
	low := strings.ToLower(id)
	return strings.HasPrefix(low, "gemini-") && strength.Parse(low, "").Known()
}

// DeleteModelPrice removes a price (the model's cost shows as unknown).
func (s *Service) DeleteModelPrice(ctx context.Context, actor *Actor, model string) error {
	if err := requireUsageAdmin(actor); err != nil {
		return err
	}
	model = normalizePriceModelID(model)
	if model == "" {
		return notFound("price")
	}
	lowModel := priceKey(model)
	return s.write(ctx, actor, func(t *tx) error {
		rows, err := t.QueryContext(ctx, `SELECT model FROM model_prices`)
		if err != nil {
			return err
		}
		var matches []string
		for rows.Next() {
			var m string
			if err := rows.Scan(&m); err != nil {
				_ = rows.Close()
				return err
			}
			if priceKey(m) == lowModel {
				matches = append(matches, m)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(matches) == 0 {
			return notFound("price")
		}
		for _, m := range matches {
			if _, err := t.ExecContext(ctx, `DELETE FROM model_prices WHERE model = ?`, m); err != nil {
				return err
			}
		}
		_, err = t.ExecContext(ctx, `INSERT OR REPLACE INTO model_price_deletions(model, deleted_at) VALUES (?,?)`, lowModel, s.nowMS())
		return err
	})
}

func requireUsageAdmin(actor *Actor) error {
	if actor == nil || actor.User == nil {
		return ErrUnauthorized
	}
	if err := actor.RequireHuman("changing prices"); err != nil {
		return err
	}
	if !actor.IsAdmin() {
		return forbidden("only admins change prices")
	}
	return actor.CanWrite()
}
