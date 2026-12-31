package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (r lineRef) stub() *PullRequest {
	return &PullRequest{ForgeID: r.forge, Repo: r.repo, BaseRef: r.base}
}

func lineOf(pr *PullRequest) lineRef {
	return lineRef{forge: pr.ForgeID, repo: pr.Repo, base: pr.BaseRef}
}

const (
	// lineFallbackFor: a base whose candidates found no run or no merge, or
	// whose merge the forge refused, builds none for this long (the line
	// tests each pull request on its own branch meanwhile).
	lineFallbackFor = 24 * time.Hour
	// lineRerunSettle: the forge's old failure reads as the candidate's
	// result for this long after its failed jobs were run again.
	lineRerunSettle = 3 * time.Minute
	// lineRerunRetry: how long after a forge refused a candidate's re-run it
	// is asked again, so a forge that goes on refusing isn't asked on every
	// step of the line.
	lineRerunRetry = 5 * time.Minute
	// lineTriedWithin bounds the head sets the line remembers failing.
	lineTriedWithin = 24 * time.Hour
	lineTriedMax    = 60
	// candFailDescPrefix starts the commit-status description lineEjectAct
	// posts onto a PR head when its merge-line candidate fails; shared with
	// babysit_base_red.go so candidate-failure detection cannot drift (WP-2953).
	candFailDescPrefix = "failed on the merge line's candidate "
)

// lineCandidatesOn: the repo's line builds candidates unless its policy says
// off (a pull request is then tested on its own branch, as when the forge
// can't build candidates). A repo attached to several projects is off when
// any of its rows says off; no row at all is on. A read that fails is off:
// testing on the pull request's own branch is the safe mode.
func (s *Service) lineCandidatesOn(ctx context.Context, ref lineRef) bool {
	var v sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT min(line_candidates) FROM project_repos WHERE forge_id = ? AND repo = ? COLLATE NOCASE`,
		ref.forge, ref.repo).Scan(&v); err != nil {
		s.log.WarnContext(ctx, "read line_candidates of a repo", "forge", ref.forge, "repo", ref.repo, "err", err)
		return false
	}
	return !v.Valid || v.Int64 != 0
}

// candPoll is what a candidate's run says now. Reading it changes nothing
// but a pass, which is recorded.
type candPoll struct {
	state  string
	reason string
	note   string
	check  CommitCheck
	failed []string
	k      int
	onBase bool
}

// lineState is one reading of a line.
type lineState struct {
	ref         lineRef
	f           *Forge
	style       string
	candOK      bool
	snap        lineSnap
	prs         map[int64]*PullRequest
	order       []*PullRequest
	held        map[int64]string
	rows        map[int64]*queueStack
	polls       map[int64]candPoll
	tip         string
	frontBehind bool
	dropped     []*PullRequest
	failing     map[string]bool
	red         string
	redWaits    bool
}

// lineMemberWhere is what holds a place in a line: armed, in it (queued_at),
// and watched by a babysit that moves it on or by none.
const lineMemberWhere = `p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref = ? AND p.state IN ('open','draft')
		  AND p.armed_at IS NOT NULL AND p.outside = 0 AND p.queued_at IS NOT NULL
		  AND (EXISTS (SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL AND b.state IN (?, ?, ?, ?))
		       OR NOT EXISTS (SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL))`

// lineHolds: the pull request still holds its place in the line, read now. A
// step reads the line once and acts on that for as long as its calls to the
// forge take. A babysit that takes the pull request out (a round's change
// waits for a person, its checks failed on the runner) goes through
// leaveQueue, which waits for the line's lock the step holds, so it can't
// take it out between this read and the step's forge calls (WP-1706). This
// read stays for what doesn't take the lock (the disarm and end paths write
// queued_at in their own transactions) and for a pull request whose babysit
// changed state since the step read the line. A read that fails is "no": the
// next step asks again.
func (s *Service) lineHolds(ctx context.Context, ref lineRef, prID int64) bool {
	var n int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pull_requests p WHERE p.id = ? AND `+lineMemberWhere,
		prID, ref.forge, ref.repo, ref.base, queueStates[0], queueStates[1], queueStates[2], queueStates[3]).Scan(&n); err != nil {
		s.log.WarnContext(ctx, "read whether a pull request is still in the merge line", "pr", prID, "err", err)
		return false
	}
	return n > 0
}

// lineMembers are the armed pull requests that hold a place in the line,
// unordered.
func (s *Service) lineMembers(ctx context.Context, ref lineRef) ([]*PullRequest, error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p WHERE `+lineMemberWhere,
		ref.forge, ref.repo, ref.base, queueStates[0], queueStates[1], queueStates[2], queueStates[3])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// lineSort is the line's one ordering: the pull request Waypoint marked
// ready, then the one that fixes a red base, then ci-urgent ones, then the
// order they were armed in, then number. The fixer goes ahead of urgent ones:
// on a red base an urgent pull request's run fails with the base (WP-1700).
// fixer is the pull request that fixes the base, 0 for none.
func lineSort(prs []*PullRequest, fixer int64) {
	rank := func(p *PullRequest) int {
		switch {
		case queueHolder(p):
			return 0
		case p.ID == fixer:
			return 1
		case p.urgent():
			return 2
		}
		return 3
	}
	slices.SortStableFunc(prs, func(a, b *PullRequest) int {
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra - rb
		}
		if queueHolder(a) && queueHolder(b) && !a.ReadyAt.Equal(*b.ReadyAt) {
			return a.ReadyAt.Compare(*b.ReadyAt)
		}
		if a.ArmedAt != nil && b.ArmedAt != nil && !a.ArmedAt.Equal(*b.ArmedAt) {
			return a.ArmedAt.Compare(*b.ArmedAt)
		}
		return a.Number - b.Number
	})
}

// lineFixer is the pull request that fixes what fails on the base's tip (at
// most one per tip: the first by order that does). tip is the base's tip as
// the forge says it, so the line reads one tip for its fixer, its red test
// and its candidates; "" reads the tip Waypoint last stored.
func (s *Service) lineFixer(ctx context.Context, prs []*PullRequest, tip string) (fixer int64, failing map[string]bool, err error) {
	return s.lineFixerMode(ctx, prs, tip, true)
}

func (s *Service) lineFixerMode(ctx context.Context, prs []*PullRequest, tip string, allowForge bool) (fixer int64, failing map[string]bool, err error) {
	if len(prs) == 0 {
		return 0, nil, nil
	}
	if tip == "" {
		tip, failing, err = s.baseFailing(ctx, prs[0])
	} else {
		failing, err = s.baseFailingAt(ctx, prs[0], tip)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("read what fails on the base's tip: %w", err)
	}
	if len(failing) == 0 {
		return 0, nil, nil
	}
	for _, p := range prs {
		if queueHolder(p) || p.HeadSHA == "" {
			continue
		}
		var fixes bool
		if allowForge {
			fixes, err = s.fixesBase(ctx, p, tip, failing)
		} else {
			fixes, err = s.fixesBaseCached(ctx, p, tip, failing)
		}
		if err != nil {
			return 0, nil, err
		}
		if fixes {
			return p.ID, failing, nil
		}
	}
	return 0, failing, nil
}

// lineOrder puts prs in the line's order, the pull request that fixes a red
// base in its place (lineSort), and says which one that is and what fails on
// the base's tip. tip is as lineFixer's.
func (s *Service) lineOrder(ctx context.Context, prs []*PullRequest, tip string) (fixer int64, failing map[string]bool, err error) {
	return s.lineOrderMode(ctx, prs, tip, true)
}

// lineOrderCached is lineOrder without outbound forge calls: it reads stored
// checks from SQLite and uses only cached s.baseRed ancestry entries populated
// by the merge line (WP-2867).
func (s *Service) lineOrderCached(ctx context.Context, prs []*PullRequest, tip string) (fixer int64, failing map[string]bool, err error) {
	return s.lineOrderMode(ctx, prs, tip, false)
}

func (s *Service) lineOrderMode(ctx context.Context, prs []*PullRequest, tip string, allowForge bool) (fixer int64, failing map[string]bool, err error) {
	lineSort(prs, 0)
	if fixer, failing, err = s.lineFixerMode(ctx, prs, tip, allowForge); err != nil {
		return 0, nil, err
	}
	lineSort(prs, fixer)
	return fixer, failing, nil
}

// liveCandPin is a live candidate's ordered heads used to pin active
// candidates against ArmedAt preemption and protect their members from
// background audit-queue flapping (WP-ADR179).
type liveCandPin struct {
	ID           int64
	State        string
	Urgent       bool
	Heads        []stackHead
	MergedPrefix int // count of leading heads already in state='merged'
}

// loadLiveStacks reads all open (ended_at IS NULL) queue_stacks rows for ref
// once per lineGather so both candidate pinning and lineCands share a single
// DB query (7271.1 / 7262.33).
func (s *Service) loadLiveStacks(ctx context.Context, f *Forge, ref lineRef) ([]*queueStack, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+stackCols+` FROM queue_stacks WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND ended_at IS NULL ORDER BY id`,
		ref.forge, ref.repo, ref.base)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var live []*queueStack
	for rows.Next() {
		st, err := scanStack(rows)
		if err != nil {
			s.log.WarnContext(ctx, "read a live candidate", "err", err)
			if st == nil || st.ID == 0 {
				return nil, fmt.Errorf("read a live candidate: %w", err)
			}
			if err := s.candEnd(ctx, f, st, stackCancelled, endUnreadable, "its row could not be read"); err != nil {
				return nil, fmt.Errorf("end an unreadable candidate: %w", err)
			}
			continue
		}
		live = append(live, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return live, nil
}

// tentativeRunningHeads extracts running-candidate HeadSHAs from live
// queue_stacks rows for the initial member standing check before lineCands
// validates base tips and runs, skipping duplicate-commit old batches and
// ceiling-expired rows (7319.1). Any member kept solely by this shield is
// re-checked once lineCands validates which running candidates are actually
// still alive.
func tentativeRunningHeads(live []*queueStack, now time.Time) map[int64]string {
	byCommit := map[string]int{}
	for _, st := range live {
		byCommit[st.CommitSHA]++
	}
	runningHeads := map[int64]string{}
	for _, st := range live {
		if st.State != stackRunning || byCommit[st.CommitSHA] > 1 || now.Sub(st.CreatedAt) >= stackMergeCeiling {
			continue
		}
		for _, h := range st.Heads {
			if h.PRID != 0 && h.SHA != "" {
				runningHeads[h.PRID] = h.SHA
			}
		}
	}
	return runningHeads
}

// validatedPinsFromCands builds candidate pins and running-only HeadSHAs from
// lineCands-validated candidates (base tip checked via candMerged, ceiling and
// poll state already applied; 7319.1). Dead, base-moved, expired, failed, or
// conflicted candidates are excluded so they can never pin order, suppress
// overrides, or shield audit holds.
func validatedPinsFromCands(cands []lineCand, tipStale bool) ([]liveCandPin, map[int64]string) {
	var pins []liveCandPin
	runningHeads := map[int64]string{}
	for _, c := range cands {
		if c.Merged < 0 || c.Merged >= len(c.Heads) {
			continue
		}
		if c.State != candRunning && c.State != candPassed {
			continue
		}
		if c.State == candRunning {
			for _, h := range c.Heads[c.Merged:] {
				if h.PRID != 0 && h.SHA != "" {
					runningHeads[h.PRID] = h.SHA
				}
			}
		}
		if tipStale {
			continue
		}
		st := stackRunning
		if c.State == candPassed {
			st = stackPassed
		}
		pins = append(pins, liveCandPin{
			ID:           c.ID,
			State:        st,
			Urgent:       c.Urgent,
			Heads:        c.Heads,
			MergedPrefix: c.Merged,
		})
	}
	return pins, runningHeads
}

// activeCandidatePinsFrom derives live running/passed/ready pins and
// running-only HeadSHA map from already-loaded queue_stacks rows (zero extra
// queue_stacks queries), using at most one batched pull_requests query to
// resolve MergedPrefix (7262.1, 7262.8, 7271.1).
func (s *Service) activeCandidatePinsFrom(ctx context.Context, live []*queueStack) ([]liveCandPin, map[int64]string) {
	var pins []liveCandPin
	runningHeads := map[int64]string{}
	headIDs := map[int64]bool{}
	for _, st := range live {
		if st.State != stackRunning && st.State != stackPassed && st.State != stackReady {
			continue
		}
		if len(st.Heads) == 0 {
			continue
		}
		pins = append(pins, liveCandPin{
			ID:     st.ID,
			State:  st.State,
			Urgent: st.urgent(),
			Heads:  st.Heads,
		})
		for _, h := range st.Heads {
			if h.PRID != 0 {
				headIDs[h.PRID] = true
				if st.State == stackRunning && h.SHA != "" {
					runningHeads[h.PRID] = h.SHA
				}
			}
		}
	}
	if len(headIDs) > 0 {
		ids := make([]any, 0, len(headIDs))
		ph := make([]string, 0, len(headIDs))
		for id := range headIDs {
			ids = append(ids, id)
			ph = append(ph, "?")
		}
		merged := map[int64]bool{}
		// #nosec G202 -- placeholders are fixed "?" tokens, values are bound
		if mrows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pull_requests WHERE state = 'merged' AND id IN (`+strings.Join(ph, ",")+`)`, ids...); err == nil {
			for mrows.Next() {
				var id int64
				if mrows.Scan(&id) == nil {
					merged[id] = true
				}
			}
			mrows.Close()
		}
		for i := range pins {
			m := 0
			for m < len(pins[i].Heads) && merged[pins[i].Heads[m].PRID] {
				m++
			}
			pins[i].MergedPrefix = m
		}
	}
	return pins, runningHeads
}

