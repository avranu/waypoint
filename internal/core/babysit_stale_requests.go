package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const maxStaleBabysitScan = 2000

// parseBabysitRequestKey parses a babysit request's tool_use_id into its
// prefix, babysit id, and optional round number (for held/park requests).
func parseBabysitRequestKey(key string) (prefix string, bid int64, roundN int, hasRound bool, ok bool) {
	for _, p := range []string{heldRequestKey, parkRequestKey, personRequestKey} {
		rest, found := strings.CutPrefix(key, p)
		if !found {
			continue
		}
		bs, tail, _ := strings.Cut(rest, ":")
		id, err := strconv.ParseInt(bs, 10, 64)
		if err != nil || id <= 0 {
			return "", 0, 0, false, false
		}
		if p == heldRequestKey || p == parkRequestKey {
			n, err := strconv.Atoi(tail)
			if err != nil || n <= 0 {
				return "", 0, 0, false, false
			}
			return p, id, n, true, true
		}
		return p, id, 0, false, true
	}
	return "", 0, 0, false, false
}

// nudgeBabysitStaleRequests closes stale babysit-filed requests in the
// background after a babysit, review-comment, or babysit-request change.
func (s *Service) nudgeBabysitStaleRequests() {
	s.babysitStaleSweep.trigger(s.goBG, func() {
		s.closeStaleBabysitRequests(context.Background())
	})
}

type babysitStaleItem struct {
	id       int64
	userID   int64
	prefix   string
	bid      int64
	roundN   int
	hasRound bool
}

// authoritativeBabysitRequest reports whether it is a genuine request Waypoint
// filed for babysit b (matching b's owner and round state), so a forged key
// can never supersede or dismiss a real babysit request.
func authoritativeBabysitRequest(it babysitStaleItem, b *Babysit) bool {
	if b.ownerID == 0 || it.userID != b.ownerID {
		return false
	}
	switch it.prefix {
	case heldRequestKey:
		if !it.hasRound {
			return false
		}
		rd := findBabysitRound(b, it.roundN)
		return rd != nil && rd.Held != nil && (rd.Held.Request == 0 || rd.Held.Request == it.id)
	case parkRequestKey:
		if !it.hasRound {
			return false
		}
		rd := findBabysitRound(b, it.roundN)
		return rd != nil && rd.Parked != ""
	case personRequestKey:
		return true
	}
	return false
}

