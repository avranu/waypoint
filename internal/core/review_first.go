package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// reviewStartDelay: a review starts a minute after the Stop that asks for
// it, whatever the wait for the next task (WP-689).
const reviewStartDelay = 60 * 1000

// beforePR is where a round before its pull request reviews.
type beforePR struct {
	Project string `json:"project"`
	Repo    string `json:"repo"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	// Asked is the base wp ship named, if it did. Base was worked out at
	// the time and can go stale, so only this one outlives the round
	// (WP-1670).
	Asked string `json:"asked,omitempty"`
	// Stacked is the branch Base was, when it was the head of an open pull
	// request this one is built on rather than a base asked for. A held
	// replay reads again whether that one is still open, as a live ship
	// does, and opens into the default branch if it isn't (WP-1670).
	Stacked string `json:"stacked,omitempty"`
	// What wp ship asked for, so Waypoint can open it if the review can't
	// run and the session never ships (WP-752). Urgent is only for a pull
	// request not open yet: one already open is labelled by the held ship
	// itself (WP-774).
	Title string `json:"title,omitempty"`
	// Also are the other tasks the ship is for (wp ship A B): the round is
	// A's, and the review is given each one's description (WP-1426).
	Also           []string `json:"also,omitempty"`
	Body           string   `json:"body,omitempty"`
	Draft          bool     `json:"draft,omitempty"`
	Ready          bool     `json:"ready,omitempty"`
	Urgent         bool     `json:"urgent,omitempty"`
	AllowDuplicate bool     `json:"allow_duplicate,omitempty"`
	// PRID is the already-open pull request when wp ship scheduled this review
	// round against an existing PR (existingPR != 0), so urgent audit queueing
	// follows that PR's live ci-urgent label (WP-2287).
	PRID int64 `json:"pr_id,omitempty"`
	// Message is the ship's -m, which wp ship posts on the task once the
	// pull request opens, and Summary its --summary (the reply to the
	// person, with {task} {pr} {url} still unfilled): the newest ship's
	// win, so a pull request Waypoint opens carries what wp ship would
	// have shown (WP-1370).
	Message string `json:"message,omitempty"`
	Summary string `json:"summary,omitempty"`
	// What Waypoint's own ship of this round has tried (shipTried): kept here
	// so a restart neither forgets it nor tells the person twice (WP-1370).
	ShipTries int    `json:"ship_tries,omitempty"`
	ShipFirst int64  `json:"ship_first,omitempty"`
	ShipNext  int64  `json:"ship_next,omitempty"`
	ShipTold  bool   `json:"ship_told,omitempty"`
	ShipErr   string `json:"ship_err,omitempty"`
	// ShipDone: Waypoint's ship of this round finished (shipRecord): a second
	// caller that was waiting on the round's lock does nothing more.
	ShipDone bool `json:"ship_done,omitempty"`
	// ShipRefused: the last failure was the forge refusing the request
	// (shipRefused), which trying again won't change.
	ShipRefused bool `json:"ship_refused,omitempty"`
	// ShipStop: why Waypoint stopped shipping this round for good (its
	// authority went, or the forge refused). The round is left as it ends.
	ShipStop string `json:"ship_stop,omitempty"`
	// TakenBy is the run that held the round's task when Waypoint last left
	// the round for it (noteTaken), and TakenAt when: the stored record of a
	// round left because another session holds the task. They are typed so
	// that the writes that rewrite before_pr from this struct keep them.
	TakenBy int64 `json:"taken_by,omitempty"`
	TakenAt int64 `json:"taken_at,omitempty"`
	// CheckErr is why the check of the session's marks couldn't be asked
	// (RequestAudit failed): the check didn't run (checkDidntRun). CheckErrAt
	// records when it happened (unix ms) so a newer failed check request
	// overrides an older finished check.
	CheckErr   string `json:"check_err,omitempty"`
	CheckErrAt int64  `json:"check_err_at,omitempty"`
	// BodyInputs are what a model rewords the body from (WP-55): a pull
	// request Waypoint opens keeps them as the direct open would. They go
	// and come with Body.
	BodyInputs *PRBodyInputs `json:"body_inputs,omitempty"`
	// TokenID is the API token the newest ship came with, so the pull
	// request Waypoint opens later has the authority that token still has
	// (none, if it was revoked): see shipAuthority (WP-1370).
	TokenID int64 `json:"token_id,omitempty"`
	facts   *shipFacts
	// HeadTime is the head's commit time (unix seconds; 0: unknown) at the
	// ship the round's review reads: the one that scheduled it, or a later
	// one that came before its audit was asked (noteRoundHead). A ship
	// whose head has another time has more than the audit read
	// (roundBehind, WP-1325). HeadSHA is its commit, which tells two heads
	// of the same second apart.
	HeadTime int64  `json:"head_time,omitempty"`
	HeadSHA  string `json:"head_sha,omitempty"`
	// PrevHeadSHA is the commit the immediately preceding review round in this
	// loop audited, when this round was scheduled after fixes (WP-2119).
	PrevHeadSHA string `json:"prev_head_sha,omitempty"`
	// ShippedHeadSHA and ShippedHeadTime record the commit a later wp ship
	// pushed while this round was running/done (e.g. with fixes to findings).
	// They preserve the fix commit's timestamp for Round N+1 without modifying
	// HeadSHA (which roundBehind compares against) and are never trusted as
	// proof of review without a matching done check audit (WP-2119).
	ShippedHeadSHA  string `json:"shipped_head_sha,omitempty"`
	ShippedHeadTime int64  `json:"shipped_head_time,omitempty"`
	// Paths and Domains capture the shipped diff's changed file paths (up to
	// 500) and WP-2064 domains so round 2+ (scheduled by reviewAgain without a
	// new review_triage row) and held PR opens always see the latest diff's
	// file types and diff-content domains (WP-2064, WP-2068).
	Paths   []string `json:"paths,omitempty"`
	Domains []string `json:"domains,omitempty"`
	// CapBlocking is >0 when the round hit reviewRoundsCap with critical/high
	// defects still standing: Waypoint holds the branch without opening an
	// unarmed PR and escalates via a human request (WP-2392).
	// UncheckedPostCheck is true when a follow-up mark check on a post-fix
	// commit failed to run or expired (WP-2120, Audit #2815.1): MergePR,
	// autoArm, and armByLabel also refuse to arm it until reviewed.
	// QuotaUnreviewed is a legacy pre-WP-2393 field kept only so in-flight
	// rows from older Waypoint builds stay unarmed via unreviewedRelease
	// (WP-1380). Since WP-2393, quota-blocked pre-PR ships defer with a
	// follow-up task (QuotaFollowup) and never open an unreviewed PR.
	// QuotaDeferred marks a round deferred that way (deferPrePRRoundForQuota,
	// deferSessionOnlyForQuota), with or without a follow-up key: its
	// ShipStop is the deferral's, not a failed ship's, so it is neither
	// unshipped nor owed, and the next wp ship of the branch resumes it.
	// DecidedHeadSHA records the exact commit SHA decided by reviewAgain so a
	// retry after a transient CreatePR error when check_err != "" (cid == 0)
	// isn't wrongly rejected as a moved branch (Audit #2825.6).
	CapBlocking        int                  `json:"cap_blocking,omitempty"`
	CapNotified        bool                 `json:"cap_notified,omitempty"`
	UncheckedPostCheck bool                 `json:"unchecked_post_check,omitempty"`
	QuotaUnreviewed    string               `json:"quota_unreviewed,omitempty"`
	QuotaFollowup      string               `json:"quota_followup,omitempty"`
	QuotaDeferred      bool                 `json:"quota_deferred,omitempty"`
	DecidedHeadSHA     string               `json:"decided_head_sha,omitempty"`
	LoopEscalation     *prePRLoopEscalation `json:"loop_escalation,omitempty"`
	// Automated pre-PR review recovery and bounded runner fixer state (WP-2622, WP-ADR176).
	FixJobID         int64  `json:"fix_job_id,omitempty"`
	FixAttempts      int    `json:"fix_attempts,omitempty"`
	FixAt            int64  `json:"fix_at,omitempty"`
	FixModel         string `json:"fix_model,omitempty"`
	RecoveryAuditID  int64  `json:"recovery_audit_id,omitempty"`
	RecoveryAttempts int    `json:"recovery_attempts,omitempty"`
	RecoveryAt       int64  `json:"recovery_at,omitempty"`
}

// shipFacts says what a ship's two texts need of the agent, set by the code
// that writes each text (WP-1370): Held ends the ship with something for the
// agent to do unless its producer says it is only to be waited out
// (idleHeld), and a Notice is only news unless its producer sets noticeAsks
// (none does today: every notice says what was done instead). The CLI ends the turn by hook when nothing is
// asked, and never when something is; a producer that forgets to say gets
// the safe answer for Held (the agent is asked) and the quiet one for a
// Notice, which the table test over every producer pins. Nil-safe.
type shipFacts struct {
	heldIdle, noticeAsks bool
	holdOnly, capNoOpen  bool
	// noUndecidedRelease prevents reviewAgain from silently releasing a round
	// with undecided findings past heldScreenWait when mandatory review is
	// enforced (structuredRequiresShipReview) or explicitly requested (WP-2834).
	noUndecidedRelease bool
	released           int64
	capBlocking        int
	uncheckedPostCheck int64
}

func (f *shipFacts) idleHeld() {
	if f != nil {
		f.heldIdle = true
	}
}

func (f *shipFacts) heldAsks(held string) bool { return held != "" && (f == nil || !f.heldIdle) }

func (f *shipFacts) noticeAsksAgent(notice string) bool {
	return notice != "" && f != nil && f.noticeAsks
}

// refreshBeforePR stores a newer ship's words on the round's before-PR
// record, so the newest ship's win when Waypoint opens the pull request
// (WP-1370). The title and body are replaced when the ship has them (a new
// body takes its body inputs with it); message and summary follow the
// ship's flags: nil is not given and keeps what the round holds, a given
// empty one clears it. --draft or --ready replaces both flags, --urgent sets
// Urgent and its absence keeps it, and the commit shipped is recorded with
// its time. The branch and base stay as the round was scheduled with them. Best effort: a failure leaves the older words, which
// still open a pull request.
func (s *Service) refreshBeforePR(ctx context.Context, actor *Actor, id int64, fresh beforePR, message, summary *string) {
	err := s.write(ctx, actor, func(t *tx) error {
		old := roundBeforePR(ctx, t, id)
		if old == nil || old.Branch != fresh.Branch {
			return nil
		}
		next := *old
		if strings.TrimSpace(fresh.Title) != "" {
			next.Title = fresh.Title
		}
		if strings.TrimSpace(fresh.Body) != "" {
			next.Body, next.BodyInputs = fresh.Body, fresh.BodyInputs
		}
		if fresh.TokenID != 0 {
			next.TokenID = fresh.TokenID
		}
		if len(fresh.Also) > 0 {
			next.Also = fresh.Also
		}
		if len(fresh.Paths) > 0 {
			next.Paths, next.Domains = fresh.Paths, fresh.Domains
		}
		if fresh.Draft || fresh.Ready {
			next.Draft, next.Ready = fresh.Draft, fresh.Ready
		}
		// --urgent from any ship of the round holds, as nextRoundBeforePR
		// carries it: a later ship that leaves it out doesn't take it back.
		next.Urgent = next.Urgent || fresh.Urgent
		if fresh.PRID != 0 {
			next.PRID = fresh.PRID
		}
		if message != nil {
			next.Message = *message
		}
		if summary != nil {
			next.Summary = *summary
		}
		if fresh.HeadSHA != "" {
			if !sameSHA(fresh.HeadSHA, old.ShippedHeadSHA) && fresh.HeadTime == 0 {
				next.ShippedHeadTime = 0
			}
			next.ShippedHeadSHA = fresh.HeadSHA
			if fresh.HeadTime > 0 {
				next.ShippedHeadTime = fresh.HeadTime
			}
		} else if fresh.HeadTime > next.ShippedHeadTime {
			// A newer commit an older wp didn't name: the SHA recorded
			// before isn't it.
			next.ShippedHeadSHA, next.ShippedHeadTime = "", fresh.HeadTime
		}
		if reflect.DeepEqual(next, *old) {
			return nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return nil
		}
		_, err = t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(raw), id)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "review: refresh a round's pull request words", "round", id, "err", err)
	}
}

// askedBase is the base wp ship named when the branch's latest round was
// scheduled: the wp ship --pr that follows the review doesn't repeat it.
func (s *Service) askedBase(ctx context.Context, actor *Actor, task, head string) string {
	var raw string
	if task != "" {
		i, _, err := s.getIssueFor(ctx, s.db.R, actor, task, RoleViewer, false)
		if err != nil {
			return ""
		}
		if s.db.R.QueryRowContext(ctx, `SELECT before_pr FROM work_log WHERE kind = 'review' AND issue_id = ? AND before_pr != '' ORDER BY id DESC LIMIT 1`, i.ID).Scan(&raw) != nil {
			return ""
		}
	} else {
		if actor == nil || actor.Session == 0 || head == "" {
			return ""
		}
		if s.db.R.QueryRowContext(ctx, `SELECT before_pr FROM work_log WHERE kind = 'review' AND issue_id IS NULL AND session_id = ? AND before_pr != '' AND `+roundBranchSQL("work_log")+` = ? ORDER BY id DESC LIMIT 1`, actor.Session, head).Scan(&raw) != nil {
			return ""
		}
	}
	var b beforePR
	if json.Unmarshal([]byte(raw), &b) != nil || b.Branch != head {
		return ""
	}
	return b.Asked
}

// roundBeforePR is the round's branch when it runs before its pull
// request (nil: after it).
func roundBeforePR(ctx context.Context, q queryer, id int64) *beforePR {
	var raw string
	if q.QueryRowContext(ctx, `SELECT before_pr FROM work_log WHERE id = ?`, id).Scan(&raw) != nil || raw == "" {
		return nil
	}
	var b beforePR
	if json.Unmarshal([]byte(raw), &b) != nil || b.Branch == "" {
		return nil
	}
	return &b
}

// heldUrgent is true when the session's newest review of the task was held
// by a wp ship --urgent of this branch: the ship that opens the pull request
// after the review doesn't have to say it again (WP-543). Only a pull
// request not open yet asks, so taking the label off later stays off.
func (s *Service) heldUrgent(ctx context.Context, actor *Actor, task, branch string) bool {
	if actor == nil || actor.Session == 0 {
		return false
	}
	var round int64
	if strings.TrimSpace(task) != "" {
		issueID, err := s.resolveIssueID(ctx, s.db.R, task)
		if err != nil {
			return false
		}
		if s.db.R.QueryRowContext(ctx, `SELECT w.id FROM work_log w JOIN agent_runs r ON r.id = w.run_id
			WHERE w.kind = 'review' AND w.session_id = ? AND w.issue_id = ? AND r.ended_at IS NULL ORDER BY w.id DESC LIMIT 1`, actor.Session, issueID).Scan(&round) != nil {
			return false
		}
	} else {
		if branch == "" {
			return false
		}
		if s.db.R.QueryRowContext(ctx, `SELECT w.id FROM work_log w
			WHERE w.kind = 'review' AND w.session_id = ? AND w.issue_id IS NULL AND w.before_pr != ''
				AND `+roundBranchSQL("w")+` = ? AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
			ORDER BY w.id DESC LIMIT 1`, actor.Session, branch).Scan(&round) != nil {
			return false
		}
	}
	bp := roundBeforePR(ctx, s.db.R, round)
	return bp != nil && bp.Urgent && bp.Branch == branch
}

// recoveryRunning is the round's pre-PR recovery audit while it is queued or
// running, else 0.
func (s *Service) recoveryRunning(ctx context.Context, round int64) (int64, error) {
	bp := roundBeforePR(ctx, s.db.R, round)
	if bp == nil || bp.RecoveryAuditID == 0 {
		return 0, nil
	}
	a, err := s.auditRow(ctx, bp.RecoveryAuditID)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil || (a.Status != AuditQueued && a.Status != AuditRunning) {
		return 0, err
	}
	return a.ID, nil
}

// fixerRunning returns the id of round's queued or running pre-PR fixer job,
// or 0 when none is active (Audit #7034.2).
func (s *Service) fixerRunning(ctx context.Context, round int64) (int64, error) {
	bp := roundBeforePR(ctx, s.db.R, round)
	if bp == nil || bp.FixJobID == 0 {
		return 0, nil
	}
	job, err := s.lookupPrePRFixJob(ctx, bp.FixJobID)
	if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if job == nil || (job.State != "queued" && job.State != "running") {
		return 0, nil
	}
	return job.ID, nil
}

// branchRound is the newest review round before a pull request of the task's
// branch (with no task: of the project's), whichever session or run it was in.
func (s *Service) branchRound(ctx context.Context, issueID, projectID int64, repo, branch string) (id int64, state string, started bool, err error) {
	err = s.db.R.QueryRowContext(ctx, `SELECT w.id, w.state, w.started_at IS NOT NULL FROM work_log w
		WHERE w.kind = 'review' AND w.before_pr != '' AND `+roundBranchSQL("w")+` = ?
			AND (? = '' OR json_extract(w.before_pr, '$.repo') = ? COLLATE NOCASE)
			AND (w.issue_id = ? OR (? = 0 AND w.issue_id IS NULL AND w.project_id = ?))
		ORDER BY w.id DESC LIMIT 1`, branch, repo, repo, issueID, issueID, projectID).Scan(&id, &state, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	return id, state, started, err
}

// unreviewedRound says why the branch's newest pre-PR round has no review a
// pull request may open on yet: "" when it doesn't say so.
func (s *Service) unreviewedRound(ctx context.Context, issueID, projectID int64, repo, branch string) (string, error) {
	id, state, started, err := s.branchRound(ctx, issueID, projectID, repo, branch)
	if err != nil || id == 0 {
		return "", err
	}
	audit, err := s.recoveryRunning(ctx, id)
	if err != nil {
		return "", err
	}
	if audit != 0 {
		return fmt.Sprintf("its recovery audit #%d is still going", audit), nil
	}
	fixJob, err := s.fixerRunning(ctx, id)
	if err != nil {
		return "", err
	}
	if fixJob != 0 {
		return fmt.Sprintf("its pre-PR review fixer (job #%d) is still running", fixJob), nil
	}
	bp := roundBeforePR(ctx, s.db.R, id)
	if (bp != nil && bp.ShipStop != "") || (state == RoundFailed && !started) {
		return "its pre-PR adversarial review did not settle", nil
	}
	return "", nil
}

// liftEscalationHold takes off the hold Waypoint put on the task when it
// escalated the branch's pre-PR review, when a live session with an online
// review runner runs wp ship of that branch again as the escalation asks: held,
// the task couldn't be taken for the review. Any other hold stays (Audit #7034.5).
func (s *Service) liftEscalationHold(ctx context.Context, actor *Actor, task, repo, branch string) error {
	if task == "" || actor == nil || actor.Session == 0 {
		return nil
	}
	issueID, err := s.resolveIssueID(ctx, s.db.R, task)
	if missingOrDenied(err) {
		return nil
	}
	if err != nil {
		return err
	}
	round, _, _, err := s.branchRound(ctx, issueID, 0, repo, branch)
	if err != nil || round == 0 {
		return err
	}
	bp := roundBeforePR(ctx, s.db.R, round)
	if bp == nil || bp.ShipStop == "" {
		return nil
	}
	note := strings.TrimSpace(holdEscalatedNote + bp.ShipStop)
	var held bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM issues WHERE id = ? AND hold_by IS NULL AND hold_agent = '' AND hold_note = ?)`, issueID, note).Scan(&held); err != nil || !held {
		return err
	}
	return s.write(ctx, actor, func(t *tx) error {
		i, _, err := s.getIssueFor(ctx, t, actor, task, RoleEditor, false)
		if missingOrDenied(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE issues SET `+holdCleared+`, updated_at = ? WHERE id = ? AND hold_by IS NULL AND hold_agent = '' AND hold_note = ?`, s.nowMS(), i.ID, note); err != nil {
			return err
		}
		t.emit(&Event{Kind: EvIssueUpdated, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key, Field: "hold", Old: note, New: "lifted"})
		return nil
	})
}

// Ship intents: what wp ship says about the task's adversarial review
// before its pull request (WP-688, WP-ADR60).
const (
	ShipAuto   = "auto"
	ShipReview = "review"
	ShipPR     = "pr"
	ShipSkip   = "skip"
)

// reviewGate is the task's (or branch's, WP-2158) run that autopilot reviews
// before its pull request, or why it can't (no).
type reviewGate struct {
	x            *AgentSession
	run, issueID int64
	pid          int64
	taskPID      int64
	key          string
	branch       string
	lim          AutopilotLimits
	no           string
	wanted       bool
	byWaypoint   bool
}

// label names what the gate reviews in messages and logs: the task key when
// one is named, else the branch name.
func (g *reviewGate) label() string {
	if g.key != "" {
		return g.key
	}
	return g.branch
}

// userID is the person whose session the gate is for, 0 with no session.
func (g *reviewGate) userID() int64 {
	if g.x == nil {
		return 0
	}
	return g.x.userID
}

// gateFor finds the run a ship's review belongs to. The gate holds only
// what autopilot can see through: an agent session of the person's (not a
// task session) with reviews on in its project, a runner on its
// machine that types reviews, and the task's run open in it. take: with no
// run open (the claim lapsed, the run was released or ended, or the task
// was never taken here), the session takes the task again, as wp ship's
// finish would a moment later, so its review still comes before the pull
// request (WP-803). Without take, no run open is a no. asked: the ship asked
// for the review (wp ship --review), so the review setting doesn't decide.
func (s *Service) gateFor(ctx context.Context, actor *Actor, task string, take, asked bool) (*reviewGate, error) {
	return s.gateForBranch(ctx, actor, 0, task, "", "", take, asked)
}

// gateForBranch is gateFor that also allows taskless pre-PR reviews when
// projectID and branch are supplied (WP-2158).
func (s *Service) gateForBranch(ctx context.Context, actor *Actor, projectID int64, task, repo, branch string, take, asked bool) (*reviewGate, error) {
	g := &reviewGate{branch: strings.TrimSpace(branch)}
	task = strings.TrimSpace(task)
	if actor == nil || actor.User == nil {
		g.no = "this isn't an agent session"
		return g, nil
	}
	if actor.Session == 0 {
		if actor.SessionErr == "" {
			g.no = "this isn't an agent session"
			return g, nil
		}
		if task == "" && (projectID == 0 || g.branch == "") {
			g.no = "no task is named or held"
			return g, nil
		}
		if task != "" {
			id, err := s.resolveIssueID(ctx, s.db.R, task)
			if err != nil {
				g.no = task + " isn't a task here"
				return g, nil //nolint:nilerr // a task it can't name has no round
			}
			g.issueID = id
			if err := s.db.R.QueryRowContext(ctx, `SELECT i.project_id, pj.key || '-' || i.number FROM issues i JOIN projects pj ON pj.id = i.project_id WHERE i.id = ?`,
				g.issueID).Scan(&g.taskPID, &g.key); err != nil {
				return nil, err
			}
			g.pid = g.taskPID
		} else {
			g.taskPID = projectID
			g.pid = projectID
		}
		_, lim, err := s.autopilotFor(ctx, s.db.R, actor.User.ID, g.pid)
		if err != nil {
			return nil, err
		}
		g.lim = lim
		if !asked && !valueOf(lim.Review) {
			g.no = "your reviews before pull requests are off here"
			return g, nil
		}
		g.wanted = true
		g.no = actor.SessionErr
		return g, nil
	}
	if task == "" && (projectID == 0 || g.branch == "") {
		g.no = "no task is named or held"
		return g, nil
	}
	x, err := scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, actor.Session), s.nowMS())
	if errors.Is(err, sql.ErrNoRows) {
		g.no = "this isn't an agent session"
		return g, nil
	}
	if err != nil {
		return nil, err
	}
	switch {
	case x.Kind == SessionTask:
		g.no = "a task session isn't reviewed by autopilot"
	case x.EndedAt != nil:
		g.no = "this session has ended"
	case x.userID != actor.User.ID:
		g.no = "this session isn't yours"
	}
	if g.no != "" {
		return g, nil
	}
	g.x = x
	if task != "" {
		if g.issueID, err = s.resolveIssueID(ctx, s.db.R, task); err != nil {
			g.no = task + " isn't a task here"
			return g, nil //nolint:nilerr // a task it can't name has no round
		}
		if err := s.db.R.QueryRowContext(ctx, `SELECT i.project_id, pj.key || '-' || i.number FROM issues i JOIN projects pj ON pj.id = i.project_id WHERE i.id = ?`,
			g.issueID).Scan(&g.taskPID, &g.key); err != nil {
			return nil, err
		}
		g.pid = g.taskPID
		if x.projectID.Valid {
			g.pid = x.projectID.Int64
		}
	} else {
		g.taskPID = projectID
		g.pid = projectID
	}
	_, lim, err := s.autopilotFor(ctx, s.db.R, x.userID, g.pid)
	if err != nil {
		return nil, err
	}
	g.lim = lim
	if !asked && !valueOf(lim.Review) {
		g.no = "your reviews before pull requests are off here"
		return g, nil
	}
	g.wanted = true
	if cliPolledSession(x) {
		if !s.hasOnlineAuditRunner(ctx, x.userID) {
			g.no = "no audit runner is online to review this change"
			return g, nil
		}
	} else if r := s.runnerOnMachine(ctx, x.userID, x.Machine); r == nil || !r.Online || !slices.Contains(r.Features, FeatureAutopilot) || !slices.Contains(r.Features, FeatureAutopilotReview) {
		g.no = "no runner online on this machine types reviews"
		return g, nil
	}
	if g.issueID == 0 {
		return g, nil
	}
	if g.run, err = s.openRunIn(ctx, s.db.R, x.ID, g.issueID); err != nil || g.run != 0 {
		return g, err
	}
	if !take {
		g.no = g.key + " isn't under way in this session (wp next takes it)"
		return g, nil
	}
	// Audit #7034.5: lift Waypoint's own escalation hold only after verifying
	// the session is live, review is enabled, a review runner is online, and
	// no other session holds the task, right before retaking it for a review.
	if g.branch != "" && actor.AgentName() != "" && s.heldElsewhere(ctx, actor, g.issueID, actor.AgentName()) == "" {
		if err := s.liftEscalationHold(ctx, actor, g.key, repo, g.branch); err != nil {
			return nil, err
		}
	}
	if g.no, err = s.retakeForReview(ctx, actor, g); err != nil || g.no != "" {
		return g, err
	}
	if g.run, err = s.openRunIn(ctx, s.db.R, x.ID, g.issueID); err == nil && g.run == 0 {
		g.no = g.key + " isn't under way in this session (wp next takes it)"
	}
	return g, err
}

// hasOnlineAuditRunner reports whether userID has any online runner capable
// of running an adversarial review audit (FeatureAudit, which runnerCanTake
// requires for JobAudit), without requiring tmux prompt-typing on the
// session's local machine (WP-2021).
func (s *Service) hasOnlineAuditRunner(ctx context.Context, userID int64) bool {
	runners, err := s.ownerRunners(ctx, userID)
	if err != nil {
		return false
	}
	for _, r := range runners {
		if r.Online && slices.Contains(r.Features, FeatureAudit) {
			return true
		}
	}
	return false
}

// skipReviewStep is why a step stands down for wp ship --skip-review.
const skipReviewStep = "the agent skipped the review with wp ship --skip-review"

// skipRoundsElsewhere marks skipped the task's review rounds still pending
// in the person's sessions (except: the round this ship already handled, 0
// for none), and stands their steps down. A wp ship --skip-review
// from a session that doesn't hold the task (another session shipping for
// a held one, a person's terminal) skips the task's review wherever it
// waits. Without this the round waited on in its own session until
// something else ended it, and its record named that instead: a /clear
// read as "you cleared the session" though the review had been skipped.
// The notice says when a skipped round's audit goes on (key names the task).
// A failed write is logged, not returned: the pull request the agent asked
// for opens either way.
func (s *Service) skipRoundsElsewhere(ctx context.Context, actor *Actor, issueID, projectID, except int64, key, repo, branch, reason string) string {
	if (issueID == 0 && (projectID == 0 || repo == "" || branch == "")) || actor.ID() == 0 {
		return ""
	}
	label := kernel.FirstNonEmpty(key, branch)
	why := "the agent skipped it: " + strings.TrimSpace(reason)
	var skipped []int64
	err := s.write(ctx, actor, func(t *tx) error {
		skipped = skipped[:0]
		var rows *sql.Rows
		var err error
		if issueID != 0 {
			rows, err = t.QueryContext(ctx, `SELECT w.id, w.session_id, coalesce(w.project_id, 0) FROM work_log w JOIN agent_sessions x ON x.id = w.session_id
				WHERE w.kind = 'review' AND w.issue_id = ? AND w.state = ? AND w.id != ? AND x.user_id = ? ORDER BY w.id`,
				issueID, RoundPending, except, actor.ID())
		} else {
			rows, err = t.QueryContext(ctx, `SELECT w.id, w.session_id, coalesce(w.project_id, 0) FROM work_log w JOIN agent_sessions x ON x.id = w.session_id
				WHERE w.kind = 'review' AND w.issue_id IS NULL AND w.project_id = ? AND w.before_pr != ''
					AND json_valid(w.before_pr) AND json_extract(w.before_pr, '$.repo') = ? COLLATE NOCASE AND json_extract(w.before_pr, '$.branch') = ?
					AND w.state = ? AND w.id != ? AND x.user_id = ? ORDER BY w.id`,
				projectID, repo, branch, RoundPending, except, actor.ID())
		}
		if err != nil {
			return err
		}
		type pending struct{ round, session, proj int64 }
		var list []pending
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.round, &p.session, &p.proj); err != nil {
				rows.Close()
				return err
			}
			list = append(list, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, p := range list {
			moved, err := s.setRound(ctx, t, p.round, []string{RoundPending}, RoundSkipped, why)
			if err != nil {
				return err
			}
			if !moved {
				continue
			}
			if err := s.stopRoundStep(ctx, t, p.session, p.round, skipReviewStep); err != nil {
				return err
			}
			pid := p.proj
			if pid == 0 {
				pid = projectID
			}
			if err := s.recordAgentSkip(ctx, t, issueID, pid, p.round); err != nil {
				return err
			}
			skipped = append(skipped, p.round)
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "review skip: other sessions' rounds not skipped", "task", label, "err", err)
		return ""
	}
	for _, id := range skipped {
		if s.roundAuditLives(ctx, id) {
			return "The other model's audit for " + label + "'s review goes on without the round: its findings go to the pull request, and a high or critical one holds the merge until it's fixed or dismissed."
		}
	}
	return ""
}

// recordAgentSkip records in triage that the agent skipped the round's
// review: its triage row, which had said review, now says skip; a round
// scheduled with no assessment gets one, with the branch its wp ship
// named and no facts about the change (this ship's are another session's).
func (s *Service) recordAgentSkip(ctx context.Context, t *tx, issueID, projectID, round int64) error {
	res, err := t.ExecContext(ctx, `UPDATE review_triage SET action = ?, why = ? WHERE round_id = ?`, triageSkip, triageWhyAgentSkip, round)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	tr := triageRow{issueID: issueID, projectID: projectID, features: triageFeatures(nil), at: s.nowMS()}
	if tr.projectID == 0 && issueID != 0 {
		if err := t.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&tr.projectID); err != nil {
			return err
		}
	}
	if tr.projectID == 0 {
		if err := t.QueryRowContext(ctx, `SELECT coalesce(project_id, 0) FROM work_log WHERE id = ?`, round).Scan(&tr.projectID); err != nil {
			return err
		}
	}
	if bp := roundBeforePR(ctx, t, round); bp != nil {
		tr.repo, tr.head, tr.base = bp.Repo, bp.Branch, bp.Base
	}
	tr.decision = decideTriage(tr.features, "", ShipSkip, 0)
	return tr.insert(ctx, t, round)
}

// openRunIn is the task's run open in the session (0: none).
func (s *Service) openRunIn(ctx context.Context, q queryer, session, issueID int64) (int64, error) {
	var run int64
	err := q.QueryRowContext(ctx, `SELECT id FROM agent_runs WHERE session_id = ? AND issue_id = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`,
		session, issueID).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return run, err
}

// retakeForReview takes the task in the session again for its review
// before the pull request, as wp next KEY would; wp ship's finish takes it
// anyway once the pull request is open. It says why it couldn't ("":
// taken). Another live session holding the task keeps it.
func (s *Service) retakeForReview(ctx context.Context, actor *Actor, g *reviewGate) (string, error) {
	id := actor.AgentName()
	if id == "" {
		return g.key + " isn't under way in this session (wp next takes it)", nil
	}
	if where := s.heldElsewhere(ctx, actor, g.issueID, id); where != "" {
		return g.key + " is under way elsewhere: " + where, nil
	}
	err := s.claimIssue(ctx, actor, g.issueID, id, true)
	switch {
	case errors.Is(err, errAlreadyClaimed):
		return g.key + " was just taken by another agent", nil
	case IsInvalid(err) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden):
		return "this session can't take it again: " + err.Error(), nil
	case err != nil:
		s.log.WarnContext(ctx, "review gate: taking the task again failed", "task", g.key, "err", err)
		return "taking it again in this session failed: " + err.Error(), nil
	}
	return "", nil
}

// ReviewsFirst says whether wp ship can schedule the task's adversarial
// review in this session, before its pull request (WP-770).
func (s *Service) ReviewsFirst(ctx context.Context, actor *Actor, task string) bool {
	g, err := s.gateFor(ctx, actor, task, false, false)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read reviews first", "task", task, "err", err)
		}
		return false
	}
	return g.no == ""
}

// reviewFirst decides what wp ship's intent (in.Review) does about the
// task's adversarial review as its pull request is about to open, or, when
// existingPR != 0, is already open. open: go on with the pull request; else held
// is what to tell the agent, the branch pushed and no pull request opened.
// notice goes before either: what happened that the intent didn't say, and
// how to get the other thing.
//
// An agent's ship opens nothing while the branch's review loop stands at a
// failsafe cap with critical or high findings (capHold): asked before a skip,
// which would end the round, and after the rest, for a ship that goes on
// because nothing here can review it.
func (s *Service) reviewFirst(ctx context.Context, actor *Actor, p *Project, in OpenPRInput, repo, head, base string, existingPR int64) (open bool, held, notice string, err error) {
	capped := func() (bool, error) {
		if existingPR != 0 || in.byWaypoint || !agentShip(actor) || actor.User == nil {
			return false, nil
		}
		msg, err := s.capHold(ctx, actor, p, kernel.FirstNonEmpty(in.For, in.Issue), repo, head)
		if err != nil || msg == "" {
			return false, err
		}
		open, held = false, msg
		in.facts.idleHeld()
		return true, nil
	}
	if in.Review == ShipSkip && strings.TrimSpace(in.Reason) != "" {
		if stop, err := capped(); err != nil || stop {
			return false, held, "", err
		}
	}
	if open, held, notice, err = s.reviewFirstIntent(ctx, actor, p, in, repo, head, base, existingPR); err != nil || !open {
		return open, held, notice, err
	}
	if stop, err := capped(); err != nil || stop {
		return false, held, "", err
	}
	return open, held, notice, nil
}

// reviewFirstIntent is reviewFirst without the cap's hold.
func (s *Service) reviewFirstIntent(ctx context.Context, actor *Actor, p *Project, in OpenPRInput, repo, head, base string, existingPR int64) (open bool, held, notice string, err error) {
	existing := existingPR != 0
	intent := kernel.FirstNonEmpty(in.Review, ShipAuto)
	if intent == ShipPR {
		intent = ShipAuto
	}
	switch intent {
	case ShipAuto, ShipReview:
		if existing && intent != ShipReview {
			return true, "", "", nil
		}
	case ShipSkip:
		if strings.TrimSpace(in.Reason) == "" {
			return false, "", "", invalid("say why the review is skipped")
		}
	default:
		return false, "", "", invalid("review must be auto, review, pr or skip")
	}
	if in.byWaypoint && in.roundID != 0 && intent == ShipAuto {
		openRun, rerr := roundRunOpen(ctx, s.db.R, in.roundID)
		if rerr != nil {
			return false, "", "", rerr
		}
		if !openRun {
			r, rerr := roundByID(ctx, s.db.R, in.roundID)
			if rerr != nil {
				return false, "", "", rerr
			}
			if r != nil {
				var nextRound int64
				if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(next_round_id, 0) FROM review_again_decisions WHERE round_id = ? AND next_round_id IS NOT NULL ORDER BY id DESC LIMIT 1`, r.id).Scan(&nextRound); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return false, "", "", err
				}
				if nextRound != 0 {
					return false, fmt.Sprintf("Pushed %s. Review round #%d already carries %s before its pull request.", head, nextRound, r.label()), "", nil
				}
				var sx *AgentSession
				if r.sessionID.Valid && r.sessionID.Int64 != 0 {
					sx, _ = scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, r.sessionID.Int64), s.nowMS())
				}
				taskPID := p.ID
				if r.issueID != 0 {
					var ipid int64
					if s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, r.issueID).Scan(&ipid) == nil && ipid != 0 {
						taskPID = ipid
					}
				}
				g := &reviewGate{x: sx, pid: p.ID, taskPID: taskPID, issueID: r.issueID, key: r.key, branch: head, run: r.runID.Int64, byWaypoint: true}
				if actor.User != nil {
					_, g.lim, rerr = s.autopilotFor(ctx, s.db.R, actor.User.ID, p.ID)
					if rerr != nil {
						return false, "", "", rerr
					}
				}
				asked, stacked := strings.TrimSpace(in.Base), ""
				if asked == "" && slices.ContainsFunc(in.StackedOn, func(b string) bool { return strings.TrimSpace(b) == base }) {
					stacked = base
				}
				bp := beforePR{Project: p.Key, Repo: repo, Branch: head, Base: base, Asked: asked, Stacked: stacked, Title: in.Title, Also: in.Also, Body: in.Body, BodyInputs: in.BodyInputs, TokenID: actor.TokenID, Message: deref(in.Message), Summary: deref(in.Summary), Draft: in.Draft, Ready: in.Ready, Urgent: in.Urgent && !existing, AllowDuplicate: in.AllowDuplicate, PRID: existingPR, HeadTime: in.HeadTime, HeadSHA: in.HeadSHA, facts: in.facts}
				if roundDecidable(r.state, r.startedAt.Valid) {
					held, n, aerr := s.reviewAgain(ctx, actor, g, bp, r.id, r.id, head)
					if aerr != nil || held != "" {
						return false, held, n, aerr
					}
					return true, "", n, nil
				}
				return true, "", "", nil
			}
		}
	}
	g, err := s.gateForBranch(ctx, actor, p.ID, kernel.FirstNonEmpty(in.For, in.Issue), repo, head, intent != ShipSkip, intent == ShipReview)
	if err != nil {
		return false, "", "", err
	}
	g.byWaypoint = in.byWaypoint
	if g.no != "" {
		switch {
		case intent == ShipSkip:
			issueID := g.issueID
			if issueID == 0 && kernel.FirstNonEmpty(in.For, in.Issue) != "" {
				var rerr error
				if issueID, rerr = s.resolveIssueID(ctx, s.db.R, kernel.FirstNonEmpty(in.For, in.Issue)); readFault(rerr) && !missingOrDenied(rerr) {
					s.log.WarnContext(ctx, "skip review: find the task whose waiting rounds end", "err", rerr)
				}
			}
			if in.noSweep {
				return true, "", "", nil
			}
			return true, "", s.skipRoundsElsewhere(ctx, actor, issueID, p.ID, 0, kernel.FirstNonEmpty(in.For, in.Issue), repo, head, in.Reason), nil
		case in.requireReview && !in.byWaypoint:
			return false, "", "", invalid("Cannot schedule mandatory adversarial review: %s", g.no)
		case intent == ShipReview && existing:
			return true, "", "No adversarial review can be scheduled here: " + g.no + "; the pull request stays open.", nil
		case intent == ShipReview:
			return true, "", "No adversarial review can be scheduled here: " + g.no + ", so the pull request opens without it.", nil
		case g.wanted && g.issueID != 0 && s.ownReviewed(ctx, g, in.HeadTime):
			return true, "", "", nil
		case g.wanted && intent == ShipAuto && !in.byWaypoint:
			why, err := s.unreviewedRound(ctx, g.issueID, g.pid, repo, head)
			if err != nil {
				return false, "", "", err
			}
			if why != "" {
				in.facts.idleHeld()
				return false, fmt.Sprintf("No pull request yet: %s, and this session can't ask for another review: %s. The branch stays pushed. To open it without a review: `wp ship --skip-review WHY`.", why, g.no), "", nil
			}
			return true, "", s.noteUnreviewed(ctx, actor, g), nil
		case g.wanted:
			return true, "", s.noteUnreviewed(ctx, actor, g), nil
		}
		return true, "", "", nil
	}
	var id, ended int64
	var state string
	var started, hasBeforePR bool
	id, state, ended, started, hasBeforePR, err = s.roundOfShip(ctx, s.db.R, g.x.ID, g.issueID, g.run, head)
	seen, e := s.latestRoundID(ctx, s.db.R, g)
	if e != nil {
		return false, "", "", e
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, "", "", err
	}
	// A post-PR review round (before_pr == '') is not a pre-PR review of this
	// branch: againLoopOf returns nil for it, so reviewAgain would return empty
	// held and let OpenPullRequest open unreviewed. Ignore it when mandatory
	// review is enforced or explicitly requested, while keeping seen for CAS so
	// a real pre-PR review round is scheduled (WP-2834).
	if (in.requireReview || intent == ShipReview) && id != 0 && !hasBeforePR {
		id, state, ended, started = 0, "", 0, false
	}
	asked, stacked := strings.TrimSpace(in.Base), ""
	if asked == "" && slices.ContainsFunc(in.StackedOn, func(b string) bool { return strings.TrimSpace(b) == base }) {
		stacked = base
	}
	var bpPaths, bpDomains []string
	if in.Change != nil {
		tf := triageFeatures(in.Change)
		bpPaths = tf.Paths
		bpDomains = tf.Domains
	}
	bp := beforePR{Project: p.Key, Repo: repo, Branch: head, Base: base, Asked: asked, Stacked: stacked, Title: in.Title, Also: in.Also, Body: in.Body, BodyInputs: in.BodyInputs, TokenID: actor.TokenID, Message: deref(in.Message), Summary: deref(in.Summary), Draft: in.Draft, Ready: in.Ready, Urgent: in.Urgent && !existing, AllowDuplicate: in.AllowDuplicate, PRID: existingPR, HeadTime: in.HeadTime, HeadSHA: in.HeadSHA, Paths: bpPaths, Domains: bpDomains}
	s.carryDeferredBeforePR(ctx, &bp, existing, g.issueID)
	wait := fmt.Sprintf("Pushed %s. Waypoint reviews %s before its pull request and opens the pull request itself when the review leaves nothing for you to do; findings that need you come to this session. Nothing more to run: end your turn.", head, g.label())
	if existing {
		wait = fmt.Sprintf("Pushed %s. Waypoint reviews %s, and its open pull request doesn't merge before the review ends; findings that need you come to this session. Nothing more to run: end your turn.", head, g.label())
	}
	var assessed *triageRow
	if in.requireReview || intent == ShipReview {
		if in.facts == nil {
			in.facts = &shipFacts{}
		}
		in.facts.noUndecidedRelease = true
	}
	bp.facts = in.facts
	waitHeld := func() string { bp.facts.idleHeld(); return wait }
	assess := func() *triageRow {
		if assessed == nil {
			assessed = s.assessChange(ctx, actor, g, p.ID, in, repo, head, base, intent)
		}
		return assessed
	}
	scheduled := false
	scheduleFor := func(why string, replace int64, skip string) error {
		retire := int64(0)
		if replace == 0 && skip == "" && id != 0 && state != RoundPending && state != RoundRunning {
			retire = id
		}
		err := s.scheduleRoundWith(ctx, actor, g, bp, seen, replace, retire, why, skip, assess())
		scheduled = scheduled || err == nil
		return err
	}
	schedule := func(replace int64, skip string) error {
		return scheduleFor(roundReplaced, replace, skip)
	}
	startOver := func() (string, error) {
		if err := scheduleFor(roundRestarted, id, ""); err != nil {
			return "", err
		}
		state = ""
		return "More was committed since " + g.label() + "'s adversarial review was asked for, so it starts over on what is pushed now.", nil
	}
	skipRound := func(why, triageWhy, stepWhy string) (string, error) {
		switch state {
		case "":
			tr := *assess()
			tr.decision.Action, tr.decision.Why = triageSkip, triageWhy
			return "", s.scheduleRound(ctx, actor, g, bp, seen, 0, "", why, &tr)
		case RoundPending, RoundRunning:
			var moved bool
			err := s.write(ctx, actor, func(t *tx) error {
				var err error
				moved, err = s.setRound(ctx, t, id, []string{RoundPending, RoundRunning}, RoundSkipped, why)
				if err != nil || !moved {
					return err
				}
				if !in.byWaypoint {
					if err := s.stopRoundStep(ctx, t, g.x.ID, id, stepWhy); err != nil {
						return err
					}
				} else if g.x != nil {
					// When Waypoint releases a held round (shipRound), leave due/waiting
					// steps intact until CreatePR succeeds so transient forge errors can
					// retry from advanceStep, but immediately cancel any queued compact
					// job and stop any StepStarting review job so it cannot type a prompt
					// for a round just marked Skipped (WP-2258).
					if err := s.stopReviewCompact(ctx, t, g.x.ID, id); err != nil {
						return err
					}
					var starting bool
					if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM autopilot_steps WHERE session_id = ? AND review_id = ? AND state = ?)`,
						g.x.ID, id, StepStarting).Scan(&starting); err != nil {
						return err
					}
					if starting {
						if err := s.stopStep(ctx, t, g.x.ID, "shipped", stepWhy); err != nil {
							return err
						}
					}
				}
				res, err := t.ExecContext(ctx, `UPDATE review_triage SET action = ?, why = ? WHERE round_id = ?`, triageSkip, triageWhy, id)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					return nil
				}
				tr := *assess()
				tr.decision.Action, tr.decision.Why = triageSkip, triageWhy
				return tr.insert(ctx, t, id)
			})
			if err == nil && moved && s.roundAuditLives(ctx, id) {
				return "The other model's audit for " + g.label() + "'s review goes on without the round: its findings go to the pull request, and a high or critical one holds the merge until it's fixed or dismissed.", nil
			}
			return "", err
		}
		return "", nil
	}
	switch intent {
	case ShipSkip:
		skipWhy := "the agent skipped it: " + strings.TrimSpace(in.Reason)
		if in.byWaypoint {
			skipWhy = "Waypoint opened the pull request without it: " + strings.TrimSpace(in.Reason)
		}
		notice, err = skipRound(skipWhy, triageWhyAgentSkip, skipReviewStep)
		if err == nil && roundDecidable(state, started) && state != RoundRunning {
			s.noteUnscored(ctx, actor, g, id, in.Reason, in.byWaypoint)
		}
		if err == nil && !in.noSweep {
			notice = strings.TrimSpace(notice + " " + s.skipRoundsElsewhere(ctx, actor, g.issueID, g.taskPID, id, g.key, repo, head, in.Reason))
		}
		return err == nil, "", notice, err
	case ShipAuto:
		reasked := false
		// Audit #7034.2: guard active recovery audits and pre-PR fixers on both
		// this session's round and the branch's newest round (another session
		// may have started it) so no competing review or unreviewed PR opens.
		checkIDs := []int64{}
		if id != 0 {
			checkIDs = append(checkIDs, id)
		}
		if brID, _, _, berr := s.branchRound(ctx, g.issueID, g.pid, repo, head); berr != nil {
			return false, "", "", berr
		} else if brID != 0 && brID != id {
			checkIDs = append(checkIDs, brID)
		}
		for _, rid := range checkIDs {
			audit, err := s.recoveryRunning(ctx, rid)
			if err != nil {
				return false, "", "", err
			}
			if audit != 0 {
				if !in.byWaypoint && rid == id {
					s.refreshBeforePR(ctx, actor, id, bp, in.Message, in.Summary)
				}
				bp.facts.idleHeld()
				return false, fmt.Sprintf("Pushed %s. Waypoint's recovery audit #%d of %s's adversarial review is still going, and Waypoint opens the pull request itself when it leaves nothing for you to do. Nothing more to run: end your turn.", head, audit, g.label()), "", nil
			}
			fixJob, err := s.fixerRunning(ctx, rid)
			if err != nil {
				return false, "", "", err
			}
			if fixJob != 0 {
				bp.facts.idleHeld()
				return false, fmt.Sprintf("Pushed %s. Waypoint's pre-PR review fixer (job #%d) is still working on %s's findings, and Waypoint opens the pull request itself once it settles. Nothing more to run: end your turn.", head, fixJob, g.label()), "", nil
			}
		}
		if state == RoundSkipped {
			// Audit #7034.2: only an explicit --skip-review ("the agent skipped
			// it: ...") may bypass review; system skips (endOf, triage rules,
			// quota deferrals) re-enter review cleanly.
			byRule, err := s.skippedByRule(ctx, id)
			if err != nil {
				return false, "", "", err
			}
			deferred, err := s.quotaDeferredRound(ctx, id)
			if err != nil {
				return false, "", "", err
			}
			var skipReason string
			if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(reason, '') FROM work_log WHERE id = ?`, id).Scan(&skipReason); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, "", "", err
			}
			if byRule || deferred || !strings.HasPrefix(skipReason, "the agent skipped it:") {
				state = ""
			}
		}
		if (state == RoundPending || state == RoundRunning || state == RoundDone) && id != 0 && !in.byWaypoint {
			s.refreshBeforePR(ctx, actor, id, bp, in.Message, in.Summary)
		}
		var againNotice string
		if roundDecidable(state, started) {
			held, n, err := s.reviewAgain(ctx, actor, g, bp, id, seen, head)
			if err != nil || held != "" {
				return false, held, n, err
			}
			againNotice = n
		}
		if state == RoundInterrupted {
			again, err := askAgainAfterInterruptFor(ctx, s.db.R, g.x.ID, g.issueID, head)
			if err != nil {
				return false, "", "", err
			}
			if !again {
				// Audit #7034.2 (WP:R-677): never open an unreviewed PR once
				// reviewInterruptsMax is reached; keep the branch pushed and
				// ask the caller to run --review or an explicit --skip-review.
				bp.facts.idleHeld()
				return false, fmt.Sprintf("No pull request yet: %s's adversarial review was interrupted %d times before it reported, so Waypoint did not open an unreviewed pull request. The branch stays pushed; run `wp ship --review` to review it again, or `wp ship --skip-review WHY` to open without a review.", g.label(), reviewInterruptsMax), "", nil
			}
			state, reasked = "", true
		}
		// A round that failed without ever starting was never reviewed: a new
		// round reviews it, never an unreviewed pull request (WP:R-677).
		neverRan := state == RoundFailed && !roundDecidable(state, started)
		if neverRan {
			state = ""
		}
		if state != "" && state != RoundPending {
			return true, "", againNotice, nil
		}
		var own ownReview
		if g.issueID != 0 {
			own, err = s.ownReviewFor(ctx, g)
			if err != nil {
				return false, "", "", err
			}
		}
		ownStale := own.id != 0 && !own.covers(in.HeadTime)
		if own.id != 0 && !ownStale && (state == RoundPending || assess().decision.Action != triageSkip) {
			ready, err := s.roundAuditReady(ctx, id)
			if err != nil {
				return false, "", "", err
			}
			if !ready {
				var pending int64
				if state == RoundPending {
					pending = id
				}
				round, err := s.ownReviewRound(ctx, actor, g, bp, seen, pending, own, assess())
				if err != nil {
					return false, "", "", err
				}
				held, n, err := s.reviewAgain(ctx, actor, g, bp, round, round, head)
				if err != nil || held != "" {
					return false, held, n, err
				}
				return true, "", n, nil
			}
		}
		var auditNotice string
		if state == RoundPending {
			if behind, err := s.roundBehind(ctx, id, in.HeadTime, in.HeadSHA); err != nil {
				return false, "", "", err
			} else if behind {
				n, err := startOver()
				if err != nil {
					return false, "", "", err
				}
				return false, waitHeld(), n, nil
			}
		}
		if state == RoundPending {
			done, n, err := s.shipAudited(ctx, actor, g, id)
			if err != nil {
				return false, "", "", err
			}
			if done {
				held, againNote, err := s.reviewAgain(ctx, actor, g, bp, id, seen, head)
				if err != nil || held != "" {
					return false, held, againNote, err
				}
				return true, "", joinNotes(n, againNote), nil
			}
			auditNotice = n
			if err := s.noteRoundHead(ctx, id, in.HeadTime, in.HeadSHA); err != nil {
				return false, "", "", err
			}
		}
		if state == "" {
			if tr := assess(); tr.decision.Action == triageSkip {
				if err := schedule(0, tr.roundReason()); err != nil {
					return false, "", "", err
				}
				return true, "", tr.notice(), nil
			}
			// When the session itself is the configured reviewer (review_model=session)
			// and a usage limit holds the session for longer than maxReviewQuotaWait
			// (or Claude quota is nearing exhaustion on a Claude session), NEVER open
			// an unreviewed unarmed PR (WP-2393):
			//   1. If another competent non-Claude model can run right now, hold and
			//      schedule the round so planReview routes the adversarial review there.
			//   2. Otherwise, keep the branch pushed, file (or reuse) an idempotent
			//      follow-up task held until quota resets, and end the ship cleanly
			//      with no PR opened.
			var quotaRouteNotice string
			if g.lim.reviewModel() == ReviewModelSession && g.x != nil {
				if qWhy, qUntil, qMeter := s.sessionOnlyQuotaBlock(ctx, g, bp.Repo); qWhy != "" {
					bar := reviewFloorBar
					if tr := assess(); tr != nil && tr.features != nil && highStakes(tr.features) != "" {
						bar = trustedAuditBar
					}
					if len(s.competentOffClaudeChain(ctx, g.x.userID, g.pid, bp.Repo, bar)) > 0 {
						quotaRouteNotice = fmt.Sprintf("Claude quota is limited (%s), so Waypoint will route %s's pre-PR adversarial review to another competent non-Claude model before opening the pull request.", qWhy, g.label())
					} else {
						tr := *assess()
						tr.decision.Action, tr.decision.Why = triageSkip, ""
						stopMsg, err := s.deferSessionOnlyForQuota(ctx, actor, g, bp, seen, &tr, qWhy, qUntil, qMeter)
						if err != nil {
							return false, "", "", err
						}
						bp.facts.idleHeld()
						return false, stopMsg, "", nil
					}
				}
			}
			if err := schedule(0, ""); err != nil {
				return false, "", "", err
			}
			if quotaRouteNotice != "" {
				auditNotice = quotaRouteNotice
			}
		}
		if neverRan {
			notice = g.label() + "'s adversarial review never ran, so a new one does and the pull request waits for it."
		} else if reasked {
			notice = g.label() + "'s adversarial review was interrupted before it reported, so it runs again and the pull request waits for it."
		} else if auditNotice != "" {
			notice = auditNotice
		} else if ownStale {
			notice = "The session's own review found nothing and more was committed since, so a review of what it didn't see comes before the pull request."
		}
		return false, waitHeld(), notice, nil
	}
	switch {
	case state == RoundPending:
		if behind, err := s.roundBehind(ctx, id, in.HeadTime, in.HeadSHA); err != nil {
			return false, "", "", err
		} else if behind {
			n, err := startOver()
			if err != nil {
				return false, "", "", err
			}
			return false, waitHeld(), n, nil
		}
		return false, waitHeld(), "", nil
	case state == RoundRunning && !in.Force:
		if cliPolledSession(g.x) && hasBeforePR {
			if id != 0 && !in.byWaypoint {
				s.refreshBeforePR(ctx, actor, id, bp, in.Message, in.Summary)
			}
			held, n, err := s.reviewAgain(ctx, actor, g, bp, id, seen, head)
			if err != nil || held != "" {
				return false, held, n, err
			}
			return true, "", n, nil
		}
		bp.facts.idleHeld()
		return false, fmt.Sprintf("Pushed %s. %s's adversarial review is this one, under way. Nothing more to run: end your turn, and Waypoint opens the pull request itself when it leaves nothing for you to do.", head, g.label()),
			"A review of this change is already under way. To start another after this turn anyway: `wp ship --review --force`.", nil
	case state == RoundRunning:
		notice = "The review under way is replaced: another starts after this turn."
		err = schedule(id, "")
	case state == RoundDone && in.Force:
		notice = "A review already finished on this change; another is scheduled, as asked."
		err = schedule(0, "")
	case state == RoundDone:
		// If the finished round still awaits marks or mark-check resolution,
		// report through reviewAgain instead of abandoning in-flight marks/checks
		// when fixes are committed (WP-2834).
		if hasBeforePR && !in.byWaypoint && id != 0 {
			rIn, rerr := s.roundInOf(ctx, id)
			if rerr != nil {
				return false, "", "", rerr
			}
			awaiting := rIn.Undecided > 0 ||
				rIn.Check == checkQueued || rIn.Check == checkRunning || rIn.Check == checkDisagreed || rIn.Check == checkResolvedFixed ||
				(rIn.Decisions == 0 && rIn.Decided > 0)
			if awaiting {
				s.refreshBeforePR(ctx, actor, id, bp, in.Message, in.Summary)
				held, n, err := s.reviewAgain(ctx, actor, g, bp, id, seen, head)
				if err != nil || held != "" {
					return false, held, n, err
				}
				return true, "", n, nil
			}
		}
		unchanged := in.HeadTime > 0 && (in.HeadTime+1)*1000 <= ended
		if explicitSHA := strings.TrimSpace(in.HeadSHA); explicitSHA != "" && hasBeforePR && id != 0 {
			covered, cerr := s.roundCoveredSHA(ctx, id)
			if cerr != nil {
				return false, "", "", cerr
			}
			if covered != "" {
				unchanged = sameSHA(explicitSHA, covered)
			}
		}
		if unchanged {
			if id != 0 && !in.byWaypoint {
				s.refreshBeforePR(ctx, actor, id, bp, in.Message, in.Summary)
			}
			notice = "A review already finished on this change and nothing was committed since, so the pull request opens now. To review it again anyway: `wp ship --review --force`."
			if existing {
				notice = "A review already finished on this change and nothing was committed since; its pull request is open. To review it again anyway: `wp ship --review --force`."
			} else if held, n, err := s.reviewAgain(ctx, actor, g, bp, id, seen, head); err != nil || held != "" {
				return false, held, n, err
			} else if n != "" {
				notice = joinNotes(notice, n)
			}
			return true, "", notice, nil
		}
		notice = "A review already finished on this change; another is scheduled for what was committed since."
		err = schedule(0, "")
	default:
		err = schedule(0, "")
	}
	if err != nil {
		return false, "", "", err
	}
	return false, waitHeld(), notice, nil
}

