package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	resumeGaveUpWithin = 24 * time.Hour
	resumeEvery        = 6 * time.Hour
	lineSelfHealAfter  = 30 * time.Minute
	lineStalledAfter   = 3 * time.Hour
	lineStalledKey     = "auto:line-stalled:"
	viaResume          = "resume"
	lineMovingAgain    = "The merge line is moving again."
	lineNoArmedPRs     = "No armed pull requests remain on this merge line."
	lineAsked          = "Every pull request still waiting is waiting for your answer to a question already in your requests."
	lineTellingChanged = "What keeps the merge line from moving has changed; a new request says what."
	resumeEnded        = "started again after Waypoint restarted"
)

// ResumeBabysits starts again, once Waypoint has started, the babysits of
// armed open pull requests that gave up in the last day or wait on a person
// for Waypoint's own reasons: the Waypoint that judged them may have been
// the fault.
func (s *Service) ResumeBabysits(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT b.pr_id FROM babysits b JOIN pull_requests p ON p.id = b.pr_id
		WHERE p.armed_at IS NOT NULL AND p.state IN ('open','draft')
		  AND b.id = (SELECT max(id) FROM babysits WHERE pr_id = b.pr_id)
		  AND ((b.state IN (?, ?) AND b.ended_at >= ?) OR (b.state = ? AND b.ended_at IS NULL))
		ORDER BY p.armed_at, p.id`, BabysitGaveUp, BabysitStopped, s.now().Add(-resumeGaveUpWithin).UnixMilli(), BabysitNeedsPerson)
	if err != nil {
		s.log.WarnContext(ctx, "resume babysits", "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		s.log.WarnContext(ctx, "resume babysits", "err", err)
		return
	}
	n := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if s.resumeBabysit(ctx, id) {
			n++
		}
	}
	if n > 0 {
		s.log.Info("babysits started again after Waypoint started", "count", n)
	}
}

// resumeBabysit starts the pull request's babysit again when it gave up or
// waits on a person for no person's reason, and wasn't resumed lately. One
// whose lock is held has a step running, so it is passed over (false) and the
// next pass looks again.
func (s *Service) resumeBabysit(ctx context.Context, prID int64) bool {
	unlock, free := s.babysitLocks.tryLock(prID)
	if !free {
		return false
	}
	b, pr, ok := s.resumable(ctx, prID)
	var owner int64
	if ok {
		if owner = b.ownerID; owner == 0 {
			owner = s.babysitOwnerFor(ctx, pr)
		} else if b.Via != "automation" || b.StartedBy == "" {
			projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
			if err != nil {
				if readFault(err) {
					s.log.WarnContext(ctx, "read project for babysit resume", "pr", prID, "err", err)
				}
			} else if resolved, err := s.resolveBabysitRunnerOwner(ctx, projectID, owner); err != nil {
				if readFault(err) {
					s.log.WarnContext(ctx, "resolve runner owner for babysit resume", "pr", prID, "owner", owner, "err", err)
				}
			} else if resolved != 0 {
				owner = resolved
			}
		}
		ok = owner != 0 && (b.Model == "" || modelRE.MatchString(b.Model))
	}
	if ok && b.Active {
		ok = s.endBabysit(ctx, b, pr, BabysitStopped, resumeEnded) == nil
	}
	unlock()
	if !ok {
		return false
	}
	model := b.Model
	if planningModel(model) {
		model = ""
	}
	// The new babysit keeps the project the old one's owner was held to, so
	// its rounds check the same membership; an owner Waypoint picks now (the
	// project's fallback, an armer) is held to the pull request's (WP-2190).
	ownerProject := b.ownerProject
	if owner != b.ownerID {
		var err error
		if ownerProject, err = s.babysitOwnerProject(ctx, s.db.R, pr, owner); err != nil {
			s.log.WarnContext(ctx, "read the project of a resumed babysit's owner", "repo", pr.Repo, "number", pr.Number, "err", err)
			return false
		}
	}
	if _, err := s.startBabysit(ctx, SystemActor(), pr, owner, ownerProject, model, viaResume, b.Notify, false); err != nil {
		s.log.WarnContext(ctx, "resume a babysit", "repo", pr.Repo, "number", pr.Number, "err", err)
		return false
	}
	return true
}

func (s *Service) resumable(ctx context.Context, prID int64) (*Babysit, *PullRequest, bool) {
	b, err := s.latestBabysit(ctx, s.db.R, prID)
	if err != nil || b == nil {
		return nil, nil, false
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr.ArmedAt == nil || (pr.State != "open" && pr.State != "draft") {
		return nil, nil, false
	}
	switch b.State {
	case BabysitGaveUp:
	case BabysitStopped:
		if b.EndReason != resumeEnded {
			return nil, nil, false
		}
		if r := activeHeldRound(b, pr.HeadSHA); r != nil {
			if r.Held.State != heldAsked {
				return nil, nil, false
			}
			if _, declined := s.heldRequestDecision(ctx, r.Held); !declined {
				return nil, nil, false
			}
		}
	case BabysitNeedsPerson:
		if n := len(b.Rounds); n > 0 && b.Rounds[n-1].To == "session" {
			return nil, nil, false
		}
		if parkedOn(b, pr.HeadSHA) {
			return nil, nil, false
		}
		if hasActiveHeldEdit(b, pr.HeadSHA) {
			return nil, nil, false
		}
		if n := len(b.Rounds); n > 0 && sameSHA(b.Rounds[n-1].SHA, pr.HeadSHA) {
			if _, refused := protectedRefusal(b.Rounds[n-1]); refused {
				return nil, nil, false
			}
		}
		if person, err := s.personComments(ctx, prID); err != nil || person > 0 {
			return nil, nil, false
		}
	default:
		return nil, nil, false
	}
	var last int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(max(created_at), 0) FROM babysits WHERE pr_id = ? AND started_via = ?`, prID, viaResume).Scan(&last); err != nil ||
		s.nowMS()-last < resumeEvery.Milliseconds() {
		return nil, nil, false
	}
	return b, pr, true
}

