package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

const overlapCleanCacheMax = 4096

type overlapCleanFingerprint struct {
	baseRef       string
	lowHeadRef    string
	highHeadRef   string
	lowHeadSHA    string
	highHeadSHA   string
	lowMergeable  int8
	highMergeable int8
	sharedKey     string
	relsKey       string
}

type overlapCleanCache struct {
	mu      sync.Mutex
	entries map[[2]int64]overlapCleanFingerprint
}

func (c *overlapCleanCache) matches(pair [2]int64, fp overlapCleanFingerprint) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	got, ok := c.entries[pair]
	return ok && got == fp
}

func (c *overlapCleanCache) set(pair [2]int64, fp overlapCleanFingerprint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[[2]int64]overlapCleanFingerprint)
	} else if _, exists := c.entries[pair]; !exists && len(c.entries) >= overlapCleanCacheMax {
		clear(c.entries)
	}
	c.entries[pair] = fp
}

func (c *overlapCleanCache) delete(pair [2]int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, pair)
}

func (c *overlapCleanCache) deletePR(prID int64) {
	if prID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for pair := range c.entries {
		if pair[0] == prID || pair[1] == prID {
			delete(c.entries, pair)
		}
	}
}

type overlapDiffCacheKey struct {
	prID    int64
	baseRef string
	headSHA string
}

func overlapMergeableTriState(m *bool) int8 {
	if m == nil {
		return -1
	}
	if *m {
		return 1
	}
	return 0
}

func overlapCleanFingerprintFor(low, high *PullRequest, filesA, filesB []string, rels []proverlap.RelationSignal) (overlapCleanFingerprint, bool) {
	if low == nil || high == nil || !low.filesKnown || !high.filesKnown || low.HeadSHA == "" || high.HeadSHA == "" {
		return overlapCleanFingerprint{}, false
	}
	setA := make(map[string]bool, len(filesA))
	for _, p := range filesA {
		if p = strings.TrimSpace(p); p != "" {
			setA[p] = true
		}
	}
	var shared []string
	seen := map[string]bool{}
	for _, p := range filesB {
		p = strings.TrimSpace(p)
		if p != "" && setA[p] && !seen[p] {
			seen[p] = true
			shared = append(shared, p)
		}
	}
	slices.Sort(shared)
	var relKeys []string
	if len(rels) > 0 {
		relKeys = make([]string, 0, len(rels))
		for _, r := range rels {
			relKeys = append(relKeys, overlapRelationKey(r))
		}
		slices.Sort(relKeys)
	}
	return overlapCleanFingerprint{
		baseRef:       low.BaseRef,
		lowHeadRef:    low.HeadRef,
		highHeadRef:   high.HeadRef,
		lowHeadSHA:    strings.ToLower(strings.TrimSpace(low.HeadSHA)),
		highHeadSHA:   strings.ToLower(strings.TrimSpace(high.HeadSHA)),
		lowMergeable:  overlapMergeableTriState(low.Mergeable),
		highMergeable: overlapMergeableTriState(high.Mergeable),
		sharedKey:     strings.Join(shared, "\x00"),
		relsKey:       strings.Join(relKeys, "\n"),
	}, true
}

// DetectPROverlaps checks prID against every other open/draft non-fork PR in
// the same repo targeting the same base branch unstacked, clears stale overlap
// records that no longer apply, records detected overlaps, and proactively
// triggers goal-aware reconciliation.
func (s *Service) DetectPROverlaps(ctx context.Context, prID int64) ([]*PROverlap, error) {
	return s.detectPROverlaps(ctx, prID, nil, nil, false)
}