// sessionOnlyQuotaBlock reports whether a session-only review
// (review_model=session) cannot run on the session right now because a quota
// limit holds the session's pool for longer than maxReviewQuotaWait, or because
// a Claude session is nearing Claude quota exhaustion (WP-2393). Returns the
// reason, expected clear/reset time, and meter snapshot (empty reason if not
// blocked).
func (s *Service) sessionOnlyQuotaBlock(ctx context.Context, g *reviewGate, repo string) (why string, until time.Time, meter *AutopilotMeter) {
	if g == nil || g.x == nil {
		return "", time.Time{}, nil
	}
	on, lim, err := s.autopilotFor(ctx, s.db.R, g.x.userID, g.pid)
	if err != nil {
		return "", time.Time{}, nil
	}
	pool := sessionQuotaPool(g.x)
	m, err := s.autopilotMeterForPool(ctx, g.x.userID, pool)
	if err != nil {
		return "", time.Time{}, nil
	}
	now := s.now()
	pWhy, recheck := autopilotPaused(m, lim, now)
	var liveStep *stepRow
	if loaded, serr := scanStep(s.db.R.QueryRowContext(ctx, `SELECT `+stepCols+` FROM autopilot_steps WHERE session_id = ? AND state IN (?, ?, ?) ORDER BY id DESC LIMIT 1`,
		g.x.ID, StepDue, StepWaiting, StepStarting)); serr == nil {
		liveStep = loaded
	}
	hold := s.reviewQuotaHold(ctx, liveStep, g.x, on, m, pWhy, recheck)
	if hold.long(now) {
		return hold.why, hold.until, m
	}
	// If the session is on Claude and Claude quota is near exhaustion (even
	// below the 90% pause cap), honor per-repo low-quota protection unless a
	// shorter (<30m) explicit pause already governs the wait.
	if pool == QuotaPoolClaude && hold.why == "" {
		dec := lowQuotaDecision(m, lim, now)
		if dec.Low {
			pid := s.resolveQuotaProjectID(ctx, g.pid, g.issueID, repo)
			if allowed, aerr := s.repoAllowsLowQuotaReviewSkip(ctx, pid, repo); aerr == nil && allowed {
				return dec.Reason, retroHoldUntil(dec, now), m
			}
		}
	}
	return "", time.Time{}, nil
}

