package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Finding states.
const (
	FindingOpen      = "open"
	FindingFixed     = "fixed"
	FindingWithdrawn = "withdrawn"
	FindingDismissed = "dismissed"
	FindingResolved  = "resolved"
	// FindingDropped: the verifier (or the evidence check) dropped it before
	// posting. Kept as a row to judge the verifier; never open, never posted.
	FindingDropped = "dropped"
)

// EvPRComment: a person replied in a bot's thread on a pull request.
const EvPRComment = "pr.comment"

// FindingEvent is one change of a finding's state.
type FindingEvent struct {
	Old   string    `json:"old"`
	State string    `json:"state"`
	Kind  string    `json:"kind"` // person, forge, verify, reply, agent, system
	By    string    `json:"by"`
	SHA   string    `json:"sha,omitempty"`
	Note  string    `json:"note,omitempty"`
	At    time.Time `json:"at"`
}

// findingBy says who changed a finding.
type findingBy struct {
	kind, name string
	userID     int64
}

var (
	byForge  = func(login string) findingBy { return findingBy{kind: "forge", name: login} }
	byVerify = func(model string) findingBy { return findingBy{kind: "verify", name: model} }
	byReply  = func(model string) findingBy { return findingBy{kind: "reply", name: model} }
)

// findingMarkerRE finds the run and place a finding's comment names.
var findingMarkerRE = lazyre.New(`<!-- waypoint-finding run=(\d+) n=(\d+) -->`)

// isWaypointText checks whether body carries a Waypoint HTML comment marker.
// Callers making security or attribution decisions MUST pair this with author
// verification via posters.waypointComment(id, author, body) (WP-2707).
func isWaypointText(body string) bool { return strings.Contains(body, "<!-- waypoint") }

// isPersonComment: a person wrote it, not a bot or Waypoint (verified against
// Waypoint's own non-mirror poster accounts or DB-recorded comment IDs; WP-2707).
func isPersonComment(c ThreadComment, ours posters) bool {
	return !ours.waypointComment(c.ID, c.Author, c.Body) && !isBotLogin(c.Author) && !ours.botText(c.Author, c.Body)
}

// threadPosters augments ours with the root author of a DB-verified Waypoint
// finding thread (audit 5780.6, 5799.1). Because bot_findings rows and their
// comment_id are recorded only by Waypoint, when root.ID == fnd.commentID,
// root.Author is Waypoint's own forge account for that thread even when
// TokenLogin failed (partially or completely) while other commenters remain
// untrusted.
func threadPosters(th ReviewThread, fnd *findingRow, ours posters) posters {
	if fnd == nil || fnd.commentID == "" || len(th.Comments) == 0 {
		return ours
	}
	root := th.Comments[0]
	if root.ID != fnd.commentID {
		return ours
	}
	return ours.withLogin(root.Author)
}

// blocksGate says whether a finding of this severity counts at a gate set
// to sev: critical is P0 ... low is P3.
func blocksGate(severity, gate string) bool { return severityRank(severity) <= severityRank(gate) }

// priority is "P1" for a severity.
func priority(sev string) string { return fmt.Sprintf("P%d", severityRank(sev)) }

// parseSeverity reads a severity as people write it: P2, medium, Medium.
func parseSeverity(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if len(v) == 2 && v[0] == 'p' && v[1] >= '0' && v[1] <= '3' {
		return severities[v[1]-'0'], true
	}
	if slices.Contains(severities, v) {
		return v, true
	}
	return "", false
}

// findingRow is a finding with what syncing needs.
type findingRow struct {
	BotFinding
	prID        int64
	runID       int64
	ordinal     int
	threadID    string
	commentID   string
	headSHA     string
	checkedSHA  string
	repliesSeen int
	private     bool
}

// The reads of one review run's findings: each is by run_id, which has an
// index. runFindingsByModelSQL is a column of a select over bot_runs r.
const (
	runFindingsSQL        = `SELECT ` + findingCols + ` FROM bot_findings f WHERE f.run_id = ? ORDER BY f.id`
	runFindingKindsSQL    = `SELECT severity, placement FROM bot_findings WHERE run_id = ? AND state != 'dropped'`
	runFindingsByModelSQL = `(SELECT json_group_object(model, n) FROM (SELECT f.model, count(*) AS n FROM bot_findings f WHERE f.run_id = r.id AND f.state != 'dropped' GROUP BY f.model))`
)

const findingCols = `f.id, f.run_id, f.pr_id, f.path, f.line, f.severity, f.claim, f.model, f.placement, f.state, f.ordinal, f.thread_id, f.comment_id,
	f.head_sha, f.checked_sha, f.replies_seen, f.private, f.created_at, f.updated_at, f.agreed, f.verified_by,
	f.prompt_version, f.strategy, f.verify, f.verify_reason`

func scanFindingRow(sc interface{ Scan(...any) error }) (*findingRow, error) {
	var f findingRow
	var line sql.NullInt64
	var created, updated int64
	if err := sc.Scan(&f.ID, &f.runID, &f.prID, &f.Path, &line, &f.Severity, &f.Claim, &f.Model, &f.Placement, &f.State, &f.ordinal, &f.threadID, &f.commentID,
		&f.headSHA, &f.checkedSHA, &f.repliesSeen, &f.private, &created, &updated, &f.Agreed, &f.VerifiedBy,
		&f.PromptVersion, &f.Strategy, &f.Verify, &f.VerifyReason); err != nil {
		return nil, err
	}
	if line.Valid {
		n := int(line.Int64)
		f.Line = &n
	}
	f.HeadSHA, f.Private, f.CreatedAt, f.UpdatedAt = f.headSHA, f.private, msTime(created), msTime(updated)
	return &f, nil
}