// personComments counts the review comments on a pull request that wait for
// a person's decision.
func (s *Service) personComments(ctx context.Context, prID int64) (int, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM review_comments WHERE pr_id = ? AND verdict = ? AND gone_at IS NULL AND resolved = 0`,
		prID, VerdictNeedsPerson).Scan(&n)
	return n, err
}

// lineRef is one merge line: a base of a repo on a forge.
type lineRef struct {
	forge      int64
	repo, base string
}

func (l lineRef) key() string {
	return fmt.Sprintf("%s%d:%s:%s", lineStalledKey, l.forge, strings.ToLower(l.repo), l.base)
}

func parseLineStalledKey(key string) (lineRef, bool) {
	rest, ok := strings.CutPrefix(key, lineStalledKey)
	if !ok {
		return lineRef{}, false
	}
	fs, afterForge, ok := strings.Cut(rest, ":")
	if !ok {
		return lineRef{}, false
	}
	forge, err := strconv.ParseInt(fs, 10, 64)
	if err != nil || forge <= 0 {
		return lineRef{}, false
	}
	repo, base, ok := strings.Cut(afterForge, ":")
	if !ok || repo == "" || base == "" {
		return lineRef{}, false
	}
	return lineRef{forge: forge, repo: repo, base: base}, true
}

// expireClearedLines expires open "Nothing is merging" requests whose merge
// line no longer has any armed open/draft pull requests or has merged a pull
// request since the alert was filed (WP-2209). It returns how many expired.
func (s *Service) expireClearedLines(ctx context.Context) int {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, tool_use_id, created_at FROM requests WHERE state = ? AND agent = 'waypoint/babysit' AND session_id IS NULL AND tool_use_id LIKE ? ORDER BY id`, RequestOpen, lineStalledKey+"%")
	if err != nil {
		s.log.WarnContext(ctx, "find stalled line requests", "err", err)
		return 0
	}
	type item struct {
		id        int64
		key       string
		createdAt int64
	}
	var list []item
	for rows.Next() {
		var x item
		if rows.Scan(&x.id, &x.key, &x.createdAt) == nil {
			list = append(list, x)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.log.WarnContext(ctx, "read stalled line requests", "err", err)
		return 0
	}
	rows.Close()
	expired := 0
	for _, x := range list {
		ref, ok := parseLineStalledKey(x.key)
		if !ok {
			continue
		}
		var hasArmed bool
		if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND armed_at IS NOT NULL AND state IN ('open','draft'))`,
			ref.forge, ref.repo, ref.base).Scan(&hasArmed); err != nil {
			continue
		}
		var mergedSince bool
		if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state = 'merged' AND merged_at IS NOT NULL AND merged_at > ?)`,
			ref.forge, ref.repo, ref.base, x.createdAt).Scan(&mergedSince); err != nil {
			continue
		}
		if hasArmed && !mergedSince {
			continue
		}
		reason := lineNoArmedPRs
		if mergedSince {
			reason = lineMovingAgain
		}
		var n int
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			var err error
			n, err = s.expireRequests(ctx, t, `r.id = ?`, []any{x.id}, reason, false, s.nowMS())
			return err
		}); err != nil {
			s.log.WarnContext(ctx, "expire a cleared line's request", "request", x.id, "line", x.key, "err", err)
		} else {
			expired += n
		}
	}
	return expired
}