// shipAudited is a plain wp ship (or --pr, the same) of a task whose round is
// still pending while its audit is done (WP-919). The session read the audit
// itself (wp audit show, wp audit mark) instead of ending its turn for the
// round's prompt, and that prompt can't go in while the session is busy, so
// a round that waited for it held the pull request for as long as the
// session kept working. Once nothing in the audit is left to decide, the ship
// is the round's report: the round ends done with the audit's findings as
// what it found, a step about to type its prompt stands down, and the pull
// request opens. Findings still to decide hold it, and the notice names them
// and how to decide them here; so does an audit still under way.
func (s *Service) shipAudited(ctx context.Context, actor *Actor, g *reviewGate, roundID int64) (bool, string, error) {
	aid, err := s.effectiveRoundAuditID(ctx, s.db.R, roundID)
	if err != nil || aid == 0 {
		return false, "", err
	}
	a, err := s.auditRow(ctx, aid)
	if errors.Is(err, ErrNotFound) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	in := roundIn{State: RoundPending, ShipAudited: true, Audit: a.Status}
	var todo []CodeAuditFinding
	bare := false
	if a.Status == AuditDone {
		if err := s.loadFindings(ctx, a); err != nil {
			return false, "", err
		}
		// Never close a pending round via wp ship while multi-model council
		// siblings are unsettled: wait while siblings are running, or settle
		// finished siblings onto a before checking roundTodo (Audit #2518.2).
		// Derive the audit anchor timestamp from work_log/a directly so this
		// works identically whether a is the primary, :other, or :sonnet audit.
		var createdAt, auditAt int64
		var runID sql.NullInt64
		_ = s.db.R.QueryRowContext(ctx, `SELECT created_at, coalesce(audit_at, 0), run_id FROM work_log WHERE id = ?`, roundID).Scan(&createdAt, &auditAt, &runID)
		if !a.CreatedAt.IsZero() && a.CreatedAt.UnixMilli() > auditAt {
			auditAt = a.CreatedAt.UnixMilli()
		}
		rev := &roundRow{id: roundID, issueID: g.issueID, key: g.key, createdAt: createdAt, runID: runID}
		st := &stepRow{userID: g.x.userID, projectID: a.projectID, sessionID: g.x.ID}
		// An audit that ended without its Haiku panel isn't the round's review
		// while the round goes by its reviewer (planWithoutPanel): the ship
		// says what it waits for.
		if a.Purpose == AuditReview {
			if bare, err = s.ranWithoutPanel(ctx, a); err != nil {
				return false, "", err
			}
		}
		first := roundBeforePR(ctx, s.db.R, roundID)
		if bare {
			if hold, err := s.bareAuditShipHold(ctx, st, rev, first, a, g.label()); err != nil || hold != "" {
				return false, hold, err
			}
		}
		if waitCouncil, cerr := s.settleCouncilSiblings(ctx, st, rev, first, a, auditAt, s.nowMS()); cerr != nil {
			return false, "", cerr
		} else if waitCouncil != "" {
			return false, "", nil
		}
		in.ReadNothing = a.readNothing() && len(a.Findings) == 0
		todo = s.roundTodo(ctx, a)
		in.Undecided = len(todo)
	}
	switch out := decideRound(in); out.Do {
	case doReport:
	case doTell:
		s.recordShipHold(ctx, actor, g.issueID, g.taskPID, a.ID, roundID, holdAudit, len(todo))
		return false, fmt.Sprintf("%s's adversarial review is audit #%d, with %s still to decide:\n%s\nRead them (`wp audit show %d`), mark each (%s), then run `wp ship`; or end your turn, and the review gives them to you.",
			g.label(), a.ID, plural1(len(todo), "finding"), findingLines(todo), a.ID, markHint(todo[0].ID, "why")), nil
	default:
		return false, "", nil
	}
	// What the round's Haiku checks confirmed before their holder died is the
	// session's to weigh beside a bare audit's findings (findingsWithPanel):
	// it hasn't seen them, so the round doesn't end without them.
	if bare {
		if runs, n, audit := s.currentPanelRuns(ctx, roundID); n > 0 {
			if _, problems := panelProblemsText(runs, audit); problems > 0 {
				return false, fmt.Sprintf("%s's audit #%d has nothing left to decide, but it ran without Waypoint's Haiku checks. The review that held them, #%d, didn't answer, and before it ended they confirmed %s you haven't been given. End your turn, and the review gives them to you.",
					g.label(), a.ID, audit, plural1(problems, "problem")), nil
			}
		}
	}
	items := make([]WorkIssue, 0, len(a.Findings))
	fixed, rejected := 0, 0
	for _, f := range a.Findings {
		out := "open"
		switch f.State {
		case "fixed":
			out = "fixed"
			fixed++
		case "rejected":
			out = "rejected"
			rejected++
		}
		items = append(items, WorkIssue{Claim: f.Title, File: f.Path, Outcome: out})
	}
	raw, _ := json.Marshal(cleanIssues(items))
	who := kernel.FirstNonEmpty(a.Model, "Grok")
	body := fmt.Sprintf("%s audited the change (audit #%d: %s/audits/%d) and found nothing to fix; the session shipped it with wp ship.", who, a.ID, s.BaseURL(), a.ID)
	if n := len(a.Findings); n > 0 {
		body = fmt.Sprintf("%s audited the change (audit #%d: %s/audits/%d) and found %d. The session marked %d fixed and %d rejected itself and shipped it with wp ship.",
			who, a.ID, s.BaseURL(), a.ID, n, fixed, rejected)
	}
	now := s.nowMS()
	ended := false
	err = s.write(ctx, actor, func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE work_log SET state = 'done', body = ?, started_at = coalesce(started_at, ?), ended_at = ?, found = ?, fixed = ?, rejected = ?, items = ?,
			read_state = ?, read_by = ?, read_at = ?, updated_at = ? WHERE id = ? AND kind = 'review' AND state = 'pending'`,
			body, now, now, len(a.Findings), fixed, rejected, string(raw), readDone, readByRules, now, now, roundID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		ended = true
		s.emitWorkLog(ctx, t, g.issueID, roundID, RoundDone)
		return s.stopRoundStep(ctx, t, g.x.ID, roundID, "the session took its review's audit itself and shipped")
	})
	if err != nil || !ended {
		return false, "", err
	}
	return true, fmt.Sprintf("%s's adversarial review was audit #%d, and nothing in it is left to decide.", g.label(), a.ID), nil
}

// stopRoundStep stops the session's autopilot step when it is about the
// round, which ended outside it (the agent's own wp ship): a job queued to
// type the round's prompt then finds itself unwanted, and the session's next
// Stop decides afresh, as after a background task's report.
func (s *Service) stopRoundStep(ctx context.Context, t *tx, sessionID, roundID int64, detail string) error {
	var n int
	if err := t.QueryRowContext(ctx, `SELECT count(*) FROM autopilot_steps WHERE session_id = ? AND review_id = ? AND state IN (?, ?, ?)`,
		sessionID, roundID, StepDue, StepWaiting, StepStarting).Scan(&n); err != nil || n == 0 {
		return err
	}
	return s.stopStep(ctx, t, sessionID, "working", detail)
}

// noteUnreviewed records in the task's work log why its pull request opens
// without the adversarial review autopilot wanted before it, and says so
// to the agent (WP-803). The same reason in the same session is recorded
// once. A record that fails doesn't hold the pull request back.
func (s *Service) noteUnreviewed(ctx context.Context, actor *Actor, g *reviewGate) string {
	body := fmt.Sprintf("wp ship went on to the pull request without the adversarial review first: %s.", g.no)
	if g.issueID != 0 {
		if err := s.gateNote(ctx, actor, g, body); err != nil {
			s.log.WarnContext(ctx, "unreviewed pull request not recorded", "task", g.label(), "err", err)
		}
	}
	return fmt.Sprintf("%s's pull request opens without its adversarial review first: %s.", g.label(), g.no)
}

// noteUnscored records in the task's work log that the agent opened the
// pull request past a finished round nothing had decided (wp ship
// --skip-review at the hold for its findings or their scoring): the round
// reads done, and without the note nothing says its findings were never
// scored. Not when the round was decided: then the skip passed over
// nothing. byWaypoint: Waypoint opened it (shipHeld), not the agent, and the
// note says so.
func (s *Service) noteUnscored(ctx context.Context, actor *Actor, g *reviewGate, round int64, why string, byWaypoint bool) {
	if g.issueID == 0 {
		return
	}
	var decided int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM review_again_decisions WHERE round_id = ?`, round).Scan(&decided); err != nil || decided > 0 {
		return
	}
	body := fmt.Sprintf("wp ship --skip-review opened the pull request before the adversarial review round's findings were scored (work log entry %d), so nothing decided whether another round was due. The agent's reason: %s", round, strings.TrimSpace(why))
	if byWaypoint {
		body = fmt.Sprintf("Waypoint opened the pull request before the adversarial review round's findings were scored (work log entry %d), so nothing decided whether another round was due. Why: %s", round, strings.TrimSpace(why))
	}
	if err := s.gateNote(ctx, actor, g, body); err != nil {
		s.log.WarnContext(ctx, "unscored review round not recorded", "task", g.key, "round", round, "err", err)
	}
}

