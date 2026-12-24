package main

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/db"
)

func TestBurnPriceForTopModels(t *testing.T) {
	for _, model := range []string{"fable", "claude-fable-5-2", "claude-fable-5-2-20261101", "anthropic/claude-fable-5-2", "mythos", "claude-mythos-5-2"} {
		p, known := burnPriceKnown(nil, model)
		if !known || p.Input != 8 || p.Output != 40 || p.CacheWrite5m != 10 || p.CacheWrite1h != 16 || p.CacheRead != 0.2 {
			t.Errorf("burnPriceKnown(nil, %q) = %+v (known=%v), want Fable 5.2 price (8/40/10/16/0.2)", model, p, known)
		}
	}
	for _, model := range []string{"claude-fable-5-1", "claude-mythos-5-1"} {
		p, known := burnPriceKnown(nil, model)
		if !known || p.Input != 10 || p.Output != 50 || p.CacheWrite5m != 12.5 || p.CacheWrite1h != 20 || p.CacheRead != 0.25 {
			t.Errorf("burnPriceKnown(nil, %q) = %+v (known=%v), want 5.1 price", model, p, known)
		}
	}
	if p, known := burnPriceKnown(nil, "claude-fable-5"); !known || p.Input != 10 || p.Output != 50 || p.CacheWrite5m != 12.5 || p.CacheWrite1h != 20 || p.CacheRead != 1 {
		t.Errorf("burnPriceKnown(nil, claude-fable-5) = %+v (known=%v), want 5.0 price", p, known)
	}
	if p, known := burnPriceKnown(nil, "claude-opus-5-5"); !known || p.Output != 20 || p.CacheRead != 0.2 {
		t.Errorf("opus fallback: %+v (known=%v)", p, known)
	}
	if p, known := burnPriceKnown(nil, "claude-sonnet-5-5"); !known || p.Output != 10 || p.CacheRead != 0.1 {
		t.Errorf("sonnet fallback: %+v (known=%v), want output=10 cache_read=0.1", p, known)
	}
	if p, known := burnPriceKnown(nil, "claude/haiku"); !known || p.Model != "claude-haiku-5-5" || p.Output != 0.5 {
		t.Errorf("haiku alias fallback: %+v (known=%v)", p, known)
	}
	// Unknown and unranked models must remain unpriced ($0), matching
	// core.priceBook.find: never defaulting to Fable and never matching Gemini
	// "flash". Known-family new/unlisted versions inherit their closest prior
	// same-family row (WP-2677).
	for _, model := range []string{
		"some-future-model",
		"deepseek-v4.1-flash",
		"opencode/deepseek-v4.1-flash",
		"llama-4-scout-high",
		"",
	} {
		if p, known := burnPriceKnown(nil, model); known || p != (burnPrice{}) {
			t.Errorf("burnPriceKnown(nil, %q) = %+v (known=%v), want zero unpriced", model, p, known)
		}
	}
	for _, tc := range []struct {
		model, wantRow string
		wantOut        float64
	}{
		{"claude-opus-5-6", "claude-opus-5-5", 20},
		{"claude-opus-6", "claude-opus-5-5", 20},
		{"claude-sonnet-5-6", "claude-sonnet-5-5", 10},
		{"claude-haiku-5-6", "claude-haiku-5-5", 0.5},
		{"claude-haiku-5-1", "claude-haiku-4-5", 5},
		{"claude-3-5-haiku-20241022", "claude-haiku-4-5", 5},
		{"claude-mythos-5", "claude-mythos-5-1", 50},
		{"claude-opus-4-1-20250805", "claude-opus-4-5", 25},
	} {
		if p, exact, known := burnPriceMatch(nil, tc.model); !known || exact || p.Model != tc.wantRow || p.Output != tc.wantOut {
			t.Errorf("burnPriceMatch(nil, %q) = (%+v, exact=%v, known=%v), want row=%q out=%v exact=false",
				tc.model, p, exact, known, tc.wantRow, tc.wantOut)
		}
	}
	// Mixed-case table rows, empty Model entries, and zero-priced overrides.
	table := []burnPrice{
		{Model: "", Input: 99, Output: 99},
		{Model: "Claude-Fable-5", Input: 1, Output: 2},
		{Model: "Claude-Fable-5-2", Input: 3, Output: 4},
		{Model: "claude-opus-5-5", Input: 0, Output: 0},
	}
	if p, known := burnPriceKnown(table, "claude-fable-5-2-20261101"); !known || p.Input != 3 {
		t.Errorf("mixed-case fetched row wins by longest prefix: %+v (known=%v)", p, known)
	}
	if _, known := burnPriceKnown(table, "claude-opus-5-5"); known {
		t.Error("zero-priced table override must mark model unpriced")
	}
	// A fallback row naming the model beats a shorter one fetched (#10488),
	// and a fetched row beats the fallback of the same id.
	short := []burnPrice{{Model: "claude-opus-5", Input: 5, Output: 25}, {Model: "claude-sonnet-5-5", Input: 7, Output: 8}}
	for _, model := range []string{"claude-opus-5-5-20260401", "anthropic/claude-opus-5-5"} {
		if p, known := burnPriceKnown(short, model); !known || p.Model != "claude-opus-5-5" {
			t.Errorf("burnPriceKnown(%q) = %+v (known=%v), want the claude-opus-5-5 row", model, p, known)
		}
	}
	if p, _ := burnPriceKnown(short, "claude-sonnet-5-5"); p.Input != 7 {
		t.Errorf("fetched row must win a tie: %+v", p)
	}
	for alias, id := range burnFallbackAliases() {
		if p := burnFallbackByID(id); p.Input == 0 && p.Output == 0 {
			t.Errorf("burnFallbackAliases[%q] references missing fallback id %q", alias, id)
		}
	}
}

