package core

import (
	"context"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/needsperson"
)

const (
	stackedParentHoldPrefix       = "waiting for stacked parent #"
	stackedSupersededParentPrefix = "stacked on superseded pull request #"
	stackedParentMaxDepth         = 16
	stackedNudgeMaxNodes          = 64
)

func isStackedParentHoldWait(wait string) bool {
	return strings.HasPrefix(wait, stackedParentHoldPrefix) ||
		strings.Contains(wait, earlyRoundHeldSep+stackedParentHoldPrefix)
}

func isStackedParentWait(wait string) bool {
	return isStackedParentHoldWait(wait) ||
		strings.HasPrefix(wait, stackedSupersededParentPrefix) ||
		strings.Contains(wait, earlyRoundHeldSep+stackedSupersededParentPrefix)
}

func stackedParentHoldWait(parentNum int, why string) string {
	return fmt.Sprintf("%s%d to settle before running a babysit round (%s)", stackedParentHoldPrefix, parentNum, why)
}

// unstableBabysitStateReason maps an active babysit state on a parent PR to
// the human-readable reason why stacked children should pause rounds, or ""
// when the parent's babysit state is healthy/settled.
func unstableBabysitStateReason(state string) string {
	switch state {
	case BabysitNeedsPerson:
		return "waiting for a person"
	case BabysitResting:
		return "resting"
	case BabysitWorking:
		return "babysitter round in progress"
	case BabysitGaveUp:
		return "babysitter gave up"
	}
	return ""
}

func isUnstableParentBabysitState(state string) bool {
	return unstableBabysitStateReason(state) != ""
}

// unstableParentReason is the single canonical predicate shared by the
// stacked-parent babysit gate and CIDoctor's pipeline health telemetry
// (Audit #7340.20).
func unstableParentReason(armed, superseded bool, mergeable *bool, ciState, babysitState string) string {
	if superseded {
		return "superseded"
	}
	if mergeable != nil && !*mergeable {
		return "has merge conflicts"
	}
	if ciState == CIFailed {
		return "CI failed"
	}
	if why := unstableBabysitStateReason(babysitState); why != "" {
		return why
	}
	if !armed {
		return "unarmed"
	}
	return ""
}

// stackedParentUnstable reports whether pr is git-stacked on an open/draft
// ancestor PR (up to its root base) that is currently unstable or blocked.
// DB read errors fail closed (holding the child and logging a warning) so a
// transient SQLite error does not cause churn rounds behind a churning parent
// (Audit #7340.4).
func (s *Service) stackedParentUnstable(ctx context.Context, pr *PullRequest) (int, string) {
	if pr == nil || pr.BaseRef == "" {
		return 0, ""
	}
	seen := map[int64]bool{pr.ID: true}
	cur := pr
	for depth := 0; ; depth++ {
		if cur.BaseRef == "" {
			return 0, ""
		}
		kept, err := s.branchKept(ctx, s.db.R, cur.ForgeID, cur.Repo, cur.BaseRef)
		if err != nil {
			s.log.WarnContext(ctx, "stacked-parent gate: read branchKept; failing closed", "pr", cur.ID, "base", cur.BaseRef, "err", err)
			return cur.Number, "parent status unreadable"
		}
		if kept {
			return 0, ""
		}
		parent, err := s.stackParent(ctx, s.db.R, cur)
		if err != nil {
			s.log.WarnContext(ctx, "stacked-parent gate: read stackParent; failing closed", "pr", cur.ID, "base", cur.BaseRef, "err", err)
			return cur.Number, "parent status unreadable"
		}
		if parent == nil || seen[parent.ID] {
			return 0, ""
		}
		if parent.State != "open" && parent.State != "draft" {
			return 0, ""
		}
		if endedBefore(parent, cur) {
			return 0, ""
		}
		if depth >= stackedParentMaxDepth {
			s.log.WarnContext(ctx, "stacked-parent gate: stack depth exceeds limit; failing closed", "pr", pr.ID, "ancestor", parent.ID, "depth", stackedParentMaxDepth)
			return parent.Number, "stack depth limit reached"
		}
		seen[parent.ID] = true
		if why := s.stackAncestorUnstableReason(ctx, parent); why != "" {
			return parent.Number, why
		}
		cur = parent
	}
}

