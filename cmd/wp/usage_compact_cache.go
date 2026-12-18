package main

import (
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
)

const (
	compactCacheVersion = 1
	compactCacheMax     = 50000
)

// cmpRowDelta holds the additive counters and median samples for one
// cmpFollowRow contributed by a single session.
type cmpRowDelta struct {
	N, Calls, Lookups, FileLookups, SeenBefore int
	Chars, Out                                 int64
	Orient, Tools, Failed, ReachedEdit         int
	Again, OwnTranscript, Agents               int
	USD                                        cmpUSD
	ToEditC, ToEditL                           []int64
}

func (d *cmpRowDelta) empty() bool { return d.N == 0 }

func rowDeltaFrom(r *cmpFollowRow) cmpRowDelta {
	return cmpRowDelta{
		N:             r.N,
		Calls:         r.calls,
		Lookups:       r.lookups,
		FileLookups:   r.FileLookups,
		SeenBefore:    r.SeenBefore,
		Chars:         r.chars,
		Out:           r.out,
		Orient:        r.orient,
		Tools:         r.Tools,
		Failed:        r.Failed,
		ReachedEdit:   r.ReachedEdit,
		Again:         r.again,
		OwnTranscript: r.OwnTranscript,
		Agents:        r.agents,
		USD:           r.usd,
		ToEditC:       r.toEditC,
		ToEditL:       r.toEditL,
	}
}

func (r *cmpFollowRow) mergeDelta(d *cmpRowDelta) {
	if d.N == 0 {
		return
	}
	r.N += d.N
	r.calls += d.Calls
	r.lookups += d.Lookups
	r.FileLookups += d.FileLookups
	r.SeenBefore += d.SeenBefore
	r.chars += d.Chars
	r.out += d.Out
	r.orient += d.Orient
	r.Tools += d.Tools
	r.Failed += d.Failed
	r.ReachedEdit += d.ReachedEdit
	r.again += d.Again
	r.OwnTranscript += d.OwnTranscript
	r.agents += d.Agents
	r.usd.add(d.USD)
	r.toEditC = append(r.toEditC, d.ToEditC...)
	r.toEditL = append(r.toEditL, d.ToEditL...)
}

type cmpReviewDelta struct {
	Row     cmpRowDelta
	Cold    int
	Another int
	CallUSD float64
	Ctx     []int64
}

func reviewDeltaFrom(r *cmpReviewRow) cmpReviewDelta {
	return cmpReviewDelta{
		Row:     rowDeltaFrom(&r.cmpFollowRow),
		Cold:    r.Cold,
		Another: r.Another,
		CallUSD: r.callUSD,
		Ctx:     r.ctx,
	}
}

func (r *cmpReviewRow) mergeDelta(d *cmpReviewDelta) {
	if d.Row.N == 0 {
		return
	}
	r.cmpFollowRow.mergeDelta(&d.Row)
	r.Cold += d.Cold
	r.Another += d.Another
	r.callUSD += d.CallUSD
	r.ctx = append(r.ctx, d.Ctx...)
}

type cmpIdleDelta struct {
	N, NeverUsed, Late int
}

type cmpCarryDelta struct {
	Windows, Files, Restored, Referenced, Kept, ShellOnly, ThenEdited int
	Chars                                                             int64
	Sets                                                              [carrySets]cmpCarried
}

type cmpTrigDelta struct {
	N, NeverUsed, Cold, FirstNoRead                                         int
	ReadUSD, SummaryUSD, RewriteUSD, LaterReadsUSD, ColdStartUSD, UnusedUSD float64
	Before, After, Ms, Summary, CallsAfter                                  []int64
	Written, Read, CallMicro                                                []int64
	History, HistoryCut                                                     []int64
	Idle                                                                    [4]cmpIdleDelta
	Carry                                                                   cmpCarryDelta
}

