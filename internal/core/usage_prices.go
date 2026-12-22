package core

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// ModelPrice is one row of the price table.
type ModelPrice struct {
	Model        string     `json:"model"` // an id prefix: claude-opus-5-5
	Input        float64    `json:"input"`
	Output       float64    `json:"output"`
	CacheWrite5m float64    `json:"cache_write_5m"`
	CacheWrite1h float64    `json:"cache_write_1h"`
	CacheRead    float64    `json:"cache_read"`
	Source       string     `json:"source,omitempty"` // "", "admin", "gateway", "runner", "observed"
	UpdatedAt    *time.Time `json:"updated_at"`       // nil for the seeded prices
}

// Cost is the API-equivalent cost of the tokens, in USD.
func (p ModelPrice) Cost(input, output, cw5, cw1, cr int64) float64 {
	return (float64(input)*p.Input + float64(output)*p.Output + float64(cw5)*p.CacheWrite5m +
		float64(cw1)*p.CacheWrite1h + float64(cr)*p.CacheRead) / 1e6
}

// priceBook finds the price of a model id.
type priceBook struct {
	list []ModelPrice
}

func newPriceBook(list []ModelPrice) *priceBook {
	b := &priceBook{list: slices.Clone(list)}
	slices.SortFunc(b.list, func(x, y ModelPrice) int { return len(y.Model) - len(x.Model) })
	return b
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
// instead of matching claude-fable-5-2), and a major-only prefix ending in a
// digit does not match a different minor version (so claude-opus-5-6 does not
// falsely match claude-opus-5, WP-2677).
func PriceIDMatches(lowID, prefix string) bool {
	if prefix == "" || !strings.HasPrefix(lowID, prefix) {
		return false
	}
	rest := lowID[len(prefix):]
	if rest == "" || prefix[len(prefix)-1] < '0' || prefix[len(prefix)-1] > '9' {
		return true
	}
	if rest[0] >= '0' && rest[0] <= '9' {
		return false
	}
	return !isMinorVersionTail(rest)
}

// priceLookupIDs returns the lowercased candidate ids for model, from full id
// down to the bare model id with provider and Bedrock prefixes stripped.
func priceLookupIDs(model string) []string {
	id := strings.ToLower(strings.TrimSpace(model))
	if id == "" {
		return nil
	}
	ids := []string{id}
	for {
		_, rest, ok := strings.Cut(id, "/")
		if !ok {
			break
		}
		id = rest
		if id != "" {
			ids = append(ids, id)
		}
	}
	if i := strings.Index(id, ".claude-"); i >= 0 {
		ids = append(ids, id[i+1:])
	}
	return ids
}

// priceFamilyFallback matches an unlisted model id of a known family to the
// closest known priced row in the same family: for a versioned model (e.g.
// claude-opus-5-6 or claude-opus-5-7), the highest known version <= it (or
// lowest known version if all known rows are newer); for an unversioned alias
// (e.g. "opus", "sonnet", "haiku"), the highest known version in that family.
func priceFamilyFallback(list []ModelPrice, bare string) (ModelPrice, bool) {
	want := strength.Parse(bare, "")
	if !want.Known() {
		return ModelPrice{}, false
	}
	wantVer := want.Major*100 + want.Minor
	var bestLE, bestAny ModelPrice
	bestLEVer, bestAnyVer := -1, -1
	minVer := math.MaxInt
	var minRow ModelPrice
	for _, p := range list {
		if p.Input <= 0 && p.Output <= 0 {
			continue
		}
		pm := strength.Parse(p.Model, "")
		if !pm.Known() || pm.Family != want.Family {
			continue
		}
		v := pm.Major*100 + pm.Minor
		if v > bestAnyVer || (v == bestAnyVer && len(p.Model) > len(bestAny.Model)) {
			bestAny, bestAnyVer = p, v
		}
		if v < minVer || (v == minVer && len(p.Model) > len(minRow.Model)) {
			minRow, minVer = p, v
		}
		if want.Major > 0 && v <= wantVer && (v > bestLEVer || (v == bestLEVer && len(p.Model) > len(bestLE.Model))) {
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

// MatchModelPrice finds the price of model in list, returning the matched row,
// whether it was an exact prefix match (vs a same-family version fallback), and
// whether a positive price was found. An explicit zero-priced exact row returns
// (row, true, false) without falling back to the family.
func MatchModelPrice(list []ModelPrice, model string) (row ModelPrice, exact bool, ok bool) {
	ids := priceLookupIDs(model)
	if len(ids) == 0 {
		return ModelPrice{}, false, false
	}
	// Exact/prefix match first (longest prefix wins; earlier entry wins ties).
	for _, id := range ids {
		var best ModelPrice
		matched := false
		for _, p := range list {
			if len(p.Model) > len(best.Model) && PriceIDMatches(id, strings.ToLower(p.Model)) {
				best, matched = p, true
			}
		}
		if matched {
			return best, true, best.Input > 0 || best.Output > 0
		}
	}
	if p, found := priceFamilyFallback(list, ids[len(ids)-1]); found {
		return p, false, true
	}
	return ModelPrice{}, false, false
}

// find returns the price for model, if there is a known one (exact prefix
// match, or version-aware same-family fallback for new versions/aliases).
func (b *priceBook) find(model string) (ModelPrice, bool) {
	p, _, ok := MatchModelPrice(b.list, model)
	return p, ok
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
	return newPriceBook(list), list, rows.Err()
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

// SetModelPrice adds or changes a model's prices. Admins only, and not agents.
func (s *Service) SetModelPrice(ctx context.Context, actor *Actor, p ModelPrice) (*ModelPrice, error) {
	if err := requireUsageAdmin(actor); err != nil {
		return nil, err
	}
	p.Model = strings.TrimSpace(p.Model)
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
	err := s.write(ctx, actor, func(t *tx) error {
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
// without ever overwriting admin-edited or seeded rows.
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
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		for _, p := range prices {
			model := canonicalPriceModelID(p.Model)
			if model == "" || len(model) > 100 || strings.ContainsAny(model, " \t\n") {
				continue
			}
			if !validAutoPrice(p) {
				continue
			}
			var curSource string
			var curUpdatedBy *int64
			err := t.QueryRowContext(ctx, `SELECT source, updated_by FROM model_prices WHERE model = ?`, model).Scan(&curSource, &curUpdatedBy)
			if err == nil {
				if curUpdatedBy != nil || priceSourceRank(curSource) > inRank {
					continue
				}
				if _, err := t.ExecContext(ctx, `UPDATE model_prices
					SET input = ?, output = ?, cache_write_5m = ?, cache_write_1h = ?, cache_read = ?, source = ?, updated_at = ?
					WHERE model = ? AND updated_by IS NULL`,
					p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead, source, now, model); err != nil {
					return err
				}
				changed++
				continue
			}
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO model_prices(model, input, output, cache_write_5m, cache_write_1h, cache_read, source, updated_at, updated_by)
				VALUES (?,?,?,?,?,?,?,?,NULL)`,
				model, p.Input, p.Output, p.CacheWrite5m, p.CacheWrite1h, p.CacheRead, source, now); err != nil {
				return err
			}
			changed++
		}
		return nil
	})
	return changed, err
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
	s := strings.TrimSpace(strength.StripProviderPrefixes(raw))
	s, _ = strength.SplitEffort(s)
	s = strings.TrimSpace(s)
	if s == "" || !modelRE.MatchString(s) {
		return ""
	}
	return s
}

// DeleteModelPrice removes a price (the model's cost shows as unknown).
func (s *Service) DeleteModelPrice(ctx context.Context, actor *Actor, model string) error {
	if err := requireUsageAdmin(actor); err != nil {
		return err
	}
	model = strings.TrimSpace(model)
	return s.write(ctx, actor, func(t *tx) error {
		r, err := t.ExecContext(ctx, `DELETE FROM model_prices WHERE model = ?`, model)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return notFound("price")
		}
		return nil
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