// inLiveCandidate reports whether pr at its head is currently part of any live
// (running, passed, or ready) merge-line candidate on base, which for a stacked
// pull request is the root line's rather than its own base (used by
// moveStackChild and babysitStepHeld).
func (s *Service) inLiveCandidate(ctx context.Context, pr *PullRequest, base string) bool {
	if pr.ID == 0 || base == "" {
		return false
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT heads FROM queue_stacks
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND ended_at IS NULL AND state IN (?, ?, ?)`,
		pr.ForgeID, pr.Repo, base, stackRunning, stackPassed, stackReady)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		var heads []stackHead
		if json.Unmarshal([]byte(raw), &heads) != nil {
			continue
		}
		for _, h := range heads {
			if h.PRID == pr.ID && h.SHA != "" && (pr.HeadSHA == "" || sameSHA(h.SHA, pr.HeadSHA)) {
				return true
			}
		}
	}
	return false
}

// pinActiveCandidates orders order so that PRs already being tested by live
// candidates stay pinned in candidate order ahead of newly-settled arrivals
// with earlier armed_at (preventing head_added_ahead / reordered churn,
// WP-ADR179). Priority rules:
//   - If any valid live candidate has already passed/is ready to merge
//     (hasPassed), it is NEVER preempted by queueHolder/ci-urgent/fixer so
//     completed full CI finishes landing immediately instead of cancelling.
//   - For running (non-passed) candidates, queueHolder, red-base fixer, and
//     ci-urgent on non-urgent pins still take priority ahead of the pin.
//   - When multiple live candidates exist (e.g. [A,B] passed + [A,B,C,D]
//     running), the union of all valid pins is preserved in priority order
//     (passed first, then longest running superset) so lookahead trains aren't
//     invalidated between burst merges.
func pinActiveCandidates(order []*PullRequest, pins []liveCandPin, fixer int64, baseRed bool, parentOf map[int64]int64) []*PullRequest {
	if len(order) <= 1 || len(pins) == 0 {
		return order
	}
	byID := make(map[int64]*PullRequest, len(order))
	for _, p := range order {
		byID[p.ID] = p
	}
	type validPin struct {
		pin    liveCandPin
		rem    []*PullRequest
		passed bool
	}
	var valid []validPin
	for _, pin := range pins {
		if pin.MergedPrefix < 0 || pin.MergedPrefix >= len(pin.Heads) {
			continue
		}
		// Every head after the merged prefix must still be present in order at
		// its exact tested SHA; any missing/moved leading, interior, or
		// trailing head invalidates the candidate so we never pin fragments of
		// a dead candidate or suppress overrides for it (7262.8).
		rest := pin.Heads[pin.MergedPrefix:]
		rem := make([]*PullRequest, 0, len(rest))
		intact := true
		for _, h := range rest {
			p := byID[h.PRID]
			if p == nil || !sameSHA(p.HeadSHA, h.SHA) {
				intact = false
				break
			}
			rem = append(rem, p)
		}
		if !intact || len(rem) == 0 {
			continue
		}
		// Ensure topological soundness: every stacked PR in rem must have its
		// parent already in rem (ahead of it).
		topoOK := true
		seen := map[int64]bool{}
		for _, p := range rem {
			if pid := parentOf[p.ID]; pid != 0 && !seen[pid] {
				topoOK = false
				break
			}
			seen[p.ID] = true
		}
		if !topoOK {
			continue
		}
		passed := pin.State == stackPassed || pin.State == stackReady
		valid = append(valid, validPin{pin: pin, rem: rem, passed: passed})
	}
	if len(valid) == 0 {
		return order
	}
	// Sort valid pins: passed/ready first, then longest remaining prefix.
	slices.SortStableFunc(valid, func(a, b validPin) int {
		if a.passed != b.passed {
			if a.passed {
				return -1
			}
			return 1
		}
		return len(b.rem) - len(a.rem)
	})
	primary := valid[0]
	// Collect priority overrides that must stay ahead of running pins (never
	// preempting an already-passed candidate that is ready to merge).
	overrideSet := map[int64]bool{}
	markOverride := func(p *PullRequest) {
		for cur := p; cur != nil && !overrideSet[cur.ID]; cur = byID[parentOf[cur.ID]] {
			overrideSet[cur.ID] = true
		}
	}
	if !primary.passed {
		for _, p := range order {
			if queueHolder(p) || (baseRed && fixer != 0 && p.ID == fixer) {
				markOverride(p)
				continue
			}
			if !primary.pin.Urgent && p.urgent() {
				markOverride(p)
			}
		}
	}
	out := make([]*PullRequest, 0, len(order))
	placed := make(map[int64]bool, len(order))
	for _, p := range order {
		if overrideSet[p.ID] && !placed[p.ID] {
			out = append(out, p)
			placed[p.ID] = true
		}
	}
	for _, vp := range valid {
		for _, p := range vp.rem {
			if !placed[p.ID] {
				out = append(out, p)
				placed[p.ID] = true
			}
		}
	}
	for _, p := range order {
		if !placed[p.ID] {
			out = append(out, p)
			placed[p.ID] = true
		}
	}
	return out
}

// lineTopoExpand expands root-level PRs by inserting settled stacked
// descendants immediately after their parent in topological order (WP-ADR153 pt 3).
func lineTopoExpand(roots []*PullRequest, childrenOf map[int64][]*PullRequest) []*PullRequest {
	if len(childrenOf) == 0 {
		return roots
	}
	out := make([]*PullRequest, 0, len(roots)+len(childrenOf))
	seen := make(map[int64]bool, len(roots)+len(childrenOf))
	var visit func(p *PullRequest)
	visit = func(p *PullRequest) {
		if seen[p.ID] {
			return
		}
		seen[p.ID] = true
		out = append(out, p)
		kids := childrenOf[p.ID]
		if len(kids) > 1 {
			lineSort(kids, 0)
		}
		for _, c := range kids {
			visit(c)
		}
	}
	for _, r := range roots {
		visit(r)
	}
	return out
}

// admitStackedChildren discovers armed stacked pull requests in ref's repo
// whose ancestor chain resolves to ref and whose parent is already settled in
// settledIDs, admitting settled stackable children onto the root merge line
// behind their parent (WP-ADR153 pt 3, WP-ADR179).
func (s *Service) admitStackedChildren(ctx context.Context, ref lineRef, ls *lineState, pinnedHeads map[int64]string, settledIDs map[int64]bool) (childrenOf map[int64][]*PullRequest, parentOf map[int64]int64) {
	childrenOf = map[int64][]*PullRequest{}
	parentOf = map[int64]int64{}
	if !ls.candOK || len(ls.order) == 0 {
		return childrenOf, parentOf
	}
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref != ? AND p.state IN ('open','draft')
		  AND p.armed_at IS NOT NULL AND p.outside = 0
		  AND (p.head_repo = '' OR p.head_repo = p.repo COLLATE NOCASE)
		  AND (EXISTS (SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL AND b.state IN (?, ?, ?, ?))
		       OR NOT EXISTS (SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL))`,
		ref.forge, ref.repo, ref.base, queueStates[0], queueStates[1], queueStates[2], queueStates[3])
	if err != nil {
		return childrenOf, parentOf
	}
	var candidates []*PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			rows.Close()
			return childrenOf, parentOf
		}
		candidates = append(candidates, p)
	}
	rows.Close()
	if len(candidates) == 0 {
		return childrenOf, parentOf
	}
	byHead := make(map[string]*PullRequest, len(ls.order)+len(candidates))
	for _, p := range ls.order {
		if p.HeadRef != "" && (p.headRepo == "" || strings.EqualFold(p.headRepo, p.Repo)) {
			byHead[p.HeadRef] = p
		}
	}
	// Fixed-point admission up to 16 hops so multi-level stacks (P1 <- P2 <- P3)
	// all enter the root train together when every ancestor is settled.
	admitted := map[int64]bool{}
	for range 16 {
		progress := false
		for _, c := range candidates {
			if admitted[c.ID] || settledIDs[c.ID] {
				continue
			}
			parent := byHead[c.BaseRef]
			if parent == nil || !settledIDs[parent.ID] {
				continue
			}
			if kept, err := s.branchKept(ctx, s.db.R, c.ForgeID, c.Repo, c.BaseRef); err != nil || kept {
				continue
			}
			if !s.stackable(ctx, c, ls.style) {
				continue
			}
			inLive := pinnedHeads[c.ID] != "" && sameSHA(pinnedHeads[c.ID], c.HeadSHA)
			why, unread := s.lineStandingFor(ctx, c, inLive, settledIDs)
			if unread && inLive {
				why = ""
			}
			if why != "" {
				continue
			}
			if why := s.lineConflictAhead(ctx, c); why != "" {
				ls.held[c.ID] = why
				continue
			}
			// Keep admission pure read-only (do NOT mutate queued_at while
			// c.BaseRef is still the parent branch, or sweepLines on the parent
			// branch will ping-pong and drop queued_at; moveStackChild sets
			// queued_at atomically when retargeting onto the root base).
			ls.prs[c.ID] = c
			settledIDs[c.ID] = true
			admitted[c.ID] = true
			childrenOf[parent.ID] = append(childrenOf[parent.ID], c)
			parentOf[c.ID] = parent.ID
			if c.HeadRef != "" {
				byHead[c.HeadRef] = c
			}
			progress = true
		}
		if !progress {
			break
		}
	}
	return childrenOf, parentOf
}

