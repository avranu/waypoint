package core

import "fmt"

// A candidate's state as the planner sees it.
const (
	candRunning  = "running"
	candPassed   = "passed"
	candFailed   = "failed"
	candConflict = "conflict"
	candLost     = "lost"
)

// lineEntry is a settled pull request in the line.
type lineEntry struct {
	PRID   int64
	Number int
	Head   string
	// Branch: this pull request can only be tested on its own branch (a
	// fork's, one that changes the CI workflow, a line that can't build
	// candidates), so at the front its branch is brought up to date and the
	// run on that head is its test.
	Branch bool
	// OnTip: the head holds the base's tip. FullPassed, FullRunning: the
	// full tier on the head. FullUrgent: that full run itself runs on the
	// urgent CI lane (i.e. the pull request carries ci-urgent, WP-2851).
	OnTip       bool
	FullPassed  bool
	FullRunning bool
	FullUrgent  bool
	// Urgent: its candidate should run on the urgent CI lane (ci-urgent PR or
	// confirmed base-recovery fixer on a red base, WP-2851).
	Urgent bool
}

// lineCand is a live candidate: Heads merged in order onto Base.
type lineCand struct {
	ID    int64
	Base  string
	Heads []stackHead
	State string
	// Merged: how many of Heads, from the first, the base's tip already
	// holds as merges in order (0 while the tip is Base); -1 when the tip
	// is anything else.
	Merged int
	// Reran: its failed jobs were run again once.
	Reran bool
	// ConflictPR: the pull request whose head didn't merge (candConflict).
	ConflictPR int64
	// BaseOnly: its run failed and every job that failed in it also fails on
	// the base's tip.
	BaseOnly bool
	// Urgent: built on an urgent candidate branch (wp-queue/...-urgent).
	Urgent bool
}

// lineSnap is a line as read once.
type lineSnap struct {
	// TipStale: the forge's read of the base doesn't show a merge Waypoint
	// just made. Nothing is decided on it.
	TipStale bool
	Entries  []lineEntry
	Cands    []lineCand
	// Saturated: jobs wait for runners, so the line starts one candidate
	// for its first BatchDepth places instead of two concurrent trains.
	Saturated  bool
	BatchDepth int
	// CleanStreak: consecutive recent non-conflict merged candidates with no
	// intervening failure (capped at cleanStreakForBatchFirst). When unsaturated
	// and CleanStreak < cleanStreakForBatchFirst, the planner hedges place 1
	// with an anchor [1] alongside batch [1..k] so a failure in #2..#k never
	// stalls the front PR.
	CleanStreak int
	// BaseRed: jobs fail on the base's tip; the line tests one place at a
	// time. FrontFixes: the front is the pull request that fixes them
	// (lineFixer's), so its failures are its own.
	BaseRed    bool
	FrontFixes bool
	// Tried: candKey of every (heads) set whose candidate ended on the
	// heads' account (failed, conflict), and, while BaseRed, of those that
	// ended base_red on this tip. The same heads aren't run again.
	Tried map[string]bool
}

// end_reason words of a candidate's row (migration 0187, WP-2520).
const (
	endMerged             = "merged"
	endFailed             = "failed"
	endConflict           = "conflict"
	endLost               = "lost"
	endNoRun              = "no_run"
	endNoMerge            = "no_merge"
	endLineChanged        = "line_changed"
	endBaseMoved          = "base_moved"
	endHeadMoved          = "head_moved"
	endFrontMergedOutside = "front_merged_outside"
	endHeadAddedAhead     = "head_added_ahead"
	endHeadLeftLine       = "head_left_line"
	endHeadMovedAhead     = "head_moved_ahead"
	endReordered          = "reordered"
	endRefused            = "refused"
	endReadyFailed        = "ready_failed"
	endDuplicate          = "duplicate"
	endBatchSplit         = "batch_split"
	endUnreadable         = "unreadable"
	endBaseRed            = "base_red"
	endUrgentLane         = "urgent_lane"
)

// isLineChangeEnd reports whether reason is one of the line/base mismatch
// cancellation reasons (WP-2520).
func isLineChangeEnd(reason string) bool {
	switch reason {
	case endLineChanged, endBaseMoved, endHeadMoved,
		endFrontMergedOutside, endHeadAddedAhead, endHeadLeftLine, endHeadMovedAhead, endReordered:
		return true
	}
	return false
}

type lineActionKind string