// gateNote adds a note to the gate's task's work log, once per session
// and text.
func (s *Service) gateNote(ctx context.Context, actor *Actor, g *reviewGate, body string) error {
	return s.write(ctx, actor, func(t *tx) error {
		var seen bool
		var sid any
		if g.x != nil {
			sid = g.x.ID
			if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log WHERE issue_id = ? AND kind = 'note' AND session_id = ? AND body = ?)`,
				g.issueID, g.x.ID, body).Scan(&seen); err != nil || seen {
				return err
			}
		} else {
			if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log WHERE issue_id = ? AND kind = 'note' AND session_id IS NULL AND body = ?)`,
				g.issueID, body).Scan(&seen); err != nil || seen {
				return err
			}
		}
		now := s.nowMS()
		var uid any
		if actor.ID() != 0 {
			uid = actor.ID()
		}
		res, err := t.ExecContext(ctx, `INSERT INTO work_log(issue_id, kind, session_id, user_id, agent, body, created_at, updated_at) VALUES (?, 'note', ?, ?, ?, ?, ?, ?)`,
			g.issueID, sid, uid, actor.AgentName(), body, now, now)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		t.emit(&Event{Kind: EvIssueWorkLog, ProjectID: g.taskPID, IssueID: g.issueID, IssueKey: g.key, New: WorkNote, Data: map[string]any{"entry": id, "state": WorkNote}})
		return nil
	})
}

