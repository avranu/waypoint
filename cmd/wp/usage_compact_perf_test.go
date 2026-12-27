package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeGzipFile(t testing.TB, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	if _, err := gw.Write(data); err != nil {
		_ = gw.Close()
		_ = f.Close()
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCompactDiscoverSkipsSubagentsSymlinksAndPrefersPlain(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "-r")
	subDir := filepath.Join(proj, "sess-plain", "subagents")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}

	s1 := &cmpTranscript{at: time.Now().Add(-2 * time.Hour)}
	s1.prompt("work")
	s1.call(1000, 0, "Read", map[string]any{"file_path": "/r/a.go"}, "plain", false)
	s1.write(t, root, "sess-plain")
	// Add a .jsonl.gz twin for sess-plain; plain .jsonl must win.
	writeGzipFile(t, filepath.Join(proj, "sess-plain.jsonl.gz"), []byte("{}\n"))

	// Gzip-only main transcript.
	s2 := &cmpTranscript{at: time.Now().Add(-2 * time.Hour)}
	s2.prompt("gz work")
	s2.call(2000, 0, "Read", map[string]any{"file_path": "/r/b.go"}, "gz", false)
	s2.compact(time.Minute, "auto", 80000, 5*time.Second, strings.Repeat("s", 3600))
	s2.call(5000, 10000, "Read", map[string]any{"file_path": "/r/b.go"}, "gz", false)
	writeGzipFile(t, filepath.Join(proj, "sess-gz.jsonl.gz"), []byte(strings.Join(s2.lines, "\n")+"\n"))

	// Subagent file (must be completely skipped).
	if err := os.WriteFile(filepath.Join(subDir, "agent-1.jsonl"), []byte(strings.Join(s2.lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Symlinked main transcript (must be ignored).
	target := filepath.Join(root, "outside.jsonl")
	if err := os.WriteFile(target, []byte(strings.Join(s2.lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(proj, "link.jsonl")); err != nil {
		t.Fatal(err)
	}

	// Symlinked project directory containing a regular transcript (must be walked,
	// matching discoverTranscripts contract).
	realProj := filepath.Join(root, "linked-real-proj")
	if err := os.MkdirAll(realProj, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realProj, "sess-symdir.jsonl"), []byte(strings.Join(s1.lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realProj, filepath.Join(root, "projects", "-symdir")); err != nil {
		t.Fatal(err)
	}

	mains, err := discoverMainTranscripts(root, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(mains) != 3 {
		t.Fatalf("expected 3 main transcripts (plain + gz + symlinked project dir), got %d: %+v", len(mains), mains)
	}
	for _, m := range mains {
		if strings.HasSuffix(m.Logical, "sess-plain.jsonl") && m.Gz {
			t.Errorf("expected plain .jsonl to win over .jsonl.gz: %+v", m)
		}
		if strings.HasSuffix(m.Logical, "sess-gz.jsonl") && !m.Gz {
			t.Errorf("expected sess-gz to be gz: %+v", m)
		}
	}

	rep, err := buildCompactReport(root, 24*time.Hour, burnFallbackPrices)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Transcripts != 3 || rep.Sessions != 3 || rep.Compacted != 1 || rep.Compactions[0].N != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestCompactSkipsProgressLinesWithNestedAssistantPayload(t *testing.T) {
	root := t.TempDir()
	s := &cmpTranscript{at: time.Now().Add(-time.Hour)}
	s.prompt("work")
	s.call(1000, 0, "Read", map[string]any{"file_path": "/r/a.go"}, "ok", false)
	// Subagent progress line whose nested data contains "type":"assistant" and "type":"user".
	s.add(time.Second, map[string]any{
		"type": "progress",
		"data": map[string]any{
			"type": "agent_progress",
			"message": map[string]any{
				"type":    "assistant",
				"message": map[string]any{"id": "sub_1", "model": "claude-haiku-5-5", "usage": map[string]any{"input_tokens": 999999}},
			},
			"blob": strings.Repeat("x", 100000),
		},
	})
	s.write(t, root, "prog")
	ev, err := readCompactFile(filepath.Join(root, "projects", "-r", "prog.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, e := range ev {
		if e.kind == 'c' {
			calls++
		}
	}
	if calls != 1 {
		t.Fatalf("expected 1 main call (progress line skipped), got %d", calls)
	}
}

func TestCompactCacheHitInvalidationAndPriceSig(t *testing.T) {
	root := t.TempDir()
	cachePath := filepath.Join(t.TempDir(), "compact-cache.gob")

	s := &cmpTranscript{at: time.Now().Add(-2 * time.Hour)}
	s.prompt("start")
	s.call(20000, 0, "Read", map[string]any{"file_path": "/r/a.go"}, strings.Repeat("a", 3600), false)
	s.compact(time.Minute, "manual", 90000, 10*time.Second, strings.Repeat("s", 3600))
	s.call(10000, 20000, "Read", map[string]any{"file_path": "/r/a.go"}, strings.Repeat("a", 3600), false)
	s.write(t, root, "one")

	cold, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, cachePath)
	if err != nil {
		t.Fatal(err)
	}
	warm, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, cachePath)
	if err != nil {
		t.Fatal(err)
	}
	coldJSON, _ := json.Marshal(cold)
	warmJSON, _ := json.Marshal(warm)
	if string(coldJSON) != string(warmJSON) {
		t.Fatalf("warm cached report differed from cold:\ncold=%s\nwarm=%s", coldJSON, warmJSON)
	}

	// Appending a second compaction to "one.jsonl" must invalidate the cached entry.
	s.compact(time.Minute, "auto", 70000, 5*time.Second, strings.Repeat("s", 3600))
	s.write(t, root, "one")
	// Bump mtime explicitly so coarse filesystem mtimes always differ.
	p := filepath.Join(root, "projects", "-r", "one.jsonl")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p, future, future)

	updated, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Compactions[0].N != 1 || updated.Compactions[1].N != 1 {
		t.Fatalf("expected updated cache after file edit (1 auto, 1 manual), got %+v", updated.Compactions)
	}

	// Changing price table must invalidate cache and recompute USD.
	doubled := make([]burnPrice, len(burnFallbackPrices))
	copy(doubled, burnFallbackPrices)
	for i := range doubled {
		doubled[i].Input *= 2
		doubled[i].Output *= 2
		doubled[i].CacheWrite5m *= 2
		doubled[i].CacheWrite1h *= 2
		doubled[i].CacheRead *= 2
	}
	repriced, err := buildCompactReportWithCache(root, 24*time.Hour, doubled, cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if repriced.Compactions[1].ReadUSD <= updated.Compactions[1].ReadUSD*1.9 {
		t.Errorf("expected doubled prices after price-table change: old=%v new=%v", updated.Compactions[1].ReadUSD, repriced.Compactions[1].ReadUSD)
	}
}

func TestCompactResultTextLenMatchesResultText(t *testing.T) {
	cases := []string{
		`"simple ascii text"`,
		`"line1\nline2\t\"quoted\"\\slash"`,
		`"unicode \u00e9 and emoji \uD83D\uDE00 end"`,
		`"\u0000"`,
		`"\uD83D"`,
		`"\uDE00"`,
		`"\uD83D\u0041"`,
		`"\uD83D\uD83D\uDE00"`,
		"\"raw invalid utf8 \xff\x80 end\"",
		"\"unescaped\ncontrol\"",
		`"unescaped " quote"`,
		`[{"type":"text","text":"hello "},{"type":"text","text":"world"}]`,
		`""`,
		`123`,
		`null`,
		`true`,
		`{}`,
		`[]`,
		`"unterminated`,
	}
	for _, tc := range cases {
		raw := json.RawMessage(tc)
		want := len(resultText(raw, 1<<24))
		got := resultTextLen(raw, 1<<24)
		if got != want {
			t.Errorf("resultTextLen(%q) = %d, want %d", tc, got, want)
		}
	}
	// Limit cap checks (including exact boundary for arrays and strings).
	big := json.RawMessage(`"` + strings.Repeat("x", 500) + `"`)
	if got := resultTextLen(big, 128); got != 128 {
		t.Errorf("capped resultTextLen = %d, want 128", got)
	}
	arr := json.RawMessage(`[{"text":"12345"},{"text":"67890"}]`)
	for _, lim := range []int{9, 10, 11} {
		want := min(10, lim)
		if got := resultTextLen(arr, lim); got != want {
			t.Errorf("resultTextLen(arr, %d) = %d, want %d", lim, got, want)
		}
	}
}

func TestCompactReadPathHandlesGzAndRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	s := &cmpTranscript{at: time.Now().Add(-time.Hour)}
	s.prompt("gz test")
	s.call(1000, 0, "Read", map[string]any{"file_path": "/r/a.go"}, "ok", false)
	payload := []byte(strings.Join(s.lines, "\n") + "\n")

	// Direct .jsonl.gz path with no plain twin must read the .gz file.
	gzPath := filepath.Join(dir, "only-gz.jsonl.gz")
	writeGzipFile(t, gzPath, payload)
	ev, err := readCompactFile(gzPath)
	if err != nil {
		t.Fatalf("readCompactFile(.jsonl.gz) error: %v", err)
	}
	if len(ev) == 0 {
		t.Fatalf("expected events from .jsonl.gz, got 0")
	}

	// Symlinked .jsonl with a .jsonl.gz twin must fail rather than falling back.
	target := filepath.Join(dir, "outside.jsonl")
	if err := os.WriteFile(target, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "linked.jsonl")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}
	writeGzipFile(t, linkPath+".gz", payload)
	if _, err := readCompactFile(linkPath); err == nil {
		t.Fatalf("expected error for symlinked .jsonl with .gz twin, got nil")
	}
}

func TestCompactScanIgnoresNullMessageAndTruncatedLines(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "edge.jsonl")
	lines := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":null}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:01Z","isCompactSummary":true,"message":null}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:02Z","message":{"id":"m1","model":"claude-sonnet-5-5"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	ev, err := readCompactFile(p)
	if err != nil {
		t.Fatalf("readCompactFile error: %v", err)
	}
	if len(ev) != 0 {
		t.Fatalf("expected 0 events for null-message/truncated lines, got %d: %+v", len(ev), ev)
	}
}

// A message is a call whatever its content looks like: content that is a
// string, or a block with a field of another type, costs only what doesn't
// read as a block, as it did before the scanner (audit #5181.3: the whole
// call, its usage and its tools' results were dropped).
func TestCompactScanKeepsCallsWhoseContentIsNotAllBlocks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "content.jsonl")
	lines := strings.Join([]string{
		// Content that is a string.
		`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":{"id":"m1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":10},"content":"hello"}}`,
		// A block whose text is no string, among blocks that read.
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"id":"m2","model":"claude-sonnet-5-5","usage":{"input_tokens":200,"output_tokens":20},"content":[{"type":"text","text":5},{"type":"text","text":"abc"},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/r/a.go"}}]}}`,
		// The same in the user line that answers it.
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","message":{"content":[{"type":"text","text":5},{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"no such file"}]}}`,
		// A boundary whose duration is no whole number.
		`{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-01T00:00:03Z","compactMetadata":{"trigger":"manual","preTokens":150000,"durationMs":1234.5}}`,
		// An id that is no string: the message itself doesn't read, as before.
		`{"type":"assistant","timestamp":"2026-01-01T00:00:04Z","message":{"id":7,"model":"claude-sonnet-5-5","usage":{"input_tokens":900},"content":[]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	ev, err := readCompactFile(p)
	if err != nil {
		t.Fatalf("readCompactFile error: %v", err)
	}
	var calls, tools, bounds []cmpEvent
	for _, e := range ev {
		switch e.kind {
		case 'c':
			calls = append(calls, e)
		case 'b':
			bounds = append(bounds, e)
		case 'p':
		default:
			tools = append(tools, e)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want the two whose message reads: %+v", len(calls), ev)
	}
	if c := calls[0]; c.in != 100 || c.out != 10 || c.model != "claude-sonnet-5-5" {
		t.Errorf("string content: call = %+v, want its usage (100 in, 10 out)", c)
	}
	if c := calls[1]; c.in != 200 || c.out != 20 || c.chars != len("abc") {
		t.Errorf("mistyped block: call = %+v, want its usage and the text that reads", c)
	}
	if len(tools) != 1 || !tools[0].failed || tools[0].resultChars != len("no such file") {
		t.Errorf("tools = %+v, want the Read with its failed result", tools)
	}
	if len(bounds) != 1 || bounds[0].trigger != "manual" || bounds[0].pre != 150000 {
		t.Errorf("boundaries = %+v, want one manual at 150000 tokens", bounds)
	}
}

func TestCompactCachePruneKeepsNewest(t *testing.T) {
	c := &compactCache{
		Version: compactCacheVersion,
		Entries: map[string]compactCacheEntry{
			"old1": {ModNano: 100},
			"old2": {ModNano: 200},
			"new1": {ModNano: 500},
			"new2": {ModNano: 400},
			"mid":  {ModNano: 300},
		},
	}
	pruneCompactCache(c, 2)
	if len(c.Entries) != 2 {
		t.Fatalf("expected 2 entries after prune, got %d", len(c.Entries))
	}
	if _, ok := c.Entries["new1"]; !ok {
		t.Errorf("expected newest entry new1 to be kept")
	}
	if _, ok := c.Entries["new2"]; !ok {
		t.Errorf("expected second newest entry new2 to be kept")
	}
}

func buildSyntheticCompactCorpus(tb testing.TB, projects, sessionsPerProj, subagentsPerSession int) string {
	tb.Helper()
	root := tb.TempDir()
	base := time.Now().Add(-3 * time.Hour)
	payload := strings.Repeat("func example() { return 42 }\n", 80) // ~2.3KB tool result
	for p := range projects {
		projDir := filepath.Join(root, "projects", fmt.Sprintf("-proj-%03d", p))
		if err := os.MkdirAll(projDir, 0o750); err != nil {
			tb.Fatal(err)
		}
		for i := range sessionsPerProj {
			s := &cmpTranscript{at: base}
			s.prompt("implement feature")
			for c := range 8 {
				s.call(1000, 30000, "Read", map[string]any{"file_path": fmt.Sprintf("/r/f%d.go", c%4)}, payload, false)
			}
			if i%2 == 0 {
				s.compact(time.Minute, "manual", 95000, 8*time.Second, strings.Repeat("s", 3600))
				s.call(15000, 20000, "Read", map[string]any{"file_path": "/r/f0.go"}, payload, false)
				s.call(500, 35000, "Edit", map[string]any{"file_path": "/r/f0.go"}, "ok", false)
			}
			raw := []byte(strings.Join(s.lines, "\n") + "\n")
			name := fmt.Sprintf("sess-%03d", i)
			if i%3 == 0 {
				writeGzipFile(tb, filepath.Join(projDir, name+".jsonl.gz"), raw)
			} else {
				if err := os.WriteFile(filepath.Join(projDir, name+".jsonl"), raw, 0o600); err != nil {
					tb.Fatal(err)
				}
			}
			if subagentsPerSession > 0 {
				subDir := filepath.Join(projDir, name, "subagents")
				if err := os.MkdirAll(subDir, 0o750); err != nil {
					tb.Fatal(err)
				}
				for sa := range subagentsPerSession {
					if err := os.WriteFile(filepath.Join(subDir, fmt.Sprintf("agent-%d.jsonl", sa)), raw, 0o600); err != nil {
						tb.Fatal(err)
					}
				}
			}
		}
	}
	return root
}

// TestCompactReportThroughputAndCacheSpeedup verifies that scanning a realistic
// multi-project corpus (plain + gzipped main transcripts + ignored subagents)
// produces exact totals and gets a strong warm-cache speedup without relying on
// a tight absolute cold wall-clock bound that flakes under -race on slow CI
// runners (absolute cold throughput is measured by BenchmarkBuildCompactReportCold).
func TestCompactReportThroughputAndCacheSpeedup(t *testing.T) {
	root := buildSyntheticCompactCorpus(t, 20, 10, 2) // 200 mains + 400 subagents
	cachePath := filepath.Join(t.TempDir(), "compact-cache.gob")

	t0 := time.Now()
	cold, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, cachePath)
	coldDur := time.Since(t0)
	if err != nil {
		t.Fatal(err)
	}
	if cold.Transcripts != 200 || cold.Sessions != 200 || cold.Compacted != 100 {
		t.Fatalf("unexpected cold totals: %+v", cold)
	}
	fi, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("stat compact cache file %s: %v", cachePath, err)
	}
	if fi.Size() == 0 {
		t.Fatalf("expected non-empty compact cache file at %s", cachePath)
	}

	t1 := time.Now()
	warm, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, cachePath)
	warmDur := time.Since(t1)
	if err != nil {
		t.Fatal(err)
	}
	if warm.Transcripts != cold.Transcripts || warm.Sessions != cold.Sessions || warm.Compacted != cold.Compacted {
		t.Fatalf("warm totals mismatch: warm=%+v cold=%+v", warm, cold)
	}
	if warmDur > 5*time.Second {
		t.Errorf("warm cached scan of 200 transcripts took %v (want < 5s)", warmDur)
	}
	// Warm cache lookup should be substantially faster than a full cold parse.
	if coldDur > 500*time.Millisecond && warmDur*3 > coldDur {
		t.Errorf("warm cached scan (%v) was not at least 3x faster than cold scan (%v)", warmDur, coldDur)
	}
	t.Logf("compact report timing (200 mains + 400 subagents): cold=%v warm=%v", coldDur, warmDur)
}

func BenchmarkBuildCompactReportCold(b *testing.B) {
	root := buildSyntheticCompactCorpus(b, 10, 10, 2) // 100 mains + 200 subagents
	b.ResetTimer()
	for range b.N {
		if _, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBuildCompactReportWarmCache(b *testing.B) {
	root := buildSyntheticCompactCorpus(b, 10, 10, 2) // 100 mains + 200 subagents
	cachePath := filepath.Join(b.TempDir(), "compact-cache.gob")
	if _, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, cachePath); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := buildCompactReportWithCache(root, 24*time.Hour, burnFallbackPrices, cachePath); err != nil {
			b.Fatal(err)
		}
	}
}