func TestGuardUnusualModelFable(t *testing.T) {
	usual := []string{"claude-opus-5-5"}
	if !guardUnusualModel("claude-fable-5-2", usual, nil) {
		t.Error("fable over opus-only automation should be unusual")
	}
	if guardUnusualModel("claude-sonnet-5-5", usual, nil) {
		t.Error("a cheaper model is never unusual")
	}
}

// The unusual-model rule decides from the same prices the burn tree counts
// at. Each row is main's decision before WP-2454 split listed prices from
// assumed ones: an unlisted id is priced by family, never skipped (audits
// 4740.2, 4792.1), and an unpriced usual model is the dearest, never free
// (4702.7, 4792.2).
func TestGuardUnusualModelUnlisted(t *testing.T) {
	for _, tc := range []struct {
		model, usual string
		want         bool
	}{
		// Unlisted candidates of a known family.
		{"claude-opus-6", "claude-sonnet-5-5", true},
		{"claude-opus-4-1-20250805", "claude-sonnet-5-5", true},
		{"openrouter/anthropic/claude-opus-6", "claude-sonnet-5-5", true},
		{"claude-3-5-haiku-20241022", "claude-sonnet-5-5", false},
		{"gemini-5-hydrogen", "claude-sonnet-5-5", true},
		{"gemini-2.0-flash", "claude-sonnet-5-5", false},
		// A new or old version of a family automation uses isn't proven dearer.
		{"claude-opus-6", "claude-opus-5-5", false},
		{"claude-sonnet-4-20250514", "claude-sonnet-5-5", false},
		{"claude-3-5-haiku-20241022", "claude-haiku-5-5", false},
		// Candidates of no family or no vendor: a guess can't stop a session.
		{"claude-newname-6-0", "claude-sonnet-5-5", false},
		{"some-future-model", "claude-haiku-5-5", false},
		// Unlisted usual models of a known family.
		{"claude-fable-5-2", "claude-sonnet-4-20250514", true},
		{"claude-haiku-5-5", "claude-sonnet-4-20250514", false},
		{"claude-haiku-5-5", "gemini-3-pro", false},
		// Usual models of no known price: nothing is proven dearer.
		{"claude-haiku-5-5", "some-future-model", false},
		{"claude-sonnet-5-5", "some-future-model", false},
		{"claude-fable-5-2", "some-future-model", false},
		{"claude-fable-5-2", "claude-newname-6-0", false},
	} {
		if got := guardUnusualModel(tc.model, []string{tc.usual}, nil); got != tc.want {
			t.Errorf("guardUnusualModel(%q, usual %q) = %v, want %v", tc.model, tc.usual, got, tc.want)
		}
	}
	if guardUnusualModel("claude-fable-5-2", []string{"claude-opus-5-5", "some-future-model"}, nil) {
		t.Error("one unpriced usual model among priced ones is still not free")
	}
	table := []burnPrice{{Model: "some-future", Output: 99}, {Model: "free-model"}}
	if !guardUnusualModel("some-future-model", []string{"claude-opus-5-5"}, table) {
		t.Error("a fetched price above the usual models makes it unusual")
	}
	if !guardUnusualModel("claude-haiku-5-5", []string{"free-model"}, table) {
		t.Error("a usual model listed at zero is free, so a paid one is dearer")
	}
}

