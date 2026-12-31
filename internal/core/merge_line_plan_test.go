package core

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

// e makes a line entry for pull request n (id n*10), head "h<n>", settled
// and behind the tip.
func e(n int) lineEntry {
	return lineEntry{PRID: int64(n) * 10, Number: n, Head: fmt.Sprintf("h%d", n)}
}

func onTip(en lineEntry, passed, running bool) lineEntry {
	en.OnTip, en.FullPassed, en.FullRunning = true, passed, running
	return en
}

func branch(en lineEntry) lineEntry  { en.Branch = true; return en }
func urgentE(en lineEntry) lineEntry { en.Urgent, en.FullUrgent = true, true; return en }
func fixerE(en lineEntry) lineEntry  { en.Urgent, en.FullUrgent = true, false; return en }

// cand makes a candidate id over the pull requests ns in order.
func cand(id int64, state string, ns ...int) lineCand {
	c := lineCand{ID: id, State: state}
	for _, n := range ns {
		c.Heads = append(c.Heads, stackHead{PRID: int64(n) * 10, Number: n, SHA: fmt.Sprintf("h%d", n)})
	}
	return c
}

func heads(ns ...int) []stackHead { return cand(0, "", ns...).Heads }

func tried(ns ...[]int) map[string]bool {
	m := map[string]bool{}
	for _, n := range ns {
		m[candKey(heads(n...))] = true
	}
	return m
}