const (
	lineStart  lineActionKind = "start"
	lineEnd    lineActionKind = "end"
	lineRerun  lineActionKind = "rerun"
	lineMerge  lineActionKind = "merge"
	lineEject  lineActionKind = "eject"
	lineUpdate lineActionKind = "update"
)

type lineAction struct {
	Kind     lineActionKind
	PR       int64
	Cand     int64
	Heads    []stackHead
	Urgent   bool // lineStart: build on the urgent candidate branch (WP-2851)
	Conflict bool // lineEject: its head didn't merge
	Why      string
	// End: lineEnd's end_reason word.
	End string
}

// entriesUrgent reports whether any entry in es needs the urgent CI lane.
func entriesUrgent(es []lineEntry) bool {
	for _, e := range es {
		if e.Urgent {
			return true
		}
	}
	return false
}

// frontFullCovers reports whether the front's own full run on the base's tip
// already covers place 1 at the required CI lane, so no place-1 candidate is
// needed. A base-recovery fixer without the ci-urgent label runs its own PR
// checks on the normal lane, so it still needs an urgent place-1 candidate
// (WP-2851).
func frontFullCovers(front lineEntry) bool {
	if !front.OnTip || !front.FullRunning {
		return false
	}
	return !front.Urgent || front.FullUrgent
}

// candKey names a set of heads in order.
func candKey(heads []stackHead) string {
	k := ""
	for _, h := range heads {
		k += fmt.Sprintf("%d@%s ", h.PRID, h.SHA)
	}
	return k
}

// entryHeads is the heads of the line's first n places.
func entryHeads(es []lineEntry, n int) []stackHead {
	hs := make([]stackHead, 0, n)
	for _, e := range es[:n] {
		hs = append(hs, stackHead{PRID: e.PRID, Number: e.Number, SHA: e.Head})
	}
	return hs
}

// covers: how many of the line's first places c tests, 0 when it no longer
// matches the line: the base moved under it other than by its own heads
// merging, a head moved, or the order changed.
func (c lineCand) covers(es []lineEntry) int {
	if c.Merged < 0 || c.Merged >= len(c.Heads) {
		return 0
	}
	rest := c.Heads[c.Merged:]
	if len(rest) > len(es) {
		return 0
	}
	for i, h := range rest {
		if es[i].PRID != h.PRID || !sameSHA(es[i].Head, h.SHA) {
			return 0
		}
	}
	return len(rest)
}

// mismatchReason explains why c.covers(es) == 0 from the snapshot alone:
// base_moved, head_moved_ahead, head_moved, head_left_line, reordered, or
// head_added_ahead. Service.lineChangedWhy refines base_moved and
// head_left_line with pull-request state (front_merged_outside or a head
// that moved and left the line) when ending the row (WP-2520).
func (c lineCand) mismatchReason(es []lineEntry) (end, why string) {
	if c.Merged < 0 {
		return endBaseMoved, "base moved under the candidate"
	}
	if c.Merged >= len(c.Heads) {
		return endLineChanged, "the line changed under it"
	}
	rest := c.Heads[c.Merged:]
	byID := make(map[int64]int, len(es))
	for i, e := range es {
		byID[e.PRID] = i
	}
	var ownMoved *stackHead
	for i, h := range rest {
		idx, ok := byID[h.PRID]
		if !ok {
			continue
		}
		if !sameSHA(es[idx].Head, h.SHA) {
			if i < len(rest)-1 {
				return endHeadMovedAhead, fmt.Sprintf("#%d ahead of it moved", h.Number)
			}
			hh := h
			ownMoved = &hh
		}
	}
	if ownMoved != nil {
		return endHeadMoved, fmt.Sprintf("#%d's head moved", ownMoved.Number)
	}
	pos := make([]int, len(rest))
	for i, h := range rest {
		idx, ok := byID[h.PRID]
		if !ok {
			return endHeadLeftLine, fmt.Sprintf("#%d left the line", h.Number)
		}
		pos[i] = idx
	}
	for i := 0; i+1 < len(pos); i++ {
		if pos[i] > pos[i+1] {
			return endReordered, fmt.Sprintf("the line was reordered (#%d moved ahead of #%d)", rest[i+1].Number, rest[i].Number)
		}
	}
	inRest := make(map[int64]bool, len(rest))
	for _, h := range rest {
		inRest[h.PRID] = true
	}
	for _, e := range es {
		if !inRest[e.PRID] {
			return endHeadAddedAhead, fmt.Sprintf("#%d joined the line ahead of it", e.Number)
		}
	}
	return endHeadAddedAhead, "a pull request joined the line ahead of it"
}