// prFindings are a pull request's findings, oldest first, without the ones
// dropped before posting (FindingDropped): everything that gates, syncs or
// shows a pull request's findings reads these.
func (s *Service) prFindings(ctx context.Context, q queryer, prID int64) ([]*findingRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+findingCols+` FROM bot_findings f WHERE f.pr_id = ? AND f.state != 'dropped' ORDER BY f.id`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*findingRow
	for rows.Next() {
		f, err := scanFindingRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Service) findingByID(ctx context.Context, q queryer, id int64) (*findingRow, error) {
	f, err := scanFindingRow(q.QueryRowContext(ctx, `SELECT `+findingCols+` FROM bot_findings f WHERE f.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("finding")
	}
	return f, err
}

// findingHistory loads the state changes of a pull request's findings,
// oldest first, by finding.
func (s *Service) findingHistory(ctx context.Context, prID int64) (map[int64][]FindingEvent, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT finding_id, old_state, state, by_kind, by_name, sha, note, created_at FROM finding_events WHERE pr_id = ? ORDER BY id`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]FindingEvent{}
	for rows.Next() {
		var id, at int64
		var e FindingEvent
		if err := rows.Scan(&id, &e.Old, &e.State, &e.Kind, &e.By, &e.SHA, &e.Note, &at); err != nil {
			return nil, err
		}
		e.At = msTime(at)
		out[id] = append(out[id], e)
	}
	return out, rows.Err()
}

// setFindingState changes a finding's state inside t and records it.
// Changing to the state it has is a no-op; it reports whether it changed.
func (s *Service) setFindingState(ctx context.Context, t *tx, id int64, to string, by findingBy, sha, note string) (bool, error) {
	var old string
	var prID int64
	if err := t.QueryRowContext(ctx, `SELECT state, pr_id FROM bot_findings WHERE id = ?`, id).Scan(&old, &prID); err != nil {
		return false, err
	}
	if old == to {
		return false, nil
	}
	now := s.nowMS()
	if _, err := t.ExecContext(ctx, `UPDATE bot_findings SET state = ?, updated_at = ? WHERE id = ?`, to, now, id); err != nil {
		return false, err
	}
	var user any
	if by.userID != 0 {
		user = by.userID
	}
	_, err := t.ExecContext(ctx, `INSERT INTO finding_events(finding_id, pr_id, old_state, state, by_kind, by_name, user_id, sha, note, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		id, prID, old, to, by.kind, by.name, user, sha, excerpt(note, 300), now)
	return true, err
}

// threadReply is a person's new comment in a bot's thread.
type threadReply struct {
	finding *findingRow
	comment ThreadComment
	thread  ReviewThread
}

// Reaction is a person's emoji on a comment.
type Reaction struct {
	Emoji string
	User  string
}

// syncResult is what reading the forge's threads taught.
type syncResult struct {
	threads  []ReviewThread
	findings []*findingRow
	replies  []threadReply
	changed  bool
}

// byThread finds the thread a finding sits in.
func (r *syncResult) byThread(f *findingRow) *ReviewThread {
	if f.threadID == "" {
		return nil
	}
	for n := range r.threads {
		if r.threads[n].ID == f.threadID {
			return &r.threads[n]
		}
	}
	return nil
}

// matchThread finds the finding a thread is about: by the marker in the
// comment Waypoint wrote, by the comment id it already knows, or (comments
// from before markers named their place) by file and wording. Markers count
// only in comments Waypoint's accounts posted: a person who typed one would
// take the finding over (WP-934).
func matchThread(th ReviewThread, findings []*findingRow, ours posters) *findingRow {
	root := th.root()
	marked := ours.ours(root.Author)
	if m := findingMarkerRE.FindStringSubmatch(root.Body); m != nil && marked {
		run, _ := strconv.ParseInt(m[1], 10, 64)
		n, _ := strconv.Atoi(m[2])
		for _, f := range findings {
			if f.runID == run && f.ordinal == n && f.Placement == "inline" {
				return f
			}
		}
	}
	for _, f := range findings {
		if f.commentID != "" && f.commentID == root.ID {
			return f
		}
	}
	if strings.Contains(root.Body, "<!-- waypoint-finding -->") && marked {
		for _, f := range findings {
			if f.commentID == "" && f.Path == th.Path && f.Placement == "inline" && similarClaim(f.Claim, root.Body) {
				return f
			}
		}
	}
	return nil
}

// syncFindings reads the pull request's threads and brings its findings in
// line: links them to their comments, notes threads people resolved (or
// reopened), 👎 from people, and replies waiting for an answer. Replies are
// announced as pr.comment events, once each.
func (s *Service) syncFindings(ctx context.Context, f *Forge, pr *PullRequest, withReactions bool) (*syncResult, error) {
	res := &syncResult{}
	cl, ok := s.Forges.(ForgeThreads)
	if !ok {
		var rerr error
		res.findings, rerr = s.prFindings(ctx, s.db.R, pr.ID)
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "pr findings failed", "pr", pr.ID, "err", rerr)
			}
		}
		return res, nil
	}
	threads, _, err := s.reviewThreads(ctx, cl, f, pr, true)
	if err != nil {
		return nil, err
	}
	threads, err = s.screenThreads(ctx, f, pr, threads)
	if err != nil {
		return nil, err
	}
	res.threads = threads
	findings, err := s.prFindings(ctx, s.db.R, pr.ID)
	if err != nil {
		return nil, err
	}
	res.findings = findings
	type link struct {
		f  *findingRow
		th ReviewThread
	}
	var links []link
	ours := s.waypointPosters(ctx, f).withOwnIDs(s.ownReplyIDs(ctx, pr.ID))
	for _, th := range threads {
		if len(th.Comments) == 0 {
			continue
		}
		if fnd := matchThread(th, findings, ours); fnd != nil {
			links = append(links, link{f: fnd, th: th})
		}
	}
	voice := s.prVoice(ctx, f)
	downvoted := map[int64]string{}
	if withReactions {
		for _, l := range links {
			if l.f.State != FindingOpen || l.th.Resolved {
				continue
			}
			rs, err := cl.CommentReactions(ctx, f, pr.Repo, pr.Number, l.th.root().ID)
			if err != nil {
				s.log.Debug("read reactions", "repo", pr.Repo, "number", pr.Number, "err", err)
				continue
			}
			for _, r := range rs {
				if (r.Emoji == "-1" || r.Emoji == "thumbsdown" || r.Emoji == "👎") && !isBotLogin(r.User) && voice.isPerson(ctx, s.db.R, r.User) {
					downvoted[l.f.ID] = r.User
					break
				}
			}
		}
	}
	projects, err := s.projectsOfRepo(ctx, f.ID, pr.Repo)
	if err != nil {
		return nil, err
	}
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		for _, l := range links {
			fnd, th := l.f, l.th
			root := th.root()
			if fnd.threadID != th.ID || fnd.commentID != root.ID {
				if _, err := t.ExecContext(ctx, `UPDATE bot_findings SET thread_id = ?, comment_id = ? WHERE id = ?`, th.ID, root.ID, fnd.ID); err != nil {
					return err
				}
				fnd.threadID, fnd.commentID = th.ID, root.ID
			}
			// An open finding follows a resolved thread, whoever resolved it.
			// A reopen in Waypoint is not undone here because it never leaves
			// a resolved thread behind: it reopens the thread on the forge, or
			// is refused while the thread reads as resolved
			// (reopenFindingThread) (WP-2379).
			switch {
			case th.Resolved && fnd.State == FindingOpen:
				ch, err := s.setFindingState(ctx, t, fnd.ID, FindingResolved, byForge(th.ResolvedBy), "", "resolved the thread")
				if err != nil {
					return err
				}
				fnd.State, res.changed = FindingResolved, res.changed || ch
			case !th.Resolved && !th.resolveUnchecked && fnd.State == FindingResolved:
				byForgeClick, err := s.resolvedOnForge(ctx, t, fnd.ID)
				if err != nil {
					return err
				}
				if !byForgeClick {
					break
				}
				ch, err := s.setFindingState(ctx, t, fnd.ID, FindingOpen, byForge(""), "", "the thread was reopened")
				if err != nil {
					return err
				}
				if err := s.reopenFindingComments(ctx, t, pr.ID, fnd.ID, rcBy{kind: "forge"}, 0); err != nil {
					return err
				}
				fnd.State, res.changed = FindingOpen, res.changed || ch
			}
			if who, ok := downvoted[fnd.ID]; ok && fnd.State == FindingOpen {
				ch, err := s.setFindingState(ctx, t, fnd.ID, FindingDismissed, byForge(who), "", "👎 on the comment")
				if err != nil {
					return err
				}
				fnd.State, res.changed = FindingDismissed, res.changed || ch
			}
			if len(th.Comments) > fnd.repliesSeen {
				if fnd.State == FindingOpen && !th.Resolved && len(th.Comments) > 1 {
					reply, ok, rerr := s.lastUnansweredPersonReply(ctx, t, f, pr.ID, th, max(1, fnd.repliesSeen), threadPosters(th, fnd, ours))
					if rerr != nil {
						return rerr
					}
					if ok {
						res.replies = append(res.replies, threadReply{finding: fnd, comment: reply, thread: th})
						for _, pid := range projects {
							t.emit(&Event{Kind: EvPRComment, ProjectID: pid, New: "reply", Data: prEventData(pr, map[string]any{
								"finding_id": fnd.ID, "comment_id": reply.ID, "thread_id": th.ID, "by": reply.Author})})
						}
					}
				}
				if _, err := t.ExecContext(ctx, `UPDATE bot_findings SET replies_seen = ? WHERE id = ?`, len(th.Comments), fnd.ID); err != nil {
					return err
				}
				fnd.repliesSeen = len(th.Comments)
			}
		}
		return nil
	})
	return res, err
}

// isFindingReplyAuthor reports whether c is a finding-thread reply Waypoint
// should answer: written by a mapped Waypoint person (user_id IS NOT NULL), or
// a non-bot outsider comment a person explicitly approved in outside_pr_text.
// Mapped people take precedence over login-name bot heuristics, while listed
// forge agent accounts (user_id NULL), allowlisted bots, unmapped bot logins,
// and headerless mirror posts return false.
func (s *Service) isFindingReplyAuthor(ctx context.Context, q queryer, f *Forge, prID int64, c ThreadComment) (bool, error) {
	if isMirrorAccount(f, c.Author) {
		res, err := s.screenForgeContentErr(ctx, q, f, c.Author, c.Body, relayContentComment, true)
		if err != nil {
			return false, err
		}
		if !res.RelayValid || res.TrustedBot {
			return false, nil
		}
		if res.Person {
			return true, nil
		}
		if isBotLogin(res.Author) {
			return false, nil
		}
		isAgent, err := s.relayedAgentAccountErr(ctx, q, f, res.SourceKind, res.Author)
		if err != nil {
			return false, err
		}
		if isAgent {
			return false, nil
		}
		return s.isOutsidePRApprovedErr(ctx, q, prID, c.ID, c.Body)
	}
	kind, _, err := s.forgeAccountErr(ctx, q, f, c.Author)
	if err != nil {
		return false, err
	}
	switch kind {
	case forgeLoginPerson:
		return true, nil
	case forgeLoginAgentAcct:
		return false, nil
	default:
		if isBotLogin(c.Author) {
			return false, nil
		}
		return s.isOutsidePRApprovedErr(ctx, q, prID, c.ID, c.Body)
	}
}

// lastUnansweredPersonReply scans th.Comments backwards down to minIdx,
// stopping at any Waypoint reply, and returns the latest eligible person (or
// person-approved outsider) comment so a trailing bot/agent comment cannot
// swallow a person's unanswered question (audit #2806.2).
func (s *Service) lastUnansweredPersonReply(ctx context.Context, q queryer, f *Forge, prID int64, th ReviewThread, minIdx int, ours posters) (ThreadComment, bool, error) {
	if minIdx < 1 {
		minIdx = 1
	}
	for i := len(th.Comments) - 1; i >= minIdx; i-- {
		c := th.Comments[i]
		if ours.waypointComment(c.ID, c.Author, c.Body) {
			return ThreadComment{}, false, nil
		}
		if ours.botText(c.Author, c.Body) {
			continue
		}
		ok, err := s.isFindingReplyAuthor(ctx, q, f, prID, c)
		if err != nil {
			return ThreadComment{}, false, err
		}
		if ok {
			return c, true, nil
		}
	}
	return ThreadComment{}, false, nil
}

// resolvedOnForge says whether a finding's resolution came from the forge
// (a person's click) rather than from Waypoint (wp pr resolve). No event is
// an answer (the forge's); a failed read is an error.
func (s *Service) resolvedOnForge(ctx context.Context, t *tx, id int64) (bool, error) {
	var kind string
	err := t.QueryRowContext(ctx, `SELECT by_kind FROM finding_events WHERE finding_id = ? AND state = ? ORDER BY id DESC LIMIT 1`, id, FindingResolved).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return kind == "forge", nil
}

// projectsOfRepo are the projects a repo is attached to.
func (s *Service) projectsOfRepo(ctx context.Context, forgeID int64, repo string) ([]int64, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT project_id FROM project_repos WHERE forge_id = ? AND repo = ? COLLATE NOCASE ORDER BY project_id`, forgeID, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// prAuthority finds a project the actor holds at least min in that has the
// pull request's repo attached; ErrNotFound when none shows it to them.
func (s *Service) prAuthority(ctx context.Context, actor *Actor, pr *PullRequest, min int) (int64, error) {
	if pr.Outside && actor.HidesDrafts() {
		return 0, notFound("pull request")
	}
	projects, err := s.projectsOfRepo(ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		return 0, err
	}
	seen := false
	for _, pid := range projects {
		role, err := s.projectRole(ctx, s.db.R, actor, pid)
		if err != nil {
			return 0, err
		}
		if role == RoleNone {
			continue
		}
		seen = true
		if role >= min {
			if min > RoleViewer {
				if err := actor.CanWrite(); err != nil {
					return 0, err
				}
			}
			return pid, nil
		}
	}
	if !seen {
		return 0, notFound("pull request")
	}
	return 0, ErrForbidden
}

// DismissFinding says a finding is wrong or not worth fixing: it stops
// blocking the review gate. Reopen undoes it. Agents may dismiss too, saying
// why: the review comes from free models that know the code less well than
// the agents working on it, and its false positives shouldn't wait on a
// person (the owner, WP-128).
func (s *Service) DismissFinding(ctx context.Context, actor *Actor, id int64, note string) (*BotFinding, error) {
	return s.decideFinding(ctx, actor, id, FindingDismissed, note)
}

// ReopenFinding takes back a dismissal (or a withdrawal).
func (s *Service) ReopenFinding(ctx context.Context, actor *Actor, id int64) (*BotFinding, error) {
	return s.decideFinding(ctx, actor, id, FindingOpen, "")
}

func (s *Service) decideFinding(ctx context.Context, actor *Actor, id int64, to, note string) (*BotFinding, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	note = strings.TrimSpace(note)
	by := findingBy{kind: "person", name: actor.User.DisplayName, userID: actor.User.ID}
	if agent := actor.AgentName(); actor.IsAgent() {
		if to == FindingDismissed && note == "" {
			return nil, invalid("say why the finding is wrong or not worth fixing (a note)")
		}
		if agent == "" {
			agent = "agent"
		}
		by.kind, by.name = "agent", fmt.Sprintf("%s (%s)", actor.User.DisplayName, agent)
	}
	fnd, err := s.findingByID(ctx, s.db.R, id)
	if err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, fnd.prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.prAuthority(ctx, actor, pr, RoleEditor)
	if err != nil {
		return nil, err
	}
	if actor.IsAgent() && (pr.State == "merged" || pr.State == "closed") {
		// A babysit round still running when its pull request merged or closed
		// would otherwise settle findings nobody reads any more (WP-2620).
		return nil, invalid("pull request #%d is already %s; finding #%d was not changed", pr.Number, pr.State, id)
	}
	if actor.IsAgent() && to == FindingDismissed {
		if fnd.State != FindingOpen {
			return nil, invalid("finding #%d is already %s; skip it, or run wp pr reopen %d first to change it", id, fnd.State, id)
		}
		if err := s.checkFindingPersonVerdict(ctx, id); err != nil {
			return nil, err
		}
	}
	if to == FindingOpen && fnd.State != FindingDismissed && fnd.State != FindingWithdrawn && fnd.State != FindingResolved {
		return nil, invalid("only a dismissed, withdrawn or resolved finding can be reopened")
	}
	// Reopening reopens the forge thread first (or is refused while it stays
	// resolved: the next check would close the finding again) and holds
	// lockThreads through the write, so a dismissal's background resolve (which
	// re-reads the state under the same lock) can't land between the two
	// (WP-2379).
	if to == FindingOpen {
		defer s.lockThreads(pr.ID)()
		if err := s.reopenFindingThread(ctx, pr, fnd); err != nil {
			return nil, err
		}
	}
	var changed bool
	round := s.roundOf(ctx, pr.ID)
	err = s.write(ctx, actor, func(t *tx) error {
		changed, err = s.setFindingState(ctx, t, id, to, by, "", note)
		if err != nil || !changed {
			return err
		}
		if to == FindingOpen {
			if err := s.reopenFindingComments(ctx, t, pr.ID, id, rcByActor(actor), round); err != nil {
				return err
			}
		}
		if to == FindingDismissed {
			if err := s.dismissFindingComments(ctx, t, pr.ID, id, note, rcByActor(actor), round); err != nil {
				return err
			}
		}
		verb := map[string]string{FindingDismissed: "dismissed", FindingOpen: "reopened"}[to]
		detail := fmt.Sprintf("%s a %s finding at %s", verb, fnd.Severity, findingPlace(fnd))
		if note != "" {
			detail += ": " + note
		}
		t.audit(AuditEntry{Action: "finding." + strings.TrimSuffix(verb, "ed"), Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detail})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "finding", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		msg := "Dismissed in Waypoint by " + by.name + "."
		if note != "" {
			msg = "Dismissed in Waypoint by " + by.name + ": " + note
		}
		s.goBG(func() {
			bg := context.WithoutCancel(ctx)
			if to == FindingDismissed {
				closed := *fnd
				closed.State = FindingDismissed
				if closed.threadID != "" {
					s.closeFindingThread(bg, pr, &closed, msg, true)
					s.reactToDismissedFinding(bg, pr, &closed, note)
				} else {
					s.postBodyFindingDismissal(bg, pr, &closed, msg)
				}
			}
			s.checkPR(bg, pr.ID, "dismiss")
		})
		if to == FindingDismissed {
			// Dismissing the last open finding may leave a babysit round with
			// nothing to do.
			s.nudgeBabysitSettled(pr.ID, actor.RunnerJob)
		}
	}
	out, err := s.findingByID(ctx, s.db.R, id)
	if err != nil {
		return nil, err
	}
	return &out.BotFinding, nil
}

// dismissFindingComments gives the review comments a dismissed finding is
// the dismissal's verdict, in the finding's own write: dismissing it by its
// number (`wp pr dismiss 280`) leaves its comment recorded as dismissed with
// the note, as dismissing the comment (`wp pr dismiss c10806`) does. A
// comment already settled keeps its verdict (WP-2619).
func (s *Service) dismissFindingComments(ctx context.Context, t *tx, prID, findingID int64, note string, by rcBy, round int) error {
	rows, err := t.QueryContext(ctx, `SELECT id, verdict, note FROM review_comments WHERE finding_id = ? AND gone_at IS NULL ORDER BY id`, findingID)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		var verdict, existingNote string
		if err := rows.Scan(&id, &verdict, &existingNote); err != nil {
			_ = rows.Close()
			return err
		}
		settled := slices.Contains(settlingVerdicts, verdict) && (verdict != VerdictPartial || existingNote != "")
		if !settled {
			ids = append(ids, id)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.recordVerdict(ctx, t, id, prID, VerdictDismissed, note, "", "", by, round, ""); err != nil {
			return err
		}
	}
	return nil
}

// checkFindingPersonVerdict refuses an agent dismissing a finding whose linked
// review comment carries a person's verdict (matching loadCommentsOpt).
func (s *Service) checkFindingPersonVerdict(ctx context.Context, findingID int64) error {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, verdict FROM review_comments WHERE finding_id = ? AND gone_at IS NULL ORDER BY id`, findingID)
	if err != nil {
		return err
	}
	type linked struct {
		id      int64
		verdict string
	}
	var comments []linked
	for rows.Next() {
		var c linked
		if err := rows.Scan(&c.id, &c.verdict); err != nil {
			_ = rows.Close()
			return err
		}
		comments = append(comments, c)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range comments {
		byPerson, err := s.verdictByPerson(ctx, s.db.R, c.id)
		if err != nil {
			return err
		}
		if byPerson {
			return invalid("finding #%d's comment c%d waits for a person (%s); an agent can't change that", findingID, c.id, c.verdict)
		}
	}
	return nil
}

// reactToDismissedFinding puts the dismissal's emoji (👎, or 👀 for a note
// that puts the finding off) on the forge comments of a dismissed finding,
// beside the closing reply closeFindingThread posted, so a person reading the
// thread sees the same marks as for a dismissed comment (WP-2619). A finding
// reopened since is left alone.
func (s *Service) reactToDismissedFinding(ctx context.Context, pr *PullRequest, fnd *findingRow, note string) {
	nt, ok := s.Forges.(ForgeReviewNotes)
	if !ok {
		return
	}
	defer s.lockThreads(pr.ID)()
	if s.findingMovedOn(ctx, pr, fnd) {
		return
	}
	list, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read comments to react to a dismissed finding", "pr", pr.ID, "finding", fnd.ID, "err", err)
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	emoji := verdictReaction(VerdictDismissed, note)
	for _, rc := range list {
		if rc.FindingID != fnd.ID || rc.Gone || rc.Verdict != VerdictDismissed || rc.Kind == "finding" || rc.Kind == "relayed" || slices.Contains(rc.Reactions, emoji) {
			continue
		}
		if err := nt.ReactTo(ctx, botForge(f), pr.Repo, pr.Number, rc.Kind, rc.extID, emoji); err != nil {
			if !errors.Is(err, ErrUnsupported) {
				s.log.WarnContext(ctx, "react to a dismissed finding's comment", "pr", pr.ID, "comment", rc.Ref, "err", err)
			}
			continue
		}
		if err := s.recordReaction(ctx, pr, rc, emoji); err != nil {
			s.log.WarnContext(ctx, "record a reaction on a dismissed finding's comment", "pr", pr.ID, "comment", rc.Ref, "err", err)
		}
	}
}

// postBodyFindingDismissal posts the dismissal explanation as a pull request
// comment for a body-placed bot finding that has no inline thread, so
// dismissing by finding number matches dismissing by its cNNN comment (5328.2).
func (s *Service) postBodyFindingDismissal(ctx context.Context, pr *PullRequest, fnd *findingRow, msg string) {
	prc, ok := s.Forges.(ForgePRs)
	if !ok || msg == "" {
		return
	}
	defer s.lockThreads(pr.ID)()
	if s.findingMovedOn(ctx, pr, fnd) || s.findingReplyPosted(ctx, fnd, msg) {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	body := fmt.Sprintf("On `%s`:\n\n%s\n<!-- waypoint-reply -->", findingPlace(fnd), msg)
	c, err := prc.PostPRComment(ctx, botForge(f), pr.Repo, pr.Number, body)
	if err != nil {
		s.log.WarnContext(ctx, "post dismissal comment for body finding", "repo", pr.Repo, "number", pr.Number, "finding", fnd.ID, "err", err)
		return
	}
	id := "posted"
	if c != nil && c.ID != "" {
		id = c.ID
	}
	if err := s.recordFindingReply(ctx, pr, fnd, id, msg, s.roundOf(ctx, pr.ID)); err != nil {
		s.log.WarnContext(ctx, "record dismissal comment for body finding", "pr", pr.ID, "finding", fnd.ID, "reply", id, "err", err)
	}
}

// lockThreads serialises, for one pull request, resolving and unresolving
// finding threads on the forge with the state changes they go with. It is held
// across forge calls, so it is per pull request: a slow forge holds up only
// that pull request's threads (WP-2379).
func (s *Service) lockThreads(prID int64) (unlock func()) {
	return s.threadLocks.lock(strconv.FormatInt(prID, 10))
}

// reopenFindingThread makes sure a finding being reopened in Waypoint has
// no resolved thread on the forge, since syncFindings closes an open finding
// whose thread reads as resolved. It reopens the thread; when the forge won't
// (no route before Forgejo 18, a refusal, a comment deleted since), it reads
// the thread the way syncFindings does and refuses the reopen only if the
// thread is there and still resolved, or is resolved by someone it can't look
// up just now (a later check that can would close the finding again). Callers
// hold lockThreads.
func (s *Service) reopenFindingThread(ctx context.Context, pr *PullRequest, fnd *findingRow) error {
	if fnd.threadID == "" && fnd.commentID == "" {
		return nil
	}
	cl, ok := s.Forges.(ForgeThreads)
	if !ok {
		return nil
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return fmt.Errorf("read the forge to reopen the finding's thread: %w", err)
	}
	uerr := cl.UnresolveThread(ctx, botForge(f), pr.Repo, &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, URL: pr.URL}, findingThread(fnd))
	if uerr == nil {
		return nil
	}
	threads, _, rerr := s.reviewThreads(ctx, cl, f, pr, false)
	if rerr != nil {
		s.log.WarnContext(ctx, "unresolve finding thread", "repo", pr.Repo, "number", pr.Number, "finding", fnd.ID, "err", uerr, "read_err", rerr)
		return invalid("the forge didn't reopen the finding's thread (%v) and its threads couldn't be read (%v): try again", uerr, rerr)
	}
	findings, err := s.prFindings(ctx, s.db.R, pr.ID)
	if err != nil {
		return err
	}
	ours := s.waypointPosters(ctx, f)
	screened, err := s.screenThreads(ctx, f, pr, threads)
	if err != nil {
		s.log.WarnContext(ctx, "unresolve finding thread", "repo", pr.Repo, "number", pr.Number, "finding", fnd.ID, "err", uerr, "screen_err", err)
		return invalid("the forge didn't reopen the finding's thread (%v) and its threads couldn't be screened (%v): try again", uerr, err)
	}
	for _, th := range screened {
		if len(th.Comments) == 0 {
			continue
		}
		if m := matchThread(th, findings, ours); m == nil || m.ID != fnd.ID {
			continue
		}
		if th.resolveUnchecked {
			s.log.WarnContext(ctx, "unresolve finding thread", "repo", pr.Repo, "number", pr.Number, "finding", fnd.ID, "err", uerr, "resolver", "unchecked")
			return invalid("the forge didn't reopen the finding's thread (%v) and who resolved it couldn't be checked: try again, or reopen the conversation there first", uerr)
		}
		if th.Resolved {
			s.log.WarnContext(ctx, "unresolve finding thread", "repo", pr.Repo, "number", pr.Number, "finding", fnd.ID, "err", uerr)
			return invalid("the finding's thread is resolved on the forge and can't be reopened from here (%v): reopen the conversation there first", uerr)
		}
		break
	}
	// Gone, or not resolved: nothing on the forge would close it again.
	s.log.InfoContext(ctx, "finding thread not reopened on the forge, and not resolved there", "repo", pr.Repo, "number", pr.Number, "finding", fnd.ID, "err", uerr)
	return nil
}

// findingThread is the thread a finding sits in, from what Waypoint stored
// (for when the forge's threads weren't read).
func findingThread(fnd *findingRow) ReviewThread {
	th := ReviewThread{ID: fnd.threadID, Path: fnd.Path, Comments: []ThreadComment{{ID: fnd.commentID, SHA: fnd.headSHA}}}
	if fnd.Line != nil {
		th.Line = *fnd.Line
	}
	return th
}

func findingPlace(f *findingRow) string {
	if f.Line != nil && *f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.Path, *f.Line)
	}
	return f.Path
}

type findingThreadClose struct {
	finding *findingRow
	msg     string
	resolve bool
}

// threadHasWaypointReply reports whether th already contains a Waypoint reply
// authored by a verified Waypoint poster after its root comment (WP-2090, WP-2707).
func threadHasWaypointReply(th ReviewThread, ours posters) bool {
	return threadHasWaypointReplyMatching(th, ours, func(string) bool { return true })
}

// threadHasWaypointReplyMatching reports whether th already contains a
// Waypoint reply authored by a verified Waypoint poster (or matching a
// DB-recorded own comment ID) after its root comment whose body matches pred
// (WP-2090, WP-2707, audit 5754.3, 5780.6).
func threadHasWaypointReplyMatching(th ReviewThread, ours posters, pred func(string) bool) bool {
	for i := 1; i < len(th.Comments); i++ {
		if ours.isOwn(th.Comments[i].ID, th.Comments[i].Author) && strings.Contains(th.Comments[i].Body, "<!-- waypoint-reply -->") && pred(th.Comments[i].Body) {
			return true
		}
	}
	return false
}

// closeFindingThread replies in a finding's thread and resolves it where
// the forge lets Waypoint. Best effort: the finding's state is what counts.
// fnd.State is the state it closes the thread for: a finding that has
// changed state since is skipped (findingMovedOn).
func (s *Service) closeFindingThread(ctx context.Context, pr *PullRequest, fnd *findingRow, msg string, resolve bool) {
	s.closeFindingThreads(ctx, pr, []findingThreadClose{{finding: fnd, msg: msg, resolve: resolve}})
}

// closeFindingThreads batches inline replies for one or more findings into a
// single Forgejo review (ReplyToThreads), skips posting duplicate replies when
// the thread or linked review_comment already has a Waypoint reply, and marks
// linked review_comments.reply_id so answerVerified does not double-reply
// (WP-2090).
func (s *Service) closeFindingThreads(ctx context.Context, pr *PullRequest, items []findingThreadClose) {
	cl, ok := s.Forges.(ForgeThreads)
	if !ok || len(items) == 0 {
		return
	}
	var active []findingThreadClose
	for _, it := range items {
		if it.finding != nil && it.finding.threadID != "" {
			active = append(active, it)
		}
	}
	if len(active) == 0 {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	bf := botForge(f)
	ours := s.waypointPosters(ctx, f).withOwnIDs(s.ownReplyIDs(ctx, pr.ID))
	byThreadID := map[string]ReviewThread{}
	if ts, err := cl.ReviewThreads(ctx, f, pr.Repo, pr.Number); err == nil {
		for _, x := range ts {
			byThreadID[x.ID] = x
		}
	}
	fp := &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, URL: pr.URL}

	type pendingReply struct {
		fnd *findingRow
		th  ReviewThread
		msg string
	}
	var toReply []pendingReply
	type resolveItem struct {
		fnd *findingRow
		th  ReviewThread
	}
	resolved := make([]resolveItem, 0, len(active))
	// Under lockThreads from the read of each finding's state to the last
	// resolve: a finding reopened in Waypoint (decideFinding holds the same
	// lock) gets neither a closing reply nor a resolve after it.
	defer s.lockThreads(pr.ID)()
	for _, it := range active {
		fnd := it.finding
		if s.findingMovedOn(ctx, pr, fnd) {
			continue
		}
		th, found := byThreadID[fnd.threadID]
		if !found {
			th = findingThread(fnd)
		}
		if it.msg != "" {
			// The same note twice is a duplicate; a new one ("Fixed in <new-sha>"
			// after a regression, or a dismissal after a fix) still goes
			// (WP-2090). Check both the live thread (augmented with the finding
			// thread's own root author when TokenLogin is unavailable) and the
			// DB reply record so failed TokenLogin never double-posts (c7894,
			// audit 5780.6).
			thOurs := threadPosters(th, fnd, ours)
			already := threadHasWaypointReplyMatching(th, thOurs, func(body string) bool {
				return strings.Contains(body, it.msg)
			})
			if !already {
				already = s.findingReplyPosted(ctx, fnd, it.msg)
			}
			if !already {
				toReply = append(toReply, pendingReply{fnd: fnd, th: th, msg: it.msg + "\n<!-- waypoint-reply -->"})
			}
		}
		if it.resolve {
			resolved = append(resolved, resolveItem{fnd: fnd, th: th})
		}
	}

	if len(toReply) > 0 {
		ids := make([]string, len(toReply))
		if br, ok := s.Forges.(ForgeBatchReplies); ok {
			var batch []ThreadReply
			var batchIdx []int
			for i, p := range toReply {
				if p.th.Path != "" && p.th.Line > 0 {
					batch = append(batch, ThreadReply{Thread: p.th, Body: p.msg})
					batchIdx = append(batchIdx, i)
				}
			}
			if len(batch) > 0 {
				bids, rerr := br.ReplyToThreads(ctx, bf, pr.Repo, fp, batch)
				if rerr != nil {
					s.log.WarnContext(ctx, "batch reply in finding threads", "repo", pr.Repo, "number", pr.Number, "err", rerr)
				}
				for bi, idx := range batchIdx {
					if bi < len(bids) && bids[bi] != "" {
						ids[idx] = bids[bi]
					}
				}
			}
		}
		// Fallback for non-batch forges, outdated threads (Line==0), or failed
		// batch items so closing replies are never silently lost.
		for i, p := range toReply {
			if ids[i] != "" {
				continue
			}
			id, rerr := cl.ReplyToThread(ctx, bf, pr.Repo, fp, p.th, p.msg)
			if errors.Is(rerr, ErrUnsupported) {
				if prc, ok := s.Forges.(ForgePRs); ok {
					lead := fmt.Sprintf("On `%s`:\n\n%s", findingPlace(p.fnd), p.msg)
					if c, cerr := prc.PostPRComment(ctx, bf, pr.Repo, pr.Number, lead); cerr == nil && c != nil {
						id, rerr = cmp(c.ID, "posted"), nil
					}
				}
			}
			if rerr != nil {
				s.log.WarnContext(ctx, "reply in finding thread", "repo", pr.Repo, "number", pr.Number, "err", rerr)
				continue
			}
			ids[i] = cmp(id, "posted")
		}
		round := s.roundOf(ctx, pr.ID)
		for i, p := range toReply {
			if ids[i] == "" {
				continue
			}
			if err := s.recordFindingReply(ctx, pr, p.fnd, ids[i], strings.TrimSuffix(p.msg, "\n<!-- waypoint-reply -->"), round); err != nil {
				// The forge has the reply: say so, as the record that would stop a
				// second one is missing (c7897).
				s.log.WarnContext(ctx, "record a reply in a finding thread", "pr", pr.ID, "finding", p.fnd.ID, "reply", ids[i], "err", err)
			}
		}
	}
	// The state is read again: a sync may have seen the finding reopened on
	// the forge, which takes no lock, while the replies went out.
	for _, rt := range resolved {
		if s.findingMovedOn(ctx, pr, rt.fnd) {
			continue
		}
		if err := cl.ResolveThread(ctx, bf, pr.Repo, fp, rt.th); err != nil {
			if errors.Is(err, ErrUnsupported) {
				// The forge has no resolve route (Forgejo before 18): the rest
				// of the batch would be refused the same way.
				s.log.InfoContext(ctx, "forge cannot resolve threads; leaving them open", "repo", pr.Repo, "number", pr.Number, "err", err)
				break
			}
			s.log.WarnContext(ctx, "resolve finding thread", "repo", pr.Repo, "number", pr.Number, "finding", rt.fnd.ID, "err", err)
		}
	}
}

// findingMovedOn reads a finding's state again before Waypoint replies in or
// resolves its thread: fnd.State is the state the close was scheduled for,
// and a finding that has left it since (reopened after a dismissal, say) is
// left alone, as is one whose state can't be read.
func (s *Service) findingMovedOn(ctx context.Context, pr *PullRequest, fnd *findingRow) bool {
	cur, err := s.findingByID(ctx, s.db.R, fnd.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read a finding before closing its thread", "repo", pr.Repo, "number", pr.Number, "finding", fnd.ID, "err", err)
		return true
	}
	return cur.State != fnd.State
}

// findingThreadComments is where a finding's thread is among the review
// comments: the comments of the finding that are in its thread (the thread's
// id, or its root comment's). Another comment linked to the finding, in
// another thread or none, isn't answered by a reply in this one (c7917).
const findingThreadComments = `finding_id = ? AND (thread_id = ? OR (ext_id = ? AND ext_id != ''))`

// findingReplyPosted says whether msg was already posted as a reply in the
// finding's thread, as recordFindingReply records it. Only the same note
// counts: a later "Fixed in <new-sha>" is a new reply. A read that fails
// counts as not posted (a duplicate note is the safe side).
func (s *Service) findingReplyPosted(ctx context.Context, fnd *findingRow, msg string) bool {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM review_comment_events
		WHERE comment_id IN (SELECT id FROM review_comments WHERE `+findingThreadComments+`) AND replied = 1 AND instr(note, ?) > 0`,
		fnd.ID, fnd.threadID, fnd.commentID, excerpt(msg, 2000)).Scan(&n)
	if err != nil {
		s.log.WarnContext(ctx, "read replies in a finding thread", "finding", fnd.ID, "err", err)
		return false
	}
	return n > 0
}

// recordFindingReply records a reply posted in a finding's thread: the
// finding's reply count, and on the review comments in that thread the reply
// and a reply event with the note, as recordPostedReply does for other
// comments (2384.22). The finding's comments in other threads keep their own
// answers (c7917).
func (s *Service) recordFindingReply(ctx context.Context, pr *PullRequest, fnd *findingRow, replyID, msg string, round int) error {
	return s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx, `UPDATE bot_findings SET replies_seen = replies_seen + 1 WHERE id = ?`, fnd.ID); err != nil {
			return err
		}
		rows, err := t.QueryContext(ctx, `SELECT id, verdict FROM review_comments WHERE `+findingThreadComments, fnd.ID, fnd.threadID, fnd.commentID)
		if err != nil {
			return err
		}
		type rcRow struct {
			id      int64
			verdict string
		}
		var rcs []rcRow
		for rows.Next() {
			var r rcRow
			if err := rows.Scan(&r.id, &r.verdict); err != nil {
				_ = rows.Close()
				return err
			}
			rcs = append(rcs, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range rcs {
			if _, err := t.ExecContext(ctx, `UPDATE review_comments SET reply_id = ? WHERE id = ? AND reply_id = ''`, replyID, r.id); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, replied, by_kind, by_name, round, note, created_at)
				VALUES (?,?,?,'',1,'system','waypoint',?,?,?)`, r.id, pr.ID, r.verdict, round, excerpt(msg, 2000), s.nowMS()); err != nil {
				return err
			}
		}
		return nil
	})
}

// repeatDedupLines is the same-file line window for deduplicating slightly
// reworded repeats of earlier Waypoint findings (WP-2087). Kept separate from
// verifyAgreedLines so tuning verifier agreement doesn't alter dedup.
const repeatDedupLines = 5

// repeatStopwords are high-frequency English and code words excluded from
// proximity-dedup overlap so unrelated findings sharing generic terms like
// "check" or "error" near each other are not suppressed (WP-2087).
var repeatStopwords = map[string]bool{
	"this": true, "that": true, "with": true, "from": true, "when": true,
	"where": true, "which": true, "then": true, "than": true, "have": true,
	"been": true, "will": true, "would": true, "could": true, "should": true,
	"does": true, "into": true, "onto": true, "only": true, "also": true,
	"some": true, "such": true, "more": true, "most": true, "each": true,
	"both": true, "code": true, "file": true, "line": true, "func": true,
	"function": true, "method": true, "error": true, "errors": true,
	"return": true, "returns": true, "returned": true, "value": true,
	"values": true, "check": true, "checks": true, "checked": true,
	"true": true, "false": true, "still": true, "never": true, "always": true,
	"before": true, "after": true, "because": true, "without": true, "using": true,
	"call": true, "calls": true, "called": true, "case": true, "type": true,
	"field": true, "name": true, "path": true, "data": true, "state": true,
	"missing": true, "wrong": true, "invalid": true, "empty": true,
}

func repeatClaimOverlap(a, b string) (shared int, ratio float64) {
	filter := func(s string) map[string]bool {
		raw := claimWords(s)
		out := make(map[string]bool, len(raw))
		for w := range raw {
			if !repeatStopwords[w] {
				out[w] = true
			}
		}
		return out
	}
	wa, wb := filter(a), filter(b)
	if len(wa) == 0 || len(wb) == 0 {
		return 0, 0
	}
	for w := range wa {
		if wb[w] {
			shared++
		}
	}
	return shared, float64(shared) / float64(min(len(wa), len(wb)))
}

// dropRepeated leaves out findings that restate one already raised on the
// pull request, in the form the forge shows: open ones, ones a person
// resolved, dismissed or the bot withdrew (a fixed finding may come back:
// that is a regression), and other reviewers' open comments. Same-file
// findings within repeatDedupLines of an earlier Waypoint finding also dedup
// when they share meaningful domain tokens (ignoring stopwords), without
// letting a low-severity dismissal silently swallow an unrelated P0/P1 finding
// (WP-2087).
func (s *Service) dropRepeated(ctx context.Context, prID int64, found []Finding, threads []ReviewThread) ([]Finding, int, error) {
	findings, err := s.prFindings(ctx, s.db.R, prID)
	if err != nil {
		return nil, 0, err
	}
	type prior struct {
		path, text string
		line       int
		severity   string
		isFinding  bool
	}
	findingThreads := map[string]bool{}
	findingRoots := map[string]bool{}
	var earlier []prior
	for _, f := range findings {
		if f.threadID != "" {
			findingThreads[f.threadID] = true
		}
		if f.commentID != "" {
			findingRoots[f.commentID] = true
		}
		if f.State != FindingFixed {
			line := 0
			if f.Line != nil {
				line = *f.Line
			}
			earlier = append(earlier, prior{path: f.Path, text: f.Claim, line: line, severity: f.Severity, isFinding: true})
		}
	}
	var ours posters
	if pr, perr := s.prByID(ctx, s.db.R, prID); perr == nil && pr != nil {
		if f, ferr := s.forgeByID(ctx, pr.ForgeID); ferr == nil {
			ours = s.waypointPosters(ctx, f).withOwnIDs(s.ownReplyIDs(ctx, prID))
		}
	}
	for _, th := range threads {
		if th.Resolved || len(th.Comments) == 0 || findingThreads[th.ID] || (th.root().ID != "" && findingRoots[th.root().ID]) || ours.waypointComment(th.root().ID, th.root().Author, th.root().Body) {
			continue
		}
		earlier = append(earlier, prior{path: th.Path, text: th.root().Body, line: th.Line})
	}
	var out []Finding
	repeated := 0
	for _, f := range found {
		if at := slices.IndexFunc(earlier, func(p prior) bool {
			if p.path != f.File && !strings.HasSuffix(p.path, "/"+f.File) {
				return false
			}
			if similarClaim(p.text, f.Claim) {
				return true
			}
			if !p.isFinding || p.line <= 0 || f.Line <= 0 {
				return false
			}
			d := p.line - f.Line
			if d < 0 {
				d = -d
			}
			if d > repeatDedupLines {
				return false
			}
			shared, ratio := repeatClaimOverlap(p.text, f.Claim)
			// Never let a low-severity dismissal suppress a P0/P1 finding unless
			// the domain terms overlap strongly.
			if severityRank(p.severity) > severityRank("medium") && severityRank(f.Severity) <= severityRank("high") {
				return shared >= 3 && ratio >= 0.50
			}
			return (shared >= 2 && ratio >= 0.45) || (shared >= 3 && ratio >= 0.30)
		}); at >= 0 {
			// The run only counts these: say which, so a wrong match can be traced.
			s.log.InfoContext(ctx, "a finding was left out as already raised", "pr", prID, "file", f.File, "line", f.Line,
				"claim", excerpt(f.Claim, 300), "earlier_line", earlier[at].line, "earlier", excerpt(earlier[at].text, 300))
			repeated++
			continue
		}
		out = append(out, f)
	}
	return out, repeated, nil
}

const conversationMax = 6000

// reviewConversationFor scopes earlier findings and open threads to chunkFiles
// first, with dismissed/withdrawn/open findings and threads on chunkFiles
// emitted before unrelated files so large PRs with many rounds never truncate
// away context on the files currently being reviewed (WP-2087).
func reviewConversationFor(findings []*findingRow, threads []ReviewThread, chunkFiles []fileDiff, ours posters) string {
	inChunk := map[string]bool{}
	for _, fd := range chunkFiles {
		inChunk[fd.path] = true
	}
	byID := map[string]ReviewThread{}
	for _, th := range threads {
		byID[th.ID] = th
	}
	handled := map[string]bool{}
	var chunkFindings, otherFindings []*findingRow
	for _, f := range findings {
		if f.Placement == "withheld" && f.private {
			continue
		}
		if _, ok := byID[f.threadID]; ok {
			handled[f.threadID] = true
		}
		if len(inChunk) > 0 && inChunk[f.Path] {
			chunkFindings = append(chunkFindings, f)
		} else {
			otherFindings = append(otherFindings, f)
		}
	}
	sortFindings := func(list []*findingRow) {
		slices.SortStableFunc(list, func(a, b *findingRow) int {
			aa, ba := 1, 1
			if a.State != FindingFixed {
				aa = 0
			}
			if b.State != FindingFixed {
				ba = 0
			}
			if aa != ba {
				return aa - ba
			}
			if a.CreatedAt.After(b.CreatedAt) {
				return -1
			}
			if b.CreatedAt.After(a.CreatedAt) {
				return 1
			}
			return int(b.ID - a.ID)
		})
	}
	sortFindings(chunkFindings)
	sortFindings(otherFindings)

	var chunkThreads, otherThreads []ReviewThread
	for _, th := range threads {
		if handled[th.ID] || th.Resolved || len(th.Comments) == 0 || ours.waypointComment(th.root().ID, th.root().Author, th.root().Body) {
			continue
		}
		if len(inChunk) > 0 && inChunk[th.Path] {
			chunkThreads = append(chunkThreads, th)
		} else {
			otherThreads = append(otherThreads, th)
		}
	}
	// Newest threads first (reverse forge order / higher trailing comment ID).
	sortThreads := func(list []ReviewThread) {
		slices.Reverse(list)
	}
	sortThreads(chunkThreads)
	sortThreads(otherThreads)

	var b strings.Builder
	line := func(format string, args ...any) {
		if b.Len() < conversationMax {
			fmt.Fprintf(&b, format+"\n", args...)
		}
	}
	say := func(c ThreadComment, thOurs posters) string {
		who := c.Author
		if thOurs.waypointComment(c.ID, c.Author, c.Body) {
			who = "Waypoint"
		}
		body := strings.TrimSpace(strings.Split(c.Body, "<!--")[0])
		return fmt.Sprintf("    %s said: %s", who, excerpt(strings.Join(strings.Fields(body), " "), 240))
	}
	writeFindings := func(header string, list []*findingRow) {
		if len(list) == 0 || b.Len() >= conversationMax {
			return
		}
		line("%s", header)
		for _, f := range list {
			state := f.State
			if f.State == FindingFixed && f.checkedSHA != "" {
				state = "fixed in " + short(f.checkedSHA)
			}
			line("- [%s] %s %s: %s", state, priority(f.Severity), findingPlace(f), excerpt(f.Claim, 300))
			if th, ok := byID[f.threadID]; ok {
				thOurs := threadPosters(th, f, ours)
				for n, c := range th.Comments {
					if n == 0 {
						continue
					}
					line("%s", say(c, thOurs))
				}
				if th.Resolved {
					line("    (a person resolved this thread)")
				}
			}
		}
	}
	writeThreads := func(header string, list []ReviewThread) {
		if len(list) == 0 || b.Len() >= conversationMax {
			return
		}
		line("%s", header)
		for _, th := range list {
			root := th.root()
			line("- %s on %s:%d: %s", root.Author, th.Path, th.Line, excerpt(strings.Join(strings.Fields(root.Body), " "), 300))
			for _, c := range th.Comments[1:] {
				line("%s", say(c, ours))
			}
		}
	}

	if len(inChunk) > 0 {
		writeFindings("Waypoint's earlier findings on files in this part:", chunkFindings)
		writeThreads("Other reviewers' open comments on files in this part:", chunkThreads)
		writeFindings("Waypoint's earlier findings on other files:", otherFindings)
		writeThreads("Other reviewers' open comments on other files:", otherThreads)
	} else {
		writeFindings("Waypoint's earlier findings on this pull request:", otherFindings)
		writeThreads("Other reviewers' open comments:", otherThreads)
	}
	if b.Len() == 0 {
		return ""
	}
	return b.String()
}

// conversationRules are what the review does with that conversation.
const conversationRules = `Report only problems not already raised above. Don't restate an open finding or an open comment of another reviewer.
Never raise again a finding a person resolved, or that was dismissed, withdrawn or answered, unless the code has changed for the worse.
A finding marked fixed may be raised again only if the problem is back.`