func trigDeltaFrom(ta *cmpTriggerAcc) cmpTrigDelta {
	d := cmpTrigDelta{
		N:             ta.t.N,
		NeverUsed:     ta.t.NeverUsed,
		Cold:          ta.t.Cold,
		FirstNoRead:   ta.t.First.NoRead,
		ReadUSD:       ta.t.ReadUSD,
		SummaryUSD:    ta.t.SummaryUSD,
		RewriteUSD:    ta.t.RewriteUSD,
		LaterReadsUSD: ta.t.LaterReadsUSD,
		ColdStartUSD:  ta.t.ColdStartUSD,
		UnusedUSD:     ta.t.UnusedUSD,
		Before:        ta.before,
		After:         ta.after,
		Ms:            ta.ms,
		Summary:       ta.summary,
		CallsAfter:    ta.callsAfter,
		Written:       ta.written,
		Read:          ta.read,
		CallMicro:     ta.callMicro,
		History:       ta.history,
		HistoryCut:    ta.historyCut,
		Carry: cmpCarryDelta{
			Windows:    ta.t.Carry.Windows,
			Files:      ta.t.Carry.Files,
			Restored:   ta.t.Carry.Restored,
			Referenced: ta.t.Carry.Referenced,
			Kept:       ta.t.Carry.Kept,
			ShellOnly:  ta.t.Carry.ShellOnly,
			ThenEdited: ta.t.Carry.ThenEdited,
			Chars:      ta.t.Carry.chars,
			Sets:       ta.t.Carry.sets,
		},
	}
	for i := range ta.idle {
		d.Idle[i] = cmpIdleDelta{N: ta.idle[i].N, NeverUsed: ta.idle[i].NeverUsed, Late: ta.idle[i].Late}
	}
	return d
}

func (ta *cmpTriggerAcc) mergeDelta(d *cmpTrigDelta) {
	if d.N == 0 {
		return
	}
	ta.t.N += d.N
	ta.t.NeverUsed += d.NeverUsed
	ta.t.Cold += d.Cold
	ta.t.First.NoRead += d.FirstNoRead
	ta.t.ReadUSD += d.ReadUSD
	ta.t.SummaryUSD += d.SummaryUSD
	ta.t.RewriteUSD += d.RewriteUSD
	ta.t.LaterReadsUSD += d.LaterReadsUSD
	ta.t.ColdStartUSD += d.ColdStartUSD
	ta.t.UnusedUSD += d.UnusedUSD
	ta.before = append(ta.before, d.Before...)
	ta.after = append(ta.after, d.After...)
	ta.ms = append(ta.ms, d.Ms...)
	ta.summary = append(ta.summary, d.Summary...)
	ta.callsAfter = append(ta.callsAfter, d.CallsAfter...)
	ta.written = append(ta.written, d.Written...)
	ta.read = append(ta.read, d.Read...)
	ta.callMicro = append(ta.callMicro, d.CallMicro...)
	ta.history = append(ta.history, d.History...)
	ta.historyCut = append(ta.historyCut, d.HistoryCut...)
	for i := range d.Idle {
		ta.idle[i].N += d.Idle[i].N
		ta.idle[i].NeverUsed += d.Idle[i].NeverUsed
		ta.idle[i].Late += d.Idle[i].Late
	}
	ct := &ta.t.Carry
	ct.Windows += d.Carry.Windows
	ct.Files += d.Carry.Files
	ct.Restored += d.Carry.Restored
	ct.Referenced += d.Carry.Referenced
	ct.Kept += d.Carry.Kept
	ct.ShellOnly += d.Carry.ShellOnly
	ct.ThenEdited += d.Carry.ThenEdited
	ct.chars += d.Carry.Chars
	for i := range d.Carry.Sets {
		ct.sets[i].Files += d.Carry.Sets[i].Files
		ct.sets[i].Chars += d.Carry.Sets[i].Chars
		ct.sets[i].Covered += d.Carry.Sets[i].Covered
		ct.sets[i].CoveredChars += d.Carry.Sets[i].CoveredChars
	}
}

// cmpFileSummary is the compact, cacheable contribution of one main transcript
// to cmpAcc. Storing per-file summaries instead of retaining []cmpEvent keeps
// memory tiny during cold scans and makes repeated runs sub-second.
type cmpFileSummary struct {
	Unreadable   bool
	Sessions     int
	Compacted    int
	StartN       int
	StartNoRead  int
	StartWritten []int64
	StartRead    []int64
	Trigs        [2]cmpTrigDelta // 0: auto, 1: manual
	Rows         [cmpRows]cmpRowDelta
	Bands        [3]cmpRowDelta
	Reviews      [3]cmpReviewDelta
	Signals      [3]cmpReviewDelta
	Events       []cmpCompactionRow
}