func (s *Service) stackAncestorUnstableReason(ctx context.Context, parent *PullRequest) string {
	var bsState string
	pb, err := s.activeBabysit(ctx, s.db.R, parent.ID)
	if err != nil {
		s.log.WarnContext(ctx, "stacked-parent gate: read parent activeBabysit; failing closed", "parent_pr", parent.ID, "err", err)
		return "parent status unreadable"
	}
	if pb != nil {
		bsState = pb.State
	}
	return unstableParentReason(parent.ArmedAt != nil, parent.SupersededAt != nil, parent.Mergeable, parent.CIState, bsState)
}

// shouldHoldForStackedParent applies the stacked-parent gate to a babysit
// round (or early round). Returns true if the round was held/escalated and
// the caller must return without dispatching a job.
//
// Invariants:
//   - ci-urgent PRs bypass the hold so urgent fixes are never blocked behind
//     an unhealthy parent (Audit #7340.5).
//   - A KeepOpen-superseded open ancestor escalates immediately to
//     BabysitNeedsPerson instead of holding silently forever (Audit #7340.3).
//   - Any other unstable or unarmed open/draft ancestor holds the child
//     cleanly until the ancestor settles, is armed, or closes/merges (waking
//     the child via nudgeStackedChildren / onBabysitEvent; Audit #7354.1).
func (s *Service) shouldHoldForStackedParent(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	if pr == nil || pr.urgent() {
		return false
	}
	parentNum, why := s.stackedParentUnstable(ctx, pr)
	if parentNum == 0 {
		return false
	}
	phase := "round"
	if b.early != nil {
		phase = "early"
	}
	babysitStackedParentHolds.WithLabelValues(phase, why).Inc()
	if why == "superseded" {
		msg := fmt.Sprintf("%s%d; retarget it onto its replacement or the base branch", stackedSupersededParentPrefix, parentNum)
		if b.early != nil {
			b.early.outcome, b.early.wait = roundHeld, msg
			return true
		}
		s.setNeedsPerson(ctx, b, pr, msg, needsperson.ReasonStackParentClosed, needsperson.SiteBabysitPersonal)
		return true
	}
	wait := stackedParentHoldWait(parentNum, why)
	if b.early != nil {
		b.early.outcome, b.early.wait = roundHeld, wait
		return true
	}
	s.setState(ctx, b, pr, BabysitWatching, wait)
	return true
}

// nudgeHeldStackedChildrenByPRID loads parent by ID and wakes stacked
// descendants currently held behind a stacked parent, covering non-babysit
// parent updates (CI green, arming, conflict clearing, supersede clearing)
// even when the parent has no babysit row (Audit #7340.1).
func (s *Service) nudgeHeldStackedChildrenByPRID(ctx context.Context, parentID int64) {
	if parentID == 0 {
		return
	}
	parent, err := s.prByID(ctx, s.db.R, parentID)
	if err != nil || parent == nil {
		return
	}
	s.nudgeStackedChildren(ctx, parent)
}

// nudgeStackedChildren walks PRs stacked directly or transitively on parent
// (BFS capped at stackedNudgeMaxNodes) and wakes only descendants whose active
// babysit is currently in a stacked-parent wait so held children resume
// immediately without disturbing unrelated siblings.
func (s *Service) nudgeStackedChildren(ctx context.Context, parent *PullRequest) {
	if parent == nil || parent.HeadRef == "" {
		return
	}
	seen := map[int64]bool{parent.ID: true}
	queue := []*PullRequest{parent}
	for len(queue) > 0 && len(seen) < stackedNudgeMaxNodes {
		cur := queue[0]
		queue = queue[1:]
		kids, err := s.prsStackedOn(ctx, cur)
		if err != nil {
			s.log.WarnContext(ctx, "stacked-parent gate: read stacked children for nudge", "parent_pr", cur.ID, "err", err)
			continue
		}
		for _, k := range kids {
			if seen[k.ID] {
				continue
			}
			if len(seen) >= stackedNudgeMaxNodes {
				return
			}
			seen[k.ID] = true
			kb, err := s.activeBabysit(ctx, s.db.R, k.ID)
			if err != nil {
				s.log.WarnContext(ctx, "stacked-parent gate: read child babysit for nudge", "child_pr", k.ID, "err", err)
			} else if kb != nil && isStackedParentWait(kb.Wait) {
				s.nudgeBabysit(k.ID, false)
			}
			queue = append(queue, k)
		}
	}
}