// lineGather reads the line once: its entries in order, the live
// candidates with where the base's tip stands in each, and what ended
// recently. It polls the running candidates, ends the ones that merged, and
// takes pull requests that are no longer settled out of the line.
func (s *Service) lineGather(ctx context.Context, ref lineRef) (*lineState, error) {
	ls := &lineState{ref: ref, prs: map[int64]*PullRequest{}, held: map[int64]string{}, rows: map[int64]*queueStack{}, polls: map[int64]candPoll{}}
	f, err := s.forgeByID(ctx, ref.forge)
	if err != nil {
		return nil, err
	}
	ls.f = f
	liveStacks, err := s.loadLiveStacks(ctx, f, ref)
	if err != nil {
		return nil, err
	}
	tentativeRunning := tentativeRunningHeads(liveStacks, s.now())
	members, err := s.lineMembers(ctx, ref)
	if err != nil {
		return nil, err
	}
	var keep []*PullRequest
	settledIDs := map[int64]bool{}
	shieldedByRunning := map[int64]bool{}
	for _, p := range members {
		ls.prs[p.ID] = p
		inLive := tentativeRunning[p.ID] != "" && sameSHA(tentativeRunning[p.ID], p.HeadSHA)
		why, unread := s.lineStandingFor(ctx, p, inLive, nil)
		if unread {
			s.log.WarnContext(ctx, "read whether a line member is settled; it keeps its place", "pr", p.ID, "why", why)
			why = ""
		}
		if why != "" {
			if queueHolder(p) && !s.frontGivesWay(ctx, p, why) {
				// Still marked ready (the title edit failed): it stays a
				// member, not half out, and the next step tries again. The
				// line goes past it, so an edit that keeps failing holds up
				// no one behind it.
				ls.held[p.ID] = "it can't merge yet (" + why + ") and couldn't be put back to draft; trying again"
				continue
			}
			s.lineDrop(ctx, ref, p, why)
			ls.dropped = append(ls.dropped, p)
			delete(ls.prs, p.ID)
			continue
		}
		if inLive {
			shieldedByRunning[p.ID] = true
		}
		keep = append(keep, p)
		settledIDs[p.ID] = true
	}
	lineSort(keep, 0)
	var asked *PullRequest
	var askedTip string
	var askedBehind, askedStale bool
	if len(keep) > 0 {
		asked = keep[0]
		askedTip, askedBehind, askedStale = s.behindBase(ctx, asked)
	}
	fixer, failing, err := s.lineOrder(ctx, keep, askedTip)
	if err != nil {
		return nil, err
	}
	for i, p := range keep {
		if why := s.lineConflictAhead(ctx, p); why != "" && i > 0 {
			ls.held[p.ID] = why
			delete(settledIDs, p.ID)
			continue
		}
		ls.order = append(ls.order, p)
	}
	ls.snap.TipStale = false
	if len(ls.order) > 0 {
		ls.failing = failing
		ls.snap.BaseRed = len(failing) > 0
		ls.snap.FrontFixes = fixer != 0 && ls.order[0].ID == fixer
	}
	if len(ls.order) > 0 {
		front := ls.order[0]
		if front == asked {
			ls.tip, ls.frontBehind, ls.snap.TipStale = askedTip, askedBehind, askedStale
		} else {
			ls.tip, ls.frontBehind, ls.snap.TipStale = s.behindBase(ctx, front)
			if ls.tip != "" && ls.tip != askedTip {
				order := slices.Clone(ls.order)
				nf, failing, err := s.lineOrder(ctx, order, ls.tip)
				if err != nil {
					return nil, err
				}
				fixer = nf
				ls.failing = failing
				ls.snap.BaseRed = len(failing) > 0
				ls.snap.FrontFixes = fixer != 0 && order[0].ID == fixer
				if order[0] != front {
					ls.snap.TipStale = true
				}
			}
		}
	}
	// Validate live candidates against ls.tip, stackMergeCeiling, and pollCand
	// BEFORE admitting stacked children or pinning order so dead, base-moved,
	// expired, or failed candidates never pin order, suppress overrides, or
	// shield running audits (7319.1).
	if err := s.lineCands(ctx, ls, liveStacks); err != nil {
		return nil, err
	}
	livePins, pinnedHeads := validatedPinsFromCands(ls.snap.Cands, ls.snap.TipStale)
	// Re-check any member that was only shielded from auditGoingErr by a
	// tentative running candidate that lineCands just proved dead (7319.1).
	if len(shieldedByRunning) > 0 && len(ls.order) > 0 {
		var survivors []*PullRequest
		orderChanged := false
		for _, p := range ls.order {
			if shieldedByRunning[p.ID] && (pinnedHeads[p.ID] == "" || !sameSHA(pinnedHeads[p.ID], p.HeadSHA)) {
				why, unread := s.lineStandingFor(ctx, p, false, nil)
				if unread {
					s.log.WarnContext(ctx, "read whether a line member is settled; it keeps its place", "pr", p.ID, "why", why)
					why = ""
				}
				if why != "" {
					orderChanged = true
					if queueHolder(p) && !s.frontGivesWay(ctx, p, why) {
						ls.held[p.ID] = "it can't merge yet (" + why + ") and couldn't be put back to draft; trying again"
						delete(settledIDs, p.ID)
						continue
					}
					s.lineDrop(ctx, ref, p, why)
					ls.dropped = append(ls.dropped, p)
					delete(ls.prs, p.ID)
					delete(settledIDs, p.ID)
					continue
				}
			}
			survivors = append(survivors, p)
		}
		if orderChanged {
			prevFront := ls.order[0]
			ls.order = survivors
			if len(ls.order) > 0 && ls.order[0] != prevFront {
				front := ls.order[0]
				ls.snap.FrontFixes = fixer != 0 && front.ID == fixer
				tip, behind, stale := s.behindBase(ctx, front)
				if tip != "" && ls.tip != "" && tip != ls.tip {
					stale = true
				}
				ls.tip, ls.frontBehind = tip, behind
				ls.snap.TipStale = ls.snap.TipStale || stale
			}
		}
	}
	if len(ls.order) > 0 {
		ls.style, ls.candOK = s.stacksOn(ctx, f, ls.order[0])
	}
	ls.candOK = ls.candOK && s.lineCandidatesOn(ctx, ref) && !s.lineFallback(ctx, ref)
	prePinFront := (*PullRequest)(nil)
	if len(ls.order) > 0 {
		prePinFront = ls.order[0]
	}
	childrenOf, parentOf := s.admitStackedChildren(ctx, ref, ls, pinnedHeads, settledIDs)
	if len(childrenOf) > 0 {
		ls.order = lineTopoExpand(ls.order, childrenOf)
	}
	if len(livePins) > 0 && len(ls.order) > 1 {
		before := slices.Clone(ls.order)
		ls.order = pinActiveCandidates(ls.order, livePins, fixer, ls.snap.BaseRed, parentOf)
		if !slices.Equal(before, ls.order) {
			s.log.InfoContext(ctx, "candidate pin preserved merge-line order",
				"repo", ref.repo, "base", ref.base, "pins", len(livePins), "front_before", before[0].Number, "front_after", ls.order[0].Number)
		}
	}
	// If pinning changed order[0], recompute front tip/fixer facts so
	// FrontFixes, frontBehind, and entry[0].Urgent/OnTip match the actual front
	// without clearing TipStale set earlier (7319.7).
	if len(ls.order) > 0 && ls.order[0] != prePinFront {
		front := ls.order[0]
		ls.snap.FrontFixes = fixer != 0 && front.ID == fixer
		tip, behind, stale := s.behindBase(ctx, front)
		if tip != "" && ls.tip != "" && tip != ls.tip {
			stale = true
		}
		ls.tip, ls.frontBehind = tip, behind
		ls.snap.TipStale = ls.snap.TipStale || stale
	}
	for i, p := range ls.order {
		e := lineEntry{
			PRID:   p.ID,
			Number: p.Number,
			Head:   p.HeadSHA,
			Branch: !ls.candOK || !s.stackable(ctx, p, ls.style),
			Urgent: p.urgent() || (i == 0 && ls.snap.BaseRed && ls.snap.FrontFixes),
		}
		if i == 0 {
			s.lineFrontFacts(ctx, ls, p, &e)
		}
		ls.snap.Entries = append(ls.snap.Entries, e)
	}
	ls.snap.Saturated = s.poolSaturated(ctx, ref.forge)
	ls.snap.BatchDepth = s.lineBatchDepth(ctx, ref)
	ls.snap.CleanStreak = s.lineCleanStreak(ctx, ref)
	if ls.snap.Tried, err = s.lineTried(ctx, ref, ls.tip, ls.snap.BaseRed); err != nil {
		return nil, err
	}
	if ls.snap.BaseRed && len(ls.snap.Entries) > 0 {
		ls.red = failingJobs(ls.failing)
		ls.redWaits = ls.snap.Tried[candKey(entryHeads(ls.snap.Entries, 1))]
	}
	return ls, nil
}

// frontGrace: how long a pull request Waypoint marked ready keeps the front
// while it isn't settled, from the later of its being marked ready and its
// change's last move (a clean base merge moves the head, not the change). A
// round that pushes nothing (WP-455) merges on the run that passed a minute
// later; a candidate that merged did so a median 2 and at most 16.5 minutes
// after it passed. Past it the front gives way (WP-1852): #582 held the front
// four hours through rounds the audit started after the ready mark.
const frontGrace = 15 * time.Minute

// frontMoveGrace is what any new head gets, however old its change: the time
// the review gate takes to be evaluated on a clean base merge.
const frontMoveGrace = 5 * time.Minute

// inFrontGrace: a marked-ready p is still within its grace.
func (s *Service) inFrontGrace(p *PullRequest) bool {
	since := *p.ReadyAt
	if at := p.contentSince(); at != nil && at.After(since) {
		since = *at
	}
	now := s.now()
	return now.Sub(since) < frontGrace || p.headAt != nil && now.Sub(*p.headAt) < frontMoveGrace
}

// frontFailed: past its grace, the front's failed head counts against it. A
// run that was only cancelled is no failure while a babysit watches it: that
// re-runs the jobs or asks a person, which takes it out of the line.
func (s *Service) frontFailed(ctx context.Context, p *PullRequest) (bool, error) {
	if !failedOn(p, p.HeadSHA) {
		return false, nil
	}
	checks, err := s.prChecks(ctx, p)
	if err != nil {
		return false, fmt.Errorf("read its checks: %w", err)
	}
	if !cancelledOnly(checks) {
		return true, nil
	}
	b, err := s.activeBabysit(ctx, s.db.R, p.ID)
	if err != nil {
		return false, fmt.Errorf("read its babysit: %w", err)
	}
	return b == nil, nil
}

// lineLeft says why p can't hold or take a place in the line, "" when it can.
// A read that failed counts as a reason for a pull request that isn't the
// front, so one outside the line doesn't join on a state nobody could read.
// The line's members are judged with lineStanding, which keeps a place through
// such a read.
func (s *Service) lineLeft(ctx context.Context, p *PullRequest) string {
	why, unread := s.lineStanding(ctx, p)
	if unread && queueHolder(p) {
		return ""
	}
	return why
}

// lineStanding says why p no longer holds a place in the line, "" when it
// does. A pull request that isn't Waypoint's marked-ready front must be
// settled: its checks passed at its head and nothing is left that could move
// the head. The front keeps its place through a round (WP-455) for
// frontGrace; past that it must not have failed its checks or be unsettled
// either (WP-1852). unread: a read failed, so why only says what couldn't be
// read. A member whose read failed keeps its place, front or not, and the
// next look asks again; ending candidates and putting it out on a failed read
// is what WP-ADR163 point 4 rules out. Its full run still going, being behind
// the base and the forge still reading mergeability are the line's own
// business and never count.
func (s *Service) lineStanding(ctx context.Context, p *PullRequest) (why string, unread bool) {
	return s.lineStandingFor(ctx, p, false, nil)
}

func (s *Service) lineStandingFor(ctx context.Context, p *PullRequest, inLiveCand bool, inLine map[int64]bool) (why string, unread bool) {
	if p.HeadSHA == "" {
		return "its head isn't known", false
	}
	if queueHolder(p) {
		if s.inFrontGrace(p) {
			// Asked for within the grace too: nothing else asks when a head
			// moves under the front, and its merge holds only for an audit
			// that exists.
			s.askHeadAudit(ctx, p)
			return "", false
		}
		failed, err := s.frontFailed(ctx, p)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read whether the front's checks failed", "pr", p.ID, "err", err)
			}
			return "its checks couldn't be read", true
		}
		if failed {
			return "its checks failed", false
		}
		return s.unsettledForLine(ctx, p, inLiveCand, inLine)
	}
	if failedOn(p, p.HeadSHA) {
		return "its checks failed", false
	}
	if p.ciSHA != p.HeadSHA || p.CIState != CIPassed {
		return "its checks haven't passed on its head", false
	}
	return s.unsettledForLine(ctx, p, inLiveCand, inLine)
}

// frontGivesWay takes a marked-ready front that lineLeft says has left back
// to draft, so it is no longer the front (queueHolder) and the non-holder
// rules in lineLeft apply: it joins again once settled, at its arming-order
// place. False when the title edit failed: it is still marked ready (WP-1852).
func (s *Service) frontGivesWay(ctx context.Context, p *PullRequest, why string) bool {
	ready := s.now().Sub(*p.ReadyAt).Round(time.Second)
	if err := s.markDraft(ctx, p); err != nil {
		s.log.WarnContext(ctx, "put a front that must give way back to draft", "pr", p.ID, "err", err)
		return false
	}
	s.log.InfoContext(ctx, "the front gave way", "repo", p.Repo, "pr", p.Number, "head", short(p.HeadSHA), "ready_for", ready.String(), "why", excerpt(why, 120))
	p.State, p.ReadyAt = "draft", nil
	return true
}

// lineDrop takes p out of the line: it has work or waiting to do first, and
// joins again when it is settled.
func (s *Service) lineDrop(ctx context.Context, ref lineRef, p *PullRequest, why string) {
	s.leaveQueueWhy(ctx, p, why)
	p.QueuedAt = nil
	s.log.InfoContext(ctx, "pull request left the line", "repo", ref.repo, "base", ref.base, "pr", p.Number, "head", short(p.HeadSHA), "why", excerpt(why, 120))
	s.nudgeBabysit(p.ID, false)
}

// lineConflictAhead: p's head was found not to merge onto heads that are
// all still ahead of it (open, at the commits it was tested with), so the
// line goes past it until they merge. Nothing is remembered but the ended
// candidate.
func (s *Service) lineConflictAhead(ctx context.Context, p *PullRequest) string {
	rows, err := s.db.R.QueryContext(ctx, `SELECT heads FROM queue_stacks WHERE conflict_pr = ? AND conflict_ahead = 1 AND state = ? ORDER BY id DESC LIMIT 3`, p.ID, stackConflict)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var heads []stackHead
		if rows.Scan(&raw) != nil || json.Unmarshal([]byte(raw), &heads) != nil {
			continue
		}
		k := slices.IndexFunc(heads, func(h stackHead) bool { return h.PRID == p.ID })
		if k <= 0 || !sameSHA(heads[k].SHA, p.HeadSHA) {
			continue
		}
		held := true
		for _, h := range heads[:k] {
			q, err := s.prByID(ctx, s.db.R, h.PRID)
			if err != nil || (q.State != "open" && q.State != "draft") || !sameSHA(q.HeadSHA, h.SHA) {
				held = false
				break
			}
		}
		if held {
			return fmt.Sprintf("its head doesn't merge cleanly onto %s, which are ahead of it; it comes back when they merge", headNames(heads[:k]))
		}
	}
	return ""
}