// The unusual-model rule acts on what the burn tree counts: a session on an
// unlisted Opus, over Sonnet-only automation, is told and then stopped.
func TestGuardModelRuleCountsUnlistedModel(t *testing.T) {
	for _, tc := range []struct {
		model, usual string
		stopped      bool
	}{
		{"claude-opus-6", "claude-sonnet-5-5", true},
		{"claude-haiku-5-5", "some-future-model", false},
	} {
		g := &guardLocal{}
		look := func(m int, cost float64) guardLook {
			l := guardAt(m, cost)
			l.model, l.progress, l.prices = tc.model, true, nil
			l.policy.Models = []string{tc.usual}
			return l
		}
		g.decide(look(0, 0))
		line := guardDefaults.ModelUSD
		told, _, _ := g.decide(look(1, line))
		_, stop, trip := g.decide(look(2, 3*line))
		if got := strings.Contains(told, "runs on "+tc.model); got != tc.stopped {
			t.Errorf("%s over %s: told = %v (%q), want %v", tc.model, tc.usual, got, told, tc.stopped)
		}
		if got := stop != "" && trip != nil && trip.Rule == "model"; got != tc.stopped {
			t.Errorf("%s over %s: stopped = %v (%q), want %v", tc.model, tc.usual, got, stop, tc.stopped)
		}
	}
}

