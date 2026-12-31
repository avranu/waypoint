package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// burnPrice is one model's price in USD per million tokens.
type burnPrice struct {
	Model        string  `json:"model"` // an id prefix: claude-opus-5-5
	Input        float64 `json:"input"`
	Output       float64 `json:"output"`
	CacheWrite5m float64 `json:"cache_write_5m"`
	CacheWrite1h float64 `json:"cache_write_1h"`
	CacheRead    float64 `json:"cache_read"`
	Deleted      bool    `json:"deleted,omitempty"`
}

// burnFallbackPrices are used when a model has no prefix match in the server's
// price table (or when the table has not been fetched). They are exactly the
// rows seeded in model_prices (0026_usage.sql, 0226_antigravity_model_prices.sql,
// 0326_claude_model_prices.sql), no more and no less, so the CLI prices no id
// the server leaves unpriced (TestBurnFallbackMatchesSeed checks both ways).
var burnFallbackPrices = []burnPrice{
	{Model: "claude-fable-5-2", Input: 8, Output: 40, CacheWrite5m: 10, CacheWrite1h: 16, CacheRead: 0.2},
	{Model: "claude-mythos-5-2", Input: 8, Output: 40, CacheWrite5m: 10, CacheWrite1h: 16, CacheRead: 0.2},
	{Model: "claude-fable-5-1", Input: 10, Output: 50, CacheWrite5m: 12.5, CacheWrite1h: 20, CacheRead: 0.25},
	{Model: "claude-mythos-5-1", Input: 10, Output: 50, CacheWrite5m: 12.5, CacheWrite1h: 20, CacheRead: 0.25},
	{Model: "claude-fable-5", Input: 10, Output: 50, CacheWrite5m: 12.5, CacheWrite1h: 20, CacheRead: 1},
	{Model: "claude-opus-5-5", Input: 4, Output: 20, CacheWrite5m: 5, CacheWrite1h: 8, CacheRead: 0.2},
	{Model: "claude-opus-5", Input: 5, Output: 25, CacheWrite5m: 6.25, CacheWrite1h: 10, CacheRead: 0.5},
	{Model: "claude-opus-4-8", Input: 5, Output: 25, CacheWrite5m: 6.25, CacheWrite1h: 10, CacheRead: 0.5},
	{Model: "claude-opus-4-7", Input: 5, Output: 25, CacheWrite5m: 6.25, CacheWrite1h: 10, CacheRead: 0.5},
	{Model: "claude-opus-4-6", Input: 5, Output: 25, CacheWrite5m: 6.25, CacheWrite1h: 10, CacheRead: 0.5},
	{Model: "claude-opus-4-5", Input: 5, Output: 25, CacheWrite5m: 6.25, CacheWrite1h: 10, CacheRead: 0.5},
	{Model: "claude-sonnet-5-5", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.1},
	{Model: "claude-sonnet-5", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.2},
	{Model: "claude-sonnet-4-6", Input: 3, Output: 15, CacheWrite5m: 3.75, CacheWrite1h: 6, CacheRead: 0.3},
	{Model: "claude-sonnet-4-5", Input: 3, Output: 15, CacheWrite5m: 3.75, CacheWrite1h: 6, CacheRead: 0.3},
	{Model: "claude-haiku-5-5", Input: 0.1, Output: 0.5, CacheWrite5m: 0.125, CacheWrite1h: 0.2, CacheRead: 0.01},
	{Model: "claude-haiku-4-5", Input: 1, Output: 5, CacheWrite5m: 1.25, CacheWrite1h: 2, CacheRead: 0.1},
	{Model: "gemini-4-neon", Input: 2.5, Output: 15, CacheWrite5m: 0, CacheWrite1h: 0, CacheRead: 0.25},
	{Model: "gemini-4-hydrogen", Input: 2.5, Output: 15, CacheWrite5m: 0, CacheWrite1h: 0, CacheRead: 0.25},
	{Model: "gemini-4-carbon", Input: 1.25, Output: 10, CacheWrite5m: 0, CacheWrite1h: 0, CacheRead: 0.125},
	{Model: "gemini-4-argon", Input: 1.25, Output: 10, CacheWrite5m: 0, CacheWrite1h: 0, CacheRead: 0.125},
	{Model: "gemini-pro-orchestrator", Input: 1.25, Output: 10, CacheWrite5m: 0, CacheWrite1h: 0, CacheRead: 0.125},
	{Model: "gemini-3.8-flash", Input: 0.3, Output: 2.5, CacheWrite5m: 0, CacheWrite1h: 0, CacheRead: 0.03},
	{Model: "gpt-oss-120b", Input: 0.2, Output: 0.8, CacheWrite5m: 0, CacheWrite1h: 0, CacheRead: 0.02},
}

// burnFallbackAliases maps short family aliases (such as "fable", "opus",
// "sonnet", "haiku", or "claude/haiku") to their current seeded model id.
// Versioned model ids that match no prefix row remain unpriced (matching
// core.priceBook.find) rather than being guessed at another generation's rate.
// It is built on first use (sync.OnceValue), not at package init: wp hook pays
// init on every call and the init budget (WP-1398) is tight.
var burnFallbackAliases = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"fable":        "claude-fable-5-2",
		"mythos":       "claude-mythos-5-2",
		"opus":         "claude-opus-5-5",
		"sonnet":       "claude-sonnet-5-5",
		"haiku":        "claude-haiku-5-5",
		"neon":         "gemini-4-neon",
		"hydrogen":     "gemini-4-hydrogen",
		"carbon":       "gemini-4-carbon",
		"argon":        "gemini-4-argon",
		"orchestrator": "gemini-pro-orchestrator",
		"gemini":       "gemini-4-carbon",
		"gpt-oss":      "gpt-oss-120b",
	}
})

func burnPriceKey(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	if s == "" {
		return ""
	}
	prefix, tail := "", s
	if i := strings.LastIndex(s, "/"); i >= 0 {
		prefix, tail = s[:i+1], s[i+1:]
	}
	tail = strength.NormalizeClaudeDots(strength.StripBedrockClaude(tail))
	return prefix + tail
}

// burnModelIDs are the lowercased ids to look a model up by, as given first
// and bare last: with each provider prefix stripped in turn
// (openrouter/anthropic/claude-opus-5-5), Bedrock's Claude wrapper stripped
// (us.anthropic.claude-opus-5-5-v1:0), and Claude dot spellings normalized to
// dash. Every price lookup here reads a model id through it, so they can't
// disagree on which model an id names.
func burnModelIDs(model string) []string {
	id := strings.ToLower(strings.TrimSpace(model))
	ids := []string{burnPriceKey(id)}
	for {
		_, rest, ok := strings.Cut(id, "/")
		if !ok {
			break
		}
		id = rest
		if k := burnPriceKey(id); !slices.Contains(ids, k) {
			ids = append(ids, k)
		}
	}
	return ids
}