func TestPlanLine(t *testing.T) {
	start := func(ns ...int) lineAction { return lineAction{Kind: lineStart, Heads: heads(ns...)} }
	startUrgent := func(ns ...int) lineAction { return lineAction{Kind: lineStart, Heads: heads(ns...), Urgent: true} }
	urgentC := func(c lineCand) lineCand { c.Urgent = true; return c }
	ends := func(id int64, why string) lineAction { return lineAction{Kind: lineEnd, Cand: id, End: why} }
	merge := func(n int, c int64) lineAction { return lineAction{Kind: lineMerge, PR: int64(n) * 10, Cand: c} }
	eject := func(n int, c int64, conflict bool) lineAction {
		return lineAction{Kind: lineEject, PR: int64(n) * 10, Cand: c, Conflict: conflict}
	}
	withMerged := func(c lineCand, m int) lineCand { c.Merged = m; return c }
	rerun := func(c lineCand) lineCand { c.Reran = true; return c }
	baseOnly := func(c lineCand) lineCand { c.BaseOnly = true; return c }

	tests := []struct {
		name string
		snap lineSnap
		want []lineAction
	}{
		{name: "stale tip decides nothing", snap: lineSnap{TipStale: true, Entries: []lineEntry{e(1)}}},
		{name: "empty line ends its candidates", snap: lineSnap{Cands: []lineCand{cand(5, candRunning, 1)}}, want: []lineAction{ends(5, endHeadLeftLine)}},
		{name: "empty line and nothing live", snap: lineSnap{}},
		{name: "front on the tip with a full pass merges without a candidate", snap: lineSnap{Entries: []lineEntry{onTip(e(1), true, false), e(2)}}, want: []lineAction{merge(1, 0)}},
		{name: "a passed candidate of place 1 merges", snap: lineSnap{Entries: []lineEntry{e(1), e(2)}, Cands: []lineCand{cand(5, candPassed, 1)}}, want: []lineAction{merge(1, 5)}},
		{name: "a passed candidate of place 2 merges while place 1's failed", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2)},
			Cands:   []lineCand{rerun(cand(5, candFailed, 1)), cand(6, candPassed, 1, 2)}}, want: []lineAction{merge(1, 6)}},
		{name: "failed, not rerun: rerun", snap: lineSnap{Entries: []lineEntry{e(1)}, Cands: []lineCand{cand(5, candFailed, 1)}}, want: []lineAction{{Kind: lineRerun, Cand: 5}}},
		{name: "failed, rerun, at place 1: eject the front", snap: lineSnap{Entries: []lineEntry{e(1), e(2)}, Cands: []lineCand{rerun(cand(5, candFailed, 1))}}, want: []lineAction{eject(1, 5, false)}},
		{name: "failed at place 2 with place 1 passed: the front merges on place 1's candidate", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2)},
			Cands:   []lineCand{cand(5, candPassed, 1), rerun(cand(6, candFailed, 1, 2))}}, want: []lineAction{merge(1, 5)}},
		{name: "failed at place 2, place 1 running: nothing", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2)},
			Cands:   []lineCand{cand(5, candRunning, 1), rerun(cand(6, candFailed, 1, 2))}}},
		{name: "failed batch ends and bisects to the front half", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2)}, BatchDepth: 2,
			Cands: []lineCand{rerun(cand(6, candFailed, 1, 2))}}, want: []lineAction{ends(6, endBatchSplit), start(1)}},
		{name: "saturated: a failed batch of eight bisects to four places, not the same eight", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3), e(4), e(5), e(6), e(7), e(8), e(9)}, Saturated: true, BatchDepth: 8,
			Cands: []lineCand{rerun(cand(6, candFailed, 1, 2, 3, 4, 5, 6, 7, 8))}}, want: []lineAction{ends(6, endBatchSplit), start(1, 2, 3, 4)}},
		{name: "saturated: a failed batch of two is followed by the front alone", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3)}, Saturated: true, BatchDepth: 2,
			Cands: []lineCand{rerun(cand(6, candFailed, 1, 2))}}, want: []lineAction{ends(6, endBatchSplit), start(1)}},
		{name: "a tried batch isn't started again", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2)}, Saturated: true, BatchDepth: 2, Tried: tried([]int{1, 2})}, want: []lineAction{start(1)}},
		{name: "conflict ejects the pull request that didn't merge", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2)},
			Cands:   []lineCand{func() lineCand { c := cand(6, candConflict, 1, 2); c.ConflictPR = 20; return c }()}},
			want: []lineAction{eject(2, 6, true)}},
		{name: "lost ends and starts afresh", snap: lineSnap{Entries: []lineEntry{e(1)}, Cands: []lineCand{cand(5, candLost, 1)}}, want: []lineAction{ends(5, endLost), start(1)}},
		{name: "head moved: candidate ends", snap: lineSnap{
			Entries: []lineEntry{{PRID: 10, Number: 1, Head: "other"}},
			Cands:   []lineCand{cand(5, candRunning, 1)}}, want: []lineAction{ends(5, endHeadMoved), {Kind: lineStart, Heads: []stackHead{{PRID: 10, Number: 1, SHA: "other"}}}}},
		{name: "head moved ahead: multi-head candidate ends with head_moved_ahead", snap: lineSnap{
			Entries: []lineEntry{{PRID: 10, Number: 1, Head: "other"}, e(2)},
			Cands:   []lineCand{cand(5, candRunning, 1, 2)}}, want: []lineAction{ends(5, endHeadMovedAhead), {Kind: lineStart, Heads: []stackHead{{PRID: 10, Number: 1, SHA: "other"}}}, {Kind: lineStart, Heads: []stackHead{{PRID: 10, Number: 1, SHA: "other"}, {PRID: 20, Number: 2, SHA: "h2"}}}}},
		// c10851: a head ahead that left the line is passed over, not the end
		// of the search: the candidate's own head that moved is still found.
		{name: "own head moved while one ahead left the line: head_moved", snap: lineSnap{
			Entries: []lineEntry{{PRID: 20, Number: 2, Head: "other"}},
			Cands:   []lineCand{cand(5, candRunning, 1, 2)}}, want: []lineAction{ends(5, endHeadMoved), {Kind: lineStart, Heads: []stackHead{{PRID: 20, Number: 2, SHA: "other"}}}}},
		{name: "head added ahead: candidate ends with head_added_ahead", snap: lineSnap{
			Entries: []lineEntry{e(3), e(1), e(2)},
			Cands:   []lineCand{cand(5, candRunning, 1, 2)}}, want: []lineAction{ends(5, endHeadAddedAhead), start(3), start(3, 1)}},
		{name: "order changed: candidate ends", snap: lineSnap{
			Entries: []lineEntry{e(2), e(1)},
			Cands:   []lineCand{cand(5, candRunning, 1, 2)}}, want: []lineAction{ends(5, endReordered), start(2), start(2, 1)}},
		{name: "tip is something else (merged -1): candidate ends", snap: lineSnap{
			Entries: []lineEntry{e(1)}, Cands: []lineCand{withMerged(cand(5, candRunning, 1), -1)}}, want: []lineAction{ends(5, endBaseMoved), start(1)}},
		{name: "merged 1 keeps a 3-head candidate valid for the remaining two", snap: lineSnap{
			Entries: []lineEntry{e(2), e(3)},
			Cands:   []lineCand{withMerged(cand(5, candPassed, 1, 2, 3), 1)}}, want: []lineAction{merge(2, 5)}},
		{name: "duplicates: the second ends", snap: lineSnap{
			Entries: []lineEntry{e(1)}, Cands: []lineCand{cand(5, candRunning, 1), cand(6, candRunning, 1)}}, want: []lineAction{ends(6, endDuplicate)}},
		{name: "saturated starts one batch of BatchDepth", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3)}, Saturated: true, BatchDepth: 2}, want: []lineAction{start(1, 2)}},
		{name: "saturated covers up to BatchDepth of ten places", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3), e(4), e(5), e(6), e(7), e(8), e(9), e(10)}, Saturated: true, BatchDepth: 8}, want: []lineAction{start(1, 2, 3, 4, 5, 6, 7, 8)}},
		{name: "saturated with fewer entries than BatchDepth covers them all", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3)}, Saturated: true, BatchDepth: 8}, want: []lineAction{start(1, 2, 3)}},
		{name: "saturated stops before a branch entry", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3), e(4), e(5), branch(e(6)), e(7), e(8)}, Saturated: true, BatchDepth: 8}, want: []lineAction{start(1, 2, 3, 4, 5)}},
		{name: "not saturated with ten entries and clean streak starts one batch up to BatchDepth (cap 8)", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3), e(4), e(5), e(6), e(7), e(8), e(9), e(10)}, BatchDepth: 8, CleanStreak: cleanStreakForBatchFirst}, want: []lineAction{start(1, 2, 3, 4, 5, 6, 7, 8)}},
		{name: "not saturated with six entries, clean streak, and BatchDepth 3 starts primary batch and one speculative lookahead", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3), e(4), e(5), e(6)}, BatchDepth: 3, CleanStreak: cleanStreakForBatchFirst}, want: []lineAction{start(1, 2, 3), start(1, 2, 3, 4, 5, 6)}},
		{name: "saturated with one live starts none", snap: lineSnap{
			Entries: []lineEntry{e(1), e(2), e(3)}, Saturated: true, BatchDepth: 2, Cands: []lineCand{cand(5, candRunning, 1, 2)}}},
		{name: "branch front not on the tip is updated", snap: lineSnap{Entries: []lineEntry{branch(e(1)), e(2)}}, want: []lineAction{{Kind: lineUpdate, PR: 10}}},
		{name: "branch front on the tip and running: nothing, no candidates behind", snap: lineSnap{
			Entries: []lineEntry{branch(onTip(e(1), false, true)), e(2)}}},
		{name: "branch front on the tip with no run is updated: a held draft is marked ready, which runs the full tier", snap: lineSnap{
			Entries: []lineEntry{branch(onTip(e(1), false, false)), e(2)}}, want: []lineAction{{Kind: lineUpdate, PR: 10}}},
		{name: "branch entry at place 2 limits candidates to place 1", snap: lineSnap{Entries: []lineEntry{e(1), branch(e(2)), e(3)}}, want: []lineAction{start(1)}},
		{name: "default batch depth hedges place 1 and batch of 2 when unsaturated without clean streak", snap: lineSnap{Entries: []lineEntry{e(1), e(2), e(3), e(4)}}, want: []lineAction{start(1), start(1, 2)}},
		{name: "front on the tip with its full run going gets one batch behind it, no place-1 candidate", snap: lineSnap{
			Entries: []lineEntry{onTip(e(1), false, true), e(2), e(3)}}, want: []lineAction{start(1, 2)}},
		{name: "red base: the front alone is started", snap: lineSnap{BaseRed: true, Entries: []lineEntry{e(1), e(2), e(3)}}, want: []lineAction{start(1)}},
		{name: "red base saturated: the front alone", snap: lineSnap{BaseRed: true, Saturated: true, BatchDepth: 3, Entries: []lineEntry{e(1), e(2), e(3)}}, want: []lineAction{start(1)}},
		{name: "red base, a candidate failed only what the base fails: it ends base_red and nothing else", snap: lineSnap{BaseRed: true,
			Entries: []lineEntry{e(1), e(2)}, Cands: []lineCand{baseOnly(cand(5, candFailed, 1))}}, want: []lineAction{ends(5, endBaseRed)}},
		{name: "red base, a candidate whose first head merged failed only what the base fails: the head left isn't started again", snap: lineSnap{BaseRed: true,
			Entries: []lineEntry{e(2), e(3)}, Cands: []lineCand{withMerged(baseOnly(cand(5, candFailed, 1, 2)), 1)}}, want: []lineAction{ends(5, endBaseRed)}},
		{name: "red base, a candidate failed its own: rerun once", snap: lineSnap{BaseRed: true,
			Entries: []lineEntry{e(1), e(2)}, Cands: []lineCand{cand(5, candFailed, 1)}}, want: []lineAction{{Kind: lineRerun, Cand: 5}}},
		{name: "red base, a candidate failed its own again: ejected", snap: lineSnap{BaseRed: true,
			Entries: []lineEntry{e(1), e(2)}, Cands: []lineCand{rerun(cand(5, candFailed, 1))}}, want: []lineAction{eject(1, 5, false)}},
		{name: "red base, a pass merges", snap: lineSnap{BaseRed: true,
			Entries: []lineEntry{e(1), e(2)}, Cands: []lineCand{cand(5, candPassed, 1)}}, want: []lineAction{merge(1, 5)}},
		{name: "red base, the front's heads tried: nothing starts", snap: lineSnap{BaseRed: true, Tried: tried([]int{1}),
			Entries: []lineEntry{e(1), e(2)}}},
		{name: "red base the front fixes: its base-only failure is its own (rerun)", snap: lineSnap{BaseRed: true, FrontFixes: true,
			Entries: []lineEntry{e(1)}, Cands: []lineCand{baseOnly(cand(5, candFailed, 1))}}, want: []lineAction{{Kind: lineRerun, Cand: 5}}},
		{name: "red base the front fixes: its base-only failure ejects after the rerun", snap: lineSnap{BaseRed: true, FrontFixes: true,
			Entries: []lineEntry{e(1)}, Cands: []lineCand{rerun(baseOnly(cand(5, candFailed, 1)))}}, want: []lineAction{eject(1, 5, false)}},
		{name: "red base: a head that doesn't merge is ejected", snap: lineSnap{BaseRed: true,
			Entries: []lineEntry{e(1), e(2)},
			Cands:   []lineCand{func() lineCand { c := cand(6, candConflict, 1, 2); c.ConflictPR = 20; return c }()}}, want: []lineAction{eject(2, 6, true)}},
		{name: "red base: a branch front is updated", snap: lineSnap{BaseRed: true, Entries: []lineEntry{branch(e(1)), e(2)}}, want: []lineAction{{Kind: lineUpdate, PR: 10}}},
		{name: "urgent front gets urgent candidate while non-urgent behind rides one normal lookahead batch", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), e(2), e(3)}}, want: []lineAction{startUrgent(1), start(1, 2)}},
		{name: "saturated urgent front isolates urgent prefix from non-urgent PRs", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), e(2), e(3)}, Saturated: true, BatchDepth: 4}, want: []lineAction{startUrgent(1)}},
		{name: "saturated urgent behind non-urgent holder batches through the urgent PR", snap: lineSnap{
			Entries: []lineEntry{e(1), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 4}, want: []lineAction{startUrgent(1, 2)}},
		{name: "running non-urgent candidate upgrades when front becomes urgent", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1))}, Cands: []lineCand{cand(5, candRunning, 1)}}, want: []lineAction{ends(5, endUrgentLane), startUrgent(1)}},
		{name: "passed non-urgent candidate merges instead of upgrading", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1))}, Cands: []lineCand{cand(5, candPassed, 1)}}, want: []lineAction{merge(1, 5)}},
		{name: "running urgent candidate is kept if entry is no longer urgent", snap: lineSnap{
			Entries: []lineEntry{e(1)}, Cands: []lineCand{urgentC(cand(5, candRunning, 1))}}},
		{name: "saturation flip keeps speculative candidate when urgent front already has an urgent candidate", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), e(2)}, Saturated: true, BatchDepth: 2,
			Cands: []lineCand{urgentC(cand(5, candRunning, 1)), cand(6, candRunning, 1, 2)}}},
		{name: "saturated non-urgent batch upgrades to isolated urgent front when front becomes urgent", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), e(2)}, Saturated: true, BatchDepth: 2,
			Cands: []lineCand{cand(6, candRunning, 1, 2)}}, want: []lineAction{ends(6, endUrgentLane), startUrgent(1)}},
		{name: "saturated urgent front already on tip and full-running keeps speculative batch", snap: lineSnap{
			Entries: []lineEntry{onTip(urgentE(e(1)), false, true), e(2)}, Saturated: true, BatchDepth: 2,
			Cands: []lineCand{cand(6, candRunning, 1, 2)}}},
		{name: "saturated urgent front on tip and full-passed merges without cancelling speculative batch", snap: lineSnap{
			Entries: []lineEntry{onTip(urgentE(e(1)), true, false), e(2)}, Saturated: true, BatchDepth: 2,
			Cands: []lineCand{cand(6, candRunning, 1, 2)}}, want: []lineAction{merge(1, 0)}},
		{name: "saturated urgent front covered by passed non-urgent candidate merges without cancelling speculative batch", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), e(2)}, Saturated: true, BatchDepth: 2,
			Cands: []lineCand{cand(5, candPassed, 1), cand(6, candRunning, 1, 2)}}, want: []lineAction{merge(1, 5)}},
		{name: "saturated urgent front already on tip and full-running starts no duplicate place-1 candidate", snap: lineSnap{
			Entries: []lineEntry{onTip(urgentE(e(1)), false, true), e(2)}, Saturated: true, BatchDepth: 2}},
		{name: "saturated non-urgent batch covering uncovered second urgent PR behind on-tip urgent front upgrades", snap: lineSnap{
			Entries: []lineEntry{onTip(urgentE(e(1)), false, true), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 3,
			Cands: []lineCand{cand(6, candRunning, 1, 2, 3)}}, want: []lineAction{ends(6, endUrgentLane), startUrgent(1, 2)}},
		{name: "saturated non-urgent batch covering uncovered second urgent PR behind place-1 urgent candidate upgrades to urgent prefix", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 3,
			Cands: []lineCand{urgentC(cand(5, candRunning, 1)), cand(6, candRunning, 1, 2, 3)}}, want: []lineAction{ends(6, endUrgentLane), startUrgent(1, 2)}},
		{name: "saturated non-urgent batch covering uncovered urgent PR behind non-urgent place-1 candidate upgrades to urgent prefix", snap: lineSnap{
			Entries: []lineEntry{e(1), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 3,
			Cands: []lineCand{cand(5, candRunning, 1), cand(6, candRunning, 1, 2, 3)}}, want: []lineAction{ends(6, endUrgentLane), startUrgent(1, 2)}},
		{name: "saturated non-urgent batch covering urgent PR behind place-1 candidate is kept when urgent prefix already tried", snap: lineSnap{
			Entries: []lineEntry{e(1), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 3, Tried: tried([]int{1, 2}),
			Cands: []lineCand{cand(5, candRunning, 1), cand(6, candRunning, 1, 2, 3)}}},
		{name: "saturated non-urgent batch behind urgent candidate covering all urgent entries is kept", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 3,
			Cands: []lineCand{urgentC(cand(5, candRunning, 1, 2)), cand(6, candRunning, 1, 2, 3)}}},
		{name: "saturated rerun-exhausted failing urgent candidate splits without cancelling non-urgent batch when no urgent replacement can start", snap: lineSnap{
			Entries: []lineEntry{e(1), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 4,
			Cands: []lineCand{urgentC(rerun(cand(5, candFailed, 1, 2))), cand(6, candRunning, 1, 2, 3)}}, want: []lineAction{ends(5, endBatchSplit)}},
		{name: "saturated rerun-exhausted failing urgent candidate falls back to urgent front and upgrades non-urgent batch", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 4,
			Cands: []lineCand{urgentC(rerun(cand(5, candFailed, 1, 2))), cand(6, candRunning, 1, 2, 3)}}, want: []lineAction{ends(5, endBatchSplit), ends(6, endUrgentLane), startUrgent(1)}},
		{name: "saturated urgent candidate due for rerun still shields speculative non-urgent batch", snap: lineSnap{
			Entries: []lineEntry{e(1), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 4,
			Cands: []lineCand{urgentC(cand(5, candFailed, 1, 2)), cand(6, candRunning, 1, 2, 3)}}, want: []lineAction{{Kind: lineRerun, Cand: 5}}},
		{name: "failed non-urgent candidate before rerun upgrades to urgent lane instead of rerunning normally", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1))},
			Cands:   []lineCand{cand(5, candFailed, 1)}}, want: []lineAction{ends(5, endUrgentLane), startUrgent(1)}},
		{name: "saturated failed non-urgent batch before rerun upgrades to isolated urgent prefix", snap: lineSnap{
			Entries: []lineEntry{e(1), urgentE(e(2)), e(3)}, Saturated: true, BatchDepth: 4,
			Cands: []lineCand{cand(6, candFailed, 1, 2, 3)}}, want: []lineAction{ends(6, endUrgentLane), startUrgent(1, 2)}},
		{name: "failed non-urgent candidate already reran still ejects urgent front", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1))},
			Cands:   []lineCand{rerun(cand(5, candFailed, 1))}}, want: []lineAction{eject(1, 5, false)}},
		{name: "red base base-only failed non-urgent candidate ends base_red even when front is urgent", snap: lineSnap{
			BaseRed: true, Entries: []lineEntry{urgentE(e(1))},
			Cands: []lineCand{baseOnly(cand(5, candFailed, 1))}}, want: []lineAction{ends(5, endBaseRed)}},
		{name: "ci-urgent front on tip with urgent full run keeps existing place-1 candidate instead of cancelling without replacement", snap: lineSnap{
			Entries: []lineEntry{onTip(urgentE(e(1)), false, true)},
			Cands:   []lineCand{cand(5, candRunning, 1)}}},
		{name: "base-recovery fixer without ci-urgent on tip with normal full run starts urgent place-1 candidate", snap: lineSnap{
			BaseRed: true, FrontFixes: true, Entries: []lineEntry{onTip(fixerE(e(1)), false, true), e(2)}}, want: []lineAction{startUrgent(1)}},
		{name: "base-recovery fixer without ci-urgent on tip with normal full run upgrades running place-1 candidate", snap: lineSnap{
			BaseRed: true, FrontFixes: true, Entries: []lineEntry{onTip(fixerE(e(1)), false, true), e(2)},
			Cands: []lineCand{cand(5, candRunning, 1)}}, want: []lineAction{ends(5, endUrgentLane), startUrgent(1)}},
		{name: "saturated base-recovery fixer without ci-urgent on tip with normal full run upgrades running place-1 candidate", snap: lineSnap{
			BaseRed: true, FrontFixes: true, Saturated: true, BatchDepth: 3, Entries: []lineEntry{onTip(fixerE(e(1)), false, true), e(2)},
			Cands: []lineCand{cand(5, candRunning, 1)}}, want: []lineAction{ends(5, endUrgentLane), startUrgent(1)}},
		{name: "conflict ejection does not spuriously cancel running candidate for urgent lane on the same step", snap: lineSnap{
			Entries: []lineEntry{urgentE(e(1)), e(2)},
			Cands:   []lineCand{cand(5, candRunning, 1), func() lineCand { c := cand(6, candConflict, 1, 2); c.ConflictPR = 20; return c }()}},
			want: []lineAction{eject(2, 6, true)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := planLine(tt.snap)
			for i := range got {
				got[i].Why = ""
			}
			// Atomic urgent-upgrade invariant: never cancel a candidate for
			// the urgent lane without starting an urgent replacement in the
			// same step.
			var hasEndUrgent, hasStartUrgent bool
			for _, a := range got {
				if a.Kind == lineEnd && a.End == endUrgentLane {
					hasEndUrgent = true
				}
				if a.Kind == lineStart && a.Urgent {
					hasStartUrgent = true
				}
			}
			if hasEndUrgent && !hasStartUrgent {
				t.Errorf("planLine emitted %s without a paired urgent start: %+v", endUrgentLane, got)
			}
			if len(got) == 0 && len(tt.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("planLine:\n got  %+v\n want %+v", got, tt.want)
			}
		})
	}
}