// watchLines frees the merge lines that have armed pull requests and none of
// them moving, and keeps a request for each still stuck after lineStalledAfter.
// A line that works again without merging keeps its request: a watchdog round
// looks like work, and expiring on it refiled the request every round
// (WP-2336). The request is expired by expireClearedLines once a pull request
// merges or none is left armed, and replaced or expired by askAboutLine when
// the line is stuck again on something else.
func (s *Service) watchLines(ctx context.Context) {
	now := s.now()
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.forge_id, p.repo, p.base_ref,
		  max(EXISTS (SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL AND b.state != ?)),
		  max(
		    coalesce((SELECT max(m.merged_at) FROM pull_requests m WHERE m.forge_id = p.forge_id AND m.repo = p.repo COLLATE NOCASE AND m.base_ref = p.base_ref AND m.state = 'merged'), 0),
		    max(p.armed_at),
		    coalesce(max((SELECT max(max(coalesce(b.wait_at, b.created_at), coalesce(b.ended_at, 0))) FROM babysits b WHERE b.pr_id = p.id)), 0))
		FROM pull_requests p WHERE p.armed_at IS NOT NULL AND p.state IN ('open','draft')
		GROUP BY p.forge_id, lower(p.repo), p.base_ref`, BabysitNeedsPerson)
	if err != nil {
		return
	}
	type line struct {
		ref    lineRef
		moving bool
		quiet  int64
	}
	var lines []line
	for rows.Next() {
		var l line
		if rows.Scan(&l.ref.forge, &l.ref.repo, &l.ref.base, &l.moving, &l.quiet) == nil {
			lines = append(lines, l)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		s.log.WarnContext(ctx, "watch merge lines", "err", err)
		return
	}
	for _, l := range lines {
		since := time.UnixMilli(l.quiet)
		if l.moving || now.Sub(since) < lineSelfHealAfter {
			continue
		}
		if s.unstickLine(ctx, l.ref) || now.Sub(since) < lineStalledAfter {
			continue
		}
		s.askAboutLine(ctx, l.ref, since)
	}
}

// armedOn is the line's armed open pull requests, first armed first.
func (s *Service) armedOn(ctx context.Context, l lineRef) ([]*PullRequest, error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref = ? AND p.armed_at IS NOT NULL AND p.state IN ('open','draft')
		ORDER BY p.armed_at, p.number`, l.forge, l.repo, l.base)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var prs []*PullRequest
	for rows.Next() {
		if pr, err := scanPR(rows); err == nil {
			prs = append(prs, pr)
		}
	}
	return prs, rows.Err()
}

