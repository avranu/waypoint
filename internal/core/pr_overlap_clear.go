package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// overlapEvidence is what an agent's dismissal of a routine overlap hold rests
// on (WP-2770): the two heads that were compared, the files they share, none
// of which has a hunk conflict, and how their issues are linked.
type overlapEvidence struct {
	low, high *PullRequest
	shared    []string
	relations []proverlap.RelationSignal
	// named is the relations String may name: its text is read by everyone who
	// can view the project.
	named []proverlap.RelationSignal
}

func (e *overlapEvidence) String() string {
	files := "no shared files"
	if n := len(e.shared); n > 0 {
		const most = 5
		files = "shared files: " + strings.Join(e.shared[:min(n, most)], ", ")
		if n > most {
			files += fmt.Sprintf(" and %d more", n-most)
		}
	}
	for _, r := range e.named {
		files += fmt.Sprintf("; %s %s %s", r.SourceIssue, r.Kind, r.TargetIssue)
	}
	return fmt.Sprintf("no hunk conflict found between #%d at %s and #%d at %s on %s; %s",
		e.low.Number, short(e.low.HeadSHA), e.high.Number, short(e.high.HeadSHA), e.low.BaseRef, files)
}

// overlapAgentMayClear refuses an agent every hold but a routine one: a
// Stage-1 assessment that hasn't finished, escalated or found a hunk conflict.
// Escalations and Stage-2 work stay a person's to clear.
func overlapAgentMayClear(r *prOverlapRow) error {
	if proverlap.IsTerminal(r.Status) && r.Status != proverlap.StatusNeedsPerson {
		return invalid("PR overlap #%d is already %s; it holds nothing", r.ID, r.Status)
	}
	if !proverlap.IsRoutineHold(&r.Record) || overlapIsPostPushHold(r) {
		return forbidden("PR overlap #%d (%s/%s) is for a person to clear: agents may only clear a routine Stage-1 assessment. Ask with `wp request ask`", r.ID, r.Status, r.Stage)
	}
	if len(r.ConflictFiles) > 0 {
		return overlapConflictRefusal(r.ID, r.ConflictFiles)
	}
	return nil
}

func overlapConflictRefusal(id int64, files []string) error {
	return forbidden("PR overlap #%d has a hunk conflict in %s, so an agent can't clear it: resolve the conflict and push, or ask a person with `wp request ask`", id, strings.Join(files, ", "))
}

// overlapStaleRefusal: the evidence is missing or no longer describes the pair.
// It doesn't name `wp pr overlaps check`: that reopens the pairs already decided.
func overlapStaleRefusal(id int64, why string) error {
	return invalid("PR overlap #%d can't be cleared by an agent now: %s. Waypoint compares open pull requests again every few minutes; retry after that", id, why)
}