// A candidate that fails only what fails on the base ends as base_red, which
// isn't counted against its heads.
func TestPlanLineBaseRedEndReason(t *testing.T) {
	c := cand(5, candFailed, 1)
	c.BaseOnly = true
	got := planLine(lineSnap{BaseRed: true, Entries: []lineEntry{e(1)}, Cands: []lineCand{c}})
	if len(got) != 1 || got[0].Kind != lineEnd || got[0].End != endBaseRed {
		t.Fatalf("got %+v", got)
	}
}

// F14: the line's one order: the marked-ready holder, the
// base's fixer, ci-urgent ones, then the time armed, then the number.
func TestLineSortOrder(t *testing.T) {
	at := func(m int) *time.Time { v := time.Date(2026, 11, 1, 0, m, 0, 0, time.UTC); return &v }
	mk := func(n int, armed int) *PullRequest {
		return &PullRequest{ID: int64(n) * 10, Number: n, State: "open", ArmedAt: at(armed)}
	}
	holder := mk(9, 50)
	holder.WipAuto, holder.ReadyAt = true, at(1)
	urgent := mk(8, 40)
	urgent.Labels = []string{CIUrgentLabel}
	fixer := mk(7, 30)
	early := mk(6, 5)
	late := mk(5, 10)
	tie := mk(4, 10)
	prs := []*PullRequest{late, tie, fixer, urgent, holder, early}
	lineSort(prs, fixer.ID)
	var got []int
	for _, p := range prs {
		got = append(got, p.Number)
	}
	if want := []int{9, 7, 8, 6, 4, 5}; !reflect.DeepEqual(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
	lineSort(prs, 0)
	got = got[:0]
	for _, p := range prs {
		got = append(got, p.Number)
	}
	if want := []int{9, 8, 6, 4, 5, 7}; !reflect.DeepEqual(got, want) {
		t.Errorf("order without a fixer %v, want %v", got, want)
	}
}