// unstickLine does what Waypoint can without a person for a line that isn't
// moving, and reports whether it started anything: a babysit for a pull
// request that never had one, whatever keeps it from merging, and again for
// one given up on in the last day (at most every resumeEvery). A wait on a
// person is left to the watchdog, which spends one assessor round per head.
func (s *Service) unstickLine(ctx context.Context, l lineRef) bool {
	prs, err := s.armedOn(ctx, l)
	if err != nil {
		return false
	}
	started := false
	for _, pr := range prs {
		b, err := s.latestBabysit(ctx, s.db.R, pr.ID)
		switch {
		case err != nil:
		case b == nil:
			started = s.babysitArmedAs(ctx, pr, s.armedOwnerFor(ctx, pr)) || started
		case b.State == BabysitGaveUp && b.EndedAt != nil && s.now().Sub(*b.EndedAt) < resumeGaveUpWithin,
			b.State == BabysitStopped && b.EndReason == resumeEnded:
			started = s.resumeBabysit(ctx, pr.ID) || started
		}
	}
	return started
}

// askAboutLine keeps the one request about a stalled line, for the person who
// armed its first pull request. What it tells is the pull requests that wait
// on something other than a question already put to a person, and why. Whether
// that is news is judged by the request's signature (lineSig: each pull
// request's number and the kind of thing it waits for), never by its text,
// which carries titles, counts and waits that change without anything new to
// do (WP-2336). While the signature tells nothing the open request doesn't,
// that request stays, its time too, and only its text is brought up to date
// in place. It is replaced when a pull request waits for something new (in one
// write, so it stays open if its successor can't be filed), and expired when
// nothing is left to tell; both are seen only once the line is stuck again, so
// while it works the request stays as it was. One a person has decided isn't
// filed again while there's nothing new beyond it, and a line that was asked
// about since it stalled isn't asked again until it moves and stalls anew.
func (s *Service) askAboutLine(ctx context.Context, l lineRef, since time.Time) {
	prs, err := s.armedOn(ctx, l)
	if err != nil || len(prs) == 0 {
		return
	}
	owner := s.babysitOwnerFor(ctx, prs[0])
	if owner == 0 {
		owner = s.repoProjectOwner(ctx, l.forge, prs[0].Repo)
	}
	if owner == 0 {
		return
	}
	key := l.key()
	told, sig, err := s.stalledLineTelling(ctx, prs, owner)
	if err != nil {
		s.log.WarnContext(ctx, "read what a stalled line waits for", "line", key, "err", err)
		return
	}
	// The line's request whoever it was filed for: the owner can change.
	var id, createdAt, userID int64
	var state, body, filedSig string
	err = s.db.R.QueryRowContext(ctx, `SELECT id, state, created_at, body, user_id, dedupe_key FROM requests WHERE tool_use_id = ? ORDER BY (state = ?) DESC, id DESC LIMIT 1`,
		key, RequestOpen).Scan(&id, &state, &createdAt, &body, &userID, &filedSig)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.WarnContext(ctx, "read a stalled line's request", "line", key, "err", err)
		return
	}
	found := err == nil
	nothingNew := found && userID == owner && sig.within(parseLineSig(filedSig))
	isOpen := found && state == RequestOpen
	switch {
	case isOpen && told == "":
		s.replaceLineRequest(ctx, SystemActor(), key, id, lineAsked, nil, nil)
		return
	case isOpen && nothingNew:
		head, _, _ := strings.Cut(body, "\n\n")
		s.retellLineRequest(ctx, key, id, stalledLineTitle(prs[0].Repo, l.base, len(prs)), head+"\n\n"+told, sig)
		return
	case isOpen:
	// One a person has decided isn't asked again with nothing new, nor one
	// filed since the line stalled; an expired one is no answer.
	case found && state != RequestExpired && (createdAt >= since.UnixMilli() || nothingNew):
		return
	}
	if told == "" {
		return
	}
	u, err := s.userByID(ctx, s.db.R, owner)
	if err != nil || u.Disabled {
		return
	}
	projectKey, err := s.attachedProjectKey(ctx, l.forge, prs[0].Repo)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read the project of a stalled merge line", "repo", prs[0].Repo, "err", err)
		}
		return
	}
	if !isOpen {
		id = 0
	}
	s.replaceLineRequest(ctx, &Actor{User: u, Agent: "waypoint/babysit"}, key, id, lineTellingChanged, &RequestInput{
		Kind: RequestAction, Title: stalledLineTitle(prs[0].Repo, l.base, len(prs)),
		Body: stalledLineBody(prs[0].Repo, l.base, since, told), ToolUseID: key, Followup: "never", Project: projectKey}, sig)
}