// lineFrontFacts reads what only the front's entry needs: whether its head
// holds the base's tip and where its full run stands. Open non-WipAuto PRs
// already on the base's tip with their full run passed (or running) reuse that
// run directly instead of launching a redundant speculative candidate.
func (s *Service) lineFrontFacts(ctx context.Context, ls *lineState, p *PullRequest, e *lineEntry) {
	e.OnTip = !ls.frontBehind && !ls.snap.TipStale
	if p.State != "open" || (p.WipAuto && p.ReadyAt == nil) || !e.OnTip {
		return
	}
	checks, err := s.prChecks(ctx, p)
	if err != nil {
		return
	}
	reasons := fullRunReasons(p, checks)
	passed := p.ciSHA == p.HeadSHA && p.CIState == CIPassed
	e.FullPassed = len(reasons) == 0 && passed
	e.FullRunning = !e.FullPassed && p.CIState != CIFailed
	e.FullUrgent = e.FullRunning && p.urgent()
}

// lineFallbackUntil: when the base's candidates ended without a run or a
// merge, or were refused, within lineFallbackFor, the time they come back.
// An unread answer is an error, not "no" (WP-1700).
func (s *Service) lineFallbackUntil(ctx context.Context, ref lineRef) (time.Time, bool, error) {
	var at int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(max(ended_at), 0) FROM queue_stacks WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ?
		AND end_reason IN (?, ?, ?) AND ended_at > ?`, ref.forge, ref.repo, ref.base, endNoRun, endNoMerge, endRefused,
		s.now().Add(-lineFallbackFor).UnixMilli()).Scan(&at); err != nil {
		return time.Time{}, false, err
	}
	if at == 0 {
		return time.Time{}, false, nil
	}
	return msTime(at).Add(lineFallbackFor), true, nil
}

// lineFallback: the line builds no candidates now. Unread, it says yes, as
// lineCandidatesOn fails closed (WP-1700).
func (s *Service) lineFallback(ctx context.Context, ref lineRef) bool {
	_, on, err := s.lineFallbackUntil(ctx, ref)
	if err != nil {
		s.log.WarnContext(ctx, "read whether a line's candidates are paused", "repo", ref.repo, "base", ref.base, "err", err)
		return true
	}
	return on
}

// lineBatchDepth is how many places a batch covers (WP-1992, WP-ADR179):
// starts at batchDefaultDepth when there is no history, doubles after a batch
// that merged whole, stays the same after one that ended on a conflict, and
// halves (binary bisection floor 2) after one that failed; never above
// batchMaxDepth.
func (s *Service) lineBatchDepth(ctx context.Context, ref lineRef) int {
	var state, raw string
	if err := s.db.R.QueryRowContext(ctx, `SELECT state, heads FROM queue_stacks WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ?
		AND ended_at IS NOT NULL AND heads LIKE '%},{%' AND state IN (?, ?, ?) ORDER BY ended_at DESC, id DESC LIMIT 1`,
		ref.forge, ref.repo, ref.base, stackMerged, stackFailed, stackConflict).Scan(&state, &raw); err != nil {
		return batchDefaultDepth
	}
	var heads []stackHead
	_ = json.Unmarshal([]byte(raw), &heads)
	switch state {
	case stackMerged:
		return min(max(2*len(heads), batchDefaultDepth), batchMaxDepth)
	case stackConflict:
		return min(max(len(heads), 2), batchMaxDepth)
	case stackFailed:
		return min(max(len(heads)/2, 2), batchMaxDepth)
	}
	return batchDefaultDepth
}

// lineCleanStreak counts consecutive recent non-conflict merged candidates
// (up to cleanStreakForBatchFirst) since the last failed candidate on ref.
func (s *Service) lineCleanStreak(ctx context.Context, ref lineRef) int {
	rows, err := s.db.R.QueryContext(ctx, `SELECT state FROM queue_stacks
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ?
		  AND ended_at IS NOT NULL AND state IN (?, ?)
		ORDER BY ended_at DESC, id DESC LIMIT ?`,
		ref.forge, ref.repo, ref.base, stackMerged, stackFailed, cleanStreakForBatchFirst)
	if err != nil {
		return 0
	}
	defer rows.Close()
	streak := 0
	for rows.Next() {
		var st string
		if rows.Scan(&st) != nil || st != stackMerged {
			break
		}
		streak++
	}
	return streak
}

// lineTried: the head sets whose candidate ended on the heads' account, and,
// while the base is red, those that ended base_red on the current tip. A
// record it can't read is an error: left out, its heads would be started
// again on every step.
func (s *Service) lineTried(ctx context.Context, ref lineRef, tip string, baseRed bool) (map[string]bool, error) {
	tried := map[string]bool{}
	red := ""
	if baseRed && tip != "" {
		red = tip
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT heads FROM queue_stacks WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ?
		AND (state IN (?, ?) OR (end_reason = ? AND base_sha = ? AND base_sha != '')) AND ended_at > ? ORDER BY id DESC LIMIT ?`, ref.forge, ref.repo, ref.base, stackFailed, stackConflict,
		endBaseRed, red, s.now().Add(-lineTriedWithin).UnixMilli(), lineTriedMax)
	if err != nil {
		return nil, fmt.Errorf("read the head sets tried: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var heads []stackHead
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("read a head set tried: %w", err)
		}
		if err := json.Unmarshal([]byte(raw), &heads); err != nil {
			return nil, fmt.Errorf("read a head set tried: %w", err)
		}
		tried[candKey(heads)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the head sets tried: %w", err)
	}
	return tried, nil
}

// lineCands processes the live candidates already loaded by lineGather, ends
// the old batches and the ones that merged, and polls the running ones.
func (s *Service) lineCands(ctx context.Context, ls *lineState, live []*queueStack) error {
	byCommit := map[string]int{}
	for _, st := range live {
		byCommit[st.CommitSHA]++
	}
	for _, st := range live {
		if byCommit[st.CommitSHA] > 1 {
			if err := s.candEnd(ctx, ls.f, st, stackCancelled, endLineChanged, "a batch of the old kind"); err != nil {
				return fmt.Errorf("end a batch of the old kind: %w", err)
			}
			continue
		}
		if st.Pos != len(st.Heads)-1 {
			st.Pos = len(st.Heads) - 1
		}
		if ls.snap.TipStale {
			ls.rows[st.ID] = st
			ls.snap.Cands = append(ls.snap.Cands, lineCand{ID: st.ID, Base: st.BaseSHA, Heads: st.Heads, State: candRunning, Merged: 0, Urgent: st.urgent()})
			continue
		}
		m, err := s.candMerged(ctx, ls, st)
		if err != nil {
			ls.snap.TipStale = true
			m = 0
		}
		st.Merged = m
		if m == len(st.Heads) {
			if st.RerunAt != 0 && st.FlakeRerun != "" {
				if st.State == stackPassed || st.State == stackReady || (st.State == stackRunning && s.pollCand(ctx, ls.f, st).state == candPassed) {
					s.candFlakeProven(ctx, st)
				}
			}
			if err := s.candEnd(ctx, ls.f, st, stackMerged, endMerged, "every head merged"); err != nil {
				return fmt.Errorf("end a merged candidate: %w", err)
			}
			continue
		}
		c := lineCand{ID: st.ID, Base: st.BaseSHA, Heads: st.Heads, Merged: m, Reran: st.RerunAt != 0, Urgent: st.urgent()}
		switch st.State {
		case stackPassed, stackReady:
			if st.RerunAt != 0 && st.FlakeRerun != "" {
				s.candFlakeProven(ctx, st)
			}
			if s.now().Sub(st.CreatedAt) >= stackMergeCeiling {
				ls.polls[st.ID] = candPoll{state: candLost, reason: endLost, note: "it passed but hadn't merged " + fmtMinutes(stackMergeCeiling) + " after it was made"}
				c.State = candLost
			} else {
				c.State = candPassed
			}
		default:
			p := s.pollCand(ctx, ls.f, st)
			ls.polls[st.ID] = p
			c.State = p.state
			if p.state == candPassed {
				st.State = stackPassed
			}
			if p.state == candFailed && len(p.failed) > 0 {
				c.BaseOnly = true
				for _, j := range p.failed {
					c.BaseOnly = c.BaseOnly && ls.failing[j]
				}
			}
			if p.state == candConflict {
				c.ConflictPR = st.Heads[p.k].PRID
			}
		}
		ls.rows[st.ID] = st
		ls.snap.Cands = append(ls.snap.Cands, c)
	}
	return nil
}

// candMerged is how many of st's heads the base's tip holds, merged in
// order as merge commits of those heads, -1 when it is anything else.
func (s *Service) candMerged(ctx context.Context, ls *lineState, st *queueStack) (int, error) {
	if ls.tip == "" {
		return 0, nil
	}
	for m := 0; m <= len(st.Heads); m++ {
		ok, err := s.stackChainN(ctx, ls.f, st, ls.tip, m)
		if err != nil {
			return -1, err
		}
		if ok {
			return m, nil
		}
	}
	return -1, nil
}