// Every row seeded in model_prices (0026_usage.sql, 0226_antigravity_model_prices.sql,
// 0326_claude_model_prices.sql) must agree with burnFallbackPrices across all
// five rate columns so offline CLI pricing never drifts from the server seed.
func TestBurnFallbackMatchesSeed(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenFresh(ctx, filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	rows, err := d.R.QueryContext(ctx, `SELECT model, input, output, cache_write_5m, cache_write_1h, cache_read FROM model_prices ORDER BY model`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var want burnPrice
		if err := rows.Scan(&want.Model, &want.Input, &want.Output, &want.CacheWrite5m, &want.CacheWrite1h, &want.CacheRead); err != nil {
			t.Fatal(err)
		}
		count++
		got, known := burnPriceKnown(nil, want.Model)
		if !known {
			t.Errorf("seeded model %q is unpriced in burnFallbackPrices", want.Model)
			continue
		}
		if got.Input != want.Input || got.Output != want.Output || got.CacheWrite5m != want.CacheWrite5m || got.CacheWrite1h != want.CacheWrite1h || got.CacheRead != want.CacheRead {
			t.Errorf("seeded model %q: fallback=%+v, seed=%+v", want.Model, got, want)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count < 20 {
		t.Fatalf("expected >= 20 seeded model_prices rows, got %d", count)
	}
	// And no fallback row the server lacks: the CLI must not price an id the
	// server leaves unpriced.
	var n int
	for _, p := range burnFallbackPrices {
		if err := d.R.QueryRowContext(ctx, `SELECT count(*) FROM model_prices WHERE model = ?`, p.Model).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("fallback row %q is not seeded in model_prices", p.Model)
		}
	}
}

// An unlisted Claude id still counts in the burn tree, so the burn alert,
// fan-out budget and quota guard do not go blind to it: at its family's
// dearest row (an old or new Opus at Opus's rate), else at the dearest
// Claude row. The report names each and the row it was counted at.
func TestBurnUnlistedClaudeModelCountsAtFamily(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "proj", "new.jsonl")
	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	writeBurnFile(t, main,
		burnLine("n1", "claude-newname-6-0", t0, 100_000, 1_500_000, 500_000, 0, 0),
		burnLine("n2", "anthropic/claude-opus-6", t0.Add(30*time.Second), 0, 1_000_000, 0, 0, 0),
	)
	tree := newBurnTree()
	tree.update(burnFiles(main), nil)
	// claude-newname-6-0 names no family: the dearest Claude row, claude-fable-5
	// (10/50, cache read 1): (100000*10 + 1500000*50 + 500000*1)/1e6 = 76.5.
	// claude-opus-6 is an Opus: inherits the newest prior Opus row,
	// claude-opus-5-5 (output 20), 1000000*20/1e6 = 20 (WP-2677).
	if got := tree.totals().Cost; math.Abs(got-96.5) > 1e-9 {
		t.Fatalf("unlisted Claude ids cost $%.4f, want $96.5", got)
	}
	rep := tree.report(main)
	if got := strings.Join(rep.AssumedPrices, ", "); got != "anthropic/claude-opus-6 as claude-opus-5-5, claude-newname-6-0 as claude-fable-5" {
		t.Fatalf("assumed prices = %q", got)
	}
	if !strings.Contains(rep.text(), "no price is listed for anthropic/claude-opus-6 as claude-opus-5-5, claude-newname-6-0 as claude-fable-5") {
		t.Fatalf("burn text does not name the assumed models:\n%s", rep.text())
	}
	c := &cli{dir: t.TempDir()}
	if out := burnRun(t, c, "new", main, t0.Add(2*time.Minute)); out == "" {
		t.Fatal("a runaway session on an unlisted Claude model must still trip the burn alert")
	}

	// A table row that matches with a zero price is honoured, not assumed.
	zero := newBurnTree()
	zero.update(burnFiles(main), []burnPrice{{Model: "claude-newname"}, {Model: "anthropic/claude-opus-6"}})
	if got := zero.totals().Cost; got != 0 || len(zero.Assumed) != 0 {
		t.Fatalf("zero-priced rows: cost $%.4f, assumed %v", got, zero.Assumed)
	}
}

// Real ids the price table does not list are counted at their own family's
// rate, not the dearest model's (audit 4740.1: a Haiku 3.5
// session at Fable's $50/M output overstated it ~60x).
func TestBurnGuardPriceUnlistedIDsByFamily(t *testing.T) {
	for _, tc := range []struct {
		model, as string
		in, out   float64
		basis     burnBasis
	}{
		{"claude-sonnet-5-5", "claude-sonnet-5-5", 2, 10, burnListed},
		// A listed model keeps its own row behind any provider prefix (audit
		// 4757.1: two prefixes priced Haiku 5.5 at Haiku 4.5's 10x rate).
		{"anthropic/claude-haiku-5-5", "claude-haiku-5-5", 0.1, 0.5, burnListed},
		{"openrouter/anthropic/claude-haiku-5-5", "claude-haiku-5-5", 0.1, 0.5, burnListed},
		{"gateway/anthropic/claude-sonnet-5-5", "claude-sonnet-5-5", 2, 10, burnListed},
		{"us.anthropic.claude-haiku-5-5-v1:0", "claude-haiku-5-5", 0.1, 0.5, burnListed},
		{"bedrock/us.anthropic.claude-sonnet-5-5-v1:0", "claude-sonnet-5-5", 2, 10, burnListed},
		{"openrouter/google/gemini-3.8-flash", "gemini-3.8-flash", 0.3, 2.5, burnListed},
		{"openrouter/anthropic/claude-opus-4-1", "claude-opus-4-5", 5, 25, burnFamily},
		{"openrouter/meta/llama-4-maverick", "", 0, 0, burnUnpriced},
		{"claude-3-5-haiku-20241022", "claude-haiku-4-5", 1, 5, burnFamily},
		{"claude-haiku-4-0", "claude-haiku-4-5", 1, 5, burnFamily},
		{"claude-opus-4-1-20250805", "claude-opus-4-5", 5, 25, burnFamily},
		{"claude-opus-4-20250514", "claude-opus-4-5", 5, 25, burnFamily},
		{"claude-sonnet-4-20250514", "claude-sonnet-4-5", 3, 15, burnFamily},
		{"us.anthropic.claude-sonnet-4-20250514-v1:0", "claude-sonnet-4-5", 3, 15, burnFamily},
		{"claude-mythos-5", "claude-mythos-5-1", 10, 50, burnFamily},
		{"claude-newname-6-0", "claude-fable-5", 10, 50, burnBlind},
		{"gemini-5-hydrogen", "gemini-4-hydrogen", 2.5, 15, burnFamily},
		{"openrouter/google/gemini-3-pro", "gemini-pro-orchestrator", 1.25, 10, burnFamily},
		{"gemini-2.0-flash", "gemini-3.8-flash", 0.3, 2.5, burnFamily},
		{"gemini-5-krypton", "gemini-4-neon", 2.5, 15, burnBlind},
		{"gpt-oss-20b", "gpt-oss-120b", 0.2, 0.8, burnFamily},
		{"deepseek-v4.1-flash", "", 0, 0, burnUnpriced},
		{"llama-4-maverick", "", 0, 0, burnUnpriced},
		// A free id never takes its paid parent's row (audit 5956.1).
		{"claude-sonnet-5-5-free", "", 0, 0, burnUnpriced},
	} {
		p, basis := burnGuardPrice(nil, tc.model)
		if p.Model != tc.as || p.Input != tc.in || p.Output != tc.out || basis != tc.basis {
			t.Errorf("burnGuardPrice(%q) = %s %v/%v basis %d, want %s %v/%v basis %d",
				tc.model, p.Model, p.Input, p.Output, basis, tc.as, tc.in, tc.out, tc.basis)
		}
		// Exact listed matches have exact=true; unlisted known-family models
		// inherit via version-aware family fallback (exact=false, known=true);
		// unknown families/vendors remain unpriced (known=false).
		_, exact, known := burnPriceMatch(nil, tc.model)
		if exact != (tc.basis == burnListed) {
			t.Errorf("burnPriceMatch(%q) exact = %v, want %v", tc.model, exact, tc.basis == burnListed)
		}
		if tc.basis == burnBlind || tc.basis == burnUnpriced {
			if known {
				t.Errorf("burnPriceMatch(%q) known = true for basis %d", tc.model, tc.basis)
			}
		}
	}
	// A fetched table's own versioned row wins over older rows when inheriting
	// a newer version in the same family.
	if p, basis := burnGuardPrice([]burnPrice{{Model: "claude-opus-5-6", Input: 3, Output: 15}}, "claude-opus-6"); p.Model != "claude-opus-5-6" || p.Output != 15 || basis != burnFamily {
		t.Errorf("newer fetched family row should govern claude-opus-6: %+v basis %d", p, basis)
	}
	if p, basis := burnGuardPrice([]burnPrice{{Model: "gpt-oss-120b"}}, "gpt-oss-20b"); p != (burnPrice{}) || basis != burnUnpriced {
		t.Errorf("vendor with every row at zero: %+v basis %d", p, basis)
	}
	if p, basis := burnGuardPrice([]burnPrice{{Model: "claude-haiku-5-6", Input: 0.2, Output: 1}}, "claude-haiku-5-7"); p.Model != "claude-haiku-5-6" || basis != burnFamily {
		t.Errorf("family from fetched table: %+v basis %d", p, basis)
	}
}

func TestLongContextMultiplierBoundaryAndBuckets(t *testing.T) {
	cases := []struct {
		model string
		ctx   int64
		want  float64
	}{
		{"claude-haiku-5-5", 100_000, 1},
		{"claude-haiku-5-5", 100_001, 5},
		{"CLAUDE-HAIKU-5-5-20261001", 100_001, 5},
		{"anthropic/claude-haiku-5-5", 100_001, 5},
		{"  anthropic/CLAUDE-HAIKU-5-5  ", 100_001, 5},
		{"openrouter/anthropic/claude-haiku-5-5", 100_001, 5},
		{"us.anthropic.claude-haiku-5-5-v1:0", 100_001, 5},
		{"claude-haiku-5-5", 99_999, 1},
		{"claude-sonnet-5-5", 150_000, 1},
		{"claude-fable-5-2", 180_000, 1},
		{"claude-opus-5-5", 160_000, 1},
	}
	for _, tc := range cases {
		if got := longContextMultiplier(tc.model, tc.ctx); got != tc.want {
			t.Errorf("longContextMultiplier(%q, %d) = %v, want %v", tc.model, tc.ctx, got, tc.want)
		}
	}
	// Verify all 5 token buckets (input, output, 5m cache write, 1h cache write,
	// cache read) scale by 5x at ctx = 100,001 and stay 1x at ctx = 100,000,
	// including through the short "haiku" alias (resolved p.Model == "claude-haiku-5-5").
	p := burnPriceFor(nil, "haiku")
	in1, out1, cw5_1, cw1_1, cr1 := p.costParts("haiku", 100, 200, 300, 400, 99_200) // ctx = 100,000 -> 1x
	in5, out5, cw5_5, cw1_5, cr5 := p.costParts("haiku", 100, 200, 300, 400, 99_201) // ctx = 100,001 -> 5x
	check := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-12 {
			t.Errorf("%s = %.12f, want %.12f", name, got, want)
		}
	}
	check("in 1x", in1, 100*0.1/1e6)
	check("out 1x", out1, 200*0.5/1e6)
	check("cw5 1x", cw5_1, 300*0.125/1e6)
	check("cw1 1x", cw1_1, 400*0.2/1e6)
	check("cr 1x", cr1, 99_200*0.01/1e6)
	check("in 5x", in5, 5*100*0.1/1e6)
	check("out 5x", out5, 5*200*0.5/1e6)
	check("cw5 5x", cw5_5, 5*300*0.125/1e6)
	check("cw1 5x", cw1_5, 5*400*0.2/1e6)
	check("cr 5x", cr5, 5*99_201*0.01/1e6)
}