// latestRoundID is the CAS snapshot for scheduling or advancing a round in g:
// the newest review round in g.run for tasked ships, or the newest taskless
// review round for (g.x.ID, g.branch) for branch-only ships (WP-2158).
func (s *Service) latestRoundID(ctx context.Context, q queryer, g *reviewGate) (int64, error) {
	var latest int64
	if g.run != 0 {
		err := q.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM work_log WHERE kind = 'review' AND run_id = ?`, g.run).Scan(&latest)
		return latest, err
	}
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM work_log WHERE kind = 'review' AND issue_id IS NULL AND session_id = ? AND before_pr != '' AND `+roundBranchSQL("work_log")+` = ?`,
		g.x.ID, g.branch).Scan(&latest)
	return latest, err
}

// roundOfShip is the adversarial review round a ship of the branch decides,
// and a report of the review (reportRoundOf) lands on: the newest of the
// run's own, else the round of the same change from the task's run before
// this one in the session (roundBeforeResume). One locator, so a report
// can't land on a round the ship won't decide (WP-1320). Rounds of
// another session never count. branch "" is the branch of the session's
// newest round before a pull request of the task, for a caller that isn't
// told one (a report); id 0 (and sql.ErrNoRows) when there is none.
func (s *Service) roundOfShip(ctx context.Context, q queryer, session, issueID, run int64, branch string) (id int64, state string, ended int64, started, hasBeforePR bool, err error) {
	if issueID == 0 {
		if branch == "" {
			return 0, "", 0, false, false, sql.ErrNoRows
		}
		err = q.QueryRowContext(ctx, `SELECT w.id, w.state, coalesce(w.ended_at, 0), w.started_at IS NOT NULL FROM work_log w
			WHERE w.kind = 'review' AND w.issue_id IS NULL AND w.session_id = ? AND w.before_pr != ''
				AND `+roundBranchSQL("w")+` = ?
				AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
				AND coalesce(json_extract(w.before_pr, '$.quota_deferred'), 0) = 0
				AND NOT EXISTS (SELECT 1 FROM pull_requests p WHERE p.repo = json_extract(w.before_pr, '$.repo') COLLATE NOCASE
					AND p.head_ref = ? AND p.state IN ('merged', 'closed') AND p.updated_at >= w.created_at)
			ORDER BY w.id DESC LIMIT 1`, session, branch, branch).Scan(&id, &state, &ended, &started)
		return id, state, ended, started, err == nil, err
	}
	err = q.QueryRowContext(ctx, `SELECT id, state, coalesce(ended_at, 0), started_at IS NOT NULL, before_pr != '' FROM work_log WHERE kind = 'review' AND run_id = ? ORDER BY id DESC LIMIT 1`, run).Scan(&id, &state, &ended, &started, &hasBeforePR)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, state, ended, started, hasBeforePR, err
	}
	if branch == "" {
		if err := q.QueryRowContext(ctx, `SELECT coalesce(`+roundBranchSQL("w")+`, '') FROM work_log w WHERE w.kind = 'review' AND w.session_id = ? AND w.issue_id = ? AND w.before_pr != '' ORDER BY w.id DESC LIMIT 1`,
			session, issueID).Scan(&branch); err != nil {
			return 0, "", 0, false, false, err
		}
	}
	id, state, ended, started, err = s.roundBeforeResume(ctx, q, session, issueID, run, branch)
	return id, state, ended, started, err == nil, err
}