func (s *Service) detectPROverlaps(ctx context.Context, prID int64, seenPairs map[[2]int64]bool, diffCache map[overlapDiffCacheKey]string, forceRecheck bool) ([]*PROverlap, error) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil || projectID == 0 {
		return nil, nil
	}
	proj, err := s.projectByID(ctx, s.db.R, projectID)
	if err != nil || proj.Settings.NoPROverlapReconcile {
		return nil, nil
	}

	// Always clear stale overlaps for pr (e.g. closed/merged/superseded, stacked
	// onto sibling, or retargeted to a different base) before checking eligibility
	// or same-base siblings.
	s.resolveStaleOverlapsForPR(ctx, pr)

	if !prEligibleForOverlap(pr) {
		s.overlapClean.deletePR(pr.ID)
		return nil, nil
	}

	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prCols+` FROM pull_requests
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ?
		  AND id != ? AND state IN ('open', 'draft')
		  AND outside = 0 AND superseded_at IS NULL
		  AND (head_repo = '' OR head_repo = repo COLLATE NOCASE)
		ORDER BY id`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID)
	if err != nil {
		return nil, err
	}
	var siblings []*PullRequest
	for rows.Next() {
		sib, err := scanPR(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		if prEligibleForOverlap(sib) {
			siblings = append(siblings, sib)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(siblings) == 0 {
		return nil, nil
	}

	s.loadOverlapFiles(ctx, pr)
	if diffCache == nil {
		diffCache = map[overlapDiffCacheKey]string{}
	}

	var detected []*PROverlap
	// Decided pairs a forced check couldn't compare. Later sweeps keep the
	// decision, so whoever asked has to ask again.
	var unchecked []string
	now := s.now()
	for _, sib := range siblings {
		if ctx.Err() != nil {
			break
		}
		if (pr.HeadRef != "" && sib.BaseRef == pr.HeadRef) || (sib.HeadRef != "" && pr.BaseRef == sib.HeadRef) {
			continue
		}
		low, high := pr, sib
		if high.ID < low.ID {
			low, high = high, low
		}
		pairKey := [2]int64{low.ID, high.ID}
		if seenPairs != nil {
			if seenPairs[pairKey] {
				continue
			}
			seenPairs[pairKey] = true
		}

		rels := s.issueRelationsBetweenPRs(ctx, low, high)

		// Fast-path: before calling PRDiff on the forge or opening a write tx,
		// skip pairs whose existing record already covers these exact heads, this
		// base branch, and these relations (kind, direction, and ends, not just
		// how many) and is active, terminal (StatusResolved only when decided by
		// keep_separate — stale-resolved rows re-open if the pair becomes
		// eligible again), or cooling down.
		hasActiveRow, decided, actsWithoutDiffs := false, false, false
		if cur, err := scanPROverlap(s.db.R.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`, low.ID, high.ID)); err == nil {
			hasActiveRow = !proverlap.IsTerminal(cur.Status)
			decided = overlapKeptSeparate(cur)
			actsWithoutDiffs = overlapProtectedFromAutoReset(cur) || cur.Status == proverlap.StatusApplying
			if !forceRecheck {
				sameHeads := sameSHA(cur.LowHeadSHA, low.HeadSHA) && sameSHA(cur.HighHeadSHA, high.HeadSHA)
				sameRels := sameOverlapRelations(rels, cur.Relations)
				if sameHeads && sameRels && cur.BaseRef == low.BaseRef {
					activeJob := proverlap.IsActive(cur.Status) && cur.RunnerJobID != 0
					terminal := proverlap.IsTerminal(cur.Status) &&
						(cur.Status != proverlap.StatusResolved || cur.Action == proverlap.ActionKeepSeparate)
					cooling := (cur.Status == proverlap.StatusDetected || cur.Status == proverlap.StatusApplying) &&
						!overlapDeferralExpired(cur, now) &&
						(cur.Attempts >= maxAttemptsForStage(cur.Stage) || (cur.NextRetryAt != nil && cur.NextRetryAt.After(now)))
					if activeJob || terminal || cooling {
						s.populateOverlapNumbers(ctx, &cur.Record)
						detected = append(detected, &cur.Record)
						continue
					}
				}
			}
		}

		s.loadOverlapFiles(ctx, sib)
		if forceRecheck && decided && (!low.filesKnown || !high.filesKnown) {
			unchecked = append(unchecked, fmt.Sprintf("#%d", sib.Number))
			continue
		}
		// While a diff ref lags, a relation alone would reset a held pair to an
		// assessment that can't read its diffs, lifting the hold until a retry.
		// The next sweep compares it; stacks and Stage-2 runs carry on.
		if (low.filesLag || high.filesLag) && !actsWithoutDiffs {
			continue
		}
		sumA := prToSummary(low)
		sumB := prToSummary(high)

		prelim := proverlap.DetectOverlap(sumA, sumB, rels, "", "")
		needsDiff := proverlap.HasCandidateSharedFiles(sumA.Files, sumB.Files)
		if prelim == nil && !needsDiff {
			if low.filesKnown && high.filesKnown {
				s.resolveOverlapPairIfNoLongerOverlapping(ctx, low.ID, high.ID, "overlap/conflict signals are no longer present")
				s.dropWeighedFromSeparatePair(ctx, low, high, rels)
			}
			continue
		}
		cleanFP, cacheable := overlapCleanFingerprintFor(low, high, sumA.Files, sumB.Files, rels)
		if !forceRecheck && prelim == nil && cacheable && !hasActiveRow && s.overlapClean.matches(pairKey, cleanFP) {
			continue
		}
		var diffA, diffB string
		if needsDiff {
			var okA, okB bool
			diffA, okA = s.readPRDiffForOverlapCached(ctx, low, diffCache)
			diffB, okB = s.readPRDiffForOverlapCached(ctx, high, diffCache)
			// Both change a shared file, so an empty diff is no answer either.
			if !okA || !okB || strings.TrimSpace(diffA) == "" || strings.TrimSpace(diffB) == "" {
				// Never treat a transient forge diff error as "confirmed zero hunk
				// conflicts": doing so would downgrade an existing conflict record
				// or advance a dismissed row's head SHAs and permanently skip new
				// conflicts on these heads. Retry on the next sweep instead.
				if forceRecheck && decided {
					unchecked = append(unchecked, fmt.Sprintf("#%d", sib.Number))
				}
				continue
			}
		}
		sig := proverlap.DetectOverlap(sumA, sumB, rels, diffA, diffB)
		if sig == nil {
			if low.filesKnown && high.filesKnown {
				s.resolveOverlapPairIfNoLongerOverlapping(ctx, low.ID, high.ID, "overlap/conflict signals are no longer present")
				s.dropWeighedFromSeparatePair(ctx, low, high, rels)
				if cacheable {
					s.overlapClean.set(pairKey, cleanFP)
				}
			}
			continue
		}
		s.overlapClean.delete(pairKey)

		rec, shouldDispatch, err := s.recordDetectedOverlap(ctx, projectID, low, high, sig, forceRecheck)
		if err != nil {
			s.log.WarnContext(ctx, "record detected PR overlap", "low", low.ID, "high", high.ID, "err", err)
			continue
		}
		if shouldDispatch && !proj.Settings.AgentsPaused {
			if derr := s.dispatchPROverlapReconcile(ctx, rec.ID); derr != nil {
				s.log.WarnContext(ctx, "dispatch PR overlap reconciliation", "overlap", rec.ID, "err", derr)
			} else if fresh, ferr := s.prOverlapByID(ctx, s.db.R, rec.ID); ferr == nil {
				rec = &fresh.Record
			}
		}
		s.populateOverlapNumbers(ctx, rec)
		detected = append(detected, rec)
	}
	if len(unchecked) > 0 {
		return detected, kernel.Invalid("#%d could not be compared with %s: the forge doesn't serve both diffs at their current heads, or one is too large. A decision to keep them separate still stands; check again once both diffs can be read", pr.Number, strings.Join(unchecked, ", "))
	}
	return detected, nil
}

// dropWeighedFromSeparatePair forgets the conflicts, and the relations now gone,
// that a kept-separate pair was decided with once the pair no longer overlaps,
// so either coming back counts as new. Its shared files stay, as they do while
// the pair still overlaps.
func (s *Service) dropWeighedFromSeparatePair(ctx context.Context, low, high *PullRequest, rels []proverlap.RelationSignal) {
	read := func(q queryer) *prOverlapRow {
		cur, err := scanPROverlap(q.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`, low.ID, high.ID))
		if err != nil || !overlapKeptSeparate(cur) || (len(cur.ConflictFiles) == 0 && !hasNewOverlapRelation(cur.Relations, rels)) {
			return nil
		}
		return cur
	}
	if read(s.db.R) == nil {
		return
	}
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		cur := read(t)
		if cur == nil {
			return nil
		}
		// Keeps the weighed relations that are still there. A new one was
		// never weighed, so it isn't added.
		relsJSON, _ := json.Marshal(slices.DeleteFunc(cur.Relations, func(r proverlap.RelationSignal) bool {
			return hasNewOverlapRelation([]proverlap.RelationSignal{r}, rels)
		}))
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET conflict_files_json = '[]', relations_json = ?, updated_at = ? WHERE id = ?`,
			string(relsJSON), s.nowMS(), cur.ID)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "forget what a separate PR overlap was decided with", "low", low.ID, "high", high.ID, "err", err)
	}
}

func prEligibleForOverlap(pr *PullRequest) bool {
	if pr == nil {
		return false
	}
	if pr.State != "open" && pr.State != "draft" {
		return false
	}
	if pr.Outside || pr.SupersededAt != nil {
		return false
	}
	if pr.BaseRef == "" || pr.HeadRef == "" {
		return false
	}
	if pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo) {
		return false
	}
	return true
}

func prToSummary(pr *PullRequest) proverlap.PRSummary {
	return proverlap.PRSummary{
		ID:        pr.ID,
		Repo:      pr.Repo,
		Number:    pr.Number,
		Title:     pr.Title,
		State:     pr.State,
		BaseRef:   pr.BaseRef,
		HeadRef:   pr.HeadRef,
		HeadSHA:   pr.HeadSHA,
		URL:       pr.URL,
		Author:    pr.Author,
		Agent:     pr.Agent,
		CIState:   pr.CIState,
		GateState: pr.GateState,
		Mergeable: pr.Mergeable,
		OpenedAt:  pr.OpenedAt,
		Files:     slices.Clone(pr.files),
	}
}

func (s *Service) readPRDiffForOverlapCached(ctx context.Context, pr *PullRequest, cache map[overlapDiffCacheKey]string) (string, bool) {
	if cache != nil && pr != nil && pr.HeadSHA != "" {
		k := overlapDiffCacheKey{prID: pr.ID, baseRef: pr.BaseRef, headSHA: strings.ToLower(strings.TrimSpace(pr.HeadSHA))}
		if diff, ok := cache[k]; ok {
			return diff, true
		}
		diff, ok := s.readPRDiffForOverlap(ctx, pr)
		if ok {
			cache[k] = diff
		}
		return diff, ok
	}
	return s.readPRDiffForOverlap(ctx, pr)
}

// loadOverlapFiles is loadPRFiles without files that may not be this head's: a
// pair is never compared, resolved or moved to new heads on those. An open pull
// request with no files may be a diff the forge hasn't made yet.
func (s *Service) loadOverlapFiles(ctx context.Context, pr *PullRequest) {
	s.loadPRFiles(ctx, pr)
	if pr.filesLag || len(pr.files) == 0 {
		pr.files, pr.filesKnown = nil, false
	}
}

func (s *Service) readPRDiffForOverlap(ctx context.Context, pr *PullRequest) (string, bool) {
	if _, ok := s.Forges.(ForgePRs); !ok {
		return "", true
	}
	dctx, cancel := context.WithTimeout(ctx, prReconcileDiffTimeout)
	defer cancel()
	diff, err := s.readDiffAtHead(dctx, pr, "", true)
	return diff, err == nil
}

// issueRelationsBetweenPRs loads explicit issue relations (blocks, follows,
// parent, duplicates, supersedes, relates) between issues linked to low and
// issues linked to high.
func (s *Service) issueRelationsBetweenPRs(ctx context.Context, low, high *PullRequest) []proverlap.RelationSignal {
	sys := SystemActor()
	linksA, errA := s.prLinks(ctx, sys, []any{low.ID})
	linksB, errB := s.prLinks(ctx, sys, []any{high.ID})
	if errA != nil || errB != nil || len(linksA) == 0 || len(linksB) == 0 {
		return nil
	}
	aIssues := map[int64]string{}
	for _, l := range linksA {
		aIssues[l.issue.ID] = l.issue.Key
	}
	bIssues := map[int64]string{}
	for _, l := range linksB {
		bIssues[l.issue.ID] = l.issue.Key
	}

	var allIDs []any
	seen := map[int64]bool{}
	for id := range aIssues {
		if !seen[id] {
			seen[id] = true
			allIDs = append(allIDs, id)
		}
	}
	for id := range bIssues {
		if !seen[id] {
			seen[id] = true
			allIDs = append(allIDs, id)
		}
	}
	if len(allIDs) < 2 {
		return nil
	}

	var out []proverlap.RelationSignal
	seenKey := map[string]bool{}
	addSig := func(sig proverlap.RelationSignal) {
		k := fmt.Sprintf("%s:%d:%d:%s:%s", sig.Kind, sig.SourcePRID, sig.TargetPRID, sig.SourceIssue, sig.TargetIssue)
		if !seenKey[k] {
			seenKey[k] = true
			out = append(out, sig)
		}
	}

	// #nosec G202 -- idList builds fixed ? placeholders; values are bound
	q := `SELECT source_id, target_id, kind, coalesce(subkind, '')
		FROM issue_relations
		WHERE source_id IN (` + idList(len(allIDs)) + `)
		  AND target_id IN (` + idList(len(allIDs)) + `)
		  AND (kind != 'follows' OR (coalesce(basis, '') != 'inferred' AND coalesce(found, '') NOT IN ('session', 'files')))`
	args := append(slices.Clone(allIDs), allIDs...)
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err == nil {
		for rows.Next() {
			var srcID, dstID int64
			var kind, subkind string
			if rows.Scan(&srcID, &dstID, &kind, &subkind) != nil {
				continue
			}
			srcKeyA, srcInA := aIssues[srcID]
			dstKeyB, dstInB := bIssues[dstID]
			if srcInA && dstInB {
				addSig(proverlap.RelationSignal{
					Kind:        kind,
					Subkind:     subkind,
					SourcePRID:  low.ID,
					TargetPRID:  high.ID,
					SourceIssue: srcKeyA,
					TargetIssue: dstKeyB,
					Summary:     fmt.Sprintf("%s (PR #%d) %s %s (PR #%d)", srcKeyA, low.Number, kind, dstKeyB, high.Number),
				})
			}
			srcKeyB, srcInB := bIssues[srcID]
			dstKeyA, dstInA := aIssues[dstID]
			if srcInB && dstInA {
				addSig(proverlap.RelationSignal{
					Kind:        kind,
					Subkind:     subkind,
					SourcePRID:  high.ID,
					TargetPRID:  low.ID,
					SourceIssue: srcKeyB,
					TargetIssue: dstKeyA,
					Summary:     fmt.Sprintf("%s (PR #%d) %s %s (PR #%d)", srcKeyB, high.Number, kind, dstKeyA, low.Number),
				})
			}
		}
		_ = rows.Close()
	}

	// #nosec G202 -- idList builds fixed ? placeholders; values are bound
	pRows, err := s.db.R.QueryContext(ctx, `SELECT id, parent_id FROM issues WHERE id IN (`+idList(len(allIDs))+`) AND parent_id IS NOT NULL`, allIDs...)
	if err == nil {
		for pRows.Next() {
			var childID, parentID int64
			if pRows.Scan(&childID, &parentID) != nil {
				continue
			}
			if cKey, okC := aIssues[childID]; okC {
				if pKey, okP := bIssues[parentID]; okP {
					addSig(proverlap.RelationSignal{
						Kind:        "parent",
						SourcePRID:  low.ID,
						TargetPRID:  high.ID,
						SourceIssue: cKey,
						TargetIssue: pKey,
						Summary:     fmt.Sprintf("%s (PR #%d) is a child of %s (PR #%d)", cKey, low.Number, pKey, high.Number),
					})
				}
			}
			if cKey, okC := bIssues[childID]; okC {
				if pKey, okP := aIssues[parentID]; okP {
					addSig(proverlap.RelationSignal{
						Kind:        "parent",
						SourcePRID:  high.ID,
						TargetPRID:  low.ID,
						SourceIssue: cKey,
						TargetIssue: pKey,
						Summary:     fmt.Sprintf("%s (PR #%d) is a child of %s (PR #%d)", cKey, high.Number, pKey, low.Number),
					})
				}
			}
		}
		_ = pRows.Close()
	}
	return out
}

func (s *Service) recordDetectedOverlap(ctx context.Context, projectID int64, low, high *PullRequest, sig *proverlap.OverlapSignal, forceRecheck bool) (*proverlap.Record, bool, error) {
	reasonsJSON, _ := json.Marshal(sig.Reasons)
	sharedJSON, _ := json.Marshal(sig.SharedFiles)
	conflictJSON, _ := json.Marshal(sig.ConflictFiles)
	relsJSON, _ := json.Marshal(sig.Relations)

	now := s.nowMS()
	var recID int64
	var shouldDispatch bool
	var staleJobToCancel int64
	var kickedRunners bool

	err := s.write(ctx, SystemActor(), func(t *tx) error {
		cur, err := scanPROverlap(t.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`, low.ID, high.ID))
		if errors.Is(err, sql.ErrNoRows) {
			var sugParent any
			if sig.SuggestedParentID != 0 {
				sugParent = sig.SuggestedParentID
			}
			res, err := t.ExecContext(ctx, `INSERT INTO pr_overlaps(
				forge_id, repo, base_ref, low_pr_id, high_pr_id, low_head_sha, high_head_sha,
				status, stage, severity, reasons_json, shared_files_json, conflict_files_json,
				relations_json, suggested_parent_pr_id, created_at, updated_at, stage_started_at, defer_count
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
				low.ForgeID, low.Repo, low.BaseRef, low.ID, high.ID, low.HeadSHA, high.HeadSHA,
				proverlap.StatusDetected, proverlap.StageAssess, sig.Severity,
				string(reasonsJSON), string(sharedJSON), string(conflictJSON), string(relsJSON),
				sugParent, now, now, now)
			if err != nil {
				return err
			}
			recID, _ = res.LastInsertId()
			shouldDispatch = true
			t.audit(AuditEntry{
				Action: "pr.overlap", Category: AuditControl, ProjectID: projectID,
				TargetType: "pr", TargetID: low.ID, Target: fmt.Sprintf("%s#%d", low.Repo, low.Number),
				URL: low.URL, Actor: "pr overlap detector",
				Detail: fmt.Sprintf("detected %s overlap between #%d and #%d (%s)", sig.Severity, low.Number, high.Number, strings.Join(sig.Reasons, ", ")),
			})
			t.emit(&Event{
				Kind: EvPROverlapDetected, ProjectID: projectID, New: sig.Severity,
				Data: map[string]any{
					"overlap_id": recID, "low_pr_id": low.ID, "high_pr_id": high.ID,
					"low_number": low.Number, "high_number": high.Number,
					"reasons": sig.Reasons,
				},
			})
			return nil
		}
		if err != nil {
			return err
		}
		recID = cur.ID
		sameHeads := sameSHA(cur.LowHeadSHA, low.HeadSHA) && sameSHA(cur.HighHeadSHA, high.HeadSHA)
		var sugParent any
		if sig.SuggestedParentID != 0 {
			sugParent = sig.SuggestedParentID
		}
		// A relation that was replaced or reversed is new even at the same count.
		newRels := hasNewOverlapRelation(sig.Relations, cur.Relations)
		relsChanged := newRels || hasNewOverlapRelation(cur.Relations, sig.Relations)

		filesKnown := low.filesKnown && high.filesKnown
		// What a row that isn't assessed afresh records. Without both diffs
		// sig knows only the relations, so the files last compared stay.
		severity, keepReasons, keepShared, keepConflicts := sig.Severity, reasonsJSON, sharedJSON, conflictJSON
		if !filesKnown {
			severity = cur.Severity
			keepReasons, _ = json.Marshal(cur.Reasons)
			keepShared, _ = json.Marshal(cur.SharedFiles)
			keepConflicts, _ = json.Marshal(cur.ConflictFiles)
		}

		// updateKeptSeparate moves a decided row to the current heads and
		// relations. Its shared files stay the ones the decision weighed: later
		// pushes are compared with those. A conflict that is gone is dropped,
		// so its return counts as new.
		updateKeptSeparate := func() error {
			_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET low_head_sha = ?, high_head_sha = ?, conflict_files_json = ?, relations_json = ?,
				    suggested_parent_pr_id = ?, updated_at = ?
				WHERE id = ?`, low.HeadSHA, high.HeadSHA, string(keepConflicts), string(relsJSON), sugParent, now, cur.ID)
			return err
		}

		// A human-held row (StatusNeedsPerson at any stage) or a pushed stack
		// awaiting its forge retarget never resets automatically: new commits on
		// either PR, a changed relation, a new shared base, or forceRecheck must
		// keep status, stage, request_id, roles, and attempts intact so the merge
		// hold cannot be dropped without a person deciding (c11093, 5525.1).
		if overlapProtectedFromAutoReset(cur) {
			lowHead, highHead := low.HeadSHA, high.HeadSHA
			if !filesKnown {
				// Stay at the heads last compared, so a later sweep compares these.
				lowHead, highHead = cur.LowHeadSHA, cur.HighHeadSHA
			}
			_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET base_ref = ?, low_head_sha = ?, high_head_sha = ?, severity = ?, reasons_json = ?,
				    shared_files_json = ?, conflict_files_json = ?, relations_json = ?,
				    suggested_parent_pr_id = ?, updated_at = ?
				WHERE id = ?`,
				low.BaseRef, lowHead, highHead, severity, string(keepReasons),
				string(keepShared), string(keepConflicts), string(relsJSON), sugParent, now, cur.ID)
			if err != nil {
				return err
			}
			// Pushed-stack retarget retries handle their own exhaustion (they
			// escalate), so attempts do not gate them here; needs_person rows
			// never auto-dispatch.
			if overlapHoldsPushedStack(cur) && cur.Status == proverlap.StatusApplying && cur.RunnerJobID == 0 &&
				(cur.NextRetryAt == nil || !cur.NextRetryAt.After(s.now())) {
				shouldDispatch = true
			}
			return nil
		}

		// A pair that moved to another shared base is assessed afresh like one
		// with new commits: the diffs the recorded outcome weighed were against
		// the old base.
		if sameHeads && cur.BaseRef == low.BaseRef {
			// Re-open if:
			//  - stale cleanup resolved the row earlier (action != keep_separate)
			//    and the pair became eligible again (reopened/unsuperseded/unstacked);
			//  - a newly linked issue/relation arrived while StageAssess is queued,
			//    or after a previous resolved/failed outcome;
			//  - an explicit forceRecheck was requested.
			reopenStale := cur.Status == proverlap.StatusResolved && cur.Action != proverlap.ActionKeepSeparate
			reassessQueued := cur.Status == proverlap.StatusQueued &&
				(newRels || (sig.SuggestedParentID != 0 && sig.SuggestedParentID != cur.SuggestedParentPRID))
			reassessNewRel := newRels && (overlapKeptSeparate(cur) || cur.Status == proverlap.StatusResolved || cur.Status == proverlap.StatusFailed)
			reassessForced := forceRecheck && (overlapKeptSeparate(cur) || cur.Status == proverlap.StatusFailed || cur.Status == proverlap.StatusDetected || cur.Status == proverlap.StatusQueued || cur.Status == proverlap.StatusResolved)
			if reopenStale || reassessQueued || reassessNewRel || reassessForced {
				if cur.Status == proverlap.StatusQueued && cur.RunnerJobID != 0 {
					staleJobToCancel = cur.RunnerJobID
				}
				reopenSeverity, reopenReasons := sig.Severity, reasonsJSON
				if !filesKnown {
					if cur.Severity == proverlap.SeverityHigh || (cur.Severity == proverlap.SeverityMedium && sig.Severity == proverlap.SeverityLow) {
						reopenSeverity = cur.Severity
					}
					merged := slices.Clone(cur.Reasons)
					for _, reason := range sig.Reasons {
						if !slices.Contains(merged, reason) {
							merged = append(merged, reason)
						}
					}
					reopenReasons, _ = json.Marshal(merged)
				}
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
					SET base_ref = ?, status = ?, stage = ?, action = '', severity = ?, reasons_json = ?,
					    shared_files_json = ?, conflict_files_json = ?, relations_json = ?,
					    suggested_parent_pr_id = ?, runner_job_id = NULL, target_pr_id = NULL,
					    attempts = 0, next_retry_at = NULL, resolved_at = NULL,
					    stage_started_at = ?, defer_count = 0, updated_at = ?
					WHERE id = ?`,
					low.BaseRef, proverlap.StatusDetected, proverlap.StageAssess, reopenSeverity,
					string(reopenReasons), string(keepShared), string(keepConflicts), string(relsJSON),
					sugParent, now, now, cur.ID)
				if err != nil {
					return err
				}
				shouldDispatch = true
				return nil
			}
			// Avoid write amplification for unchanged terminal rows (including StatusFailed).
			// A removed relation is still written, or the fast path would miss
			// on this pair at every sweep.
			if proverlap.IsTerminal(cur.Status) && !forceRecheck && !relsChanged {
				return nil
			}
			if overlapKeptSeparate(cur) {
				return updateKeptSeparate()
			}
			if cur.Status == proverlap.StatusRunning && newRels {
				// The running assessment's prompt lacks the new relation. Leave
				// it off the row, so it is still new to the decision.
				relsJSON, _ = json.Marshal(cur.Relations)
			}
			_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET base_ref = ?, severity = ?, reasons_json = ?, shared_files_json = ?,
				    conflict_files_json = ?, relations_json = ?, suggested_parent_pr_id = ?, updated_at = ?
				WHERE id = ?`,
				low.BaseRef, severity, string(keepReasons), string(keepShared),
				string(keepConflicts), string(relsJSON), sugParent, now, cur.ID)
			if err != nil {
				return err
			}
			if (cur.Status == proverlap.StatusDetected || (cur.Status == proverlap.StatusApplying && cur.RunnerJobID == 0)) &&
				cur.Attempts < maxAttemptsForStage(cur.Stage) &&
				(cur.NextRetryAt == nil || !cur.NextRetryAt.After(s.now())) {
				shouldDispatch = true
			}
			return nil
		}

		// Heads (or the shared base) changed since last recorded overlap.
		keptSeparate := overlapKeptSeparate(cur)
		switch cur.Status {
		case proverlap.StatusResolved, proverlap.StatusDismissed:
			// A keep_separate decision outlives pushes until the pair has
			// something it didn't weigh (WP-2770). A lockfile both now change
			// isn't that: sharing one was never an overlap.
			if keptSeparate && !forceRecheck && cur.BaseRef == low.BaseRef && !newRels &&
				!hasNewPath(slices.DeleteFunc(slices.Clone(sig.SharedFiles), proverlap.IsLockfile), cur.SharedFiles) && !hasNewPath(sig.ConflictFiles, cur.ConflictFiles) {
				if !filesKnown {
					// Stay at the heads last compared, so a later sweep or
					// push still finds what this one brought.
					return nil
				}
				return updateKeptSeparate()
			}
			// A person's dismissal stands unless brand-new hunk conflicts emerged.
			if cur.Status == proverlap.StatusDismissed && !keptSeparate && !forceRecheck &&
				(len(sig.ConflictFiles) == 0 || len(cur.ConflictFiles) > 0) {
				if !filesKnown {
					return nil // as for keep_separate
				}
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
					SET low_head_sha = ?, high_head_sha = ?, base_ref = ?, updated_at = ?
					WHERE id = ?`, low.HeadSHA, high.HeadSHA, low.BaseRef, now, cur.ID)
				return err
			}
		case proverlap.StatusRunning, proverlap.StatusApplying:
			// A Stage-2 apply no runner has claimed (queued, or deferred with
			// no job) keeps its plan, attempts and place in the runner queue
			// when heads move on the same base: babysit fixes CI there, and
			// starting over at Stage-1 after each push would never let the
			// apply run (5961.1). The run clones the branches when claimed.
			if cur.Status == proverlap.StatusApplying && cur.Stage == proverlap.StageApply && cur.BaseRef == low.BaseRef {
				unclaimed := cur.RunnerJobID == 0
				if !unclaimed {
					var jState string
					unclaimed = t.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, cur.RunnerJobID).Scan(&jState) == nil && jState == "queued"
				}
				if unclaimed {
					_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
						SET low_head_sha = ?, high_head_sha = ?, severity = ?, reasons_json = ?, shared_files_json = ?,
						    conflict_files_json = ?, relations_json = ?, suggested_parent_pr_id = ?, updated_at = ?
						WHERE id = ?`,
						low.HeadSHA, high.HeadSHA, severity, string(keepReasons), string(keepShared),
						string(keepConflicts), string(relsJSON), sugParent, now, cur.ID)
					if err != nil {
						return err
					}
					shouldDispatch = cur.RunnerJobID == 0 && cur.Attempts < maxAttemptsForStage(cur.Stage) &&
						(cur.NextRetryAt == nil || !cur.NextRetryAt.After(s.now()))
					return nil
				}
			}
			if cur.RunnerJobID != 0 {
				// If a StageApply job is still queued (not yet claimed by a runner),
				// withdraw it atomically inside this write transaction so no runner
				// can claim it before we reset the row for fresh heads.
				if cur.Status == proverlap.StatusApplying {
					var jState string
					if t.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, cur.RunnerJobID).Scan(&jState) == nil && jState == "queued" {
						ended, cerr := t.endRunnerJob(ctx, cur.RunnerJobID, "cancelled", nil, nil, "PR overlap head or relations changed; re-queuing reconciliation")
						if cerr != nil {
							return cerr
						}
						if ended {
							kickedRunners = true
							break
						}
					}
				}
				// Let the running job finish; keep low_head_sha/high_head_sha and
				// base_ref at the snapshot it started on so handleReconcileJobFinished
				// detects the mismatch on completion and immediately triggers fresh
				// detection.
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
					SET severity = ?, reasons_json = ?, shared_files_json = ?,
					    conflict_files_json = ?, relations_json = ?, suggested_parent_pr_id = ?, updated_at = ?
					WHERE id = ?`,
					severity, string(keepReasons), string(keepShared),
					string(keepConflicts), string(relsJSON), sugParent, now, cur.ID)
				return err
			}
		case proverlap.StatusQueued:
			if cur.RunnerJobID != 0 {
				staleJobToCancel = cur.RunnerJobID
			}
		}

		// Reset for fresh heads.
		_, err = t.ExecContext(ctx, `UPDATE pr_overlaps
			SET base_ref = ?, low_head_sha = ?, high_head_sha = ?,
			    status = ?, stage = ?, action = '', severity = ?, reasons_json = ?, shared_files_json = ?,
			    conflict_files_json = ?, relations_json = ?, suggested_parent_pr_id = ?,
			    runner_job_id = NULL, target_pr_id = NULL, next_retry_at = NULL,
			    attempts = 0, resolved_at = NULL, stage_started_at = ?, defer_count = 0, updated_at = ?
			WHERE id = ?`,
			low.BaseRef, low.HeadSHA, high.HeadSHA,
			proverlap.StatusDetected, proverlap.StageAssess, sig.Severity,
			string(reasonsJSON), string(sharedJSON), string(conflictJSON), string(relsJSON),
			sugParent, now, now, cur.ID)
		if err != nil {
			return err
		}
		shouldDispatch = true
		t.emit(&Event{
			Kind: EvPROverlapDetected, ProjectID: projectID, New: sig.Severity,
			Data: map[string]any{
				"overlap_id": cur.ID, "low_pr_id": low.ID, "high_pr_id": high.ID,
				"low_number": low.Number, "high_number": high.Number,
				"reasons": sig.Reasons,
			},
		})
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if staleJobToCancel != 0 {
		s.cancelStepJob(context.WithoutCancel(ctx), staleJobToCancel, "PR overlap head or relations changed; re-queuing reconciliation")
	} else if kickedRunners {
		s.kickRunners()
	}
	fresh, err := s.prOverlapByID(ctx, s.db.R, recID)
	if err != nil {
		return nil, false, err
	}
	return &fresh.Record, shouldDispatch, nil
}

