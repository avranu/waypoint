package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// babysitReqKind parses a babysit request's tool_use_id into its prefix,
// babysit id, and optional round number (for held/park requests).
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

// closeStaleBabysitRequests closes open babysit-filed requests
// (auto:babysit-held:, auto:babysit-park:, auto:babysit-person:) whose pull
// request has merged or closed, whose babysit ended or moved on to a newer
// round/head, whose review comments were settled, or that were superseded by a
// newer request of the same kind for the same pull request (WP-2209).
func (s *Service) closeStaleBabysitRequests(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, tool_use_id FROM requests WHERE state = ? AND agent = 'waypoint/babysit' AND session_id IS NULL AND tool_use_id LIKE 'auto:babysit-%' ORDER BY id`, RequestOpen)
	if err != nil {
		s.log.WarnContext(ctx, "find stale babysit requests", "err", err)
		return
	}
	type item struct {
		id       int64
		prefix   string
		bid      int64
		roundN   int
		hasRound bool
	}
	var list []item
	for rows.Next() {
		var id int64
		var key string
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return
		}
		prefix, bid, roundN, hasRound, ok := parseBabysitRequestKey(key)
		if !ok {
			continue
		}
		list = append(list, item{id: id, prefix: prefix, bid: bid, roundN: roundN, hasRound: hasRound})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.log.WarnContext(ctx, "read stale babysit requests", "err", err)
		return
	}
	rows.Close()
	if len(list) == 0 {
		return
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
				if readFault(err) {
					s.log.WarnContext(ctx, "read babysit for stale request check", "babysit", it.bid, "err", err)
				}
				continue
			default:
				babysits[it.bid] = b
			}
		}
		if b == nil {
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
				if readFault(err) {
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

	for _, it := range list {
		if missingBabysit[it.bid] {
			s.closeStaleRequest(ctx, it.id, "Closed automatically: its pull request or babysitting record no longer exists.")
			continue
		}
		b := babysits[it.bid]
		if b == nil {
			continue
		}
		if missingPR[b.PRID] {
			s.closeStaleRequest(ctx, it.id, "Closed automatically: its pull request no longer exists.")
			continue
		}
		pr := prs[b.PRID]
		if pr == nil {
			continue
		}
		reason := s.staleBabysitRequestReason(ctx, it.id, it.prefix, it.roundN, it.hasRound, b, pr, maxID[prKey{prID: pr.ID, prefix: it.prefix}])
		if reason != "" {
			s.closeStaleRequest(ctx, it.id, reason)
		}
	}
}

func (s *Service) staleBabysitRequestReason(ctx context.Context, reqID int64, prefix string, roundN int, hasRound bool, b *Babysit, pr *PullRequest, newestID int64) string {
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
	if newestID > reqID {
		switch prefix {
		case heldRequestKey:
			return fmt.Sprintf("Closed automatically: superseded by a newer protected-file push request for %s.", prLabel)
		case parkRequestKey:
			return fmt.Sprintf("Closed automatically: superseded by a newer question for %s.", prLabel)
		case personRequestKey:
			return fmt.Sprintf("Closed automatically: superseded by a newer review-comment request for %s.", prLabel)
		}
	}
	switch prefix {
	case heldRequestKey:
		if b.EndedAt != nil {
			if b.EndReason != "" {
				return fmt.Sprintf("Closed automatically: babysitting on %s ended (%s).", prLabel, b.EndReason)
			}
			return fmt.Sprintf("Closed automatically: babysitting on %s ended.", prLabel)
		}
		if last := lastRound(b); hasRound && last != nil && last.N > roundN {
			return fmt.Sprintf("Closed automatically: babysitting on %s moved on to round %d.", prLabel, last.N)
		}
		if rd := findBabysitRound(b, roundN); hasRound && rd != nil {
			if rd.Held != nil {
				if rd.Held.Request != 0 && rd.Held.Request != reqID {
					return fmt.Sprintf("Closed automatically: superseded by a newer protected-file push request for %s.", prLabel)
				}
				switch rd.Held.State {
				case heldApplied, heldDeclined, heldFailed, heldApplying:
					return fmt.Sprintf("Closed automatically: round %d's protected-file change on %s is already %s.", roundN, prLabel, rd.Held.State)
				}
			}
			if pr.HeadSHA != "" && rd.SHA != "" && !sameSHA(pr.HeadSHA, rd.SHA) && (rd.PushSHA == "" || !sameSHA(pr.HeadSHA, rd.PushSHA)) {
				return fmt.Sprintf("Closed automatically: %s moved to a newer commit (%s).", prLabel, short(pr.HeadSHA))
			}
		}
	case parkRequestKey:
		if b.EndedAt != nil {
			if b.EndReason != "" {
				return fmt.Sprintf("Closed automatically: babysitting on %s ended (%s).", prLabel, b.EndReason)
			}
			return fmt.Sprintf("Closed automatically: babysitting on %s ended.", prLabel)
		}
		if last := lastRound(b); hasRound && last != nil && last.N > roundN {
			return fmt.Sprintf("Closed automatically: babysitting on %s moved on to round %d.", prLabel, last.N)
		}
		if rd := findBabysitRound(b, roundN); hasRound && rd != nil {
			if rd.Reply != "" {
				return fmt.Sprintf("Closed automatically: babysitting on %s already moved on from round %d.", prLabel, roundN)
			}
			if pr.HeadSHA != "" && (rd.ParkSHA != "" || rd.SHA != "") && !sameSHA(rd.ParkSHA, pr.HeadSHA) && !sameSHA(rd.SHA, pr.HeadSHA) {
				return fmt.Sprintf("Closed automatically: %s moved to a newer commit (%s).", prLabel, short(pr.HeadSHA))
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