// roundBeforeResume is the round of the same change from the task's run
// before this one in the session, when this run only took over from it: the
// session paused or its claim lapsed, and came back. Without it,
// the review the session already did is forgotten and wp ship asks for
// another. Only a run that stopped short of an end of its own counts (no
// run ended done or released in between), only a round of the same branch,
// and not one still pending: that one runs in no run, so a new one does.
func (s *Service) roundBeforeResume(ctx context.Context, q queryer, session, issueID, run int64, branch string) (id int64, state string, ended int64, started bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT w.id, w.state, coalesce(w.ended_at, 0), w.started_at IS NOT NULL FROM work_log w
		WHERE w.kind = 'review' AND w.session_id = ? AND w.issue_id = ? AND w.run_id < ? AND w.state != 'pending'
			AND w.before_pr != '' AND `+roundBranchSQL("w")+` = ?
			AND NOT EXISTS (SELECT 1 FROM agent_runs r WHERE r.issue_id = w.issue_id AND r.id >= w.run_id AND r.id < ?
				AND (r.ended_at IS NULL OR r.outcome NOT IN ('paused', 'expired', 'timeout')))
		ORDER BY w.id DESC LIMIT 1`, session, issueID, run, branch, run).Scan(&id, &state, &ended, &started)
	return id, state, ended, started, err
}

// scheduleRound records the run's round before its pull request: pending,
// so the session's next Stop makes it due, or, with skip, skipped for that
// reason (so no round runs after the pull request either). replace is a
// round, pending or under way, that the new one replaces; it ends interrupted
// for replaceWhy (roundReplaced or roundRestarted). seen is the run's newest
// round when the ship looked (0: none): if another ship recorded one since,
// nothing is, so two at once don't schedule two reviews. tr is the round's
// triage (WP-692), recorded with it.
func (s *Service) scheduleRound(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, seen, replace int64, replaceWhy, skip string, tr *triageRow) error {
	return s.scheduleRoundWith(ctx, actor, g, bp, seen, replace, 0, replaceWhy, skip, tr)
}

func (s *Service) scheduleRoundWith(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, seen, replace, retire int64, replaceWhy, skip string, tr *triageRow) error {
	raw, _ := json.Marshal(bp)
	at := s.nowMS()
	s.raced(ctx)
	err := s.write(ctx, actor, func(t *tx) error {
		latest, err := s.latestRoundID(ctx, t, g)
		if err != nil {
			return err
		}
		if latest != seen {
			return fmt.Errorf("another wp ship of %s was handling its adversarial review at the same moment and went first; end your turn, it carries the round on: %w", g.label(), ErrConflict)
		}
		if replace != 0 {
			moved, err := s.setRound(ctx, t, replace, []string{RoundPending, RoundRunning}, RoundInterrupted, replaceWhy)
			if err != nil {
				return err
			}
			if moved && g.x != nil {
				if err := s.stopRoundStep(ctx, t, g.x.ID, replace, "its review starts over"); err != nil {
					return err
				}
			}
		} else if retire != 0 {
			// Retire an already-terminal round (RoundDone/RoundFailed/etc.) so
			// shipSettledRounds does not keep retrying it after a new round starts,
			// without mutating RoundRunning or hiding taskless rounds from the loop
			// ledger (againLoopOf filters ship_done=0 only when issue_id IS NULL).
			if g.issueID != 0 {
				if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_done', json('true')) WHERE id = ? AND state NOT IN ('pending', 'running') AND before_pr != '' AND json_valid(before_pr)`, retire); err != nil {
					return err
				}
			}
			if g.x != nil {
				if err := s.stopRoundStep(ctx, t, g.x.ID, retire, "another adversarial review starts"); err != nil {
					return err
				}
			}
		}
		id, err := s.newReviewRoundIn(ctx, t, g.x, g.run, g.issueID, g.taskPID, g.lim.reviewPrompt(), at)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(raw), id); err != nil {
			return err
		}
		if tr != nil {
			if err := tr.supersede(ctx, t, seen); err != nil {
				return err
			}
			if err := tr.insert(ctx, t, id); err != nil {
				return err
			}
		}
		if skip != "" {
			_, err = s.setRound(ctx, t, id, []string{RoundPending}, RoundSkipped, skip)
			return err
		}
		if g.x != nil {
			if err := s.putStep(ctx, t, g.x, g.pid, g.run, at, StepDue, "", "", at, id); err != nil {
				return err
			}
			s.log.InfoContext(ctx, "review step made at ship", "round", id, "run", g.run, "session", g.x.ID, "due", at)
		}
		return nil
	})
	if err == nil {
		if replace != 0 {
			s.cancelRoundAudits(ctx, replace)
		} else if retire != 0 {
			s.cancelRoundAudits(ctx, retire)
		}
	}
	return err
}