func TestBurnUnknownModelDoesNotTriggerFalseAlert(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "proj", "unk.jsonl")
	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	writeBurnFile(t, main,
		burnLine("u1", "deepseek-v4.1-flash", t0, 100_000, 1_500_000, 500_000, 0, 0),
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"llama-4-scout-high","created_at":"2026-12-15T08:01:00Z","input_tokens":500000,"output_tokens":1500000,"cache_read_tokens":500000}`+"\n",
	)
	tree := newBurnTree()
	tree.update(burnFiles(main), nil)
	if got := tree.totals().Cost; got != 0 {
		t.Fatalf("unknown non-Claude models must not accumulate fake Fable cost: got $%.4f", got)
	}
	if len(tree.Assumed) != 0 {
		t.Fatalf("non-Claude models are not costed by assumption: %v", tree.Assumed)
	}
	c := &cli{dir: t.TempDir()}
	if out := burnRun(t, c, "unk", main, t0.Add(2*time.Minute)); out != "" {
		t.Fatalf("unknown model must not trigger false burn alert: %s", out)
	}
}

func TestBurnAndWhereHaikuLongContextAndVerifiedRates(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	root := t.TempDir()
	main := filepath.Join(root, "proj", "rates.jsonl")
	writeBurnFile(t, main,
		// Haiku 5.5 with 5m cache write at ctx = 100,000 (standard 1x rate, cw5 = 0.125):
		// (10*0.1 + 1000*0.5 + 1000*0.125 + 98990*0.01) / 1e6 = 0.0016159
		burnLine("h1", "claude-haiku-5-5", t0, 10, 1000, 98_990, 1000, 0),
		// Haiku 5.5 with 5m cache write at ctx = 100,001 (>100k -> 5x rate, cw5 = 0.625):
		// 5 * (10*0.1 + 1000*0.5 + 2000*0.125 + 97991*0.01) / 1e6 = 5 * 0.00173091 = 0.00865455
		burnLine("h2", "claude-haiku-5-5", t0.Add(30*time.Second), 10, 1000, 97_991, 2000, 0),
		// Haiku 5.5 with 1h cache write at ctx = 101,807 (>100k -> 5x rate):
		// 5 * (2*0.1 + 5402*0.5 + 5646*0.2 + 96159*0.01) / 1e6 = 5 * 0.00479199 = 0.02395995
		burnLine("h3", "claude-haiku-5-5", t0.Add(time.Minute), 2, 5402, 96_159, 0, 5646),
		// Sonnet 5.5 verified cost-state vector -> $0.1577294
		burnLine("s1", "claude-sonnet-5-5", t0.Add(2*time.Minute), 10, 2122, 123_414, 0, 31_037),
		// Fable 5.2: (100*8 + 1000*40 + 5000*10 + 10000*16 + 100000*0.2) / 1e6 = 0.2708
		burnLine("f1", "claude-fable-5-2", t0.Add(3*time.Minute), 100, 1000, 100_000, 5000, 10_000),
	)
	wantHaiku := 0.0016159 + 0.00865455 + 0.02395995
	wantTotal := wantHaiku + 0.1577294 + 0.2708
	tree := newBurnTree()
	tree.update(burnFiles(main), nil)
	if got := tree.totals().Cost; math.Abs(got-wantTotal) > 1e-8 {
		t.Fatalf("burnTree cost = %.8f, want %.8f", got, wantTotal)
	}

	// Verify Antigravity PLANNER_RESPONSE path also applies Haiku >100k 5x tier.
	agyFile := filepath.Join(root, "proj", "agy-haiku.jsonl")
	writeBurnFile(t, agyFile,
		// ctx = 100 + 100_000 = 100,100 (>100k -> 5x):
		// 5 * (100*0.1 + 1000*0.5 + 100000*0.01) / 1e6 = 5 * 0.00151 = 0.00755
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"claude-haiku-5-5","created_at":"2026-12-15T08:00:00Z","input_tokens":100,"output_tokens":1000,"cache_read_tokens":100000}`+"\n",
	)
	agyTree := newBurnTree()
	agyTree.update(burnFiles(agyFile), nil)
	if got := agyTree.totals().Cost; math.Abs(got-0.00755) > 1e-8 {
		t.Fatalf("agy burnTree haiku >100k cost = %.8f, want 0.00755", got)
	}

	// Verify wp report usage (whRun) applies the exact same rates, Haiku >100k 5x tier,
	// and reports unpriced models under JSON key unpriced_models at $0.
	dir := t.TempDir()
	whWrite(t, filepath.Join(dir, "projects", "-work-proj", "rates.jsonl"),
		burnLine("h1", "claude-haiku-5-5", t0, 10, 1000, 98_990, 1000, 0)+
			burnLine("h2", "claude-haiku-5-5", t0.Add(30*time.Second), 10, 1000, 97_991, 2000, 0)+
			burnLine("h3", "claude-haiku-5-5", t0.Add(time.Minute), 2, 5402, 96_159, 0, 5646)+
			burnLine("s1", "claude-sonnet-5-5", t0.Add(2*time.Minute), 10, 2122, 123_414, 0, 31_037)+
			burnLine("f1", "claude-fable-5-2", t0.Add(3*time.Minute), 100, 1000, 100_000, 5000, 10_000)+
			burnLine("u1", "acme-unknown-1", t0.Add(4*time.Minute), 1000, 1000, 10_000, 0, 0),
	)
	rep, _ := whRun(t, dir, "--since=2026-12-15T00:00:00Z", "--until=2026-12-16T00:00:00Z")
	if math.Abs(rep.Cost-wantTotal) > 1e-8 {
		t.Fatalf("whRun Cost = %.8f, want %.8f (models=%+v)", rep.Cost, wantTotal, rep.Models)
	}
	rawJSON, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"unpriced_models":["acme-unknown-1"]`) {
		t.Errorf("JSON must emit unpriced_models, got %s", rawJSON)
	}
	if strings.Contains(string(rawJSON), `"models_priced_by_assumption"`) {
		t.Errorf("JSON must not emit misleading models_priced_by_assumption key: %s", rawJSON)
	}
	wantByModel := map[string]float64{
		"claude-haiku-5-5":  wantHaiku,
		"claude-sonnet-5-5": 0.1577294,
		"claude-fable-5-2":  0.2708,
		"acme-unknown-1":    0,
	}
	for _, row := range rep.Models {
		want, ok := wantByModel[row.Model]
		if !ok {
			t.Errorf("unexpected model row %+v", row)
			continue
		}
		if math.Abs(row.Cost-want) > 1e-8 {
			t.Errorf("whRun model %s cost = %.8f, want %.8f", row.Model, row.Cost, want)
		}
	}
}

// A dated snapshot of a shorter id must not match a row that extends it by a
// digit: claude-fable-5-20260101 is claude-fable-5, not claude-fable-5-2.
func TestBurnPriceDatedIDStaysOnItsFamilyRow(t *testing.T) {
	for id, want := range map[string]string{
		"claude-fable-5-20260101":            "claude-fable-5",
		"claude-fable-5-2":                   "claude-fable-5-2",
		"claude-fable-5-2-20260101":          "claude-fable-5-2",
		"anthropic/claude-fable-5-2@x":       "claude-fable-5-2",
		"us.anthropic.claude-fable-5-2-v1:0": "claude-fable-5-2",
	} {
		if p := burnPriceFor(nil, id); p.Model != want {
			t.Errorf("burnPriceFor(%q) = row %q, want %q", id, p.Model, want)
		}
	}
}