// newestStatus is the latest Created among all's statuses that parse, never
// later than now; zero when none does. Any status row the forge posted is
// movement of a candidate's run.
func newestStatus(all []CommitCheck, now time.Time) time.Time {
	var newest time.Time
	for _, c := range all {
		t, err := time.Parse(time.RFC3339, c.Created)
		if err != nil {
			continue
		}
		if t.After(now) {
			t = now
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest
}

// pollCand follows a running candidate's run.
func (s *Service) pollCand(ctx context.Context, f *Forge, st *queueStack) candPoll {
	running := candPoll{state: candRunning}
	cl, ok := s.Forges.(ForgeChecks)
	if !ok {
		return running
	}
	age := s.now().Sub(st.CreatedAt)
	moved := st.CreatedAt
	if st.RerunAt != 0 && msTime(st.RerunAt).After(moved) {
		moved = msTime(st.RerunAt)
	}
	read := false
	overdue := func(what string) candPoll {
		switch {
		case age >= stackRunCeiling:
			return candPoll{state: candLost, reason: endLost, note: what + " " + fmtMinutes(stackRunCeiling) + " after it was made"}
		case read && s.now().Sub(moved) >= stackRunMax:
			return candPoll{state: candLost, reason: endLost, note: what + " and nothing about its checks changed in " + fmtMinutes(stackRunMax)}
		}
		return running
	}
	all, err := cl.CommitChecks(ctx, f, st.Repo, st.CommitSHA)
	if err != nil {
		s.log.WarnContext(ctx, "read a candidate's checks", "candidate", st.ID, "err", err)
		return overdue("its checks couldn't be read")
	}
	read = true
	if t := newestStatus(all, s.now()); t.After(moved) {
		moved = t
	}
	var checks []CommitCheck
	for _, c := range dropSuperseded(all) {
		if !ownCheck(c.Name) {
			checks = append(checks, c)
		}
	}
	if len(checks) == 0 {
		if age >= stackStartWait {
			return candPoll{state: candLost, reason: endNoRun, note: "no CI run started on its branch in " + fmtMinutes(stackStartWait)}
		}
		return running
	}
	rerunning := st.RerunAt != 0 && s.now().Sub(msTime(st.RerunAt)) < lineRerunSettle
	ran := false
	for _, c := range checks {
		switch c.State {
		case CheckFailed:
			if rerunning {
				return running
			}
			k, onBase := s.stackConflictAt(ctx, f, st, checks)
			if k == 0 || onBase {
				if k < 0 {
					k = 0
				}
				return candPoll{state: candConflict, note: fmt.Sprintf("#%d (%s) doesn't merge cleanly onto the base", st.Heads[k].Number, short(st.Heads[k].SHA)), check: c, k: k, onBase: true}
			}
			if k > 0 {
				return candPoll{state: candConflict, note: fmt.Sprintf("#%d (%s) doesn't merge cleanly onto %s", st.Heads[k].Number, short(st.Heads[k].SHA), headNames(st.Heads[:k])), check: c, k: k}
			}
			var jobs []string
			for _, f := range checks {
				if f.State == CheckFailed {
					jobs = append(jobs, checkJob(f.Name))
				}
			}
			return candPoll{state: candFailed, note: c.Name + " failed", check: c, failed: jobs}
		case CheckPending:
			return overdue(c.Name + " is still running")
		}
		ran = ran || !skippedCheck(c)
	}
	if al, ok := s.Forges.(ForgeActionLogs); ok {
		runs, err := al.ActionRunsAt(ctx, f, st.Repo, st.CommitSHA)
		if err != nil {
			s.log.WarnContext(ctx, "read the runs of a candidate", "candidate", st.ID, "err", err)
			return overdue("its runs couldn't be read")
		}
		counting := countingRuns(runs)
		for _, r := range runs {
			if runDone(r.Status) {
				continue
			}
			// WP-2218: a run whose upstream job failed and whose rest is
			// stuck "blocked" never ends, and it failed: the candidate fails
			// with it even when no check stands for the failed job (its
			// runner died before posting one). A run a newer one of its
			// workflow replaced doesn't count.
			if jobs, jerr := al.ActionJobs(ctx, f, st.Repo, r.ID); jerr == nil && runTerminalFailed(jobs) {
				if cr, ok := counting[runGroup(r)]; ok && cr.ID != r.ID {
					continue
				}
				if rerunning {
					return running
				}
				return candPoll{state: candFailed, note: stuckRunNote(r, jobs), check: CommitCheck{URL: r.HTMLURL}}
			}
			return overdue("its run hasn't ended")
		}
	}
	if !ran {
		return candPoll{state: candLost, reason: endNoRun, note: "its run skipped every check"}
	}
	pol, attached, err := s.repoMergePolicy(ctx, st.ForgeID, st.Repo)
	if err != nil {
		s.log.WarnContext(ctx, "read the merge policy of a candidate's repo", "candidate", st.ID, "err", err)
		return overdue("the repo's merge policy couldn't be read")
	}
	if attached {
		for _, name := range pol.RequiredChecks {
			if ownCheck(name) {
				continue
			}
			want := pushCheckName(name)
			if !slices.ContainsFunc(checks, func(c CommitCheck) bool { return strings.EqualFold(c.Name, want) && c.State == CheckSuccess }) {
				return candPoll{state: candFailed, note: "required check " + want + " didn't pass on it", check: CommitCheck{Name: want}}
			}
		}
	}
	tree, runURL, why := s.stackTree(ctx, f, st, checks)
	switch {
	case tree == "" && why == "":
		return overdue("no job log of its run could be read")
	case why != "":
		return candPoll{state: candLost, reason: endNoMerge, note: why}
	}
	res, err := s.db.W.ExecContext(ctx, `UPDATE queue_stacks SET state = ?, tree = ?, run_url = ? WHERE id = ? AND state = ? AND ended_at IS NULL`,
		stackPassed, tree, runURL, st.ID, stackRunning)
	if err != nil {
		s.log.WarnContext(ctx, "record a passed candidate", "candidate", st.ID, "err", err)
		return running
	}
	st.Tree, st.RunURL = tree, runURL
	s.log.InfoContext(ctx, "candidate passed", "repo", st.Repo, "base", st.BaseRef, "candidate", st.ID, "heads", headNumbers(st.Heads))
	if n, err := res.RowsAffected(); (err != nil || n > 0) && st.RerunAt != 0 && st.FlakeRerun != "" {
		s.candFlakeProven(ctx, st)
	}
	return candPoll{state: candPassed}
}

// stuckRunNote says why a candidate failed on run r, which failed with its
// other jobs stuck "blocked" (WP-2218): the jobs that failed, by name.
func stuckRunNote(r ActionRun, jobs []ActionJob) string {
	var failed []string
	for _, j := range jobs {
		switch strings.ToLower(j.Status) {
		case "failure", "cancelled", "canceled":
			if j.Name != "" {
				failed = append(failed, j.Name)
			}
		}
	}
	note := fmt.Sprintf("run #%d failed and its other jobs can't start", r.Index)
	if len(failed) > 0 {
		note = strings.Join(failed, ", ") + " failed in run #" + strconv.FormatInt(r.Index, 10) + " and its other jobs can't start"
	}
	return note
}

func headNumbers(heads []stackHead) string {
	ns := make([]string, 0, len(heads))
	for _, h := range heads {
		ns = append(ns, strconv.Itoa(h.Number))
	}
	return strings.Join(ns, ",")
}

// candEnd ends st: its unfinished run is cancelled and its branch deleted.
// The pull request marked ready on it goes back to draft, unless it merged.
func (s *Service) candEnd(ctx context.Context, f *Forge, st *queueStack, state, reason, note string) error {
	return s.candEndAs(ctx, f, st, state, reason, note, nil)
}

// candRekey is what a candidate that ends base_red is recorded as, in the
// same write that ends it: the tip it was tested on and the heads left.
type candRekey struct {
	base  string
	heads string
	pos   int
}

// candEndAs is candEnd with rekey, when set, written in the one statement
// that ends the row. The forge's side is cleaned up only once that write
// succeeded; its error is returned.
func (s *Service) candEndAs(ctx context.Context, f *Forge, st *queueStack, state, reason, note string, rk *candRekey) error {
	q := `UPDATE queue_stacks SET state = ?, note = ?, end_reason = ?, ended_at = ?`
	args := []any{state, excerpt(note, 300), reason, s.nowMS()}
	if rk != nil {
		q += `, base_sha = ?, heads = ?, pos = ?`
		args = append(args, rk.base, rk.heads, rk.pos)
	}
	res, err := s.db.W.ExecContext(ctx, q+` WHERE id = ? AND ended_at IS NULL`, append(args, st.ID)...)
	if err != nil {
		s.log.WarnContext(ctx, "end a candidate", "candidate", st.ID, "err", err)
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return nil
	}
	was := st.State
	st.State, st.Ended, st.Note, st.EndReason = state, true, note, reason
	s.log.InfoContext(ctx, "candidate ended", "repo", st.Repo, "base", st.BaseRef, "candidate", st.ID, "heads", headNumbers(st.Heads), "state", state, "reason", reason)
	if state == stackMerged {
		s.log.InfoContext(ctx, "candidate merged on", "repo", st.Repo, "base", st.BaseRef, "candidate", st.ID, "heads", headNumbers(st.Heads))
	}
	if was == stackReady && state != stackMerged {
		s.candDiscardReady(ctx, f, st, note)
	}
	if was == stackRunning {
		if cl, ok := s.Forges.(ForgeStacks); ok && st.CommitSHA != "" {
			if _, err := cl.CancelRunsAt(ctx, f, st.Repo, st.CommitSHA); err != nil {
				s.log.WarnContext(ctx, "cancel a candidate's run", "candidate", st.ID, "err", err)
			}
		}
	}
	s.deleteStackBranch(ctx, f, st)
	return nil
}

// candDiscardReady takes back the readiness a pull request got from st: the
// head says the candidate no longer counts (so the edit's run doesn't skip
// its checks) and it goes back to draft for the usual way. Who got it is
// what markReadyOn recorded (ready_cand), still at that head: not a head of
// st that happens to be ready (its readiness may be its own full run's), nor
// st's pr_id (the last head, while the line marks the first ready).
func (s *Service) candDiscardReady(ctx context.Context, f *Forge, st *queueStack, why string) {
	ids, err := queryIDs(ctx, s.db.R, `SELECT id FROM pull_requests WHERE ready_cand = ? AND state = 'open'`, st.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read who was marked ready on a candidate", "candidate", st.ID, "err", err)
		return
	}
	for _, id := range ids {
		pr, err := s.prByID(ctx, s.db.R, id)
		if err != nil || pr.State != "open" || !pr.WipAuto || !sameSHA(pr.readySHA, pr.HeadSHA) {
			continue
		}
		s.postStackFailure(ctx, f, pr, st, why)
		if err := s.markDraft(ctx, pr); err != nil {
			s.log.WarnContext(ctx, "put a pull request back to draft", "pr", pr.ID, "err", err)
		}
		s.nudgeBabysit(pr.ID, false)
	}
}

// readyCand is pr's candidate that stands in for its being behind its base
// (readinessFor): marked ready on it, with the base's tip being its heads
// before pr's merged in order. Merged is pr's place in it. nil otherwise.
// It changes nothing.
func (s *Service) readyCand(ctx context.Context, pr *PullRequest, tip string) *queueStack {
	if tip == "" || pr.ArmedAt == nil {
		return nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+stackCols+` FROM queue_stacks WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state = ? AND ended_at IS NULL`,
		pr.ForgeID, pr.Repo, pr.BaseRef, stackReady)
	if err != nil {
		return nil
	}
	var cands []*queueStack
	for rows.Next() {
		if st, err := scanStack(rows); err == nil {
			cands = append(cands, st)
		}
	}
	rows.Close()
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil
	}
	for _, st := range cands {
		m := slices.IndexFunc(st.Heads, func(h stackHead) bool { return h.PRID == pr.ID })
		if m < 0 || !sameSHA(st.Heads[m].SHA, pr.HeadSHA) {
			continue
		}
		if ok, err := s.stackChainN(ctx, f, st, tip, m); err == nil && ok {
			st.Merged = m
			return st
		}
	}
	return nil
}

// candMergedOn follows a merge made on a candidate: the merge commit is
// marked tested when it is the candidate's tree (its last head) or a step of
// the chain the candidate's run vouches for; the candidate ends when its last
// head merged.
func (s *Service) candMergedOn(ctx context.Context, f *Forge, pr *PullRequest, st *queueStack, merged string) {
	if st.RerunAt != 0 && st.FlakeRerun != "" && (st.State == stackPassed || st.State == stackReady) {
		s.candFlakeProven(ctx, st)
	}
	last := st.Merged == len(st.Heads)-1
	defer func() {
		if last {
			//wplint:ignore blankerr candEndAs logs a failed end; the next step's lineCands finds every head merged and ends it then
			_ = s.candEnd(ctx, f, st, stackMerged, endMerged, "merged as "+short(merged))
		}
	}()
	tr, ok := s.Forges.(ForgeTrees)
	cl, ok2 := s.Forges.(ForgeChecks)
	if !ok || !ok2 || st.Tree == "" || merged == "" {
		return
	}
	desc := fmt.Sprintf("same tree as the merge line's candidate %s, which passed every check", st.name())
	if last {
		if len(st.Heads) > 1 {
			desc = fmt.Sprintf("step %d of %d of the merge line's candidate %s, which passed every check", st.Merged+1, len(st.Heads), st.name())
		}
		if mt, err := tr.CommitTree(ctx, f, pr.Repo, merged); err != nil || !strings.EqualFold(mt, st.Tree) {
			return
		}
	} else {
		if ok, err := s.stackChainN(ctx, f, st, merged, st.Merged+1); err != nil || !ok {
			return
		}
		desc = fmt.Sprintf("step %d of %d of the merge line's candidate %s, which passed every check", st.Merged+1, len(st.Heads), st.name())
	}
	if err := cl.SetCommitStatus(ctx, f, pr.Repo, merged, CommitStatusPost{Context: testedContext, State: "success",
		Description: excerpt(desc, 140), TargetURL: cmp(st.RunURL, pr.URL)}); err != nil {
		s.log.WarnContext(ctx, "mark a merge made on a candidate tested", "repo", pr.Repo, "number", pr.Number, "err", err)
	}
}

// candRefused: the forge refused a merge a candidate allowed. The base gets
// no candidates for a day (lineFallback) and the pull request goes back to
// draft for the usual way.
func (s *Service) candRefused(ctx context.Context, pr *PullRequest, st *queueStack, why string) {
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	//wplint:ignore blankerr candEndAs logs a failed end, which leaves the row live; the step asked for below reads the line again either way
	_ = s.candEnd(ctx, f, st, stackRefused, endRefused, "the forge refused the merge: "+why)
	s.lineChangedAsync(lineOf(pr))
}

// lineStep reads the line, does what planLine says, and says where each
// pull request stands.
func (s *Service) lineStep(ctx context.Context, ref lineRef) {
	ctx, unlock := s.queueLockCtx(ctx, ref.stub())
	defer unlock()
	ls, err := s.lineGather(ctx, ref)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read the merge line", "repo", ref.repo, "base", ref.base, "err", err)
		}
		return
	}
	// A member's branch in the front batch window moved, so don't start new
	// candidates on a head that is about to change; existing candidates can
	// still merge or end cleanly (WP-1815). One ended only to restart it on
	// the urgent lane waits too: its replacement would not start.
	moved := !ls.snap.TipStale && s.renumberPass(ctx, ls.ref, ls.tip, ls.order)
	acts := planLine(ls.snap)
	var burstCand int64
	var burstPR int64
	for _, a := range acts {
		if ctx.Err() != nil {
			return
		}
		if moved && (a.Kind == lineStart || a.Kind == lineUpdate || (a.Kind == lineMerge && a.Cand == 0) || a.End == endUrgentLane) {
			continue
		}
		if err := s.lineAct(ctx, ls, a); err != nil {
			break
		}
		if a.Kind == lineMerge && a.Cand != 0 {
			burstCand = a.Cand
			burstPR = a.PR
		}
	}
	// Burst-land remaining heads of a passed multi-PR candidate in the same
	// locked step when the forge tip updates immediately, avoiding inter-PR
	// wait gaps and re-exposure to sweeps or flaps (WP-ADR179).
	if burstCand != 0 && burstPR != 0 {
		burstMerged := 1
		for range batchMaxDepth - 1 {
			if ctx.Err() != nil {
				break
			}
			var st string
			if err := s.db.R.QueryRowContext(ctx, `SELECT state FROM pull_requests WHERE id = ?`, burstPR).Scan(&st); err != nil || st != "merged" {
				break
			}
			again, err := s.lineGather(ctx, ref)
			if err != nil {
				break
			}
			ls = again
			if ls.snap.TipStale {
				break
			}
			nextActs := planLine(ls.snap)
			var nextMerge *lineAction
			for i := range nextActs {
				if nextActs[i].Kind == lineMerge && nextActs[i].Cand == burstCand {
					nextMerge = &nextActs[i]
					break
				}
			}
			if nextMerge == nil {
				break
			}
			if err := s.lineAct(ctx, ls, *nextMerge); err != nil {
				break
			}
			burstPR = nextMerge.PR
			burstMerged++
		}
		if burstMerged > 1 {
			s.log.InfoContext(ctx, "burst-merged batch heads in one step",
				"repo", ref.repo, "base", ref.base, "candidate", burstCand, "merged", burstMerged)
		}
	}
	if len(acts) > 0 || len(ls.dropped) > 0 {
		if again, err := s.lineGather(ctx, ref); err == nil {
			ls = again
		}
	}
	s.lineWaits(ctx, ls)
}

