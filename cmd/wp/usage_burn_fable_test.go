package main

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestBurnPriceForTopModels(t *testing.T) {
	for _, model := range []string{"fable", "claude-fable-5-2", "claude-fable-5-2-20261101", "mythos", "claude-mythos-5-2"} {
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
	for _, model := range []string{"claude-fable-5", "claude-mythos-5"} {
		p, known := burnPriceKnown(nil, model)
		if !known || p.Input != 10 || p.Output != 50 || p.CacheWrite5m != 12.5 || p.CacheWrite1h != 20 || p.CacheRead != 1 {
			t.Errorf("burnPriceKnown(nil, %q) = %+v (known=%v), want 5.0 price", model, p, known)
		}
	}
	if p, known := burnPriceKnown(nil, "claude-opus-5-5"); !known || p.Output != 20 || p.CacheRead != 0.2 {
		t.Errorf("opus fallback: %+v (known=%v)", p, known)
	}
	if p, known := burnPriceKnown(nil, "claude-sonnet-5-5"); !known || p.Output != 10 || p.CacheRead != 0.1 {
		t.Errorf("sonnet fallback: %+v (known=%v), want output=10 cache_read=0.1", p, known)
	}
	if p, known := burnPriceKnown(nil, "gemini-5-flash"); !known || p.Output != 2.5 || p.CacheRead != 0.03 {
		t.Errorf("gemini flash family fallback: %+v (known=%v)", p, known)
	}
	// Unknown and non-Claude/non-Gemini models must remain unpriced ($0), never
	// defaulting to Fable or falsely matching Gemini "flash".
	for _, model := range []string{"some-future-model", "deepseek-v4.1-flash", "opencode/deepseek-v4.1-flash", "llama-4-scout-high", ""} {
		if p, known := burnPriceKnown(nil, model); known || p != (burnPrice{}) {
			t.Errorf("burnPriceKnown(nil, %q) = %+v (known=%v), want zero unpriced", model, p, known)
		}
	}
	table := []burnPrice{{Model: "claude-fable-5", Input: 1, Output: 2}, {Model: "claude-fable-5-2", Input: 3, Output: 4}}
	if p := burnPriceFor(table, "claude-fable-5-2-20261101"); p.Input != 3 {
		t.Errorf("a fetched row wins by longest prefix: %+v", p)
	}
	for _, f := range burnFallbackFamily {
		if p := burnFallbackByID(f.ID); p.Input == 0 && p.Output == 0 {
			t.Errorf("burnFallbackFamily %+v references missing fallback id %q", f, f.ID)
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

// A model (or usual model) of no known price is never called unusual: the rule
// can stop a session, so it needs known prices, not assumptions.
func TestGuardUnusualModelUnknown(t *testing.T) {
	usual := []string{"claude-opus-5-5"}
	if guardUnusualModel("some-future-model", usual, nil) {
		t.Error("a model of unknown price is not known to be dearer than opus")
	}
	if guardUnusualModel("claude-sonnet-5-5", []string{"some-future-model"}, nil) {
		t.Error("a model cannot be proven dearer than a usual model whose price is unknown")
	}
	table := []burnPrice{{Model: "some-future", Output: 99}}
	if !guardUnusualModel("some-future-model", usual, table) {
		t.Error("a fetched price above the usual models makes it unusual")
	}
}

// The fallback rows agree with the rows the server seeds under the same id
// (migrations 0026_usage.sql and 0308_claude_model_prices.sql), so a price
// does not depend on the fetch.
func TestBurnFallbackMatchesSeed(t *testing.T) {
	if p := burnPriceFor(nil, "claude-fable-5"); p.CacheRead != 1 {
		t.Errorf("claude-fable-5 cache read %v, seeded at 1", p.CacheRead)
	}
	if p := burnPriceFor(nil, "claude-fable-5-2"); p.Input != 8 || p.Output != 40 || p.CacheWrite5m != 10 || p.CacheWrite1h != 16 || p.CacheRead != 0.2 {
		t.Errorf("claude-fable-5-2 = %+v, seeded at 8/40/10/16/0.2", p)
	}
	if p := burnPriceFor(nil, "claude-sonnet-5-5"); p.CacheRead != 0.1 {
		t.Errorf("claude-sonnet-5-5 cache read %v, seeded at 0.1", p.CacheRead)
	}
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
		t.Fatalf("unknown models must not accumulate fake Fable cost: got $%.4f", got)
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
		// Haiku 5.5 at ctx = 100,000 (standard 1x rate):
		// (10*0.1 + 1000*0.5 + 99990*0.01) / 1e6 = 0.0015009
		burnLine("h1", "claude-haiku-5-5", t0, 10, 1000, 99_990, 0, 0),
		// Haiku 5.5 at ctx = 101,807 (>100k -> 5x rate, exact local cost-state call):
		// 5 * (2*0.1 + 5402*0.5 + 5646*0.2 + 96159*0.01) / 1e6 = 5 * 0.00479199 = 0.02395995
		burnLine("h2", "claude-haiku-5-5", t0.Add(time.Minute), 2, 5402, 96_159, 0, 5646),
		// Sonnet 5.5 exact local cost-state vector -> $0.1577294
		burnLine("s1", "claude-sonnet-5-5", t0.Add(2*time.Minute), 10, 2122, 123_414, 0, 31_037),
		// Fable 5.2: (100*8 + 1000*40 + 5000*10 + 10000*16 + 100000*0.2) / 1e6 = 0.2708
		burnLine("f1", "claude-fable-5-2", t0.Add(3*time.Minute), 100, 1000, 100_000, 5000, 10_000),
	)
	wantTotal := 0.0015009 + 0.02395995 + 0.1577294 + 0.2708
	tree := newBurnTree()
	tree.update(burnFiles(main), nil)
	if got := tree.totals().Cost; math.Abs(got-wantTotal) > 1e-8 {
		t.Fatalf("burnTree cost = %.8f, want %.8f", got, wantTotal)
	}

	// Verify wp report usage (whRun) applies the exact same rates and Haiku >100k 5x tier.
	dir := t.TempDir()
	whWrite(t, filepath.Join(dir, "projects", "-work-proj", "rates.jsonl"),
		burnLine("h1", "claude-haiku-5-5", t0, 10, 1000, 99_990, 0, 0)+
			burnLine("h2", "claude-haiku-5-5", t0.Add(time.Minute), 2, 5402, 96_159, 0, 5646)+
			burnLine("s1", "claude-sonnet-5-5", t0.Add(2*time.Minute), 10, 2122, 123_414, 0, 31_037)+
			burnLine("f1", "claude-fable-5-2", t0.Add(3*time.Minute), 100, 1000, 100_000, 5000, 10_000),
	)
	rep, _ := whRun(t, dir, "--since=2026-12-15T00:00:00Z", "--until=2026-12-16T00:00:00Z")
	if math.Abs(rep.Cost-wantTotal) > 1e-8 {
		t.Fatalf("whRun Cost = %.8f, want %.8f (models=%+v)", rep.Cost, wantTotal, rep.Models)
	}
	wantByModel := map[string]float64{
		"claude-haiku-5-5":  0.0015009 + 0.02395995,
		"claude-sonnet-5-5": 0.1577294,
		"claude-fable-5-2":  0.2708,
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