// planLine decides what the line does now.
func planLine(s lineSnap) []lineAction {
	if s.TipStale {
		return nil
	}
	var acts []lineAction
	// Phase 1: structural invalidation and dedup only. Urgent-lane upgrades
	// live in Phase 3 alongside candidate starts so endUrgentLane is never
	// emitted without a concrete urgent replacement in the same step (WP-2851).
	by := map[int]lineCand{}
	for _, c := range s.Cands {
		n := c.covers(s.Entries)
		switch {
		case n == 0:
			end, why := c.mismatchReason(s.Entries)
			acts = append(acts, lineAction{Kind: lineEnd, Cand: c.ID, Why: why, End: end})
		case c.State == candLost:
			acts = append(acts, lineAction{Kind: lineEnd, Cand: c.ID, Why: "its run never came or never ended", End: endLost})
		default:
			if _, dup := by[n]; dup {
				acts = append(acts, lineAction{Kind: lineEnd, Cand: c.ID, Why: "another candidate tests the same places", End: endDuplicate})
				continue
			}
			by[n] = c
		}
	}
	if len(s.Entries) == 0 {
		return acts
	}
	front := s.Entries[0]

	if front.OnTip && front.FullPassed {
		return append(acts, lineAction{Kind: lineMerge, PR: front.PRID})
	}
	for n := 1; n <= len(s.Entries); n++ {
		if c, ok := by[n]; ok && c.State == candPassed {
			return append(acts, lineAction{Kind: lineMerge, PR: front.PRID, Cand: c.ID})
		}
	}

	ejected := false
	redEnded := map[string]bool{}
	// split: the batches ended here because they failed. bisectMax tracks the
	// smallest binary-bisection midpoint (n/2) of any failed batch in this step
	// so a failed batch of k splits cleanly to [0..k/2) instead of collapsing
	// straight to serial testing (WP-ADR179).
	split := map[string]bool{}
	bisectMax := 0
	// pendingRerun defers lineRerun until Phase 3 settles so a failed
	// non-urgent candidate that is upgraded to an urgent candidate is ended
	// and replaced instead of rerun on the normal lane.
	pendingRerun := map[int]lineCand{}
	flushReruns := func() {
		for n := 1; n <= len(s.Entries); n++ {
			if c, ok := pendingRerun[n]; ok {
				acts = append(acts, lineAction{Kind: lineRerun, Cand: c.ID})
				delete(pendingRerun, n)
			}
		}
	}
	cancelSupersets := func(failedN int, endReason, why string, deferToUrgentUpgrade bool) {
		for k := failedN + 1; k <= len(s.Entries); k++ {
			if sup, ok := by[k]; ok {
				// Preserve WP-2851 saturated urgent-lane upgrade semantics on
				// batch splits: when an urgent prefix batch splits under
				// saturation alongside a non-urgent superset, let Step 1 handle
				// urgent_lane upgrades (or keep the running batch when no
				// urgent replacement can start). On ejections (lineEject /
				// candConflict), Step 1 never runs so deferToUrgentUpgrade is
				// false and doomed supersets are cancelled immediately (7319.3).
				if deferToUrgentUpgrade && !sup.Urgent {
					continue
				}
				delete(pendingRerun, k)
				delete(by, k)
				acts = append(acts, lineAction{Kind: lineEnd, Cand: sup.ID, Why: why, End: endReason})
			}
		}
	}
	for n := 1; n <= len(s.Entries) && !ejected; n++ {
		c, ok := by[n]
		if !ok || c.State == candRunning {
			continue
		}
		switch {
		case c.State == candConflict:
			acts = append(acts, lineAction{Kind: lineEject, PR: c.ConflictPR, Cand: c.ID, Conflict: true, Why: "its head doesn't merge onto the pull requests ahead of it or the base"})
			cancelSupersets(n, endHeadLeftLine, "a candidate ahead conflicted; cancelling larger speculative train", false)
			ejected = true
		case c.State == candFailed && c.BaseOnly && s.BaseRed && !s.FrontFixes:
			acts = append(acts, lineAction{Kind: lineEnd, Cand: c.ID, Why: "it failed only what fails on the base's tip", End: endBaseRed})
			delete(by, n)
			redEnded[candKey(c.Heads[c.Merged:])] = true
		case c.State == candFailed && !c.Reran:
			pendingRerun[n] = c
			c.State = candRunning
			by[n] = c
		case c.State == candFailed:
			_, has := by[n-1]
			switch {
			case n == 1:
				acts = append(acts, lineAction{Kind: lineEject, PR: s.Entries[n-1].PRID, Cand: c.ID, Why: "the line's candidate failed on the base's tip with only its head merged"})
				cancelSupersets(n, endHeadLeftLine, "the front candidate failed; cancelling larger speculative train", false)
				ejected = true
			case has:
			default:
				acts = append(acts, lineAction{Kind: lineEnd, Cand: c.ID, Why: "the batch failed; bisecting to isolate the failing change", End: endBatchSplit})
				delete(by, n)
				cancelSupersets(n, endBatchSplit, "a prefix batch failed; cancelling larger speculative train to bisect", c.Urgent && s.Saturated)
				split[candKey(c.Heads[c.Merged:])] = true
				mid := max(1, n/2)
				if bisectMax == 0 || mid < bisectMax {
					bisectMax = mid
				}
			}
		}
	}
	if ejected {
		flushReruns()
		return acts
	}

	if front.Branch {
		flushReruns()
		if !front.OnTip || !front.FullRunning {
			acts = append(acts, lineAction{Kind: lineUpdate, PR: front.PRID})
		}
		return acts
	}

	places := min(len(s.Entries), batchMaxDepth)
	for i, e := range s.Entries[:places] {
		if e.Branch {
			places = i
			break
		}
	}
	if s.BaseRed {
		places = min(places, 1)
	}
	canStart := func(n int) bool {
		if n < 1 || n > places {
			return false
		}
		if n == 1 && frontFullCovers(front) {
			return false
		}
		heads := entryHeads(s.Entries, n)
		return !s.Tried[candKey(heads)] && !redEnded[candKey(heads)]
	}
	canStartOrUpgrade := func(n int) bool {
		if !canStart(n) || split[candKey(entryHeads(s.Entries, n))] {
			return false
		}
		if c, live := by[n]; live {
			return !c.Urgent && c.State == candRunning
		}
		return true
	}
	endForUrgent := func(n int, c lineCand) {
		delete(pendingRerun, n)
		delete(by, n)
		acts = append(acts, lineAction{Kind: lineEnd, Cand: c.ID, Why: "an urgent pull request needs the urgent CI lane", End: endUrgentLane})
	}
	start := func(n int, urgent bool) bool {
		if !canStart(n) || split[candKey(entryHeads(s.Entries, n))] {
			return false
		}
		if _, live := by[n]; live {
			return false
		}
		hs := entryHeads(s.Entries, n)
		acts = append(acts, lineAction{Kind: lineStart, Heads: hs, Urgent: urgent})
		by[n] = lineCand{Heads: hs, State: candRunning, Urgent: urgent}
		return true
	}
	// bisectStart starts the largest untried prefix <= want by halving on
	// tried/split sets (want -> want/2 -> ... -> 1), keeping candidates strictly
	// above minExclusive. Urgency is evaluated per prefix so bisecting a
	// [normal, urgent] pair starts [normal] on the normal CI lane.
	bisectStart := func(want, minExclusive int, allowUrgent bool) bool {
		n := min(want, places)
		for n > minExclusive {
			u := allowUrgent && entriesUrgent(s.Entries[:n])
			if start(n, u) {
				return true
			}
			if n == 1 {
				break
			}
			next := n / 2
			if next <= minExclusive {
				break
			}
			n = next
		}
		return false
	}

	depth := s.BatchDepth
	if depth <= 0 {
		depth = batchDefaultDepth
	}
	if bisectMax > 0 && bisectMax < depth {
		depth = bisectMax
	}
	primaryLimit := min(places, depth)

	// Any active rerun, fresh bisection, or prior failed/conflicted prefix on
	// the current entries suppresses speculative lookahead so we isolate the
	// failure cleanly without spawning supersets over a failing prefix.
	rerunning := len(pendingRerun) > 0
	for _, c := range by {
		if c.Reran {
			rerunning = true
			break
		}
	}
	bisecting := bisectMax > 0
	if !bisecting {
		for k := 1; k <= places; k++ {
			if s.Tried[candKey(entryHeads(s.Entries, k))] {
				bisecting = true
				break
			}
		}
	}

	// Step 1: isolate and prioritize urgent entries (ci-urgent or base-recovery
	// fixer) on the urgent CI lane, upgrading any covering non-urgent candidate
	// atomically in the same step (WP-2851). When bisecting or rerunning a
	// failing prefix, bound urgentScope by primaryLimit (and never start a
	// larger urgent superset over a pendingRerun candidate; 7262.2).
	urgentScope := places
	if s.Saturated || bisecting || rerunning {
		urgentScope = primaryLimit
	}
	if bisectMax > 0 && bisectMax < urgentScope {
		urgentScope = bisectMax
	}
	if len(pendingRerun) > 0 {
		minPending := 0
		for k := range pendingRerun {
			if minPending == 0 || k < minPending {
				minPending = k
			}
		}
		if minPending > 0 && minPending < urgentScope {
			urgentScope = minPending
		}
	}
	urgentN := 0
	for i := range urgentScope {
		if s.Entries[i].Urgent {
			urgentN = i + 1
		}
	}
	urgentCover := 0
	if frontFullCovers(front) {
		urgentCover = 1
	}
	for k, c := range by {
		if k > urgentCover && c.Urgent && c.State == candRunning {
			urgentCover = k
		}
	}
	urgentStarted := false
	if urgentN > urgentCover {
		target := 0
		for k := urgentN; k > urgentCover; k-- {
			if s.Entries[k-1].Urgent && canStartOrUpgrade(k) {
				target = k
				break
			}
		}
		if target > 0 {
			for k := urgentCover + 1; k <= len(s.Entries); k++ {
				if c, ok := by[k]; ok && !c.Urgent && c.State == candRunning && entriesUrgent(s.Entries[urgentCover:k]) {
					endForUrgent(k, c)
				}
			}
			if start(target, true) {
				urgentStarted = true
			}
			if s.Saturated {
				flushReruns()
				return acts
			}
		}
	}

	// Step 2 & 3: empirically calibrated adaptive merge-train scheduling
	// (WP-2589, WP-ADR179).
	//   - Saturated / bisecting / rerunning: 1 primary batch [1..primaryLimit]
	//     with binary bisection on tried/split prefixes.
	//   - Unsaturated & CleanStreak >= cleanStreakForBatchFirst (healthy repo):
	//     batch-first [1..primaryLimit] + 1 non-overlapping lookahead batch
	//     [1..min(places, maxCover+depth)] (at most 2 concurrent trains).
	//   - Unsaturated & CleanStreak < cleanStreakForBatchFirst (elevated flake
	//     or failure risk): hedge front PR with anchor [1] + batch [1..k]
	//     (at most 2 concurrent trains), so a failure in #2..#k never delays #1.
	if s.Saturated || bisecting || rerunning {
		if len(by) == 0 {
			want := primaryLimit
			if urgentN > 0 {
				want = urgentN
			}
			if !bisectStart(want, 0, urgentN > 0) && frontFullCovers(front) && places > 1 && !s.Saturated {
				bisectStart(primaryLimit, 1, false)
			}
		}
		flushReruns()
		return acts
	}

	if s.CleanStreak >= cleanStreakForBatchFirst {
		if len(by) == 0 {
			want := primaryLimit
			if urgentN > 0 {
				want = urgentN
			}
			if !bisectStart(want, 0, urgentN > 0) && frontFullCovers(front) && places > 1 {
				bisectStart(primaryLimit, 1, false)
			}
		}
		if !urgentStarted && len(by) < maxSpeculativeTrains {
			maxCover := 0
			if frontFullCovers(front) {
				maxCover = 1
			}
			for k, c := range by {
				if k > maxCover && c.State == candRunning {
					maxCover = k
				}
			}
			if maxCover > 0 && maxCover < places {
				lookahead := min(places, maxCover+depth)
				bisectStart(lookahead, maxCover, false)
			}
		}
		flushReruns()
		return acts
	}

	// Hedged unsaturated mode: [1] anchor + [1..k] batch (max 2 trains).
	// When Step 1 already launched an urgent prefix (urgentStarted), the
	// second speculative train for non-urgent PRs behind it rides on the normal
	// CI lane (allowUrgent=false) so non-urgent PRs never steal urgent slots.
	if len(by) < maxSpeculativeTrains && !frontFullCovers(front) {
		if _, has1 := by[1]; !has1 {
			start(1, urgentN >= 1 && entriesUrgent(s.Entries[:1]))
		}
	}
	if len(by) < maxSpeculativeTrains && places >= 2 {
		hasBatch := false
		for k := range by {
			if k >= 2 {
				hasBatch = true
				break
			}
		}
		if !hasBatch {
			want := max(primaryLimit, 2)
			if want > places {
				want = places
			}
			// Step 1 already launched any urgent prefix up to urgentN; the
			// speculative batch covering non-urgent PRs behind it stays on the
			// normal CI lane so non-urgent PRs never steal urgent slots (WP-2851).
			bisectStart(want, 1, false)
		}
	}

	flushReruns()
	return acts
}