// lineAct does a. Its error is a candidate's end that couldn't be written:
// the candidate is still live and the rest of the plan must not run.
func (s *Service) lineAct(ctx context.Context, ls *lineState, a lineAction) error {
	switch a.Kind {
	case lineStart:
		s.candStart(ctx, ls, a.Heads, a.Urgent)
	case lineEnd:
		if st := ls.rows[a.Cand]; st != nil {
			reason, note := a.End, a.Why
			state := stackCancelled
			if isLineChangeEnd(reason) {
				if s.restMerged(ctx, st) {
					if st.RerunAt != 0 && st.FlakeRerun != "" && (st.State == stackPassed || st.State == stackReady || ls.polls[st.ID].state == candPassed) {
						s.candFlakeProven(ctx, st)
					}
					reason, state = endMerged, stackMerged
				} else {
					reason, note = s.lineChangedWhy(ctx, ls, st, reason, note)
				}
			}
			switch reason {
			case endLost:
				state = stackCancelled
				if p, ok := ls.polls[st.ID]; ok && p.reason != "" {
					reason = p.reason
					note = p.note
				}
			case endBatchSplit:
				state = stackFailed
			}
			var rk *candRekey
			if reason == endBaseRed {
				rk = s.candRedOnTip(ls, st)
			}
			return s.candEndAs(ctx, ls.f, st, state, reason, note, rk)
		}
	case lineRerun:
		s.candRerun(ctx, ls, a)
	case lineMerge:
		s.lineMergeAct(ctx, ls, a)
	case lineEject:
		return s.lineEjectAct(ctx, ls, a)
	case lineUpdate:
		s.lineUpdateAct(ctx, ls, a)
	}
	return nil
}

// candRedOnTip records a candidate that ends base_red as the test it was on
// the base's tip now: built on X with heads [A,B], once A merged it tested B
// on the tip that holds A, and that is what lineTried must find to keep B
// from being started again on the same red tip. The row's base and heads
// become the tip and the heads left, written with the end (candEndAs); its
// branch and commit stay.
func (s *Service) candRedOnTip(ls *lineState, st *queueStack) *candRekey {
	if st.Merged <= 0 || st.Merged >= len(st.Heads) || ls.tip == "" || sameSHA(ls.tip, st.BaseSHA) {
		return nil
	}
	rest := st.Heads[st.Merged:]
	hj, _ := json.Marshal(rest)
	return &candRekey{base: ls.tip, heads: string(hj), pos: len(rest) - 1}
}

// restMerged: every head of st not yet seen on the base is a merged pull
// request now.
func (s *Service) restMerged(ctx context.Context, st *queueStack) bool {
	if st.Merged < 0 || st.Merged >= len(st.Heads) {
		return false
	}
	for _, h := range st.Heads[st.Merged:] {
		var state string
		if err := s.db.R.QueryRowContext(ctx, `SELECT state FROM pull_requests WHERE id = ?`, h.PRID).Scan(&state); err != nil || state != "merged" {
			return false
		}
	}
	return true
}