// buildPROverlapContext automatically gathers the full context for both PRs,
// their linked issues (original task prompts/descriptions + permitted human
// prompts), linked project goals (full body + parent hierarchy), project-wide
// active goals, approved/requested ADRs, and PR diffs, strictly enforcing
// ownerActor project/draft visibility and WP-2352 agent prompt visibility.
func (s *Service) buildPROverlapContext(ctx context.Context, row *prOverlapRow, prA, prB *PullRequest, projectID, ownerID int64, targetPR, otherPR *PullRequest, diffA, diffB string) (proverlap.ReconcileContext, string) {
	sumA := prToSummary(prA)
	sumB := prToSummary(prB)
	sumA.Description = s.prDescriptionForContext(ctx, prA)
	sumB.Description = s.prDescriptionForContext(ctx, prB)

	var ownerActor, promptActor *Actor
	if ownerID != 0 {
		if u, err := s.userByID(ctx, s.db.R, ownerID); err == nil && !u.Disabled {
			ownerActor = &Actor{User: u}
			// WP-2352 / audit 4434.1: pass an agent-marked actor to humanPromptFor
			// so another person's verbatim session prompts never enter an AI agent's
			// prompt even when ownerID is an admin.
			promptActor = &Actor{User: u, Agent: "waypoint/pr-reconcile"}
		}
	}

	var issuesA, issuesB []proverlap.IssueContext
	var issueIDsA, issueIDsB []int64
	var issueGoalsA, issueGoalsB map[int64][]string
	if ownerActor != nil {
		issuesA, issueIDsA, issueGoalsA = s.loadPRIssueContexts(ctx, prA, projectID, ownerActor, promptActor)
		issuesB, issueIDsB, issueGoalsB = s.loadPRIssueContexts(ctx, prB, projectID, ownerActor, promptActor)
	}

	allIssueIDs := append(slices.Clone(issueIDsA), issueIDsB...)
	issueKeyByID := map[int64]string{}
	for _, ic := range issuesA {
		issueKeyByID[ic.ID] = ic.Key
	}
	for _, ic := range issuesB {
		issueKeyByID[ic.ID] = ic.Key
	}

	linkedGoalIssues := map[int64][]string{}
	addGoalIssue := func(goalID int64, issueKey string) {
		if goalID == 0 || issueKey == "" {
			return
		}
		if !slices.Contains(linkedGoalIssues[goalID], issueKey) {
			linkedGoalIssues[goalID] = append(linkedGoalIssues[goalID], issueKey)
		}
	}
	for gid, keys := range issueGoalsA {
		for _, k := range keys {
			addGoalIssue(gid, k)
		}
	}
	for gid, keys := range issueGoalsB {
		for _, k := range keys {
			addGoalIssue(gid, k)
		}
	}

	var goals []proverlap.GoalContext
	var decisions []proverlap.DecisionContext
	if ownerActor != nil {
		goals = s.loadOverlapGoals(ctx, projectID, allIssueIDs, issueKeyByID, linkedGoalIssues, ownerActor)
		decisions = s.loadOverlapDecisions(ctx, projectID, allIssueIDs, ownerActor)
	}

	var hunkConflicts []proverlap.HunkConflict
	if len(row.SharedFiles) > 0 && diffA != "" && diffB != "" {
		hunkConflicts = proverlap.DetectHunkConflicts(diffA, diffB)
	}
	visibleRels := s.filterOverlapRelationsForActor(ctx, ownerActor, projectID, row.Relations)
	_, _, orderNote := proverlap.SuggestStackOrder(sumA, sumB, visibleRels)
	sugParent := row.SuggestedParentPRID
	sugChild := prB.ID
	switch sugParent {
	case prB.ID:
		sugChild = prA.ID
	case 0:
		sugParent = prA.ID
	}

	sig := proverlap.OverlapSignal{
		Severity:           row.Severity,
		Reasons:            row.Reasons,
		SharedFiles:        row.SharedFiles,
		ConflictFiles:      row.ConflictFiles,
		HunkConflicts:      hunkConflicts,
		Relations:          visibleRels,
		SuggestedParentID:  sugParent,
		SuggestedChildID:   sugChild,
		SuggestedOrderNote: orderNote,
	}

	rctx := proverlap.ReconcileContext{
		Repo:             row.Repo,
		BaseRef:          row.BaseRef,
		PRA:              sumA,
		PRB:              sumB,
		IssuesA:          issuesA,
		IssuesB:          issuesB,
		Goals:            goals,
		Decisions:        decisions,
		Signal:           sig,
		CheckedOutPR:     targetPR.Number,
		CheckedOutBranch: targetPR.HeadRef,
		OtherPR:          otherPR.Number,
		OtherBranch:      otherPR.HeadRef,
		DiffA:            diffA,
		DiffB:            diffB,
		PriorDecision:    row.Decision,
	}

	var keysA, keysB []string
	for _, ic := range issuesA {
		keysA = append(keysA, ic.Key)
	}
	for _, ic := range issuesB {
		keysB = append(keysB, ic.Key)
	}
	summary := fmt.Sprintf("#%d (%s) vs #%d (%s); %d shared file%s, %d goal%s, %d decision%s",
		prA.Number, cmp(strings.Join(keysA, ","), "no task"),
		prB.Number, cmp(strings.Join(keysB, ","), "no task"),
		len(row.SharedFiles), plural(len(row.SharedFiles)),
		len(goals), plural(len(goals)),
		len(decisions), plural(len(decisions)))
	return rctx, summary
}

