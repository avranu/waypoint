package core

import (
	"context"
	"fmt"
	"strings"
)

const stackedParentHoldPrefix = "waiting for stacked parent #"

func isStackedParentHoldWait(wait string) bool {
	return strings.HasPrefix(wait, stackedParentHoldPrefix)
}

func stackedParentHoldWait(parentNum int, why string) string {
	return fmt.Sprintf("%s%d to settle before running a babysit round (%s)", stackedParentHoldPrefix, parentNum, why)
}

// stackedParentUnstable reports whether pr is git-stacked on an open/draft
// ancestor PR (up to its root base) that is currently unstable or blocked
// (unarmed, superseded, conflicted, failing CI, or actively running/parked in
// a babysit state). While an ancestor is actively churning or blocked, burning
// babysitter rounds on stacked children wastes tokens and CI because parent
// pushes will invalidate the child anyway; once the parent is healthy and
// converging cleanly (or settled in the merge line), children run in parallel.
func (s *Service) stackedParentUnstable(ctx context.Context, pr *PullRequest) (int, string) {
	if pr == nil || pr.BaseRef == "" {
		return 0, ""
	}
	seen := map[int64]bool{pr.ID: true}
	cur := pr
	for range 16 {
		if cur.BaseRef == "" {
			return 0, ""
		}
		if kept, err := s.branchKept(ctx, s.db.R, cur.ForgeID, cur.Repo, cur.BaseRef); err != nil || kept {
			return 0, ""
		}
		parent, err := s.stackParent(ctx, s.db.R, cur)
		if err != nil || parent == nil || seen[parent.ID] {
			return 0, ""
		}
		if parent.State != "open" && parent.State != "draft" {
			return 0, ""
		}
		if endedBefore(parent, cur) {
			return 0, ""
		}
		seen[parent.ID] = true
		if why := s.stackAncestorUnstableReason(ctx, parent); why != "" {
			return parent.Number, why
		}
		cur = parent
	}
	return 0, ""
}

func (s *Service) stackAncestorUnstableReason(ctx context.Context, parent *PullRequest) string {
	if parent.SupersededAt != nil {
		return "superseded"
	}
	if parent.ArmedAt == nil {
		return "unarmed"
	}
	if parent.Mergeable != nil && !*parent.Mergeable {
		return "has merge conflicts"
	}
	if parent.CIState == CIFailed {
		return "CI failed"
	}
	if pb, err := s.activeBabysit(ctx, s.db.R, parent.ID); err == nil && pb != nil {
		switch pb.State {
		case BabysitNeedsPerson:
			return "waiting for a person"
		case BabysitResting:
			return "resting"
		case BabysitWorking:
			return "babysitter round in progress"
		case BabysitGaveUp:
			return "babysitter gave up"
		}
	}
	return ""
}

func isUnstableParentBabysitState(state string) bool {
	switch state {
	case BabysitWorking, BabysitNeedsPerson, BabysitResting, BabysitGaveUp:
		return true
	}
	return false
}

// nudgeStackedChildren wakes active babysits on PRs stacked directly or
// transitively on parent when parent leaves an unstable/blocked state so
// held children resume immediately without waiting for the periodic sweep.
func (s *Service) nudgeStackedChildren(ctx context.Context, parent *PullRequest) {
	if parent == nil || parent.HeadRef == "" {
		return
	}
	seen := map[int64]bool{parent.ID: true}
	queue := []*PullRequest{parent}
	for len(queue) > 0 && len(seen) < 64 {
		cur := queue[0]
		queue = queue[1:]
		kids, err := s.prsStackedOn(ctx, cur)
		if err != nil {
			continue
		}
		for _, k := range kids {
			if seen[k.ID] {
				continue
			}
			seen[k.ID] = true
			s.nudgeBabysit(k.ID, false)
			queue = append(queue, k)
		}
	}
}