// burnBareID is the model's id without any provider prefix.
func burnBareID(model string) string {
	ids := burnModelIDs(model)
	return ids[len(ids)-1]
}

// longContextMultiplier returns the per-call API price multiplier when a
// model's prompt context exceeds its long-context tier threshold (WP-2454).
// For Claude Haiku 5.x+ (claude-haiku-5-5, claude-haiku-5-6, …), calls with
// prompt context > 100,000 tokens are billed at 5x across input, output,
// 5m/1h cache write, and cache read buckets.
func longContextMultiplier(model string, ctx int64) float64 {
	if ctx <= 100_000 {
		return 1
	}
	bare := burnBareID(model)
	m := strength.Parse(bare, "")
	if m.Family == "haiku" && m.Major >= 5 {
		return 5
	}
	return 1
}

// costParts splits one call's list-price USD across input, output, 5m cache
// write, 1h cache write, and cache read, applying any long-context multiplier.
func (p burnPrice) costParts(model string, input, output, cw5, cw1, cr int64) (inUSD, outUSD, cw5USD, cw1USD, crUSD float64) {
	id := p.Model
	if id == "" {
		id = model
	}
	scale := longContextMultiplier(id, input+cr+cw5+cw1) / 1e6
	return float64(input) * p.Input * scale,
		float64(output) * p.Output * scale,
		float64(cw5) * p.CacheWrite5m * scale,
		float64(cw1) * p.CacheWrite1h * scale,
		float64(cr) * p.CacheRead * scale
}

// burnMergedPrices merges table (server prices and admin deletion tombstones,
// winning exact-model ties) with burnFallbackPrices into core.ModelPrice rows
// for core.MatchModelPrice. Both live rows and Deleted tombstones compete in
// MatchModelPrice's longest-prefix space so deleting a short prefix (e.g. gpt-5)
// never hides a more specific live row (e.g. gpt-5-mini).
func burnMergedPrices(table []burnPrice) []core.ModelPrice {
	out := make([]core.ModelPrice, 0, len(table)+len(burnFallbackPrices))
	seen := make(map[string]bool, len(table)+len(burnFallbackPrices))
	add := func(rows []burnPrice) {
		for _, p := range rows {
			low := burnPriceKey(p.Model)
			if low == "" || seen[low] {
				continue
			}
			seen[low] = true
			out = append(out, core.ModelPrice{
				Model:        p.Model,
				Input:        p.Input,
				Output:       p.Output,
				CacheWrite5m: p.CacheWrite5m,
				CacheWrite1h: p.CacheWrite1h,
				CacheRead:    p.CacheRead,
				Deleted:      p.Deleted,
			})
		}
	}
	add(table)
	add(burnFallbackPrices)
	return out
}

func burnPriceFromCore(p core.ModelPrice) burnPrice {
	return burnPrice{
		Model:        p.Model,
		Input:        p.Input,
		Output:       p.Output,
		CacheWrite5m: p.CacheWrite5m,
		CacheWrite1h: p.CacheWrite1h,
		CacheRead:    p.CacheRead,
	}
}

func burnPriceLookup(table []burnPrice, model string) (p burnPrice, exact, known, deleted bool) {
	merged := burnMergedPrices(table)
	row, ex, ok := core.MatchModelPrice(merged, model)
	if ex && row.Deleted {
		return burnPrice{}, true, false, true
	}
	if ex || ok {
		return burnPriceFromCore(row), ex, ok, false
	}
	ids := burnModelIDs(model)
	if len(ids) > 0 {
		if id, hasAlias := burnFallbackAliases()[ids[len(ids)-1]]; hasAlias {
			row, ex, ok = core.MatchModelPrice(merged, id)
			if ex && row.Deleted {
				return burnPrice{}, true, false, true
			}
			if ex || ok {
				return burnPriceFromCore(row), ex, ok, false
			}
		}
	}
	return burnPrice{}, false, false, false
}

// burnPriceMatch finds the listed or same-family-inherited price of a model
// using core.MatchModelPrice (exact prefix match first, then version-aware
// same-family fallback for new versions and aliases, WP-2677). Admin-deleted
// models (tombstone rows in table) stay unknown unless a more specific live
// prefix matches.
func burnPriceMatch(table []burnPrice, model string) (p burnPrice, exact bool, known bool) {
	p, ex, ok, deleted := burnPriceLookup(table, model)
	if deleted {
		return burnPrice{}, false, false
	}
	return p, ex, ok
}

// burnPriceFor finds the listed price of a model, whatever provider prefixes
// its id has (burnModelIDs): exact prefix match first, else version-aware
// same-family fallback (matching core.priceBook.find), else zero.
func burnPriceFor(table []burnPrice, model string) burnPrice {
	p, _ := burnPriceKnown(table, model)
	return p
}

// burnPriceKnown is burnPriceFor, and whether a price was found.
func burnPriceKnown(table []burnPrice, model string) (burnPrice, bool) {
	p, _, known := burnPriceMatch(table, model)
	return p, known
}

// burnFallbackByID is the fallback row with that id prefix.
func burnFallbackByID(id string) burnPrice {
	for _, p := range burnFallbackPrices {
		if p.Model == id {
			return p
		}
	}
	return burnPrice{}
}

// burnBasis says how burnGuardPrice found a model's price.
type burnBasis int

const (
	// burnUnpriced: no row matched and no vendor below made the model, so it
	// counts at zero (Llama, DeepSeek).
	burnUnpriced burnBasis = iota
	// burnListed: an exact price row matched (burnPriceMatch exact=true),
	// including one explicitly set to zero.
	burnListed
	// burnFamily: an unlisted version of a known family (e.g. claude-opus-5-6,
	// claude-opus-5-7, claude-opus-6), counted at the closest prior version in
	// that family (or dearest family row if not ranked by strength).
	burnFamily
	// burnBlind: an unlisted id of a known vendor but no known family,
	// counted at the vendor's dearest row.
	burnBlind
)

// burnVendors are the vendors whose unlisted ids a guard still prices, with
// their model families, dearest first, so an id naming two prices the same
// every time.
var burnVendors = []struct {
	prefix   string
	families []string
}{
	{"claude-", []string{"fable", "mythos", "opus", "sonnet", "haiku"}},
	{"gemini-", []string{"neon", "hydrogen", "carbon", "argon", "helium", "pro", "flash"}},
	{"gpt-oss-", []string{"gpt-oss"}},
}

