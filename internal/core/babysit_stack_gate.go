package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/needsperson"
)

const (
	stackedParentHoldPrefix       = "waiting for stacked parent #"
	stackedSupersededParentPrefix = "stacked on superseded pull request #"
	// stackedUnarmedParentHoldMax bounds how long a stacked child holds behind
	// an otherwise-healthy unarmed parent so a human-held unarmed base PR
	// cannot silently deadlock an armed child forever (Audit #7340.2).
	// Matches doctorGreenDraftIdle (2h) and rate-limits rounds behind a
	// persistently unarmed parent to at most one per 2h (Audit #7346.6).
	stackedUnarmedParentHoldMax = 2 * time.Hour
)

func isStackedParentHoldWait(wait string) bool {
	return strings.HasPrefix(wait, stackedParentHoldPrefix)
}

func isStackedParentWait(wait string) bool {
	return isStackedParentHoldWait(wait) || strings.HasPrefix(wait, stackedSupersededParentPrefix)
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
// Hard blockers (superseded, conflicts, CI failed, active/blocked babysitter)
// take precedence over a soft "unarmed" intermediate ancestor so an expired
// unarmed-parent hold cannot mask a deeper broken ancestor (Audit #7346.7).
// DB read errors fail closed (holding the child and logging a warning) so a
// transient SQLite error does not cause churn rounds behind a churning parent
// (Audit #7340.4).
func (s *Service) stackedParentUnstable(ctx context.Context, pr *PullRequest) (int, string) {
	if pr == nil || pr.BaseRef == "" {
		return 0, ""
	}
	var softParent int
	var softWhy string
	seen := map[int64]bool{pr.ID: true}
	cur := pr
	for range 16 {
		if cur.BaseRef == "" {
			break
		}
		kept, err := s.branchKept(ctx, s.db.R, cur.ForgeID, cur.Repo, cur.BaseRef)
		if err != nil {
			s.log.WarnContext(ctx, "stacked-parent gate: read branchKept; failing closed", "pr", cur.ID, "base", cur.BaseRef, "err", err)
			return cur.Number, "parent status unreadable"
		}
		if kept {
			break
		}
		parent, err := s.stackParent(ctx, s.db.R, cur)
		if err != nil {
			s.log.WarnContext(ctx, "stacked-parent gate: read stackParent; failing closed", "pr", cur.ID, "base", cur.BaseRef, "err", err)
			return cur.Number, "parent status unreadable"
		}
		if parent == nil || seen[parent.ID] {
			break
		}
		if parent.State != "open" && parent.State != "draft" {
			break
		}
		if endedBefore(parent, cur) {
			break
		}
		seen[parent.ID] = true
		if why := s.stackAncestorUnstableReason(ctx, parent); why != "" {
			if why != "unarmed" {
				return parent.Number, why
			}
			if softParent == 0 {
				softParent, softWhy = parent.Number, why
			}
		}
		cur = parent
	}
	return softParent, softWhy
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
//   - An otherwise-healthy unarmed ancestor holds for at most
//     stackedUnarmedParentHoldMax so a human-held unarmed parent cannot
//     deadlock an armed child indefinitely (Audit #7340.2).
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
	if why == "unarmed" && b.State == BabysitWatching && isStackedParentHoldWait(b.Wait) && strings.Contains(b.Wait, "(unarmed)") && s.now().Sub(b.WaitSince) >= stackedUnarmedParentHoldMax {
		return false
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

// nudgeStackedChildren wakes active babysits on PRs stacked directly or
// transitively on parent when parent leaves an unstable/blocked state so
// held children resume immediately without waiting for the periodic sweep.
func (s *Service) nudgeStackedChildren(ctx context.Context, parent *PullRequest) {
	s.nudgeStackedChildrenMode(ctx, parent, false)
}

// nudgeHeldStackedChildrenByPRID loads parent by ID and wakes only stacked
// descendants whose active babysit is currently in a stacked-parent hold,
// covering non-babysit parent updates (CI green, arming, conflict clearing,
// supersede clearing) even when the parent has no babysit row (Audit #7340.1).
func (s *Service) nudgeHeldStackedChildrenByPRID(ctx context.Context, parentID int64) {
	if parentID == 0 {
		return
	}
	parent, err := s.prByID(ctx, s.db.R, parentID)
	if err != nil || parent == nil {
		return
	}
	s.nudgeStackedChildrenMode(ctx, parent, true)
}

func (s *Service) nudgeStackedChildrenMode(ctx context.Context, parent *PullRequest, heldOnly bool) {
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
			if !heldOnly {
				s.nudgeBabysit(k.ID, false)
			} else if kb, err := s.activeBabysit(ctx, s.db.R, k.ID); err == nil && kb != nil && isStackedParentWait(kb.Wait) {
				s.nudgeBabysit(k.ID, false)
			}
			queue = append(queue, k)
		}
	}
}