func (s *Service) prDescriptionForContext(ctx context.Context, pr *PullRequest) string {
	if fp := s.footprintOf(ctx, pr.ID); fp.Ship != nil && strings.TrimSpace(fp.Ship.Body) != "" {
		return fp.Ship.Body
	}
	return s.prBodyNow(ctx, pr)
}

func (s *Service) canReadProjectItem(ctx context.Context, actor *Actor, projectID *int64) bool {
	if actor == nil {
		return false
	}
	if projectID == nil || *projectID == 0 {
		return true // global note
	}
	return s.requireProjectRole(ctx, s.db.R, actor, *projectID, RoleViewer) == nil
}

func (s *Service) loadPRIssueContexts(ctx context.Context, pr *PullRequest, projectID int64, ownerActor, promptActor *Actor) ([]proverlap.IssueContext, []int64, map[int64][]string) {
	// Use ownerActor (not SystemActor) AND scope strictly to projectID so
	// private-project issues and drafts invisible to the runner owner or to
	// viewers of projectID never enter the agent prompt or stored summary.
	links, err := s.prLinks(ctx, ownerActor, []any{pr.ID})
	if err != nil || len(links) == 0 {
		return nil, nil, nil
	}
	var out []proverlap.IssueContext
	var ids []int64
	goalIssues := map[int64][]string{}
	seen := map[int64]bool{}
	for _, l := range links {
		if seen[l.issue.ID] || len(out) >= prOverlapMaxIssues {
			continue
		}
		seen[l.issue.ID] = true
		is, err := s.issueByID(ctx, s.db.R, l.issue.ID, true)
		if err != nil || is.Draft {
			continue
		}
		if projectID != 0 && is.ProjectID != projectID {
			continue
		}
		pid := is.ProjectID
		if !s.canReadProjectItem(ctx, ownerActor, &pid) {
			continue
		}
		ids = append(ids, is.ID)
		ic := proverlap.IssueContext{
			ID:      is.ID,
			Key:     l.issue.Key,
			Type:    is.Type,
			Outside: is.Outside,
		}
		if is.Outside {
			out = append(out, ic)
			continue
		}
		ic.Title = is.Title
		ic.Description = is.Description
		var intent string
		var hpID sql.NullInt64
		if s.db.R.QueryRowContext(ctx, `SELECT coalesce(intent, ''), human_prompt_id FROM issues WHERE id = ?`, is.ID).Scan(&intent, &hpID) == nil {
			ic.Intent = intent
			if hpID.Valid && hpID.Int64 != 0 && promptActor != nil {
				if hp, err := s.humanPromptFor(ctx, s.db.R, promptActor, &pid, hpID); err == nil && hp != nil && !hp.TextHidden {
					ic.HumanPrompt = hp.Text
				}
			}
		}
		if g := s.issueGoal(ctx, s.db.R, ownerActor, is.ID, is.ProjectID); g != nil && g.Goal != nil {
			ic.GoalID = g.Goal.ID
			ic.GoalTitle = g.Goal.Title
			ic.GoalGrounding = g.Grounding
			goalIssues[g.Goal.ID] = append(goalIssues[g.Goal.ID], ic.Key)
		}
		out = append(out, ic)
	}
	return out, ids, goalIssues
}