// burnGuardPrice is the price every spend guard counts a model at: the burn
// tree (burn alerts, fan-out budgets, the quota guard's spend rules) and the
// quota guard's unusual-model rule. Exact rows return burnListed (including an
// explicit zero-price row). Unlisted versions of a known family inherit their
// closest prior version in that family via core.MatchModelPrice and return
// burnFamily (so a newly released claude-opus-5-6 or 5-7 inherits 5-5's $4/$20
// rather than an ancient dearer 5.0 row, WP-2677). Unlisted ids of a known
// vendor with no known family fall back to the vendor's dearest row (burnBlind).
func burnGuardPrice(table []burnPrice, model string) (burnPrice, burnBasis) {
	p, exact, known, deleted := burnPriceLookup(table, model)
	if deleted {
		return burnPrice{}, burnUnpriced
	}
	if exact {
		return p, burnListed
	}
	if known {
		return p, burnFamily
	}
	if strength.IsFreeModel(model) {
		return burnPrice{}, burnUnpriced
	}
	vendor, family := burnFamilyOf(model)
	if vendor == "" {
		return burnPrice{}, burnUnpriced
	}
	if rows := burnFamilyRows(table, vendor, family); family != "" && len(rows) > 0 {
		return rows[0], burnFamily
	}
	if rows := burnFamilyRows(table, vendor, ""); len(rows) > 0 {
		return rows[0], burnBlind
	}
	return burnPrice{}, burnUnpriced
}

// burnFamilyOf is the burnVendors prefix and family a model id names, "" for
// each it doesn't.
func burnFamilyOf(model string) (vendor, family string) {
	bare := burnBareID(model)
	for _, v := range burnVendors {
		if !strings.Contains(bare, v.prefix) {
			continue
		}
		for _, f := range v.families {
			if strings.Contains(bare, f) {
				return v.prefix, f
			}
		}
		return v.prefix, ""
	}
	return "", ""
}