// roundAuditReady says whether a pending round's audit ended with
// findings the session hasn't been given yet: they are the round's.
func (s *Service) roundAuditReady(ctx context.Context, round int64) (bool, error) {
	if round == 0 {
		return false, nil
	}
	var ready bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log w JOIN code_audits a
		ON (a.id = `+againReviewerSQL+` OR (a.request_key = 'review-round:' || w.id || ':sonnet' AND a.status = ?))
		JOIN code_audit_findings f ON f.audit_id = a.id
		WHERE w.id = ? AND w.state = 'pending' AND a.status = ?)`, AuditDone, round, AuditDone).Scan(&ready)
	return ready, err
}

// ownReviewNote is the audit note of a round the session's own review
// stands as (ownReviewRound): no other model's findings are the round's.
const ownReviewNote = "the session ran its own adversarial review before the round started"

// ownReviewRound records the session's own review as the change's round
// before its pull request: a round that ran (done), new, or the pending
// one (its step stands down), with the triage that says the session
// reviewed it. An audit the pending round had asked for goes on as the
// pull request's (roundAuditOutlives), as when a round's reviewer ends
// before its audit. The round has no findings until the session reports
// them (ReportReview), and wp ship holds for that. seen is as for
// scheduleRound.
func (s *Service) ownReviewRound(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, seen, pending int64, own ownReview, tr *triageRow) (int64, error) {
	raw, _ := json.Marshal(bp)
	at := s.nowMS()
	how := "its reviewer's report is in the work log"
	if own.attached {
		how = "the agent attached its report by hand"
	}
	body := fmt.Sprintf("The session ran its own adversarial review of the change (%s: wp worklog %s), which stands as this round. Its findings are the session's to report (wp audit report), and are checked and scored from there.", how, g.key)
	id := pending
	s.raced(ctx)
	err := s.write(ctx, actor, func(t *tx) error {
		latest, err := s.latestRoundID(ctx, t, g)
		if err != nil {
			return err
		}
		if latest != seen {
			return fmt.Errorf("another wp ship changed %s's adversarial review just now; run wp ship again to see where it stands: %w", g.label(), ErrConflict)
		}
		note := ownReviewNote
		if id == 0 {
			var err error
			if id, err = s.newReviewRoundIn(ctx, t, g.x, g.run, g.issueID, g.taskPID, g.lim.reviewPrompt(), at); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(raw), id); err != nil {
				return err
			}
		} else {
			var audit sql.NullInt64
			if err := t.QueryRowContext(ctx, `SELECT w.audit_id FROM work_log w JOIN code_audits a ON a.id = w.audit_id
				WHERE w.id = ? AND w.audit_note = '' AND a.status IN (?, ?)`, id, AuditQueued, AuditRunning).Scan(&audit); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if audit.Valid {
				note = fmt.Sprintf("%saudit #%d was still going when the session's own review ended first; the audit goes on as the pull request's", roundAuditOutwaited, audit.Int64)
			}
		}
		res, err := t.ExecContext(ctx, `UPDATE work_log SET state = 'done', body = ?, started_at = coalesce(started_at, ?), ended_at = ?,
			audit_note = CASE WHEN audit_note = '' THEN ? ELSE audit_note END, read_state = ?, read_by = ?, read_at = ?, updated_at = ?
			WHERE id = ? AND kind = 'review' AND state = 'pending'`, body, at, at, note, readDone, readByRules, at, at, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%s's adversarial review started just now; run wp ship again: %w", g.key, ErrConflict)
		}
		s.emitWorkLog(ctx, t, g.issueID, id, RoundDone)
		if err := s.stopRoundStep(ctx, t, g.x.ID, id, "the session ran its own adversarial review"); err != nil {
			return err
		}
		var assessed bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM review_triage WHERE round_id = ?)`, id).Scan(&assessed); err != nil {
			return err
		}
		if assessed {
			_, err := t.ExecContext(ctx, `UPDATE review_triage SET why = ? WHERE round_id = ? AND action = ? AND why = ''`, triageWhyOwnReview, id, triageReview)
			return err
		}
		if tr == nil {
			return nil
		}
		row := *tr
		if row.decision.Action != triageReview || row.decision.Why == "" {
			row.decision.Action, row.decision.Why = triageReview, triageWhyOwnReview
		}
		if err := row.supersede(ctx, t, seen); err != nil {
			return err
		}
		return row.insert(ctx, t, id)
	})
	return id, err
}