// closeStaleBabysitRequests closes open babysit-filed requests
// (auto:babysit-held:, auto:babysit-park:, auto:babysit-person:) whose pull
// request has merged or closed, whose babysit ended or moved on to a newer
// head (or round for parked questions), whose review comments were settled, or
// that were superseded by a newer authoritative request of the same kind for
// the same pull request (WP-2209). It returns how many requests were closed.
func (s *Service) closeStaleBabysitRequests(ctx context.Context) int {
	var list []babysitStaleItem
	var cursor int64
	for {
		rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, tool_use_id FROM requests WHERE state = ? AND agent = 'waypoint/babysit' AND session_id IS NULL AND tool_use_id LIKE 'auto:babysit-%' AND id > ? ORDER BY id LIMIT ?`, RequestOpen, cursor, maxStaleBabysitScan)
		if err != nil {
			s.log.WarnContext(ctx, "find stale babysit requests", "err", err)
			return 0
		}
		n := 0
		for rows.Next() {
			var id, userID int64
			var key string
			if err := rows.Scan(&id, &userID, &key); err != nil {
				rows.Close()
				return 0
			}
			n++
			cursor = id
			prefix, bid, roundN, hasRound, ok := parseBabysitRequestKey(key)
			if !ok {
				continue
			}
			list = append(list, babysitStaleItem{id: id, userID: userID, prefix: prefix, bid: bid, roundN: roundN, hasRound: hasRound})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			s.log.WarnContext(ctx, "read stale babysit requests", "err", err)
			return 0
		}
		if n < maxStaleBabysitScan {
			break
		}
	}
	if len(list) == 0 {
		return 0
	}

	type prKey struct {
		prID   int64
		prefix string
	}
	babysits := map[int64]*Babysit{}
	missingBabysit := map[int64]bool{}
	prs := map[int64]*PullRequest{}
	missingPR := map[int64]bool{}
	maxID := map[prKey]int64{}

	for _, it := range list {
		b, loaded := babysits[it.bid]
		if !loaded && !missingBabysit[it.bid] {
			var err error
			b, err = scanBabysit(s.db.R.QueryRowContext(ctx, `SELECT `+babysitCols+babysitFrom+` WHERE b.id = ?`, it.bid))
			switch {
			case errors.Is(err, sql.ErrNoRows):
				missingBabysit[it.bid] = true
			case err != nil:
				if kernel.ReadFault(err) {
					s.log.WarnContext(ctx, "read babysit for stale request check", "babysit", it.bid, "err", err)
				}
				continue
			default:
				babysits[it.bid] = b
			}
		}
		if b == nil || !authoritativeBabysitRequest(it, b) {
			continue
		}
		pr, loaded := prs[b.PRID]
		if !loaded && !missingPR[b.PRID] {
			var err error
			pr, err = s.prByID(ctx, s.db.R, b.PRID)
			switch {
			case errors.Is(err, sql.ErrNoRows), errors.Is(err, ErrNotFound):
				missingPR[b.PRID] = true
			case err != nil:
				if kernel.ReadFault(err) {
					s.log.WarnContext(ctx, "read PR for stale request check", "pr", b.PRID, "err", err)
				}
				continue
			default:
				prs[b.PRID] = pr
			}
		}
		if pr == nil {
			continue
		}
		k := prKey{prID: pr.ID, prefix: it.prefix}
		if it.id > maxID[k] {
			maxID[k] = it.id
		}
	}

	closed := 0
	for _, it := range list {
		if missingBabysit[it.bid] {
			if s.closeStaleRequest(ctx, it.id, "Closed automatically: its pull request or babysitting record no longer exists.") {
				closed++
			}
			continue
		}
		b := babysits[it.bid]
		if b == nil || !authoritativeBabysitRequest(it, b) {
			continue
		}
		if missingPR[b.PRID] {
			if s.closeStaleRequest(ctx, it.id, "Closed automatically: its pull request no longer exists.") {
				closed++
			}
			continue
		}
		pr := prs[b.PRID]
		if pr == nil {
			continue
		}
		reason := s.staleBabysitRequestReason(ctx, it, b, pr, maxID[prKey{prID: pr.ID, prefix: it.prefix}])
		if reason != "" && s.closeStaleRequest(ctx, it.id, reason) {
			closed++
		}
	}
	return closed
}

func (s *Service) staleBabysitRequestReason(ctx context.Context, it babysitStaleItem, b *Babysit, pr *PullRequest, newestID int64) string {
	prLabel := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
	switch pr.State {
	case "merged":
		return fmt.Sprintf("Closed automatically: pull request %s merged.", prLabel)
	case "closed":
		return fmt.Sprintf("Closed automatically: pull request %s was closed.", prLabel)
	default:
		if pr.State != "open" && pr.State != "draft" {
			return fmt.Sprintf("Closed automatically: pull request %s is %s.", prLabel, pr.State)
		}
	}
	if newestID > it.id {
		switch it.prefix {
		case heldRequestKey:
			return fmt.Sprintf("Closed automatically: superseded by a newer protected-file push request for %s.", prLabel)
		case parkRequestKey:
			return fmt.Sprintf("Closed automatically: superseded by a newer question for %s.", prLabel)
		case personRequestKey:
			return fmt.Sprintf("Closed automatically: superseded by a newer review-comment request for %s.", prLabel)
		}
	}
	switch it.prefix {
	case heldRequestKey:
		// A babysit Waypoint itself ended on a restart (resumeEnded) still
		// honors its held approvals (onHeldAnswered), so its request stays open.
		if b.EndedAt != nil && (b.State != BabysitStopped || b.EndReason != resumeEnded) {
			if b.EndReason != "" {
				return fmt.Sprintf("Closed automatically: babysitting on %s ended (%s).", prLabel, b.EndReason)
			}
			return fmt.Sprintf("Closed automatically: babysitting on %s ended.", prLabel)
		}
		// Do NOT close simply because a later round started: onHeldAnswered
		// can still apply round N's held patch while the PR remains on rd.SHA
		// or rd.PushSHA (e.g. a later round triggered by CI failing for lack
		// of the held patch). Close only if the held edit was already decided
		// or the PR head actually moved to a different commit.
		if rd := findBabysitRound(b, it.roundN); it.hasRound && rd != nil {
			if rd.Held != nil {
				switch rd.Held.State {
				case heldApplied, heldDeclined, heldFailed, heldApplying:
					return fmt.Sprintf("Closed automatically: round %d's protected-file change on %s is already %s.", it.roundN, prLabel, rd.Held.State)
				}
			}
			if pr.HeadSHA != "" && rd.SHA != "" && !kernel.SameSHA(pr.HeadSHA, rd.SHA) && (rd.PushSHA == "" || !kernel.SameSHA(pr.HeadSHA, rd.PushSHA)) {
				return fmt.Sprintf("Closed automatically: %s moved to a newer commit (%s).", prLabel, kernel.ShortSHA(pr.HeadSHA))
			}
		}
	case parkRequestKey:
		if b.EndedAt != nil {
			if b.EndReason != "" {
				return fmt.Sprintf("Closed automatically: babysitting on %s ended (%s).", prLabel, b.EndReason)
			}
			return fmt.Sprintf("Closed automatically: babysitting on %s ended.", prLabel)
		}
		if last := lastRound(b); it.hasRound && last != nil && last.N > it.roundN {
			return fmt.Sprintf("Closed automatically: babysitting on %s moved on to round %d.", prLabel, last.N)
		}
		if rd := findBabysitRound(b, it.roundN); it.hasRound && rd != nil {
			if rd.Reply != "" {
				return fmt.Sprintf("Closed automatically: babysitting on %s already moved on from round %d.", prLabel, it.roundN)
			}
			if pr.HeadSHA != "" && (rd.ParkSHA != "" || rd.SHA != "") && !kernel.SameSHA(rd.ParkSHA, pr.HeadSHA) && !kernel.SameSHA(rd.SHA, pr.HeadSHA) {
				return fmt.Sprintf("Closed automatically: %s moved to a newer commit (%s).", prLabel, kernel.ShortSHA(pr.HeadSHA))
			}
		}
	case personRequestKey:
		if n, err := s.personComments(ctx, pr.ID); err == nil && n == 0 {
			return fmt.Sprintf("Closed automatically: no review comments on %s wait on a person anymore.", prLabel)
		}
	}
	return ""
}

func findBabysitRound(b *Babysit, n int) *BabysitRound {
	for i := range b.Rounds {
		if b.Rounds[i].N == n {
			return &b.Rounds[i]
		}
	}
	return nil
}