// burnFamilyRows are the priced rows of table and the fallbacks whose id
// starts with vendor and names family ("" any), dearest first: by output,
// then input, then cache read. A fallback row gives way to table's row of the
// same id.
func burnFamilyRows(table []burnPrice, vendor, family string) []burnPrice {
	var out []burnPrice
	seen := map[string]bool{}
	for _, rows := range [][]burnPrice{table, burnFallbackPrices} {
		for _, r := range rows {
			id := burnPriceKey(r.Model)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			if r.Deleted || !strings.HasPrefix(id, vendor) || !strings.Contains(id, family) {
				continue
			}
			if r.Output > 0 {
				out = append(out, r)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b burnPrice) int {
		return cmp.Or(cmp.Compare(b.Output, a.Output), cmp.Compare(b.Input, a.Input), cmp.Compare(b.CacheRead, a.CacheRead))
	})
	return out
}

// burnPricesFile caches the server's price table.
type burnPricesFile struct {
	Fetched time.Time   `json:"fetched"`
	Prices  []burnPrice `json:"prices"`
}

const burnPricesTTL = time.Hour

// loadBurnPrices reads the cached price table (fallbacks when absent). With
// fetch, it asks the server when the cache is older than burnPricesTTL; a failure
// keeps what there is.
func (c *cli) loadBurnPrices(fetch bool) []burnPrice {
	var f burnPricesFile
	path := filepath.Join(c.dir, "prices.json")
	if c.dir != "" {
		_ = readJSON(path, &f)
	}
	if fetch && c.dir != "" && c.server() != "" && c.token() != "" && time.Since(f.Fetched) > burnPricesTTL {
		// A per-call timeout: the runner calls this beside goroutines that
		// share c, so c.hookTimeout isn't written here. Request include_deleted=1
		// so admin-deleted models stay unknown on the CLI spend guard (Audit #5748.2).
		var got []burnPrice
		if b, err := c.callTimeout(hookHTTPTimeout, "GET", "/api/v1/usage/prices?include_deleted=1", nil); err == nil && json.Unmarshal(b, &got) == nil && len(got) > 0 {
			f = burnPricesFile{Fetched: time.Now(), Prices: got}
			_ = writeJSON(path, f)
		}
	}
	seen := make(map[string]bool, len(f.Prices))
	out := make([]burnPrice, 0, len(f.Prices)+len(burnFallbackPrices))
	for _, p := range f.Prices {
		out = append(out, p)
		if low := burnPriceKey(p.Model); low != "" {
			seen[low] = true
		}
	}
	for _, fb := range burnFallbackPrices {
		if !seen[burnPriceKey(fb.Model)] {
			out = append(out, fb)
		}
	}
	return out
}

// burnAgent is one transcript of the tree: the main session or a subagent.
type burnAgent struct {
	Kind    string  `json:"kind"` // main, an agent type, or fork
	Desc    string  `json:"desc,omitempty"`
	Depth   int     `json:"depth,omitempty"`
	Model   string  `json:"model,omitempty"`
	Calls   int     `json:"calls"`
	CtxSum  int64   `json:"ctx_sum"`
	CtxMax  int64   `json:"ctx_max"`
	Cost    float64 `json:"cost"`
	CostCR  float64 `json:"cost_cr"` // of Cost: cache reads
	First   int64   `json:"first,omitempty"`
	Last    int64   `json:"last,omitempty"`
	metaSet bool
}

func (a *burnAgent) avgCtx() int64 {
	if a.Calls == 0 {
		return 0
	}
	return a.CtxSum / int64(a.Calls)
}

// burnTree is the spend of a session and its subagents. Message ids are
// counted once across all files, because a fork's transcript starts with
// copies of its parent's messages.
type burnTree struct {
	Seen    map[string]bool  `json:"seen"`
	Offsets map[string]int64 `json:"offsets"` // by file name: bytes already read
	// Gz marks, by file name, the .jsonl.gz files that are done with: read to
	// the end, or refused.
	Gz      map[string]gzMark     `json:"gz,omitempty"`
	Agents  map[string]*burnAgent `json:"agents"`  // by agent id; "main" for the session itself
	Minutes map[int64]float64     `json:"minutes"` // cost by minute (unix/60), for the recent rate
	// AgySteps is what each Antigravity step was counted at: agy rewrites a
	// step's line as its tokens grow, and the last line is the step's cost.
	AgySteps map[string]burnStep `json:"agy_steps,omitempty"`
	// Assumed maps each model id of no listed price to the row it was
	// counted at (burnGuardPrice).
	Assumed map[string]string `json:"assumed_as,omitempty"`
	// Unpriced lists model ids with no listed or fallback price (counted at $0).
	Unpriced map[string]bool `json:"unpriced,omitempty"`

	bounded bool
	budget  int64
}

// burnStep is one counted Antigravity step, so a rewrite can replace it.
type burnStep struct {
	Ctx  int64   `json:"ctx"`
	Cost float64 `json:"cost"`
	CR   float64 `json:"cr"`
	TS   int64   `json:"ts,omitempty"`
}

func newBurnTree() *burnTree {
	return &burnTree{Seen: map[string]bool{}, Offsets: map[string]int64{}, Agents: map[string]*burnAgent{}, Minutes: map[int64]float64{}}
}

// burnMeta is what Claude Code writes beside a subagent's transcript.
type burnMeta struct {
	AgentType     string `json:"agentType"`
	IsFork        bool   `json:"isFork"`
	SpawnDepth    int    `json:"spawnDepth"`
	ParentAgentID string `json:"parentAgentId"`
	Description   string `json:"description"`
}

// burnFile is one transcript to read.
type burnFile struct {
	path, id   string
	kind, desc string
	depth      int
}

// burnFiles lists the transcripts of a session: the main one first, then any
// subagents (Claude Code subagents/agent-*.jsonl or Antigravity child
// conversations from conversation_summaries.db).
func burnFiles(main string) []burnFile {
	fs := []burnFile{{path: main, id: "main"}}
	if sub := antigravitySubagentFiles(main); len(sub) > 0 {
		return append(fs, sub...)
	}
	dir := strings.TrimSuffix(main, ".jsonl") + string(filepath.Separator) + "subagents"
	ents, _ := os.ReadDir(dir)
	seen := map[string]bool{}
	for _, e := range ents {
		// a compressed one is the same transcript, listed under its .jsonl name
		stem, _, ok := transcriptName(e.Name())
		if ok && strings.HasPrefix(stem, "agent-") && !seen[stem] {
			seen[stem] = true
			fs = append(fs, burnFile{path: filepath.Join(dir, stem+transcriptExt), id: strings.TrimPrefix(stem, "agent-")})
		}
	}
	return fs
}

// unread says whether the tree has something to read in a file: the one
// question update and behind ask, so that what update is done with is never
// what behind waits for. A .jsonl.gz is done with once it was read to its end
// or refused, whatever its offset says.
func (t *burnTree) unread(f burnFile) (size int64, ok bool) {
	fi, err := statTranscript(f.path)
	if err != nil || !fi.Info.Mode().IsRegular() {
		return 0, false // nothing openTranscriptFile would open
	}
	packed, m := fi.Info.Size(), t.Gz[f.id]
	if m.accepted(fi.Gz, packed) || m.refused(fi.Gz, packed) {
		return 0, false
	}
	return fi.Size, fi.Size != t.Offsets[f.id]
}

// markGz keeps what was found of a file's .jsonl.gz.
func (t *burnTree) markGz(id string, m gzMark) {
	if m == (gzMark{}) {
		delete(t.Gz, id)
		return
	}
	if t.Gz == nil {
		t.Gz = map[string]gzMark{}
	}
	t.Gz[id] = m
}

// update reads what is new in the files since the last time. It returns
// whether anything changed.
func (t *burnTree) update(files []burnFile, prices []burnPrice) bool {
	changed := false
	for _, f := range files {
		if t.bounded && t.budget < 0 {
			break
		}
		size, ok := t.unread(f)
		if !ok {
			continue
		}
		if size < t.Offsets[f.id] {
			t.Offsets[f.id] = 0
		}
		if t.read(f, prices) {
			changed = true
		}
	}
	return changed
}

func (t *burnTree) agent(f burnFile) *burnAgent {
	a := t.Agents[f.id]
	if a == nil {
		a = &burnAgent{Kind: "main"}
		t.Agents[f.id] = a
	}
	if !a.metaSet && f.id != "main" {
		a.metaSet = true
		if f.kind != "" {
			a.Kind, a.Desc, a.Depth = f.kind, f.desc, f.depth
			return a
		}
		var m burnMeta
		if b, err := os.ReadFile(strings.TrimSuffix(f.path, ".jsonl") + ".meta.json"); err == nil && json.Unmarshal(b, &m) == nil { // #nosec G304 -- beside the transcript Claude Code gave us
			a.Kind, a.Desc, a.Depth = m.AgentType, m.Description, m.SpawnDepth
			if m.IsFork {
				a.Kind = "fork"
			}
		} else {
			a.Kind = "agent"
		}
	}
	return a
}

var burnUsageMark = []byte(`"usage"`)

// read parses one file from its offset; the first line of a Claude message
// id wins, the last line of an Antigravity step. It returns whether the tree
// changed, which a refusal does: it is remembered.
func (t *burnTree) read(f burnFile, prices []burnPrice) bool {
	fh, err := openTranscriptFile(f.path)
	if err != nil {
		return false
	}
	defer func() { _ = fh.Close() }()
	var mark gzMark
	if err := fh.verify(); err != nil {
		if !mark.refuse(err) {
			return false
		}
		t.markGz(f.id, mark)
		return true
	}
	size := fh.Size
	off := t.Offsets[f.id]
	if off > size {
		return false
	}
	a := t.agent(f)
	br := bufio.NewReaderSize(io.NewSectionReader(fh, off, size-off), 256<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			off += int64(len(line))
			t.budget -= int64(len(line))
			t.add(f.id, a, line, prices)
			if t.bounded && t.budget < 0 {
				break
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				mark.accept(fh.transcriptInfo)
			}
			break
		}
	}
	t.Offsets[f.id] = off
	t.markGz(f.id, mark)
	return true
}