// heldUnshipped says why the step's task, held for its review before the
// pull request, is still unshipped once its round is over ("": the step
// has no such round, the round isn't over, or the task shipped). It says
// what became of the round, so the person isn't told it didn't run when
// it did. release is set when the review never got its chance for a reason
// of Waypoint's own, so Waypoint opens the pull request (shipRound); it says
// why the review didn't run.
func (s *Service) heldUnshipped(ctx context.Context, st *stepRow) (why string, err error) {
	if !st.reviewID.Valid {
		return "", nil
	}
	bp := roundBeforePR(ctx, s.db.R, st.reviewID.Int64)
	if bp == nil {
		return "", nil
	}
	var ended sql.NullInt64
	var state, reason, key string
	var sessionID, issueID int64
	if st.runID.Valid {
		err = s.db.R.QueryRowContext(ctx, `SELECT r.ended_at, w.state, w.reason, p.key || '-' || i.number, coalesce(w.session_id, 0), w.issue_id FROM work_log w JOIN agent_runs r ON r.id = ?
			JOIN issues i ON i.id = r.issue_id JOIN projects p ON p.id = i.project_id WHERE w.id = ?`, st.runID.Int64, st.reviewID.Int64).Scan(&ended, &state, &reason, &key, &sessionID, &issueID)
	} else {
		if bp.ShipDone || bp.QuotaDeferred || s.openPROfBranch(ctx, bp) != 0 {
			return "", nil
		}
		var created int64
		err = s.db.R.QueryRowContext(ctx, `SELECT NULL, w.state, w.reason, coalesce(`+roundBranchSQL("w")+`, ''), coalesce(w.session_id, 0), coalesce(w.issue_id, 0), w.created_at FROM work_log w WHERE w.id = ? AND w.issue_id IS NULL`, st.reviewID.Int64).Scan(&ended, &state, &reason, &key, &sessionID, &issueID, &created)
		if err == nil {
			if gone, gerr := roundPRGone(ctx, s.db.R, bp, created); gerr != nil {
				return "", gerr
			} else if gone {
				return "", nil
			}
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || ended.Valid {
		return "", err
	}
	what := ""
	switch state {
	case RoundPending, RoundRunning:
		return "", nil
	case RoundDone:
		what = "its adversarial review ran, but the session didn't run wp ship after it"
	case RoundSkipped:
		what = "its adversarial review was skipped"
	case RoundFailed:
		what = "its adversarial review didn't finish"
	case RoundInterrupted:
		what = "its adversarial review was interrupted"
	default:
		what = "its adversarial review is " + state
	}
	reason = strings.TrimSpace(reason)
	if reason != "" && state != RoundDone {
		what += " (" + reason + ")"
	}
	if facts, _ := s.factsOfRound(ctx, st.reviewID.Int64); facts != "" {
		what += "; " + facts
	}
	return key + " isn't shipped yet: " + what, nil
}

// roundAuditLives: the round's audit hasn't failed or been cancelled, so
// once the round has ended without it, it goes to the pull request
// (handOverRoundAudits, WP-1059).
func (s *Service) roundAuditLives(ctx context.Context, roundID int64) bool {
	var ok bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log w JOIN code_audits a
		ON (a.id = w.audit_id OR a.request_key IN ('review-round:' || w.id || ':sonnet', 'review-round:' || w.id || ':other'))
		WHERE w.id = ? AND a.purpose = ? AND a.status IN ('queued', 'running', 'done'))`, roundID, AuditReview).Scan(&ok)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read round audit lives", "roundID", roundID, "err", err)
		}
		return false
	}
	return ok
}

// reaskHeldRound asks again for a review held before its pull request that
// was taken from the session before it reported (a person's prompt
// mid-review): otherwise nothing runs it, and the pull request waits for a
// review that never comes (WP-823). The new round is the same change's, so
// it takes over the old one's triage. The Stop then makes it due as any
// held round, a minute later, and a person still at the session holds it
// (WP-816).
func (s *Service) reaskHeldRound(ctx context.Context, t *tx, x *AgentSession, at int64) error {
	var id, run, issueID, projID, createdAt int64
	var state, reason, prompt, bp, branch string
	err := t.QueryRowContext(ctx, `SELECT w.id, coalesce(w.run_id, 0), coalesce(w.issue_id, 0), coalesce(w.project_id, 0), w.created_at, w.state, w.reason, w.prompt, w.before_pr, coalesce(`+roundBranchSQL("w")+`, '')
		FROM work_log w LEFT JOIN agent_runs r ON r.id = w.run_id
		WHERE w.kind = 'review' AND w.session_id = ?
			AND ((w.run_id IS NOT NULL AND r.ended_at IS NULL AND r.session_id = w.session_id) OR (w.run_id IS NULL AND w.issue_id IS NULL AND w.state = ?))
		ORDER BY w.id DESC LIMIT 1`, x.ID, RoundInterrupted).Scan(&id, &run, &issueID, &projID, &createdAt, &state, &reason, &prompt, &bp, &branch)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (state != RoundInterrupted || bp == "")) {
		return nil
	}
	if err != nil {
		return err
	}
	var moved bool
	if issueID != 0 {
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM agent_runs WHERE session_id = ? AND id > ? AND issue_id != ?)`,
			x.ID, run, issueID).Scan(&moved); err != nil || moved {
			return err
		}
	} else {
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM agent_runs WHERE session_id = ? AND started_at > ?)`,
			x.ID, createdAt).Scan(&moved); err != nil || moved {
			return err
		}
	}
	if again, err := askAgainAfterInterruptFor(ctx, t, x.ID, issueID, branch); err != nil {
		return err
	} else if !again {
		pid := x.projectID.Int64
		switch {
		case issueID == 0 && projID != 0:
			pid = projID // a taskless round is the ship's project's, whatever the session's is
		case !x.projectID.Valid:
			if projID != 0 {
				pid = projID
			} else if issueID != 0 {
				if err := t.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&pid); err != nil {
					return err
				}
			}
		}
		s.log.InfoContext(ctx, "review round interrupted for the last time: step made to release it", "round", id, "session", x.ID, "interrupts", reviewInterruptsMax)
		return s.putStep(ctx, t, x, pid, run, at, StepDue, "", "", at, id)
	}
	var parsed beforePR
	if json.Unmarshal([]byte(bp), &parsed) == nil {
		parsed.clearShip()
		if reason == roundRestarted {
			parsed.HeadSHA, parsed.HeadTime, parsed.PrevHeadSHA = "", 0, ""
		}
		if raw, err := json.Marshal(parsed); err == nil {
			bp = string(raw)
		}
	}
	next, err := s.newReviewRoundIn(ctx, t, x, run, issueID, projID, prompt, at)
	if err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, bp, next); err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `UPDATE review_triage SET round_id = ? WHERE round_id = ?`, next, id)
	return err
}

// reviewFirstAtStop handles a Stop while the session's task waits for its
// review before the pull request: the round is due in a minute, or, run
// and stopped short of wp ship, it ends with this Stop as its report. It
// says whether it handled the Stop.
func (s *Service) reviewFirstAtStop(ctx context.Context, t *tx, x *AgentSession, ev *HookEvent, seen map[string]int64, at int64) (string, bool, error) {
	if err := s.reaskHeldRound(ctx, t, x, at); err != nil {
		return "", false, err
	}
	var id, run, issueID, projID, since int64
	var state, key string
	// #nosec G202 -- constant SQL fragments
	err := t.QueryRowContext(ctx, `SELECT w.id, coalesce(w.run_id, 0), coalesce(w.issue_id, 0), coalesce(w.project_id, i.project_id, 0), w.state,
			CASE WHEN i.id IS NOT NULL THEN pj.key || '-' || i.number ELSE coalesce(`+roundBranchSQL("w")+`, '') END, coalesce(w.started_at, w.created_at)
		FROM work_log w
		LEFT JOIN agent_runs r ON r.id = w.run_id
		LEFT JOIN issues i ON i.id = w.issue_id
		LEFT JOIN projects pj ON pj.id = coalesce(i.project_id, w.project_id)
		WHERE w.kind = 'review' AND w.session_id = ? AND w.before_pr != ''
			AND (w.state IN ('pending', 'running')
				OR (w.state = 'done'
					AND w.reason = ''
					AND coalesce(CASE WHEN json_valid(w.before_pr) THEN json_extract(w.before_pr, '$.ship_done') END, 0) = 0
					AND coalesce(CASE WHEN json_valid(w.before_pr) THEN json_extract(w.before_pr, '$.ship_stop') END, '') = ''
					AND (NOT EXISTS (SELECT 1 FROM review_again_decisions d WHERE d.round_id = w.id)
						OR EXISTS (SELECT 1 FROM review_again_decisions d JOIN code_audits ca2
							ON ca2.request_key > printf('review-round:%d:check:', w.id) AND ca2.request_key < printf('review-round:%d:check;', w.id)
							WHERE d.round_id = w.id AND coalesce(d.next_round_id, 0) = 0 AND ca2.created_at >= d.created_at))
					AND NOT EXISTS (SELECT 1 FROM pull_requests pr
						WHERE lower(pr.repo) = lower(coalesce(CASE WHEN json_valid(w.before_pr) THEN json_extract(w.before_pr, '$.repo') END, ''))
							AND pr.head_ref = coalesce(CASE WHEN json_valid(w.before_pr) THEN json_extract(w.before_pr, '$.branch') END, '')
							AND (pr.state IN ('open', 'draft') OR pr.created_at >= w.created_at))
					AND EXISTS (SELECT 1 FROM code_audits ca WHERE `+roundCheckMatchSQL("ca", "w.id")+`)))
			AND ((w.run_id IS NOT NULL AND r.ended_at IS NULL) OR (w.run_id IS NULL AND w.issue_id IS NULL))
		ORDER BY w.id DESC LIMIT 1`, x.ID).Scan(&id, &run, &issueID, &projID, &state, &key, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	pid := projID
	if issueID != 0 && x.projectID.Valid {
		pid = x.projectID.Int64
	} else if pid == 0 && x.projectID.Valid {
		pid = x.projectID.Int64
	}
	if state == RoundRunning || state == RoundDone {
		aid, err := s.effectiveRoundAuditID(ctx, t, id)
		if err != nil {
			return "", true, err
		}
		cid, err := s.latestRoundCheckID(ctx, t, id)
		if err != nil {
			return "", true, err
		}
		var chk roundCheckInfo
		if cid != 0 {
			chk, err = s.roundCheckState(ctx, t, id, aid, cid)
			if err != nil {
				return "", true, err
			}
			if (chk.state == checkQueued || chk.state == checkRunning) && at-chk.since >= checkPatience.Milliseconds() {
				chk.state = checkAbsent
			}
		}
		subagents := subagentsSince(seen, since, at)
		if state == RoundDone {
			if chk.state == checkResolvedNoFix || chk.state == checkResolvedFixed {
				if !subagents {
					t.emit(&Event{Kind: EvCodeAudit, ProjectID: pid, IssueID: issueID, Field: "check_stop",
						Data: map[string]any{"round": id, "check": chk.state, "check_id": cid}})
				}
				return "", true, nil
			}
			return "", false, nil
		}
		var sinceChange time.Duration
		if chk.since > 0 && at > chk.since {
			sinceChange = time.Duration(at-chk.since) * time.Millisecond
		}
		in := roundIn{State: state, Stopped: true, Subagents: subagents, Check: chk.state, SinceChange: sinceChange}
		if decideRound(in).Do != doReport {
			if !subagents && (chk.state == checkResolvedNoFix || chk.state == checkResolvedFixed) {
				t.emit(&Event{Kind: EvCodeAudit, ProjectID: pid, IssueID: issueID, Field: "check_stop",
					Data: map[string]any{"round": id, "check": chk.state, "check_id": cid}})
			}
			return "", true, nil
		}
		if _, err := s.roundAtStopByID(ctx, t, x, id, ev.LastMessage, at); err != nil {
			return "", true, err
		}
		return "", true, s.stopStep(ctx, t, x.ID, "working", key+" isn't shipped: the session stopped after its adversarial review without wp ship")
	}
	on, _, err := s.autopilotFor(ctx, t, x.userID, pid)
	if err != nil {
		return "", true, err
	}
	note := fmt.Sprintf("Autopilot: %s's adversarial review comes next, before its pull request. Type `keep` to keep the session.", key)
	if !on {
		note = fmt.Sprintf("%s's adversarial review comes next, before its pull request. Autopilot is off here, so no task starts after it. Type `keep` to keep the session.", key)
	}
	var step int64
	var reason string
	err = t.QueryRowContext(ctx, `SELECT id, reason FROM autopilot_steps WHERE session_id = ? AND review_id = ? AND state IN (?, ?)`, x.ID, id, StepDue, StepWaiting).Scan(&step, &reason)
	if err == nil {
		if reason == WaitAudit {
			_, err = t.ExecContext(ctx, `UPDATE autopilot_steps SET stop_at = ?, updated_at = ? WHERE id = ?`, at, at, step)
		} else {
			_, err = t.ExecContext(ctx, `UPDATE autopilot_steps SET stop_at = ?, due_at = ?, updated_at = ? WHERE id = ?`, at, at+reviewStartDelay, at, step)
		}
		s.log.InfoContext(ctx, "review step moved by the Stop", "round", id, "step", step, "reason", reason, "due", at+reviewStartDelay)
		return note, true, err
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", true, err
	}
	s.log.InfoContext(ctx, "review step made by the Stop", "round", id, "run", run, "due", at+reviewStartDelay)
	return note, true, s.putStep(ctx, t, x, pid, run, at, StepDue, "", "", at+reviewStartDelay, id)
}