// summarizeCompactEvents collapses a single session's events into a compact
// summary so the raw []cmpEvent slice can be discarded immediately.
func summarizeCompactEvents(ev []cmpEvent, prices []burnPrice) cmpFileSummary {
	a := newCmpAcc(prices)
	a.session(ev)
	s := cmpFileSummary{
		Sessions:     a.rep.Sessions,
		Compacted:    a.rep.Compacted,
		StartN:       a.rep.Start.N,
		StartNoRead:  a.rep.Start.NoRead,
		StartWritten: a.startWritten,
		StartRead:    a.startRead,
		Events:       a.rep.Events,
	}
	s.Trigs[0] = trigDeltaFrom(a.trig["auto"])
	s.Trigs[1] = trigDeltaFrom(a.trig["manual"])
	for i := range a.rows {
		if a.rows[i].N > 0 {
			s.Rows[i] = rowDeltaFrom(&a.rows[i])
		}
	}
	for i := range a.bands {
		if a.bands[i].N > 0 {
			s.Bands[i] = rowDeltaFrom(&a.bands[i])
		}
	}
	for i := range a.reviews {
		if a.reviews[i].N > 0 {
			s.Reviews[i] = reviewDeltaFrom(&a.reviews[i])
		}
	}
	for i := range a.signals {
		if a.signals[i].N > 0 {
			s.Signals[i] = reviewDeltaFrom(&a.signals[i])
		}
	}
	return s
}

func (a *cmpAcc) mergeSummary(s *cmpFileSummary) {
	if s.Unreadable {
		a.rep.Unreadable++
		return
	}
	if s.Sessions == 0 {
		return
	}
	a.rep.Sessions += s.Sessions
	a.rep.Compacted += s.Compacted
	a.rep.Start.N += s.StartN
	a.rep.Start.NoRead += s.StartNoRead
	a.startWritten = append(a.startWritten, s.StartWritten...)
	a.startRead = append(a.startRead, s.StartRead...)
	a.trig["auto"].mergeDelta(&s.Trigs[0])
	a.trig["manual"].mergeDelta(&s.Trigs[1])
	for i := range s.Rows {
		if !s.Rows[i].empty() {
			a.rows[i].mergeDelta(&s.Rows[i])
		}
	}
	for i := range s.Bands {
		if !s.Bands[i].empty() {
			a.bands[i].mergeDelta(&s.Bands[i])
		}
	}
	for i := range s.Reviews {
		if !s.Reviews[i].Row.empty() {
			a.reviews[i].mergeDelta(&s.Reviews[i])
		}
	}
	for i := range s.Signals {
		if !s.Signals[i].Row.empty() {
			a.signals[i].mergeDelta(&s.Signals[i])
		}
	}
	a.rep.Events = append(a.rep.Events, s.Events...)
}

type compactCacheEntry struct {
	Real    string
	Size    int64
	ModNano int64
	Summary cmpFileSummary
}

type compactCache struct {
	Version  int
	PriceSig string
	Entries  map[string]compactCacheEntry
}

func burnPricesSig(prices []burnPrice) string {
	b, _ := json.Marshal(prices)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func compactCachePath(claudeRoot string) string {
	dir, err := configDir()
	if err != nil || dir == "" {
		return ""
	}
	clean := filepath.Clean(claudeRoot)
	sum := sha256.Sum256([]byte(clean))
	return filepath.Join(dir, "compact-cache-"+hex.EncodeToString(sum[:6])+"-v"+strconv.Itoa(compactCacheVersion)+".gob")
}

func loadCompactCache(path, priceSig string) *compactCache {
	empty := &compactCache{
		Version:  compactCacheVersion,
		PriceSig: priceSig,
		Entries:  map[string]compactCacheEntry{},
	}
	if path == "" {
		return empty
	}
	f, err := os.Open(path) // #nosec G304 -- local cache path derived from configDir
	if err != nil {
		return empty
	}
	defer func() { _ = f.Close() }()
	var c compactCache
	if err := gob.NewDecoder(f).Decode(&c); err != nil {
		return empty
	}
	if c.Version != compactCacheVersion || c.PriceSig != priceSig || c.Entries == nil {
		return empty
	}
	return &c
}

func pruneCompactCache(c *compactCache, maxEntries int) {
	if c == nil || maxEntries <= 0 || len(c.Entries) <= maxEntries {
		return
	}
	type kv struct {
		k   string
		mod int64
	}
	all := make([]kv, 0, len(c.Entries))
	for k, v := range c.Entries {
		all = append(all, kv{k: k, mod: v.ModNano})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mod > all[j].mod })
	pruned := make(map[string]compactCacheEntry, maxEntries)
	for _, item := range all[:maxEntries] {
		pruned[item.k] = c.Entries[item.k]
	}
	c.Entries = pruned
}

func saveCompactCache(path string, c *compactCache) {
	if path == "" || c == nil {
		return
	}
	pruneCompactCache(c, compactCacheMax)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".compact-cache-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if err := gob.NewEncoder(tmp).Encode(c); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	_ = os.Chmod(tmpName, 0o600)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
	}
}