// lineChangedWhy refines a line/base mismatch end reason using pull-request
// state that the pure planner snapshot doesn't carry: a front merged outside
// the candidate's chain (front_merged_outside), or a head that left the line
// because its SHA moved (head_moved_ahead / head_moved) (WP-2520).
func (s *Service) lineChangedWhy(ctx context.Context, ls *lineState, st *queueStack, reason, why string) (string, string) {
	lookupPR := func(prID int64) (state, headSHA, mergeSHA string, ok bool) {
		if p := ls.prs[prID]; p != nil {
			return p.State, p.HeadSHA, p.MergeSHA, true
		}
		for _, p := range ls.dropped {
			if p.ID == prID {
				return p.State, p.HeadSHA, p.MergeSHA, true
			}
		}
		if err := s.db.R.QueryRowContext(ctx, `SELECT state, head_sha, merge_sha FROM pull_requests WHERE id = ?`, prID).Scan(&state, &headSHA, &mergeSHA); err == nil {
			return state, headSHA, mergeSHA, true
		}
		return "", "", "", false
	}
	if st.Merged < 0 {
		// Count the leading strict prefix of st.Heads that are merged (at most
		// len(st.Heads)-1: a single-head candidate or one whose own final head
		// merged while st.Merged < 0 has no proper prefix to excuse).
		mergedPrefix := 0
		for mergedPrefix < len(st.Heads)-1 {
			state, _, _, ok := lookupPR(st.Heads[mergedPrefix].PRID)
			if !ok {
				// A head that can't be read is not one known unmerged: nothing
				// after it is proven to have merged out of order.
				return endBaseMoved, "base moved under the candidate"
			}
			if state != "merged" {
				break
			}
			mergedPrefix++
		}
		// A head merged while one ahead of it hasn't (the chain merges in
		// order), or the last head of a candidate still live (its own merge
		// would have ended it, candMergedOn): neither is the candidate's doing.
		for _, h := range st.Heads[mergedPrefix:] {
			if state, _, _, ok := lookupPR(h.PRID); ok && state == "merged" {
				return endFrontMergedOutside, fmt.Sprintf("#%d merged outside the candidate", h.Number)
			}
		}
		// Only upgrade base_moved to front_merged_outside for a leading merged
		// prefix when we positively prove a head merged outside the chain;
		// forge errors, deep histories without merge_sha, and histories the
		// chain may be hidden in stay base_moved (Audit #4967.5, #5042.4,
		// #5042.8, #5080.3, c10850).
		if mergedPrefix > 0 {
			if outside := s.candPrefixOutside(ctx, ls.f, st, ls.tip, mergedPrefix, lookupPR); outside != nil {
				return endFrontMergedOutside, fmt.Sprintf("#%d merged outside the candidate", outside.Number)
			}
		}
		return endBaseMoved, "base moved under the candidate"
	}
	if st.Merged >= len(st.Heads) {
		return reason, why
	}
	rest := st.Heads[st.Merged:]
	var ownMoved *stackHead
	for i, h := range rest {
		state, sha, _, ok := lookupPR(h.PRID)
		if !ok {
			continue
		}
		if state == "merged" {
			return endFrontMergedOutside, fmt.Sprintf("#%d merged outside the candidate", h.Number)
		}
		if sha != "" && !sameSHA(sha, h.SHA) {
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
	return reason, why
}

// candPrefixOutside checks whether the leading merged prefix st.Heads[:prefixLen]
// (1 <= prefixLen < len(st.Heads)) is positively proven to have merged outside
// st's clean chain onto st.BaseSHA: as anything but the chain's merge commit
// of that head (a squash, a rebase, a merge onto another tip). The head's
// work being on the base is no part of the question: it is, the pull request
// merged. It returns the offending head only when proven:
//
//   - a recorded merge_sha that is not the chain's commit (stackChainN fails
//     with no error), or
//   - the whole history of tip down to st.BaseSHA read, with no chain commit
//     of the prefix in it. The chain's commits descend from st.BaseSHA, so
//     that history is the first-parent path and what each commit on it
//     merged in. The path is walked; a commit merged in is known free of the
//     chain only when it is a head st recorded: that head was there before
//     st was made, so no merge made on st is behind it. Anything else merged
//     in (a base pushed as a merge of its old tip into local work puts the
//     chain on the second parent's side) may hold the chain, and proves
//     nothing.
//
// Clean prefixes, forge errors, histories deeper than the walk cap without
// merge_sha, and histories not read whole return nil so the caller keeps
// base_moved.
func (s *Service) candPrefixOutside(ctx context.Context, f *Forge, st *queueStack, tip string, prefixLen int, lookupPR func(int64) (state, headSHA, mergeSHA string, ok bool)) *stackHead {
	clean := 0
	for m := prefixLen; m >= 1; m-- {
		_, _, mergeSHA, ok := lookupPR(st.Heads[m-1].PRID)
		if !ok || mergeSHA == "" {
			continue
		}
		okChain, err := s.stackChainN(ctx, f, st, mergeSHA, m)
		if err != nil {
			return nil
		}
		if okChain {
			if m == prefixLen {
				return nil
			}
			clean = m
			break
		}
		for earlier := 1; earlier < m; earlier++ {
			if _, _, esha, ok := lookupPR(st.Heads[earlier-1].PRID); ok && esha != "" {
				if okE, errE := s.stackChainN(ctx, f, st, esha, earlier); errE == nil && !okE {
					h := st.Heads[earlier-1]
					return &h
				}
			}
		}
		h := st.Heads[m-1]
		return &h
	}
	if tip == "" {
		return nil
	}
	cur := tip
	limit := len(st.Heads) + 20
	for step := 0; step < limit; step++ {
		ps, err := s.stackParents(ctx, f, st.Repo, cur)
		if err != nil || len(ps) == 0 {
			return nil
		}
		for _, side := range ps[1:] {
			if !slices.ContainsFunc(st.Heads, func(h stackHead) bool { return sameSHA(h.SHA, side) }) {
				return nil
			}
		}
		parent := ps[0]
		if sameSHA(parent, st.BaseSHA) {
			h := st.Heads[clean]
			return &h
		}
		okChain, err := s.stackChainN(ctx, f, st, parent, prefixLen)
		if err != nil {
			return nil
		}
		if okChain {
			return nil
		}
		for m := prefixLen - 1; m > clean; m-- {
			okM, errM := s.stackChainN(ctx, f, st, parent, m)
			if errM != nil {
				return nil
			}
			if okM {
				clean = m
				break
			}
		}
		cur = parent
	}
	return nil
}

// candStart makes a candidate for heads (the line's first places): a branch
// cut from the base's tip with one commit that lists them. When urgent is set,
// the branch carries stackUrgentSuffix under stackPrefix so workflows route
// the push run to forgejo-ci-urgent (WP-2851).
func (s *Service) candStart(ctx context.Context, ls *lineState, heads []stackHead, urgent bool) {
	last := ls.prs[heads[len(heads)-1].PRID]
	cm, ok := s.Forges.(ForgeCommitter)
	if last == nil || !ok || ls.tip == "" || ls.snap.TipStale {
		return
	}
	if s.lineFallback(ctx, ls.ref) {
		return
	}
	tip := ls.tip
	var body strings.Builder
	body.WriteString("# Waypoint's merge line (WP-1659): the run on this branch merges these pull\n# request heads, in order, into this commit's parent and tests the result.\n")
	for _, h := range heads {
		fmt.Fprintf(&body, "%d %s\n", h.Number, h.SHA)
	}
	branch := fmt.Sprintf("%s%s/%d-%s", stackPrefix, ls.ref.base, last.Number, strconv.FormatInt(s.nowMS(), 36))
	if urgent {
		branch += stackUrgentSuffix
	}
	st := &queueStack{ForgeID: ls.ref.forge, Repo: ls.ref.repo, BaseRef: ls.ref.base, PRID: last.ID, BaseSHA: tip, Heads: heads, Pos: len(heads) - 1, State: stackRunning,
		Branch: branch, CreatedAt: s.now()}
	c, err := cm.CommitFiles(ctx, ls.f, ls.ref.repo, CommitInput{Base: ls.ref.base, Branch: st.Branch,
		Message: "Merge line candidate: " + st.name(), Files: []FileChange{{Path: stackFile, Content: body.String()}}})
	if err != nil {
		s.log.WarnContext(ctx, "make a merge line candidate", "repo", ls.ref.repo, "base", ls.ref.base, "err", err)
		return
	}
	st.CommitSHA = strings.ToLower(c.SHA)
	if ps, err := s.stackParents(ctx, ls.f, ls.ref.repo, st.CommitSHA); err != nil || len(ps) != 1 || !sameSHA(ps[0], tip) {
		s.deleteStackBranch(ctx, ls.f, st)
		return
	}
	hj, _ := json.Marshal(heads)
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		st.ForgeID, st.Repo, st.BaseRef, st.PRID, st.BaseSHA, string(hj), st.Pos, st.Branch, st.CommitSHA, st.State, st.CreatedAt.UnixMilli())
	if err != nil {
		s.log.WarnContext(ctx, "record a merge line candidate", "candidate", st.Branch, "err", err)
		s.deleteStackBranch(ctx, ls.f, st)
		return
	}
	st.ID, _ = res.LastInsertId()
	lane := "normal"
	if urgent {
		lane = "urgent"
	}
	ciUrgentCandidatesTotal.WithLabelValues(lane).Inc()
	mode := "hedged"
	if ls.snap.Saturated {
		mode = "saturated"
	} else if ls.snap.CleanStreak >= cleanStreakForBatchFirst {
		mode = "batch_first"
	}
	s.log.InfoContext(ctx, "candidate started", "repo", st.Repo, "base", st.BaseRef, "candidate", st.ID, "heads", headNumbers(heads), "tip", short(tip), "urgent", urgent,
		"mode", mode, "batch_depth", ls.snap.BatchDepth, "clean_streak", ls.snap.CleanStreak, "saturated", ls.snap.Saturated)
}

// candRerun runs a failed candidate's failed jobs again, once; a forge that
// can't says so by the candidate failing the second time all the same. A
// forge that didn't take the request (an error, not "can't") leaves the
// candidate not run again, so the next step asks again and the first failure
// isn't read as a second one that ejects the front. That goes on while the
// candidate is younger than stackRunMax; after it the failure counts. The
// asks are lineRerunRetry apart.
//
// The re-run is recorded (reran) only once it counts: after the forge took
// it, started some of it, can't re-run at all, or was asked for long enough.
// A refusal writes nothing, so no write that takes a mark back can fail and
// leave the first failure counted as the second (c6423, c6439). A count that
// can't be written leaves the candidate not re-run, so the next step asks
// again: a re-run too many, never an ejection on one failure.
func (s *Service) candRerun(ctx context.Context, ls *lineState, a lineAction) {
	st := ls.rows[a.Cand]
	if st == nil {
		return
	}
	if at, ok := s.rerunRefusedAt.Load(st.ID); ok && s.now().Sub(at.(time.Time)) < lineRerunRetry {
		return
	}
	s.rerunRefusedAt.Delete(st.ID)
	retried := 0
	var checks []flakeCheck
	if cl, ok := s.Forges.(ForgeCIRetry); ok {
		can, err := cl.CanRetryChecks(ctx, ls.f)
		asked := err == nil
		n := 0
		if err == nil && can {
			checks = s.candFlakeChecks(ctx, ls.f, st, ls.polls[st.ID])
			s.keepFailedEvidence(ctx, ls.f, st.Repo, st.CommitSHA)
			s.noteCIActive(ls.f.ID, st.Repo)
			n, err = cl.RetryChecks(ctx, ls.f, st.Repo, st.CommitSHA)
		}
		retried = n
		if err != nil {
			if asked {
				s.log.WarnContext(ctx, "run a candidate's failed jobs again", "candidate", st.ID, "err", err)
			} else {
				s.log.WarnContext(ctx, "ask whether a candidate's failed jobs can run again", "candidate", st.ID, "err", err)
			}
			if n == 0 && s.now().Sub(st.CreatedAt) < stackRunMax {
				s.rerunRefusedAt.Store(st.ID, s.now())
				return
			}
		}
	}
	now := s.nowMS()
	flakeJSON := ""
	if retried > 0 && len(checks) > 0 {
		if raw, err := json.Marshal(flakeRerun{SHA: st.CommitSHA, At: now, Checks: checks}); err == nil {
			flakeJSON = string(raw)
		}
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE queue_stacks SET reran = ?, flake_rerun = ? WHERE id = ? AND ended_at IS NULL`, now, flakeJSON, st.ID); err != nil {
		s.log.WarnContext(ctx, "record a candidate's re-run", "candidate", st.ID, "err", err)
		return
	}
	st.RerunAt = now
	st.FlakeRerun = flakeJSON
	s.log.InfoContext(ctx, "candidate rerun", "repo", st.Repo, "base", st.BaseRef, "candidate", st.ID, "heads", headNumbers(st.Heads))
}

// lineMergeAct merges the front on its passed candidate: a draft is marked
// ready on it (its head says the candidate is its full run), then the merge
// goes through the usual readiness and policy checks.
func (s *Service) lineMergeAct(ctx context.Context, ls *lineState, a lineAction) {
	pr := ls.prs[a.PR]
	if pr == nil {
		return
	}
	if !s.lineHolds(ctx, ls.ref, pr.ID) {
		s.log.InfoContext(ctx, "the front left the line before its merge", "repo", pr.Repo, "base", pr.BaseRef, "pr", pr.Number)
		return
	}
	if a.Cand != 0 {
		st := ls.rows[a.Cand]
		if st == nil {
			return
		}
		// The candidate is ready from its first merge on; each head after it
		// is still a draft until its own turn (WP-1994).
		draft := pr.WipAuto && (pr.State == "draft" || pr.ReadyAt == nil || !sameSHA(pr.readySHA, pr.HeadSHA))
		if st.State != stackReady || draft {
			if pr.WipAuto {
				if err := s.candMarkReady(ctx, ls.f, pr, st); err != nil {
					s.log.WarnContext(ctx, "mark a pull request ready on its candidate", "repo", pr.Repo, "number", pr.Number, "err", err)
					if st.State == stackReady && s.now().Sub(st.CreatedAt) < stackRunCeiling {
						// Pull requests already merged on this candidate's run:
						// the next step asks again rather than end it and test
						// the rest a second time.
						return
					}
					s.postStackFailure(ctx, ls.f, pr, st, "Waypoint couldn't mark it ready on the candidate")
					//wplint:ignore blankerr candEndAs logs a failed end; it returns here either way, and the candidate, live and not ready, is planned again next step
					_ = s.candEnd(ctx, ls.f, st, stackCancelled, endReadyFailed, "couldn't mark it ready: "+excerpt(err.Error(), 120))
					return
				}
			}
			if _, err := s.db.W.ExecContext(ctx, `UPDATE queue_stacks SET state = ? WHERE id = ? AND ended_at IS NULL`, stackReady, st.ID); err != nil {
				s.log.WarnContext(ctx, "record a candidate ready", "candidate", st.ID, "err", err)
				return
			}
			st.State = stackReady
		}
	}
	s.maybeAutoMerge(ctx, pr.ID)
}

// candMarkReady marks pr ready on st: waypoint/stack says so on its head, and
// a draft's title edit records no checks as its draft tier's, so no full run
// is waited for.
func (s *Service) candMarkReady(ctx context.Context, f *Forge, pr *PullRequest, st *queueStack) error {
	cl, ok := s.Forges.(ForgeChecks)
	if !ok {
		return fmt.Errorf("this forge client can't post statuses")
	}
	if err := cl.SetCommitStatus(ctx, f, pr.Repo, pr.HeadSHA, CommitStatusPost{Context: stackContext, State: "success",
		Description: excerpt("passed on the merge line's candidate "+st.name(), 140), TargetURL: cmp(st.RunURL, pr.URL)}); err != nil {
		return err
	}
	return s.markReadyOn(ctx, pr, st)
}

// lineEjectAct takes a.PR out of the line: the candidate failed on it, or
// its head doesn't merge. Its error is the candidate's end that couldn't be
// written: nothing is posted or dropped, and the next step ejects again.
func (s *Service) lineEjectAct(ctx context.Context, ls *lineState, a lineAction) error {
	st, pr := ls.rows[a.Cand], ls.prs[a.PR]
	if st == nil || pr == nil {
		return nil
	}
	p := ls.polls[st.ID]
	s.log.InfoContext(ctx, "pull request ejected", "repo", pr.Repo, "base", pr.BaseRef, "pr", pr.Number, "candidate", st.ID, "why", excerpt(cmp(p.note, a.Why), 160))
	if a.Conflict {
		ahead := !p.onBase && p.k > 0
		if _, err := s.db.W.ExecContext(ctx, `UPDATE queue_stacks SET conflict_pr = ?, conflict_ahead = ? WHERE id = ? AND ended_at IS NULL`, pr.ID, ahead, st.ID); err != nil {
			s.log.WarnContext(ctx, "record a candidate's conflict", "candidate", st.ID, "err", err)
			return fmt.Errorf("record a candidate's conflict: %w", err)
		}
		if err := s.candEnd(ctx, ls.f, st, stackConflict, endConflict, p.note); err != nil {
			return err
		}
		if ahead {
			return nil
		}
		s.stackBaseConflict(st, st.Heads[p.k])
		s.lineDrop(ctx, ls.ref, pr, reasonConflict(pr.BaseRef)+"; a round resolves it")
		return nil
	}
	if err := s.candEnd(ctx, ls.f, st, stackFailed, endFailed, p.note); err != nil {
		return err
	}
	name := cmp(p.check.Name, stackContext)
	if cl, ok := s.Forges.(ForgeChecks); ok && !ownCheck(name) {
		if err := cl.SetCommitStatus(ctx, ls.f, pr.Repo, pr.HeadSHA, CommitStatusPost{Context: name, State: "failure",
			Description: excerpt(candFailDescPrefix+st.name(), 140), TargetURL: cmp(p.check.URL, cmp(st.RunURL, pr.URL))}); err != nil {
			s.log.WarnContext(ctx, "post a candidate's failure on its head", "pr", pr.ID, "err", err)
		} else if err := s.refreshHead(ctx, ls.f, pr.Repo, pr.HeadSHA); err != nil {
			s.log.WarnContext(ctx, "read a head's checks", "pr", pr.ID, "err", err)
		}
	}
	s.lineDrop(ctx, ls.ref, pr, "its candidate failed: "+p.note)
	return nil
}

// lineUpdateAct brings the front's own branch up to date: a line that can't
// test it on a candidate. The update's run is its candidate's run.
func (s *Service) lineUpdateAct(ctx context.Context, ls *lineState, a lineAction) {
	pr := ls.prs[a.PR]
	if pr == nil {
		return
	}
	if !s.lineHolds(ctx, ls.ref, pr.ID) {
		s.log.InfoContext(ctx, "the front left the line before its update", "repo", pr.Repo, "base", pr.BaseRef, "pr", pr.Number)
		return
	}
	oldHead := pr.HeadSHA
	promoted := false
	before := func() {
		if s.readyForUpdate(ctx, pr) {
			promoted = true
		}
	}
	cancelOldHeadRuns := func() {
		if !promoted || oldHead == "" {
			return
		}
		if cl, ok := s.Forges.(ForgeStacks); ok && ls.f != nil {
			if _, err := cl.CancelRunsAt(ctx, ls.f, pr.Repo, oldHead); err != nil && !errors.Is(err, ErrUnsupported) {
				s.log.WarnContext(ctx, "cancel superseded pre-update CI runs", "repo", pr.Repo, "pr", pr.Number, "sha", short(oldHead), "err", err)
			}
		}
	}
	rollbackPromotion := func() {
		if !promoted {
			return
		}
		if err := s.markDraft(ctx, pr); err != nil {
			s.log.WarnContext(ctx, "revert draft after failed branch update", "repo", pr.Repo, "pr", pr.Number, "err", err)
			return
		}
		pr.State, pr.ReadyAt = "draft", nil
		cancelOldHeadRuns()
	}
	switch s.updateIfBehindThen(ctx, pr, before) {
	case upToDate:
		before()
	case upUpdated:
		// Cancel any full-tier edited run that readyForUpdate fired on the
		// superseded oldHead, only after confirming the forge actually moved
		// the PR head (a forge may answer 200 to UpdateBranch without pushing
		// a new commit; cancelling oldHead then would kill the live run).
		if promoted && oldHead != "" && s.headMovedOnForge(ctx, ls.f, pr, oldHead) {
			cancelOldHeadRuns()
		}
	case upConflict:
		rollbackPromotion()
		s.lineDrop(ctx, ls.ref, pr, reasonConflict(pr.BaseRef)+"; a round resolves it")
	case upFailed:
		rollbackPromotion()
		if b, err := s.activeBabysit(ctx, s.db.R, pr.ID); err == nil && b != nil {
			s.setState(ctx, b, pr, BabysitWatching, "in the merge line for "+cmp(pr.BaseRef, "its base")+": couldn't bring the branch up to date; trying again")
		}
	}
}

// headMovedOnForge reports whether the forge currently shows pr at a commit
// other than oldHead. It fails closed (false) if the forge cannot be queried
// or does not confirm a new head SHA.
func (s *Service) headMovedOnForge(ctx context.Context, f *Forge, pr *PullRequest, oldHead string) bool {
	if f == nil || pr == nil || oldHead == "" {
		return false
	}
	prc, ok := s.Forges.(ForgePRs)
	if !ok {
		return false
	}
	fp, err := prc.GetPR(ctx, f, pr.Repo, pr.Number)
	if err != nil || fp == nil || fp.HeadSHA == "" {
		return false
	}
	return !sameSHA(fp.HeadSHA, oldHead)
}

// readyForUpdate marks pr's draft ready before an update of its branch. It
// reports whether pr transitioned from draft to ready.
func (s *Service) readyForUpdate(ctx context.Context, pr *PullRequest) bool {
	if pr.State != "draft" || !pr.WipAuto {
		return false
	}
	if err := s.markReady(ctx, pr); err != nil {
		s.log.WarnContext(ctx, "mark a draft ready", "pr", pr.ID, "err", err)
		return false
	}
	if p, err := s.prByID(ctx, s.db.R, pr.ID); err == nil {
		pr.State, pr.Title, pr.ReadyAt = p.State, p.Title, p.ReadyAt
		pr.readySHA, pr.readyStatusID, pr.readyChecks, pr.readySkipped = p.readySHA, p.readyStatusID, p.readyChecks, p.readySkipped
	}
	return true
}

// lineWaits says on each babysit where its pull request stands in the line.
func (s *Service) lineWaits(ctx context.Context, ls *lineState) {
	base := cmp(ls.ref.base, "its base")
	for i, p := range ls.order {
		b, err := s.activeBabysit(ctx, s.db.R, p.ID)
		if err != nil || b == nil || !slices.Contains(queueStates, b.State) {
			continue
		}
		s.setState(ctx, b, p, BabysitWatching, lineWait(ls, i, base))
	}
	for id, why := range ls.held {
		p := ls.prs[id]
		if b, err := s.activeBabysit(ctx, s.db.R, id); err == nil && b != nil && p != nil && slices.Contains(queueStates, b.State) {
			s.setState(ctx, b, p, BabysitWatching, "in the merge line for "+base+": "+why)
		}
	}
}

// lineWait is entry i's wait text. The same text is on the babysit, the page
// (queueStage) and `wp pr wait`.
func lineWait(ls *lineState, i int, base string) string {
	var cand *queueStack
	for _, c := range ls.snap.Cands {
		st := ls.rows[c.ID]
		if st == nil || st.Ended {
			continue
		}
		n := c.covers(ls.snap.Entries)
		if n > i && (cand == nil || n < len(cand.Heads)-cand.Merged) {
			cand = st
		}
	}
	var what string
	switch {
	case cand != nil && (cand.State == stackPassed || cand.State == stackReady):
		what = "tested on a candidate (" + cand.name() + "): passed; it merges without an update or a full run when its turn comes"
		if i == 0 {
			what = "tested on a candidate (" + cand.name() + "): passed; merging"
		}
	case cand != nil:
		what = "tested on a candidate (" + cand.name() + "): its run is going"
	case i == 0 && ls.redWaits:
		what = base + " is failing (" + ls.red + "); waiting for a fix to merge"
	case i == 0 && ls.snap.Entries[0].FullPassed && ls.snap.Entries[0].OnTip:
		what = "its full run passed; merging"
	case i == 0 && ls.snap.Entries[0].OnTip && ls.snap.Entries[0].FullRunning:
		what = "its full run is going"
	case i == 0 && ls.snap.Entries[0].Branch:
		what = "its own branch is brought up to date, then its run is its test"
	case ls.snap.TipStale:
		what = "waiting for " + base + " to show the merge just made"
	default:
		what = "waiting for its candidate to start"
	}
	if i == 0 {
		return "front of the merge line for " + base + ": " + what
	}
	var names []string
	for j, p := range ls.order[:i] {
		if j == 3 {
			names = append(names, fmt.Sprintf("%d more", i-3))
			break
		}
		names = append(names, fmt.Sprintf("#%d", p.Number))
	}
	return fmt.Sprintf("in the merge line for %s: %s, behind %s; %s", base, ordinal(i+1), joinAnd(names), what)
}

type lineRun struct {
	running, dirty bool
}

var lineRuns sync.Map

type lineRunMu struct {
	mu sync.Mutex
	lineRun
}

// lineChanged has the line look again after something changed it. While a
// step of the line is running the request is remembered and the step goes
// once more when it ends: a merge made by a step, or a push that arrives
// during it, is read by the next one, never by two at once.
func (s *Service) lineChanged(ctx context.Context, ref lineRef) {
	v, _ := lineRuns.LoadOrStore(s.lineRunKey(ref), &lineRunMu{})
	r := v.(*lineRunMu)
	r.mu.Lock()
	if r.running {
		r.dirty = true
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()
	for {
		r.mu.Lock()
		r.dirty = false
		r.mu.Unlock()
		s.lineStep(ctx, ref)
		r.mu.Lock()
		if !r.dirty || ctx.Err() != nil {
			r.running = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
}

func (s *Service) lineRunKey(ref lineRef) string {
	return fmt.Sprintf("%p/%s", s, ref.key())
}

// lineChangedAsync is lineChanged in the background.
func (s *Service) lineChangedAsync(ref lineRef) {
	s.goBG(func() { s.lineChanged(withForgeSource(context.Background(), "merge line"), ref) })
}

// sweepLines has every line with a member or a live candidate look again,
// which follows the candidates' runs and takes up what no event announced.
func (s *Service) sweepLines(ctx context.Context) {
	hasLive := map[string]bool{}
	var refs []lineRef
	seen := map[string]bool{}
	addRef := func(r lineRef, live bool) {
		k := r.key()
		if live {
			hasLive[k] = true
		}
		if !seen[k] {
			seen[k] = true
			refs = append(refs, r)
		}
	}
	if lrows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT forge_id, repo, base_ref FROM queue_stacks WHERE ended_at IS NULL`); err == nil {
		for lrows.Next() {
			var r lineRef
			if lrows.Scan(&r.forge, &r.repo, &r.base) == nil {
				addRef(r, true)
			}
		}
		lrows.Close()
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT forge_id, repo, base_ref FROM pull_requests WHERE state IN ('open','draft') AND armed_at IS NOT NULL AND queued_at IS NOT NULL`)
	if err != nil {
		return
	}
	for rows.Next() {
		var r lineRef
		if rows.Scan(&r.forge, &r.repo, &r.base) == nil {
			addRef(r, false)
		}
	}
	rows.Close()
	for _, r := range refs {
		if ctx.Err() != nil {
			return
		}
		// Skip ephemeral stacked parent branches unless they still own a live
		// queue_stacks row (children ride the root base's line, WP-ADR153 pt 3).
		if !hasLive[r.key()] && s.isEphemeralStackBranch(ctx, r) {
			continue
		}
		s.lineChanged(ctx, r)
	}
}

// lineBaseConflicted reports whether pr is to stay out of the line because its
// current head conflicts with the base itself on the base's current tip: as an
// update of the branch found (in memory), or an ended candidate did (kept
// across restarts). A head with a conflict on record whose records or base
// can't be read stays out too, as unknown isn't "no conflict", and is looked at
// again after driftRetry.
func (s *Service) lineBaseConflicted(ctx context.Context, pr *PullRequest) bool {
	if pr.HeadSHA == "" {
		return false
	}
	unknown := func() bool {
		at := s.now().Add(driftRetry)
		s.setMergeWake(ctx, pr.ID, &at)
		return true
	}
	bases, err := s.candConflictBases(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read the candidates a pull request conflicted in", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		return unknown()
	}
	if len(bases) == 0 && !s.updateConflicted(pr) {
		return false
	}
	tip, _, stale := s.behindBase(ctx, pr)
	if stale {
		return unknown()
	}
	if tip == "" {
		return false
	}
	if slices.ContainsFunc(bases, func(b string) bool { return sameSHA(b, tip) }) {
		return true
	}
	v, ok := s.baseUpdated.Load(fmt.Sprintf("%d@%s", pr.ID, tip))
	if !ok {
		return false
	}
	was, ok := v.(baseUpdate)
	return ok && was.outcome == upConflict && sameSHA(was.from, pr.HeadSHA)
}

// candConflictBases are the base tips that ended candidates found pr's current
// head to conflict with on its own. Every such candidate is read: the head may
// have been pushed back after others conflicted.
func (s *Service) candConflictBases(ctx context.Context, pr *PullRequest) ([]string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT base_sha, heads FROM queue_stacks
		WHERE conflict_pr = ? AND conflict_ahead = 0 AND state = ?`, pr.ID, stackConflict)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bases []string
	for rows.Next() {
		var baseSHA, raw string
		if err := rows.Scan(&baseSHA, &raw); err != nil {
			return nil, err
		}
		var heads []stackHead
		if baseSHA == "" || json.Unmarshal([]byte(raw), &heads) != nil {
			continue
		}
		if slices.ContainsFunc(heads, func(h stackHead) bool { return h.PRID == pr.ID && sameSHA(h.SHA, pr.HeadSHA) }) {
			bases = append(bases, baseSHA)
		}
	}
	return bases, rows.Err()
}

// joinUnbabysat puts a settled armed pull request that no babysit watches (a
// fork's, one a person stopped or that gave up, one the babysit gate refuses)
// in the line, where it is updated or tested on a candidate and merged as
// any other. A babysit that needs a person keeps it out: that is a state
// outside queueStates, and lineMembers takes only the two cases. Reports
// whether it joined.
func (s *Service) joinUnbabysat(ctx context.Context, pr *PullRequest) bool {
	if pr.QueuedAt != nil {
		return false
	}
	if b, err := s.activeBabysit(ctx, s.db.R, pr.ID); err != nil || b != nil {
		return false
	}
	if s.lineBaseConflicted(ctx, pr) {
		return false
	}
	if s.lineLeft(ctx, pr) != "" {
		return false
	}
	s.joinLine(ctx, pr)
	s.lineChangedAsync(lineOf(pr))
	return true
}

// joinLine puts a settled armed pull request in the line.
func (s *Service) joinLine(ctx context.Context, pr *PullRequest) {
	if pr.QueuedAt != nil {
		return
	}
	at := s.now()
	// One transaction: a leave can't come between the place and its span.
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET queued_at = coalesce(queued_at, ?) WHERE id = ?`, at.UnixMilli(), pr.ID); err != nil {
			return err
		}
		return openLineSpan(ctx, t, pr.ID, at)
	}); err != nil {
		s.log.WarnContext(ctx, "join the merge line", "pr", pr.ID, "err", err)
		return
	}
	pr.QueuedAt = &at
	s.log.InfoContext(ctx, "pull request joined the line", "repo", pr.Repo, "base", pr.BaseRef, "pr", pr.Number, "head", short(pr.HeadSHA))
}

// inCandidate: a live candidate merges pr's head. Unread, it says yes, so a
// branch isn't updated under a candidate that may hold it (WP-1700).
func (s *Service) inCandidate(ctx context.Context, prID int64) bool {
	var n int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM queue_stacks WHERE ended_at IS NULL AND heads LIKE ?`, fmt.Sprintf(`%%"pr_id":%d,%%`, prID)).Scan(&n); err != nil {
		s.log.WarnContext(ctx, "read whether a live candidate holds a pull request", "pr", prID, "err", err)
		return true
	}
	return n > 0
}