// add counts one transcript line (Claude Code rawLine or Antigravity PLANNER_RESPONSE).
func (t *burnTree) add(fileID string, a *burnAgent, line []byte, prices []burnPrice) {
	if bytes.Contains(line, burnUsageMark) {
		var l rawLine
		if json.Unmarshal(line, &l) == nil && l.Type == "assistant" && l.Message != nil && l.Message.Usage != nil && l.Message.ID != "" {
			m, u := l.Message, l.Message.Usage
			model := cleanModel(m.Model)
			if model == "" || strings.HasPrefix(model, "<") || t.Seen[m.ID] {
				return
			}
			t.Seen[m.ID] = true
			cw5, cw1 := u.CacheCreation, int64(0)
			if cc := u.CC; cc != nil && cc.E5m+cc.E1h > 0 {
				cw5, cw1 = cc.E5m, cc.E1h
				if rest := u.CacheCreation - cc.E5m - cc.E1h; rest > 0 {
					cw5 += rest
				}
			}
			p := t.price(prices, model)
			inUSD, outUSD, cw5USD, cw1USD, cr := p.costParts(model, u.Input, u.Output, cw5, cw1, u.CacheRead)
			cost := inUSD + outUSD + cw5USD + cw1USD + cr
			ctx := u.Input + u.CacheRead + u.CacheCreation
			t.recordBurn(a, model, ctx, cost, cr, parseTS(l.Timestamp))
			return
		}
	}
	if !isAntigravityTranscriptLine(line) {
		return
	}
	var agy agyTranscriptLine
	if json.Unmarshal(line, &agy) != nil || agy.Type != "PLANNER_RESPONSE" {
		return
	}
	model := cleanModel(agy.Model)
	outTok := agy.out()
	if model == "" || strings.HasPrefix(model, "<") || agy.InputTokens+outTok+agy.CacheReadTokens == 0 {
		return
	}
	id := fmt.Sprintf("%s:agy-step-%d", fileID, agy.StepIndex)
	p := t.price(prices, model)
	inUSD, outUSD, _, _, cr := p.costParts(model, agy.InputTokens, outTok, 0, 0, agy.CacheReadTokens)
	cost := inUSD + outUSD + cr
	ctx := agy.InputTokens + agy.CacheReadTokens
	ts := parseTS(agy.CreatedAt)
	if t.AgySteps == nil {
		t.AgySteps = map[string]burnStep{}
	}
	if prev, ok := t.AgySteps[id]; ok {
		// A rewritten step: take out what it was counted at, count it anew.
		a.Calls--
		a.CtxSum -= prev.Ctx
		a.Cost -= prev.Cost
		a.CostCR -= prev.CR
		if prev.TS > 0 {
			t.Minutes[prev.TS/60000] -= prev.Cost
		}
	} else if t.Seen[id] {
		return // counted before steps were kept, at a cost that is gone
	}
	t.Seen[id] = true
	t.AgySteps[id] = burnStep{Ctx: ctx, Cost: cost, CR: cr, TS: ts}
	t.recordBurn(a, model, ctx, cost, cr, ts)
}

// price is burnGuardPrice, noting the models whose price was assumed or unpriced.
func (t *burnTree) price(prices []burnPrice, model string) burnPrice {
	p, basis := burnGuardPrice(prices, model)
	switch basis {
	case burnFamily, burnBlind:
		if t.Assumed == nil {
			t.Assumed = map[string]string{}
		}
		t.Assumed[model] = p.Model
	case burnUnpriced:
		_, _, _, deleted := burnPriceLookup(prices, model)
		if deleted || !strength.IsFreeModel(model) {
			if t.Unpriced == nil {
				t.Unpriced = map[string]bool{}
			}
			t.Unpriced[model] = true
		}
	}
	return p
}

func (t *burnTree) recordBurn(a *burnAgent, model string, ctx int64, cost, cr float64, ts int64) {
	a.Calls++
	a.CtxSum += ctx
	a.CtxMax = max(a.CtxMax, ctx)
	a.Cost += cost
	a.CostCR += cr
	a.Model = model
	if ts > 0 {
		if a.First == 0 || ts < a.First {
			a.First = ts
		}
		a.Last = max(a.Last, ts)
		t.Minutes[ts/60000] += cost
	}
}

// burnTotals are the sums over the tree.
type burnTotals struct {
	Agents, Calls int // Agents: without the main session
	Cost, CostCR  float64
	CtxSum        int64
	First, Last   int64
}

func (t *burnTree) totals() burnTotals {
	var s burnTotals
	for id, a := range t.Agents {
		if id != "main" {
			s.Agents++
		}
		s.Calls += a.Calls
		s.Cost += a.Cost
		s.CostCR += a.CostCR
		s.CtxSum += a.CtxSum
		if a.First > 0 && (s.First == 0 || a.First < s.First) {
			s.First = a.First
		}
		s.Last = max(s.Last, a.Last)
	}
	return s
}

func (s burnTotals) avgCtx() int64 {
	if s.Calls == 0 {
		return 0
	}
	return s.CtxSum / int64(s.Calls)
}

func (s burnTotals) minutes() float64 { return float64(s.Last-s.First) / 60000 }

// perHour is the average rate over the whole run (0 when it is too short).
func (s burnTotals) perHour() float64 {
	if m := s.minutes(); m >= 1 {
		return s.Cost / m * 60
	}
	return 0
}

// recentRate is $/h over the 10 minutes up to now, from the per-minute costs.
func (t *burnTree) recentRate(now time.Time) float64 {
	cur := now.Unix() / 60
	var sum float64
	for m, c := range t.Minutes {
		if m > cur-10 && m <= cur {
			sum += c
		}
	}
	return sum * 6
}