// routineOverlapEvidence compares the pair r records at its current heads. It
// refuses when r isn't a routine hold, when either side can't be read, when the
// two diffs have a hunk conflict, and when they can't show there is none
// (proverlap.UncheckedPaths).
func (s *Service) routineOverlapEvidence(ctx context.Context, r *prOverlapRow) (*overlapEvidence, error) {
	if err := overlapAgentMayClear(r); err != nil {
		return nil, err
	}
	low, high, err := s.loadOverlapPRPair(ctx, s.db.R, r.LowPRID, r.HighPRID)
	if err != nil {
		return nil, err
	}
	ev := &overlapEvidence{low: low, high: high, relations: r.Relations}
	if err := ev.matches(r, low, high); err != nil {
		return nil, err
	}
	if hasNewOverlapRelation(s.issueRelationsBetweenPRs(ctx, low, high), r.Relations) {
		return nil, overlapStaleRefusal(r.ID, "a head, base or relation changed since the pair was compared")
	}
	sums, diffs := make([]proverlap.PRSummary, 2), make([]string, 2)
	for i, pr := range []*PullRequest{low, high} {
		dctx, cancel := context.WithTimeout(ctx, prReconcileDiffTimeout)
		diff, err := s.readDiffAtHead(dctx, pr, pr.BaseRef, true)
		cancel()
		if errors.Is(err, errDiffTooLarge) {
			return nil, forbidden("PR overlap #%d can't be cleared by an agent: the diff of #%d is too large to check for conflicts. Ask a person with `wp request ask`", r.ID, pr.Number)
		}
		if err != nil || strings.TrimSpace(diff) == "" {
			return nil, overlapStaleRefusal(r.ID, fmt.Sprintf("the diff of #%d can't be read at %s", pr.Number, short(pr.HeadSHA)))
		}
		sums[i], diffs[i] = prToSummary(pr), diff
		sums[i].Files = diffFiles(diff).Paths
	}
	if hasNewOverlapRelation(s.issueRelationsBetweenPRs(ctx, low, high), r.Relations) {
		return nil, overlapStaleRefusal(r.ID, "a head, base or relation changed since the pair was compared")
	}
	ev.shared = proverlap.SharedPaths(sums[0].Files, sums[1].Files)
	if sig := proverlap.DetectOverlap(sums[0], sums[1], nil, diffs[0], diffs[1]); sig != nil && len(sig.ConflictFiles) > 0 {
		return nil, overlapConflictRefusal(r.ID, sig.ConflictFiles)
	}
	// The recorded files count too: one a diff no longer lists wasn't compared.
	hidden, rebased := proverlap.UncheckedPaths(slices.Concat(r.SharedFiles, ev.shared), diffs[0], diffs[1])
	if len(hidden) > 0 {
		return nil, forbidden("PR overlap #%d can't be cleared by an agent: a diff doesn't show the change to %s (renamed, or left out by the forge), so it can't be checked for conflicts. Ask a person with `wp request ask`", r.ID, strings.Join(hidden, ", "))
	}
	if len(rebased) > 0 {
		return nil, forbidden("PR overlap #%d can't be cleared by an agent: #%d and #%d may start from different versions of %s, so their diffs can't show they don't conflict. Merge %s into both and push, or ask a person with `wp request ask`", r.ID, low.Number, high.Number, strings.Join(rebased, ", "), r.BaseRef)
	}
	return ev, nil
}

// matches: r and both pull requests, as they are now, are still at the heads
// and base the evidence compared.
func (e *overlapEvidence) matches(r *prOverlapRow, low, high *PullRequest) error {
	if low == nil || high == nil {
		return notFound("pull request")
	}
	if !sameSHA(r.LowHeadSHA, e.low.HeadSHA) || !sameSHA(r.HighHeadSHA, e.high.HeadSHA) ||
		!sameSHA(low.HeadSHA, e.low.HeadSHA) || !sameSHA(high.HeadSHA, e.high.HeadSHA) ||
		r.BaseRef != e.low.BaseRef || low.BaseRef != r.BaseRef || high.BaseRef != r.BaseRef ||
		!sameOverlapRelations(r.Relations, e.relations) {
		return overlapStaleRefusal(r.ID, "a head, base or relation changed since the pair was compared")
	}
	return nil
}

// errPRHeadMoved: the forge doesn't confirm the head a diff was wanted at.
var errPRHeadMoved = errors.New("the forge doesn't confirm the pull request's head")

// readDiffAtHead reads pr's diff at pr.HeadSHA. The forge answers by pull
// request number, so its head is confirmed before and after (WP-2185), and with
// checkRef its diff ref too: one that lags the push (WP-2567) would pass the
// previous head's diff off as this one's. A base, if given, must be the
// forge's.
func (s *Service) readDiffAtHead(ctx context.Context, pr *PullRequest, base string, checkRef bool) (string, error) {
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return "", ErrUnsupported
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return "", err
	}
	if !s.prDiffAtHead(ctx, cl, f, pr.Repo, pr.Number, base, pr.HeadSHA, checkRef) {
		return "", errPRHeadMoved
	}
	diff, err := cl.PRDiff(ctx, f, pr.Repo, &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef})
	if err != nil && !errors.Is(err, errDiffTooLarge) {
		return "", err
	}
	if !s.prDiffAtHead(ctx, cl, f, pr.Repo, pr.Number, base, pr.HeadSHA, checkRef) {
		return "", errPRHeadMoved
	}
	return diff, err
}