// failingJobs names the failing jobs of a base's tip, in order.
func failingJobs(failing map[string]bool) string {
	names := make([]string, 0, len(failing))
	for j := range failing {
		names = append(names, checkJobName(j))
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// candEjectText is what a round for pr's failed head is told when the head
// was ejected from a candidate: the failure was seen with the head merged onto
// the base's tip (and the heads ahead of it), not on its own branch, where it
// may not reproduce. "" when pr's head wasn't ejected from a candidate.
func (s *Service) candEjectText(ctx context.Context, pr *PullRequest) string {
	var raw, tip, run string
	err := s.db.R.QueryRowContext(ctx, `SELECT heads, base_sha, run_url FROM queue_stacks WHERE pr_id = ? AND state = ? AND end_reason = ? ORDER BY id DESC LIMIT 1`,
		pr.ID, stackFailed, endFailed).Scan(&raw, &tip, &run)
	if err != nil {
		return ""
	}
	var heads []stackHead
	if json.Unmarshal([]byte(raw), &heads) != nil || len(heads) == 0 {
		return ""
	}
	k := slices.IndexFunc(heads, func(h stackHead) bool { return h.PRID == pr.ID })
	if k < 0 || !sameSHA(heads[k].SHA, pr.HeadSHA) {
		return ""
	}
	base, fetch := "its base", "its base"
	if pr.BaseRef != "" {
		base, fetch = pr.BaseRef, shWord(pr.BaseRef)
	}
	onto := base + " at " + short(tip)
	if k > 0 {
		onto += " and the heads ahead of it (" + headNames(heads[:k])[len("the base + "):] + ")"
	}
	text := fmt.Sprintf("This head was tested on the merge line's candidate, not on its own branch: the check below failed with the head merged onto %s. "+
		"It may not fail on the branch alone. Merge %s into the branch first (git fetch origin %s && git merge FETCH_HEAD), reproduce the failure there, then fix it.", onto, base, fetch)
	if run != "" {
		text += " The candidate's run: " + run
	}
	return text
}