// currentTranscript is the transcript burn reports on: --session (an id or
// a path), the session this shell belongs to, the one the hooks recorded for
// this directory, else the newest transcript for it across all local harnesses.
func (c *cli) currentTranscript(session, cwd string) (string, error) {
	pick := func(s string) string {
		if dbPath, sid, ok := parseOpenCodeSessionRef(s); ok {
			if openCodeSessionExists(dbPath, sid) {
				return s
			}
			return ""
		}
		if _, _, ok := transcriptName(s); ok {
			s = logicalTranscript(s)
			if _, err := statTranscript(s); err == nil { // #nosec G703 -- the user named the transcript
				return s
			}
			return ""
		}
		if strings.HasSuffix(s, ".json") {
			if fi, err := os.Lstat(s); err == nil && fi.Mode().IsRegular() { // #nosec G703 -- the user named the transcript
				return s
			}
			return ""
		}
		return transcriptOfSession(s)
	}
	if session != "" {
		if p := pick(session); p != "" {
			return p, nil
		}
		return "", fmt.Errorf("no transcript for session %s (searched Claude Code, Antigravity, Codex, OpenCode, and Gemini CLI)", session)
	}
	if p := pick(os.Getenv("WAYPOINT_TRANSCRIPT")); os.Getenv("WAYPOINT_TRANSCRIPT") != "" && p != "" {
		return p, nil
	}
	for _, env := range []string{"WAYPOINT_SESSION", "ANTIGRAVITY_CONVERSATION_ID", "GEMINI_SESSION_ID", "CODEX_THREAD_ID", "OPENCODE_SESSION_ID"} {
		if s := os.Getenv(env); s != "" {
			if p := transcriptOfSession(s); p != "" {
				return p, nil
			}
		}
	}
	if envID, _ := harness.DetectEnvSessionID(os.Getenv); envID != "" {
		if p := transcriptOfSession(envID); p != "" {
			return p, nil
		}
	}
	for d := filepath.Clean(cwd); ; d = filepath.Dir(d) {
		for _, cs := range c.state.sessionsAt(d) {
			if p := transcriptOfSession(cs.Session); p != "" {
				return p, nil
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	if best := newestHarnessSessionAtCwd(cwd); best != "" {
		return best, nil
	}
	return "", errors.New("no session transcript found for this directory across local harnesses; pass --session ID")
}

type burnRow struct {
	ID    string  `json:"id"`
	Kind  string  `json:"kind"`
	Desc  string  `json:"description,omitempty"`
	Depth int     `json:"depth"`
	Model string  `json:"model"`
	Calls int     `json:"calls"`
	Avg   int64   `json:"avg_context"`
	Max   int64   `json:"max_context"`
	Cost  float64 `json:"cost"`
}

type burnReport struct {
	Transcript string    `json:"transcript"`
	Agents     []burnRow `json:"agents"`
	Calls      int       `json:"calls"`
	AvgContext int64     `json:"avg_context"`
	Cost       float64   `json:"cost"`
	Minutes    float64   `json:"minutes"`
	PerHour    float64   `json:"per_hour"`
	// AssumedPrices are the model ids of no listed price, each with the
	// row it was counted at ("claude-opus-4-1 as claude-opus-4-8").
	AssumedPrices []string `json:"assumed_prices,omitempty"`
	// UnpricedModels are the model ids with no listed or fallback price, left
	// out of dollar totals.
	UnpricedModels []string `json:"unpriced_models,omitempty"`
}

func cmdBurn(c *cli, args []string) error {
	fs := c.flags()
	session := fs.String("session", "", "the `ID` of the session (or the path of its transcript)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	path, err := c.currentTranscript(*session, cwd)
	if err != nil {
		return err
	}
	tree := newBurnTree()
	prices := c.loadBurnPrices(true)
	if dbPath, sid, ok := parseOpenCodeSessionRef(path); ok {
		if err := tree.readOpenCodeSession(dbPath, sid, prices); err != nil {
			return err
		}
	} else if h := harnessOfTranscriptPath(path); h == "codex" || h == "gemini-cli" || h == "opencode" {
		if err := tree.readHarnessSessionFile(path, h, prices); err != nil {
			return err
		}
	} else {
		tree.update(burnFiles(path), prices)
	}
	rep := tree.report(path)
	if c.asJSON {
		b, _ := json.Marshal(rep)
		return c.emit(b, func() string { return "" })
	}
	c.println(rep.text())
	return nil
}

func (t *burnTree) report(path string) burnReport {
	r := burnReport{Transcript: path}
	for id, a := range t.Agents {
		r.Agents = append(r.Agents, burnRow{ID: id, Kind: a.Kind, Desc: a.Desc, Depth: a.Depth, Model: a.Model, Calls: a.Calls, Avg: a.avgCtx(), Max: a.CtxMax, Cost: a.Cost})
	}
	sort.Slice(r.Agents, func(i, j int) bool {
		if r.Agents[i].Cost != r.Agents[j].Cost {
			return r.Agents[i].Cost > r.Agents[j].Cost
		}
		return r.Agents[i].ID < r.Agents[j].ID
	})
	s := t.totals()
	r.Calls, r.AvgContext, r.Cost, r.Minutes, r.PerHour = s.Calls, s.avgCtx(), s.Cost, s.minutes(), s.perHour()
	for m, as := range t.Assumed {
		r.AssumedPrices = append(r.AssumedPrices, m+" as "+as)
	}
	sort.Strings(r.AssumedPrices)
	for m := range t.Unpriced {
		r.UnpricedModels = append(r.UnpricedModels, m)
	}
	sort.Strings(r.UnpricedModels)
	return r
}

func (r burnReport) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-26s %-14s %6s %8s %8s %9s\n", "AGENT", "MODEL", "CALLS", "AVG CTX", "MAX CTX", "$")
	for _, a := range r.Agents {
		kind := a.Kind
		if a.Depth > 0 {
			kind += fmt.Sprintf("@d%d", a.Depth)
		}
		fmt.Fprintf(&b, "%-26s %-14s %6d %8s %8s %9.2f\n", truncRunes(kind, 26), truncRunes(strings.TrimPrefix(a.Model, "claude-"), 14), a.Calls, kTokens(a.Avg), kTokens(a.Max), a.Cost)
	}
	rate := "-"
	if r.PerHour > 0 {
		rate = fmt.Sprintf("$%.0f/h", r.PerHour)
	}
	fmt.Fprintf(&b, "TOTAL: %d agents, %d calls, avg context %s, $%.2f in %.0f min (%s)", max(len(r.Agents)-1, 0), r.Calls, kTokens(r.AvgContext), r.Cost, r.Minutes, rate)
	if len(r.AssumedPrices) > 0 {
		fmt.Fprintf(&b, "\nno price is listed for %s: counted at the dearest row of its family, else of its vendor", strings.Join(r.AssumedPrices, ", "))
	}
	if len(r.UnpricedModels) > 0 {
		fmt.Fprintf(&b, "\nno price is listed for %s: left out of dollar totals", strings.Join(r.UnpricedModels, ", "))
	}
	return b.String()
}

// kTokens writes a token count as 283k.
func kTokens(n int64) string {
	if n < 1000 {
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("%dk", (n+500)/1000)
}

// burnHookBudget is how many bytes of transcript one hook call may read, so
// a session with 100 MB behind it catches up over a few calls and never
// runs into the hook's timeout.
var burnHookBudget int64 = 8 << 20

// behind says whether some file has more to read than the tree has.
func (t *burnTree) behind(files []burnFile) bool {
	for _, f := range files {
		if size, ok := t.unread(f); ok && size > t.Offsets[f.id] {
			return true
		}
	}
	return false
}

const (
	burnAlertDefault = 100.0
	burnAlertRepeat  = 30 * time.Minute
)

// burnAlertLimit is the $/h line (WP_BURN_ALERT_PER_HOUR); 0 turns the alert off.
func burnAlertLimit() float64 {
	if v := strings.TrimSpace(os.Getenv("WP_BURN_ALERT_PER_HOUR")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			return f
		}
	}
	return burnAlertDefault
}

// burnNow is the clock of the hook (a test swaps it).
var burnNow = time.Now

// burnState is what the hook keeps per session, in <config>/burn/<id>.json.
type burnState struct {
	Tree           *burnTree `json:"tree"`
	TranscriptPath string    `json:"transcript_path,omitempty"` // logical transcript path across any CLAUDE_CONFIG_DIR / harness
	AlertRate      float64   `json:"alert_rate,omitempty"`      // $/h at the last alert
	AlertAt        time.Time `json:"alert_at,omitzero"`
	// A fan-out package's session (WP-148): told to hand off at its budget,
	// stopped at 1.5 times it.
	BudgetSaid    bool `json:"budget_said,omitempty"`
	BudgetStopped bool `json:"budget_stopped,omitempty"`
	// Guard: the live quota guard's counts (WP-932).
	Guard *guardLocal `json:"guard,omitempty"`
	// Crons: prompts scheduled by CronCreate / ScheduleWakeup in this session
	// (stored outside Guard so recording a cron before the first transcript
	// read never initializes Guard.LastCost prematurely).
	Crons []guardCron `json:"crons,omitempty"`
}

var reSafeID = lazyre.New(`^[A-Za-z0-9._-]{1,128}$`)

func (c *cli) burnPath(session string) string {
	if c.dir == "" || !reSafeID.MatchString(session) {
		return ""
	}
	return filepath.Join(c.dir, "burn", session+".json")
}

// quotaStateLockWait is how long burn and guard state locks wait before giving up;
// tests lower it when exercising lock-timeout fallback paths.
var quotaStateLockWait = 5 * time.Second

// withBurnState runs change on the session's burn state under a lock, and
// saves it when change says so.
func (c *cli) withBurnState(session string, change func(*burnState) bool) {
	path := c.burnPath(session)
	if path == "" {
		return
	}
	unlock, err := lockFileWithin(path+".lock", quotaStateLockWait)
	if err != nil {
		return
	}
	defer unlock()
	st := &burnState{}
	_ = readJSON(path, st)
	if st.Tree == nil {
		st.Tree = newBurnTree()
	}
	// Prompt outcomes a prompt hook left while this lock was held go in
	// first, so change sees the state those prompts made.
	drained, deferred := pendingGuardPrompts(path)
	if len(drained) > 0 {
		policy, hold := c.guardNow(burnNow())
		applyGuardDeferred(st, deferred, policy, hold)
	}
	if change(st) || len(drained) > 0 {
		b, err := json.Marshal(st)
		if err != nil {
			return
		}
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		tmp := path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil && os.Rename(tmp, path) == nil {
			for _, f := range drained {
				_ = os.Remove(f)
			}
		}
	}
}

// burnHookOpts configures evalHookBurnOpts for a harness's PostToolUse path.
type burnHookOpts struct {
	bundle          bool
	extraContextLen int
}

// evalHookBurn evaluates one PostToolUse event for burn-rate alerts, CI lint
// feedback, /wp btw/exe notes, wp ship turn-end checks, and active-session
// bundled messages/decisions (WP-1869), returning a canonical Reply, an
// optional postWrite callback for background cleanup, and an optional ack
// callback that MUST run only after the reply is emitted.
func evalHookBurn(c *cli, in hookEventInput) (harness.Reply, func(), func()) {
	return evalHookBurnOpts(c, in, burnHookOpts{bundle: true})
}

func evalHookBurnOpts(c *cli, in hookEventInput, opts burnHookOpts) (harness.Reply, func(), func()) {
	burn, stop := c.burnText(&in)
	if stop != "" {
		post := func() {
			// endBackgroundSession runs `claude stop`; another harness's
			// session can't be ended that way, but its package still ends.
			if in.Harness == "" || in.Harness == "claude" {
				endBackgroundSession(in.SessionID)
			}
			fanoutEnded("budget", in.TranscriptPath, c.sessionCost(in.SessionID))
		}
		return harness.Reply{Event: harness.EventPostToolUse, RawEvent: in.RawEvent, StopTurn: true, StopReason: stop}, post, nil
	}
	text := strings.TrimSpace(c.hookCILint(&in) + "\n" + burn)
	if in.AgentID == "" {
		text = strings.TrimSpace(text + "\n\n" + c.takeNotes(in.SessionID, in.TranscriptPath))
	}
	shipHandled := false
	if in.AgentID == "" && in.ToolName == "Bash" && isShipCall(bashCommand(in.ToolInput)) {
		if id := bashBackground(in.ToolResponse); id != "" {
			c.noteShipBackground(in.SessionID, id)
		} else if text == "" {
			stopBytes, more := c.shipStop(in, "")
			if stopBytes != nil {
				var sr struct {
					StopReason string `json:"stopReason"`
				}
				_ = json.Unmarshal(stopBytes, &sr)
				return harness.Reply{Event: harness.EventPostToolUse, RawEvent: in.RawEvent, StopTurn: true, StopReason: sr.StopReason}, nil, nil
			}
			if more != "" {
				text = more
				shipHandled = true
			}
		}
	} else if in.AgentID == "" {
		c.dropUnusedShipEnd(in.SessionID)
	}
	var ack func()
	if opts.bundle && in.AgentID == "" && !shipHandled {
		if in.HookEventName == "" {
			in.HookEventName = harness.EventPostToolUse
		}
		existingLen := opts.extraContextLen + len(text)
		if opts.extraContextLen > 0 && len(text) > 0 {
			existingLen += 2
		}
		var bundled string
		bundled, ack = evalHookBundle(c, in, existingLen)
		if bundled != "" {
			text = joinParts(text, bundled)
		}
	}
	if text != "" {
		return harness.Reply{Event: harness.EventPostToolUse, RawEvent: in.RawEvent, Context: text}, nil, ack
	}
	return harness.Reply{}, nil, nil
}

// hookClaudeBurn is the PostToolUse hook: never blocks, emits burn/lint/notes/
// bundled messages and acks bundled delivery only after stdout write succeeds.
func hookClaudeBurn(c *cli, stdin io.Reader, stdout io.Writer) {
	var in hookEventInput
	if json.NewDecoder(io.LimitReader(stdin, 4<<20)).Decode(&in) != nil {
		return
	}
	rep, post, ack := evalHookBurn(c, in)
	if writeClaudeReply(stdout, rep) && ack != nil {
		ack()
	}
	if post != nil {
		post()
	}
}

// burnText is the burn meter's part of the hook: "" unless the tree burns
// fast, or a fan-out package's session reached its budget; stop, when it
// must stop now.
//
// Every harness runs it: the meter prices what it can read of the transcript
// (Claude Code's and Antigravity's), and the quota guard's hold and hours
// rules and the .live file for its pulse need no prices.
// burnHookTarget resolves the root transcript path and burnFile list for a live
// PostToolUse hook. On Antigravity subagent tool calls, hook_dispatch.go rewrites
// in.SessionID to the root conversation and sets in.AgentID to the subagent ID
// while leaving in.TranscriptPath pointing to the subagent's own transcript;
// passing that path as burnFiles("main") would overwrite Agents["main"] and
// Offsets["main"] in burn/<root>.json and double-count the subagent.
func burnHookTarget(in *hookEventInput, savedPath string) (logicalMain string, files []burnFile) {
	if brainDir, convID, ok := antigravityConvOfPath(in.TranscriptPath); ok && in.SessionID != "" {
		if convID == in.SessionID || (strings.HasPrefix(in.SessionID, "agy-") && convID == strings.TrimPrefix(in.SessionID, "agy-")) {
			return logicalTranscript(in.TranscriptPath), burnFiles(in.TranscriptPath)
		}
		candidates := []string{in.SessionID}
		if trimmed, hasPrefix := strings.CutPrefix(in.SessionID, "agy-"); hasPrefix && trimmed != "" {
			candidates = append(candidates, trimmed)
		}
		rootPath := ""
		var fallback string
		for _, cand := range candidates {
			if !reSafeID.MatchString(cand) || cand == "." || cand == ".." {
				continue
			}
			logsDir := filepath.Join(brainDir, cand, ".system_generated", "logs")
			for _, name := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
				p := filepath.Join(logsDir, name)
				if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() { // #nosec G703 -- cand validated by reSafeID
					if fi.Size() > 0 {
						rootPath = p
						break
					}
					if fallback == "" {
						fallback = p
					}
				}
			}
			if rootPath != "" {
				break
			}
		}
		if rootPath == "" {
			rootPath = fallback
		}
		if rootPath == "" && savedPath != "" {
			if _, savedID, ok := antigravityConvOfPath(savedPath); ok {
				for _, cand := range candidates {
					if savedID == cand {
						rootPath = savedPath
						break
					}
				}
			}
		}
		subID := cmpStr(in.AgentID, convID)
		if rootPath != "" {
			files = burnFiles(rootPath)
			seen := make(map[string]bool, len(files))
			for _, f := range files {
				seen[f.id] = true
			}
			if !seen[subID] {
				files = append(files, burnFile{path: in.TranscriptPath, id: subID, kind: "subagent", depth: 1})
				seen[subID] = true
			}
			for _, sf := range antigravitySubagentFiles(in.TranscriptPath) {
				if !seen[sf.id] {
					files = append(files, sf)
					seen[sf.id] = true
				}
			}
			return logicalTranscript(rootPath), files
		}
		// Root transcript does not exist on disk yet: count the subagent under
		// its own agent ID (never "main") and leave st.TranscriptPath untouched.
		files = []burnFile{{path: in.TranscriptPath, id: subID, kind: "subagent", depth: 1}}
		seen := map[string]bool{subID: true}
		for _, sf := range antigravitySubagentFiles(in.TranscriptPath) {
			if !seen[sf.id] {
				files = append(files, sf)
				seen[sf.id] = true
			}
		}
		return "", files
	}
	return logicalTranscript(in.TranscriptPath), burnFiles(in.TranscriptPath)
}

func (c *cli) burnText(in *hookEventInput) (text, stop string) {
	quiet := os.Getenv("WAYPOINT_NO_BURN") != ""
	if in.SessionID == "" {
		return "", ""
	}
	if !filepath.IsAbs(in.TranscriptPath) {
		if in.ToolName == "CronCreate" || in.ToolName == "ScheduleWakeup" || in.ToolName == "CronDelete" {
			c.withBurnState(in.SessionID, func(st *burnState) bool {
				return guardNoteScheduledTool(in, st, burnNow())
			})
		}
		return "", ""
	}
	prices := c.loadBurnPrices(false)
	c.withBurnState(in.SessionID, func(st *burnState) bool {
		logicalPath, files := burnHookTarget(in, st.TranscriptPath)
		pathChanged := false
		if logicalPath != "" && st.TranscriptPath != logicalPath {
			st.TranscriptPath = logicalPath
			pathChanged = true
		}
		schedChanged := guardNoteScheduledTool(in, st, burnNow())
		st.Tree.bounded, st.Tree.budget = true, burnHookBudget
		changed := st.Tree.update(files, prices)
		st.Tree.bounded = false
		if st.Tree.behind(files) {
			return changed || schedChanged || pathChanged
		}
		var mutated bool
		if !quiet {
			text, mutated = st.decide(burnNow())
		}
		said, halt, budgetChanged := fanoutBudgetLine(st, st.Tree.totals().Cost)
		if said != "" {
			text = strings.TrimSpace(text + "\n" + said)
		}
		stop = halt
		guardText, guardStop, guardChanged := c.guardBurn(in, st, prices)
		if stop == "" {
			stop = guardStop
		} else if guardStop != "" {
			guardText = strings.TrimSpace(guardText + "\n" + guardStop)
		}
		text = strings.TrimSpace(text + "\n" + guardText)
		return changed || schedChanged || mutated || budgetChanged || guardChanged || pathChanged
	})
	return text, stop
}

// sessionCost is what the burn hook last counted for a session.
func (c *cli) sessionCost(session string) float64 {
	path := c.burnPath(session)
	var st burnState
	if path == "" || readJSON(path, &st) != nil || st.Tree == nil {
		return 0
	}
	return st.Tree.totals().Cost
}

// decide says what the hook adds to the context: nothing, unless the last 10
// minutes run above the alert line. It speaks once, then again only when the
// rate has doubled since the last alert or 30 minutes later while still above
// the line. The bool: whether the state changed.
func (st *burnState) decide(now time.Time) (string, bool) {
	limit := burnAlertLimit()
	rate := st.Tree.recentRate(now)
	if limit <= 0 || rate <= limit {
		if st.AlertRate != 0 && rate < limit/2 {
			st.AlertRate, st.AlertAt = 0, time.Time{}
			return "", true
		}
		return "", false
	}
	if st.AlertRate != 0 && rate < 2*st.AlertRate && now.Sub(st.AlertAt) < burnAlertRepeat {
		return "", false
	}
	st.AlertRate, st.AlertAt = rate, now
	s := st.Tree.totals()
	who := "this session is"
	if s.Agents > 0 {
		who = fmt.Sprintf("this session and %d agents are", s.Agents)
	}
	return fmt.Sprintf("Unusual spend: %s running at $%.0f/h (avg context %s). If that's not intended, stop or narrow the agents; `wp report usage --session` shows which.", who, rate, kTokens(s.avgCtx())), true
}