func (s *Service) loadOverlapGoals(ctx context.Context, projectID int64, issueIDs []int64, issueKeyByID map[int64]string, linkedGoalIssues map[int64][]string, ownerActor *Actor) []proverlap.GoalContext {
	if len(issueIDs) > 0 {
		args := make([]any, 0, len(issueIDs)+3)
		args = append(args, KIssue, KDesign)
		for _, id := range issueIDs {
			args = append(args, id)
		}
		// #nosec G202 -- idList builds fixed ? placeholders; values are bound
		rows, err := s.db.R.QueryContext(ctx, `SELECT src_id, dst_id FROM knowledge_links
			WHERE src_type = ? AND dst_type = ? AND rel = 'serves' AND src_id IN (`+idList(len(issueIDs))+`)`, args...)
		if err == nil {
			for rows.Next() {
				var issID, goalID int64
				if rows.Scan(&issID, &goalID) == nil {
					if key := issueKeyByID[issID]; key != "" && !slices.Contains(linkedGoalIssues[goalID], key) {
						linkedGoalIssues[goalID] = append(linkedGoalIssues[goalID], key)
					}
				}
			}
			_ = rows.Close()
		}
	}

	var orderedIDs []int64
	seen := map[int64]bool{}
	addID := func(id int64) {
		if id == 0 || seen[id] || len(orderedIDs) >= prOverlapMaxGoals {
			return
		}
		seen[id] = true
		orderedIDs = append(orderedIDs, id)
	}

	var directIDs []int64
	for gid := range linkedGoalIssues {
		directIDs = append(directIDs, gid)
	}
	slices.Sort(directIDs)
	for _, gid := range directIDs {
		addID(gid)
	}

	if projectID != 0 && len(orderedIDs) < prOverlapMaxGoals {
		rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM design_notes
			WHERE kind = 'goal' AND status = 'active'
			  AND (approved_at IS NOT NULL OR requested_by IS NOT NULL)
			  AND (project_id = ? OR project_id IS NULL)
			ORDER BY CASE WHEN project_id = ? THEN 0 ELSE 1 END, id
			LIMIT ?`, projectID, projectID, prOverlapMaxGoals)
		if err == nil {
			for rows.Next() {
				var id int64
				if rows.Scan(&id) == nil {
					addID(id)
				}
			}
			_ = rows.Close()
		}
	}

	var out []proverlap.GoalContext
	for _, gid := range orderedIDs {
		row := s.db.R.QueryRowContext(ctx, designSelect(true)+` WHERE n.id = ? AND n.kind = 'goal' AND n.status = 'active'`, gid)
		note, err := scanDesign(row)
		if err != nil {
			continue
		}
		if !s.canReadProjectItem(ctx, ownerActor, note.ProjectID) {
			continue
		}
		if projectID != 0 && note.ProjectID != nil && *note.ProjectID != 0 && *note.ProjectID != projectID {
			continue
		}
		var parentChain []string
		for _, step := range s.goalParents(ctx, s.db.R, ownerActor, gid) {
			parentChain = append(parentChain, step.Title)
		}
		linked := slices.Clone(linkedGoalIssues[gid])
		slices.Sort(linked)
		out = append(out, proverlap.GoalContext{
			ID:           note.ID,
			Code:         note.Code,
			Title:        note.Title,
			Body:         note.Body,
			ProjectKey:   note.ProjectKey,
			LinkedIssues: linked,
			ParentChain:  parentChain,
		})
	}
	return out
}

func (s *Service) loadOverlapDecisions(ctx context.Context, projectID int64, issueIDs []int64, ownerActor *Actor) []proverlap.DecisionContext {
	var out []proverlap.DecisionContext
	seen := map[int64]bool{}
	appendNote := func(n *DesignNote) {
		if n == nil || seen[n.ID] || len(out) >= prOverlapMaxDecisions {
			return
		}
		if !s.canReadProjectItem(ctx, ownerActor, n.ProjectID) {
			return
		}
		if projectID != 0 && n.ProjectID != nil && *n.ProjectID != 0 && *n.ProjectID != projectID {
			return
		}
		seen[n.ID] = true
		out = append(out, proverlap.DecisionContext{
			ID:    n.ID,
			Code:  n.Code,
			Title: n.Title,
			Body:  n.Body,
		})
	}

	// 1. Active approved or person-requested ADRs linked to either PR's issues
	// (either direction in knowledge_links or via requested_issue_id).
	if len(issueIDs) > 0 {
		idArgs := make([]any, len(issueIDs))
		for i, id := range issueIDs {
			idArgs[i] = id
		}
		args := make([]any, 0, len(idArgs)*3+5)
		args = append(args, idArgs...)
		args = append(args, KDesign, KIssue)
		args = append(args, idArgs...)
		args = append(args, KIssue, KDesign)
		args = append(args, idArgs...)
		args = append(args, prOverlapMaxDecisions)
		// #nosec G202 -- fixed columns and ? placeholders; values are bound
		rows, err := s.db.R.QueryContext(ctx, designSelect(true)+` WHERE n.kind = 'decision' AND n.status = 'active'
			AND (n.approved_at IS NOT NULL OR n.requested_by IS NOT NULL)
			AND (
				n.requested_issue_id IN (`+idList(len(idArgs))+`)
				OR n.id IN (SELECT src_id FROM knowledge_links WHERE src_type = ? AND dst_type = ? AND dst_id IN (`+idList(len(idArgs))+`))
				OR n.id IN (SELECT dst_id FROM knowledge_links WHERE src_type = ? AND dst_type = ? AND src_id IN (`+idList(len(idArgs))+`))
			)
			ORDER BY n.id LIMIT ?`, args...)
		if err == nil {
			for rows.Next() {
				if n, err := scanDesign(rows); err == nil {
					appendNote(n)
				}
			}
			_ = rows.Close()
		}
	}

	// 2. Fallback to active approved project-wide ADRs if capacity remains.
	if projectID != 0 && len(out) < prOverlapMaxDecisions {
		rows, err := s.db.R.QueryContext(ctx, designSelect(true)+` WHERE n.kind = 'decision' AND n.status = 'active'
			AND n.approved_at IS NOT NULL AND n.project_id = ?
			ORDER BY n.updated_at DESC, n.id DESC LIMIT ?`, projectID, prOverlapMaxDecisions)
		if err == nil {
			for rows.Next() {
				if n, err := scanDesign(rows); err == nil {
					appendNote(n)
				}
			}
			_ = rows.Close()
		}
	}
	return out
}