// replaceLineRequest expires the line's open request (id, when not 0) and
// files in (when not nil) with its signature in one write, so the line keeps
// its old request unless the new one is filed: a request that can't be filed
// leaves the old one open, and the next pass tries again.
func (s *Service) replaceLineRequest(ctx context.Context, actor *Actor, key string, id int64, reason string, in *RequestInput, sig lineSig) {
	if err := actor.CanWrite(); err != nil {
		s.log.WarnContext(ctx, "replace a stalled line's request", "line", key, "err", err)
		return
	}
	if err := s.write(ctx, actor, func(t *tx) error {
		at := s.nowMS()
		if id != 0 {
			if _, err := s.expireRequests(ctx, t, `r.id = ?`, []any{id}, reason, false, at); err != nil {
				return err
			}
		}
		if in == nil {
			return nil
		}
		nid, _, err := s.createRequestTx(ctx, t, actor, nil, *in, at)
		if err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `UPDATE requests SET dedupe_key = ? WHERE id = ?`, sig.String(), nid)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "replace a stalled line's request", "line", key, "err", err)
	}
}

// retellLineRequest brings the line's open request's text and signature up to
// date in place when they differ, without filing it anew: what it tells has
// changed, but nothing a person hasn't been told.
func (s *Service) retellLineRequest(ctx context.Context, key string, id int64, title, body string, sig lineSig) {
	if len(body) > maxRequestBody {
		s.log.WarnContext(ctx, "retell a stalled line's request", "line", key, "err", "the text is over the limit")
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		at := s.nowMS()
		res, err := t.ExecContext(ctx, `UPDATE requests SET title = ?, body = ?, dedupe_key = ?, updated_at = ?
			WHERE id = ? AND state = 'open' AND (title != ? OR body != ? OR dedupe_key != ?)`,
			title, body, sig.String(), at, id, title, body, sig.String())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		var number int
		var rkind, agent, pkey string
		var user int64
		var project, session sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT r.number, r.kind, r.user_id, r.project_id, r.session_id, r.agent, coalesce(p.key, '')
			FROM requests r LEFT JOIN projects p ON p.id = r.project_id WHERE r.id = ?`, id).Scan(&number, &rkind, &user, &project, &session, &agent, &pkey); err != nil {
			return err
		}
		t.emit(requestEvent(EvRequestUpdated, id, requestRef(pkey, number), number, rkind, RequestOpen, user, project, session, title, agent))
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "retell a stalled line's request", "line", key, "err", err)
	}
}

// lineSig is what a line's request tells, as a person would act on it: each
// pull request's number with the kind of thing it waits for (lineStuckOn), and
// those with a review comment waiting for a decision. It is kept in the
// request's dedupe_key, which no other request kept with a stalled line's key
// uses.
type lineSig map[string]bool

const lineSigPrefix = "line-sig:"

func (g lineSig) String() string {
	parts := make([]string, 0, len(g))
	for p := range g {
		parts = append(parts, p)
	}
	sort.Strings(parts)
	return lineSigPrefix + strings.Join(parts, " ")
}

func parseLineSig(s string) lineSig {
	rest, ok := strings.CutPrefix(s, lineSigPrefix)
	if !ok {
		return nil
	}
	g := lineSig{}
	for _, p := range strings.Fields(rest) {
		g[p] = true
	}
	return g
}

// within: everything g tells, filed tells too. A request filed without a
// signature (before there was one) holds nothing.
func (g lineSig) within(filed lineSig) bool {
	if filed == nil {
		return false
	}
	for p := range g {
		if !filed[p] {
			return false
		}
	}
	return true
}

func stalledLineTitle(repo, base string, n int) string {
	if n == 1 {
		return fmt.Sprintf("Nothing is merging into %s %s: its one armed pull request isn't moving", repo, base)
	}
	return fmt.Sprintf("Nothing is merging into %s %s: %d armed pull requests, none moving", repo, base, n)
}

// stalledFor is a duration in words, as the request says it.
func stalledFor(d time.Duration) string {
	if h := d.Hours(); h == float64(int(h)) {
		if h == 1 {
			return "an hour"
		}
		return fmt.Sprintf("%d hours", int(h))
	}
	return d.String()
}

// stalledLineBody is the request's whole text: the head, which says since
// when and stays while the request does, then the telling.
func stalledLineBody(repo, base string, since time.Time, told string) string {
	return stalledLineHead(repo, base, since) + "\n\n" + told
}

func stalledLineHead(repo, base string, since time.Time) string {
	return fmt.Sprintf("No pull request has merged into %s of %s or made progress since %s.", base, repo, since.UTC().Format("2 Jan 15:04 UTC"))
}

// stalledLineTelling says what a person needs, apart from since when (a time
// stays true while the request stays open, as a duration wouldn't): what each
// pull request waits for that no question put to a person covers, and only the
// actions that apply to these, with its signature. It is "" when every pull
// request waits on such a question put to owner. A pull request whose
// babysitting can't be read fails it: what it waits for isn't known.
func (s *Service) stalledLineTelling(ctx context.Context, prs []*PullRequest, owner int64) (string, lineSig, error) {
	asked := 0
	var b strings.Builder
	restart, comments, n := false, false, 0
	sig := lineSig{}
	for _, pr := range prs {
		if s.lineAskedAbout(ctx, pr, owner) {
			asked++
			continue
		}
		on, kind, again, err := s.lineStuckOn(ctx, pr)
		if err != nil {
			return "", nil, err
		}
		sig[fmt.Sprintf("%d:%s", pr.Number, kind)] = true
		restart = restart || again
		if c, err := s.personComments(ctx, pr.ID); err == nil && c > 0 {
			comments = true
			sig[fmt.Sprintf("%d:comments", pr.Number)] = true
		}
		n++
		fmt.Fprintf(&b, "- #%d %s: %s\n", pr.Number, pr.Title, on)
	}
	if n == 0 {
		return "", sig, nil
	}
	var out strings.Builder
	if len(prs) == 1 {
		out.WriteString("It has one armed pull request, and this is what it is waiting for:\n\n")
	} else {
		fmt.Fprintf(&out, "It has %d armed pull requests; this is what the %d that no question to you covers wait for:\n\n", len(prs), n)
	}
	out.WriteString(b.String())
	if asked > 0 {
		fmt.Fprintf(&out, "\nThe other %d wait for your answer to a question already in your requests.\n", asked)
	}
	out.WriteString("\n")
	if restart {
		out.WriteString("To have Waypoint try one again now: `wp pr babysit N`. ")
	}
	if comments {
		out.WriteString("A review comment is waiting for your decision: `wp pr comments N` shows it. Accept or reject it on the pull request's page, or with `wp pr ack ID --accept|--reject -m WHY`. ")
	}
	fmt.Fprintf(&out, "This request closes by itself once a pull request merges or none is left armed. While Waypoint works on one it stays as it is; once the line has been quiet again for %s, it is kept up to date, replaced if a pull request waits for something new, or closed if nothing is left to tell.", stalledFor(lineStalledAfter))
	return out.String(), sig, nil
}

// lineAskedAbout: the pull request waits on a person, and a question already
// put to owner covers that wait (its babysit's park, a held change or a
// review comment, whichever is open), so telling owner again adds nothing.
func (s *Service) lineAskedAbout(ctx context.Context, pr *PullRequest, owner int64) bool {
	b, err := s.latestBabysit(ctx, s.db.R, pr.ID)
	if err != nil || b == nil || b.State != BabysitNeedsPerson || b.ownerID != owner || !personsWait(b.Wait) {
		return false
	}
	if strings.HasPrefix(b.Wait, parkWait) && !parkedOn(b, pr.HeadSHA) {
		return false
	}
	id := strconv.FormatInt(b.ID, 10) + ":%"
	var one int
	return s.db.R.QueryRowContext(ctx, `SELECT 1 FROM requests WHERE user_id = ? AND agent = 'waypoint/babysit' AND session_id IS NULL AND state = ?
		AND (tool_use_id LIKE ? OR tool_use_id LIKE ? OR tool_use_id LIKE ?) LIMIT 1`,
		owner, RequestOpen, parkRequestKey+id, heldRequestKey+id, personRequestKey+id).Scan(&one) == nil
}

// lineStuckOn says, in plain words, what keeps an armed pull request from
// moving, the kind of thing that is (its part of lineSig: words that don't
// change while the wait's details do), and whether starting its babysit again
// could help.
func (s *Service) lineStuckOn(ctx context.Context, pr *PullRequest) (say, kind string, again bool, err error) {
	b, err := s.latestBabysit(ctx, s.db.R, pr.ID)
	switch {
	case err != nil:
		return "", "", false, err
	case b == nil:
		if why := s.babysitGate(ctx, pr); why != "" {
			return "no agent may work on it: " + why, "gated", false, nil
		}
		return "no agent is working on it, because Waypoint found no runner it may send one to", "no-runner", true, nil
	case b.State == BabysitGaveUp:
		return fmt.Sprintf("Waypoint gave up on it after %d fix-up round%s (%s)", b.Round, plural(b.Round), b.EndReason), "gave-up", true, nil
	case b.State == BabysitStopped:
		return "its babysitting was stopped (" + cmp(b.EndReason, "by hand") + ")", "stopped", true, nil
	case b.State == BabysitNeedsPerson && isFullRunReason(b.Wait):
		return "its CI hasn't finished the full run Waypoint waits for" +
			" (its count of checks and basis change as it runs, so they aren't repeated here). Starting its babysit again won't change that; the run's page on the forge says whether it is still going, and a re-run of it there starts it again", "full-run", false, nil
	case b.State == BabysitNeedsPerson && waitsForSession(b):
		return "it waits for a session to push its fix: " + b.Wait, "session", false, nil
	case b.State == BabysitNeedsPerson:
		return "it waits for a person: " + b.Wait, "person", false, nil
	}
	return "its babysit is " + strings.ReplaceAll(b.State, "_", " "), b.State, false, nil
}

// waitsForSession: what it waits for now is a round's fix refused for
// protected files, so a task asks a session, not a person, to push it. The
// wait says so, not the last round: a later step can move the wait on
// without a round.
func waitsForSession(b *Babysit) bool {
	return protectedWaitRE.MatchString(b.Wait)
}
