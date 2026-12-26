package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/udiff"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Request kinds.
const (
	RequestQuestion   = "question"
	RequestChange     = "change"
	RequestCommand    = "command"
	RequestPermission = "permission"
	RequestAction     = "action"
)

// RequestKinds in the order people read them.
var RequestKinds = []string{RequestQuestion, RequestChange, RequestCommand, RequestPermission, RequestAction}

// Request states: open, then one decision; changes go on through applying.
const (
	RequestOpen      = "open"
	RequestAnswered  = "answered"
	RequestApproved  = "approved"
	RequestDenied    = "denied"
	RequestDone      = "done"
	RequestDismissed = "dismissed"
	RequestConverted = "converted"
	RequestWithdrawn = "withdrawn"
	RequestApplying  = "applying"
	RequestApplied   = "applied"
	RequestFailed    = "failed"
	RequestConflict  = "conflict"
	RequestExpired   = "expired"
)

// RequestDecisionConvert is the decision verb recorded when a person converts
// an open request into a bug report (WP-ADR172).
const RequestDecisionConvert = "convert"

// decidedStates are the states an agent is told about.
var decidedStates = []string{RequestAnswered, RequestApproved, RequestDenied, RequestDone, RequestDismissed, RequestConverted, RequestApplied, RequestFailed, RequestConflict}

// allRequestStates is the full set of persisted request states accepted by ListRequests.
var allRequestStates = []string{RequestOpen, RequestAnswered, RequestApproved, RequestDenied, RequestDone, RequestDismissed, RequestConverted, RequestWithdrawn, RequestApplying, RequestApplied, RequestFailed, RequestConflict, RequestExpired}

const (
	maxRequestBody = 40_000
	// maxRequestTitle: a longer title is split into a summary and the details.
	maxRequestTitle     = 200
	maxRequestFile      = 512 << 10
	maxRequestFiles     = 50
	maxRequestTotal     = 1 << 20
	maxCellOutput       = 256 << 10
	permissionDedupe    = 10 * time.Minute
	maxRequestQuestions = 8
)

// Question is one thing asked: free text, or one or several choices.
type Question struct {
	Question string   `json:"question"`
	Header   string   `json:"header,omitempty"`
	Choices  []Choice `json:"choices,omitempty"`
	Multi    bool     `json:"multi,omitempty"`
	Default  string   `json:"default,omitempty"`
}

// Choice is an option of a question.
type Choice struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Answer answers one question: the choices picked and/or typed text.
type Answer struct {
	Choices []string `json:"choices,omitempty"`
	Text    string   `json:"text,omitempty"`
}

// ToolCall is what a permission request is about.
type ToolCall struct {
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"input,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// RequestFile is a file a change request writes. Content is kept on the
// server and isn't listed; Diff is computed here from the base the agent
// sent (checked against its blob id), so what a person approves is what is
// written.
type RequestFile struct {
	Path      string `json:"path"`
	BaseSHA   string `json:"base_sha,omitempty"`
	Delete    bool   `json:"delete,omitempty"`
	New       bool   `json:"new,omitempty"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Diff      string `json:"diff,omitempty"`
	// Outside: Path is an absolute path outside any git repository (WP-115),
	// which only a runner on the asking machine can write.
	Outside bool `json:"outside,omitempty"`
}

// RequestFileInput is a file as the agent sends it.
type RequestFileInput struct {
	Path    string `json:"path"`
	BaseSHA string `json:"base_sha"`          // git blob of the file the change was made against; "" for a new file
	Base    string `json:"base,omitempty"`    // that file's content, to compute the diff here
	Content string `json:"content,omitempty"` // the new content
	Delete  bool   `json:"delete,omitempty"`
	Outside bool   `json:"outside,omitempty"` // Path is absolute, outside any git repo
}

type storedFile struct {
	RequestFile
	Content string `json:"content,omitempty"`
}

// CellInput is a command to run, as the agent asks.
type CellInput struct {
	Command string `json:"command"`
	Dir     string `json:"dir,omitempty"`
}

// CellRun is one run of a command cell.
type CellRun struct {
	ID         int64      `json:"id"`
	Command    string     `json:"command"`
	State      string     `json:"state"` // queued, running, done, failed, cancelled, expired
	ExitCode   *int       `json:"exit_code,omitempty"`
	Output     string     `json:"output,omitempty"`
	Truncated  bool       `json:"truncated,omitempty"`
	Error      string     `json:"error,omitempty"`
	RunBy      *UserRef   `json:"run_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	DurationMS int64      `json:"duration_ms,omitempty"`
	// Waiting: queued, what its runner job waits for (WP-503).
	Waiting string `json:"waiting,omitempty"`
	// Dir: the directory its runner job was given (WP-2279).
	Dir string `json:"dir,omitempty"`
}

// RequestCell is a command a person runs from a request, like a notebook
// cell. Runs are newest first; Run again adds to them.
type RequestCell struct {
	N       int    `json:"n"`
	Command string `json:"command"`
	Dir     string `json:"dir,omitempty"`
	Machine string `json:"machine,omitempty"`
	// RunsIn is where Run runs it on the viewer's runner when that isn't
	// the directory it names (Dir, else its session's cwd): that one is a
	// runner job's worktree, removed when the job ended. CantRunIn says why
	// there is nowhere to run it instead (WP-2279).
	RunsIn    string     `json:"runs_in,omitempty"`
	CantRunIn string     `json:"cant_run_in,omitempty"`
	Runs      []*CellRun `json:"runs"`
	id        int64
}

// RequestResult is what applying or deciding produced.
type RequestResult struct {
	Commit    string   `json:"commit,omitempty"`
	Branch    string   `json:"branch,omitempty"`
	PRURL     string   `json:"pr_url,omitempty"`
	PRTitle   string   `json:"pr_title,omitempty"`
	PRNumber  int      `json:"pr_number,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
	// NoChange is set when the approved change altered no file: every file
	// already had the requested content (WP-948). Reason says so.
	NoChange bool `json:"no_change,omitempty"`
	// Rule: the allow rule a person added when approving a permission
	// request (WP-233); the pull request adding it is PRURL, or Reason says
	// it was already there. A rule picked that couldn't be added leaves it
	// unset, and Reason says why.
	Rule string `json:"rule,omitempty"`
	// ConvertedToRef is the bug report ref (e.g. "WP:B-12") created when a
	// person converted this request into a bug report (WP-ADR172).
	ConvertedToRef string `json:"converted_to_ref,omitempty"`
	// MootPredicate and MootProof record the server-verified objective mootness
	// evidence when another agent withdraws an objectively moot request (WP-2858).
	MootPredicate string `json:"moot_predicate,omitempty"`
	MootProof     string `json:"moot_proof,omitempty"`
	// WithdrawnBy, WithdrawerStrength, WithdrawalAssessor, and
	// WithdrawalAssessment record honest provenance when another competent agent
	// withdraws a request via Waypoint's competence + safety/reason gates
	// (WP-2858, Jess #7947).
	WithdrawnBy          string `json:"withdrawn_by,omitempty"`
	WithdrawerStrength   string `json:"withdrawer_strength,omitempty"`
	WithdrawalAssessor   string `json:"withdrawal_assessor,omitempty"`
	WithdrawalAssessment string `json:"withdrawal_assessment,omitempty"`
}

// RequestSession is the session a request came from, in brief.
type RequestSession struct {
	ID      int64  `json:"id"`
	Machine string `json:"machine"`
	Repo    string `json:"repo,omitempty"`
	Branch  string `json:"branch,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Title   string `json:"title,omitempty"`
	State   string `json:"state"`
}

// RequestRunner says whether a runner of the person looking is online on the
// request's machine (WP-D17) and, for changes, whether it can apply in the
// request's directory so the page can choose the right default (WP-904).
type RequestRunner struct {
	Machine     string   `json:"machine"`
	Online      bool     `json:"online"`
	Dir         string   `json:"dir,omitempty"`
	Allowed     *bool    `json:"allowed,omitempty"`
	JobWorktree bool     `json:"job_worktree,omitempty"`
	AllowedDirs []string `json:"allowed_dirs,omitempty"`
}

// Request is something an agent asks of a person.
type Request struct {
	ID      int64           `json:"id"`
	Code    string          `json:"code"` // R-12
	Ref     string          `json:"ref"`  // WP:R-12; me:R-3 outside a project
	Number  int             `json:"number"`
	Project *SessionProject `json:"project,omitempty"`
	Kind    string          `json:"kind"`
	Title   string          `json:"title"`
	Body    string          `json:"body,omitempty"`
	State   string          `json:"state"`
	User    *UserRef        `json:"user"` // the person it is for
	Agent   string          `json:"agent,omitempty"`
	Session *RequestSession `json:"session,omitempty"`
	Issue   *IssueRef       `json:"issue,omitempty"`

	Questions []Question     `json:"questions,omitempty"`
	Answers   []Answer       `json:"answers,omitempty"`
	Files     []RequestFile  `json:"files,omitempty"`
	Message   string         `json:"message,omitempty"` // a change's commit message
	Tool      *ToolCall      `json:"tool,omitempty"`
	Cells     []*RequestCell `json:"cells,omitempty"`
	// EnvRead: answering "Allow reads" vouches for these environment
	// addresses (WP-1087); only wp env vouch files one.
	EnvRead *EnvReadAsk `json:"env_read,omitempty"`
	// Watches: the conditions that close it by themselves, with their last
	// check (WP-126).
	Watches []*RequestWatch `json:"watches,omitempty"`
	// Refused: what the classifier refused in its session in the hour
	// before it was filed (WP-232), for the person deciding it.
	Refused []*ToolRefusal `json:"refused,omitempty"`
	// AdversarialReview: asynchronous OpenLLMs adversarial review of this
	// request's appropriateness and root-cause fit (WP-2499).
	AdversarialReview *RequestAdversarialReview `json:"adversarial_review,omitempty"`
	// Rules: the allow rules a person may add with an approval of an open
	// permission request, narrowest first, to RuleRepo's
	// .claude/settings.json (WP-233); none when no rule covers the call
	// safely or the session's repo isn't known.
	Rules    []PermissionRule `json:"rules,omitempty"`
	RuleRepo string           `json:"rule_repo,omitempty"`

	Answer   string `json:"answer,omitempty"`
	Decision string `json:"decision,omitempty"`
	Note     string `json:"note,omitempty"`
	Via      string `json:"via,omitempty"`  // terminal: answered in the agent's terminal
	Auto     bool   `json:"auto,omitempty"` // filed by Waypoint from a question at the end of the agent's turn
	// Followup: whether the decision wakes the agent (WP-176): any (the
	// default), never, or on (only the choices or decisions in FollowupOn).
	// Otherwise it waits for the agent's next prompt or start, and the agent
	// can look any time (wp request show).
	Followup   string   `json:"followup"`
	FollowupOn []string `json:"followup_on,omitempty"`
	// Blocking: the agent waits on the answer to do more work (WP-209), so
	// it goes within minutes instead of waiting in the session's batch.
	Blocking bool `json:"blocking,omitempty"`
	// Quiet: a dismissal the agent isn't told about (WP-197, see quiet).
	Quiet        bool           `json:"quiet,omitempty"`
	DecidedBy    *UserRef       `json:"decided_by,omitempty"`
	DecidedAt    *time.Time     `json:"decided_at,omitempty"`
	DeliveredAt  *time.Time     `json:"delivered_at,omitempty"`
	SnoozedUntil *time.Time     `json:"snoozed_until,omitempty"`
	ApplyPath    string         `json:"apply_path,omitempty"` // runner, pr
	Result       RequestResult  `json:"result"`
	Error        string         `json:"error,omitempty"`
	CanDecide    bool           `json:"can_decide"`
	Runner       *RequestRunner `json:"runner,omitempty"`
	Safety       *RequestSafety `json:"safety,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
	URL          string         `json:"url"`

	userID              int64
	projectID           sql.NullInt64
	sessionID           sql.NullInt64
	issueID             sql.NullInt64
	files               []storedFile
	filerRunnerJob      int64
	filerScoped         bool
	filerScope          map[int64]int
	omitDecisionDetails bool // fitDecisions sheds Details/context before dropping a decision (WP-1869)
	omitDecisionContext bool
	truncateDecisionTo  int // fitDecisions bounds lone oversized non-waking decisions with a `wp request show` pointer
}

func (r *Request) snoozed(now int64) bool {
	return r.SnoozedUntil != nil && r.SnoozedUntil.UnixMilli() > now
}

// IsDecided: a person has decided it.
func (r *Request) IsDecided() bool { return slices.Contains(decidedStates, r.State) }

type requestPayload struct {
	Questions      []Question    `json:"questions,omitempty"`
	Answers        []Answer      `json:"answers,omitempty"`
	Files          []storedFile  `json:"files,omitempty"`
	Message        string        `json:"message,omitempty"`
	Tool           *ToolCall     `json:"tool,omitempty"`
	EnvRead        *EnvReadAsk   `json:"env_read,omitempty"`
	FilerRunnerJob int64         `json:"filer_runner_job,omitempty"`
	FilerScoped    bool          `json:"filer_scoped,omitempty"`
	FilerScope     map[int64]int `json:"filer_scope,omitempty"`
}

// RequestInput creates a request.
type RequestInput struct {
	Kind      string             `json:"kind"`
	Title     string             `json:"title"`
	Body      string             `json:"body"`
	Project   string             `json:"project"` // a key; the session's project if empty
	Issue     string             `json:"issue"`
	Questions []Question         `json:"questions"`
	Files     []RequestFileInput `json:"files"`
	Message   string             `json:"message"` // a change's commit message
	Cells     []CellInput        `json:"cells"`
	Tool      string             `json:"tool"`
	ToolInput json.RawMessage    `json:"tool_input"`
	Reason    string             `json:"reason"`
	ToolUseID string             `json:"tool_use_id"`
	// Organization files the request in the parent (organization) project of
	// the one it would go to, when there is one: set for a file in a directory
	// above the repo (WP-115).
	Organization bool `json:"organization"`
	// Followup: does an answer need the agent to act? any (default), never,
	// or on, with FollowupOn the choices (or decisions: approved, denied,
	// done, dismissed) that do (WP-176).
	Followup   string   `json:"followup"`
	FollowupOn []string `json:"followup_on"`
	// Blocking: the agent's other work waits on the answer, so it goes
	// within minutes; otherwise it waits to share a wake-up (WP-209).
	Blocking bool `json:"blocking"`
	// ClosesWhen: conditions that close the request when one holds (WP-126).
	ClosesWhen []WatchInput `json:"closes_when"`
	// CheckPrecedent runs pre-ask open-request dedup and precedent deflection
	// before filing a question request (WP-2515). Set by agent-facing API/MCP
	// entry points; internal system workflows (fan-outs, babysitters, CI faults,
	// automations) leave it false so system approval gates are never deflected.
	CheckPrecedent bool `json:"-"`
	// Force skips pre-ask open-request dedup and precedent deflection (WP-2515).
	Force   bool   `json:"force,omitempty"`
	Source  string `json:"-"` // requestAuto: filed by Waypoint from the end of a turn (WP-96)
	envRead *EnvReadAsk
}

var requestRefRE = lazyre.New(`(?i)^(?:([^:]+):)?r-?(\d+)$`)

func requestRef(projectKey string, number int) string {
	if projectKey == "" {
		return fmt.Sprintf("me:R-%d", number)
	}
	return fmt.Sprintf("%s:R-%d", projectKey, number)
}

// requestVisible is the SQL for requests an actor may see: their own, and
// project requests in projects they edit (who may decide them).
func requestVisible(actor *Actor, alias string) (string, []any) {
	if actor.IsAdmin() {
		return "1=1", nil
	}
	editor, eargs := actor.MemberProjects(RoleEditor)
	if actor.Scope != nil {
		member, margs := actor.MemberProjects(RoleViewer)
		return fmt.Sprintf(`((%[1]s.user_id = ? AND %[1]s.project_id IN %[2]s) OR %[1]s.project_id IN %[3]s)`, alias, member, editor),
			append(append([]any{actor.ID()}, margs...), eargs...)
	}
	return fmt.Sprintf(`(%[1]s.user_id = ? OR %[1]s.project_id IN %[2]s)`, alias, editor), append([]any{actor.ID()}, eargs...)
}

// projectByRefVisible resolves a project prefix for resolveRequestID without
// leaking hidden project keys in ambiguity errors (WP-2191).
func (s *Service) projectByRefVisible(ctx context.Context, q queryer, actor *Actor, projRef, reqRef string) (*Project, error) {
	p, err := s.projectByRef(ctx, q, projRef)
	if err == nil {
		return p, nil
	}
	if errors.Is(err, ErrNotFound) {
		return nil, notFound("request " + reqRef)
	}
	if !IsInvalid(err) {
		return nil, err
	}
	rows, qerr := q.QueryContext(ctx, `SELECT id, key, name, parent_id FROM projects`)
	if qerr != nil {
		return nil, qerr
	}
	var all []*Project
	for rows.Next() {
		var pr Project
		var parent sql.NullInt64
		if serr := rows.Scan(&pr.ID, &pr.Key, &pr.Name, &parent); serr != nil {
			rows.Close()
			return nil, serr
		}
		pr.ParentID = ptrInt(parent)
		all = append(all, &pr)
	}
	rows.Close()
	if rerr := rows.Err(); rerr != nil {
		return nil, rerr
	}
	var vis []*Project
	for _, h := range matchProjectRef(all, projRef) {
		role, rerr := s.projectRole(ctx, q, actor, h.ID)
		if rerr != nil {
			return nil, rerr
		}
		if role > RoleNone {
			vis = append(vis, h)
		}
	}
	switch len(vis) {
	case 0:
		return nil, notFound("request " + reqRef)
	case 1:
		return s.projectByID(ctx, q, vis[0].ID)
	}
	opts := make([]string, len(vis))
	for i, h := range vis {
		opts[i] = h.Key
	}
	return nil, invalid("%q could be %s; use the key", projRef, strings.Join(opts, " or "))
}

type requestProjectKey struct{}

// WithRequestProject attaches a preferred project ref (key, name, or "me") to
// ctx so bare request refs like R-12 disambiguate to that project before
// reporting ambiguity, while keeping explicit PROJ:R-12 and unambiguous
// cross-project lookups working (WP-2690).
func WithRequestProject(ctx context.Context, project string) context.Context {
	project = strings.TrimSpace(project)
	if project == "" {
		return ctx
	}
	return context.WithValue(ctx, requestProjectKey{}, project)
}

func requestProjectFrom(ctx context.Context) string {
	v, _ := ctx.Value(requestProjectKey{}).(string)
	return v
}

type requestCand struct {
	id      int64
	session sql.NullInt64
	project sql.NullInt64
}

func (s *Service) matchRequestProject(ctx context.Context, q queryer, actor *Actor, cands []requestCand, projHint, ref string, number int, vis string, vargs []any) (int64, bool) {
	if strings.EqualFold(projHint, "me") {
		for _, c := range cands {
			if !c.project.Valid {
				return c.id, true
			}
		}
		var id int64
		if err := q.QueryRowContext(ctx, `SELECT r.id FROM requests r WHERE r.project_id IS NULL AND r.user_id = ? AND r.number = ? AND `+vis+` LIMIT 1`,
			append([]any{actor.ID(), number}, vargs...)...).Scan(&id); err == nil {
			return id, true
		}
		return 0, false
	}
	p, err := s.projectByRefVisible(ctx, q, actor, projHint, ref)
	if err != nil || p == nil {
		return 0, false
	}
	for _, c := range cands {
		if c.project.Valid && c.project.Int64 == p.ID {
			return c.id, true
		}
	}
	var id int64
	if err := q.QueryRowContext(ctx, `SELECT r.id FROM requests r WHERE r.project_id = ? AND r.number = ? AND `+vis+` LIMIT 1`,
		append([]any{p.ID, number}, vargs...)...).Scan(&id); err == nil {
		return id, true
	}
	return 0, false
}

// resolveRequestID finds a request the actor may see from a reference: a
// number (the id), R-12 (the preferred project's, the session's, then the only
// one), or KEY:R-12 / me:R-12.
func (s *Service) resolveRequestID(ctx context.Context, q queryer, actor *Actor, ref string) (int64, error) {
	ref = strings.TrimSpace(ref)
	if actor == nil || actor.User == nil {
		return 0, ErrUnauthorized
	}
	vis, vargs := requestVisible(actor, "r")
	if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
		var id int64
		err := q.QueryRowContext(ctx, `SELECT r.id FROM requests r WHERE r.id = ? AND `+vis, append([]any{n}, vargs...)...).Scan(&id)
		if err != nil {
			return 0, notFound("request " + ref)
		}
		return id, nil
	}
	m := requestRefRE.FindStringSubmatch(ref)
	if m == nil {
		return 0, notFound("request " + ref)
	}
	number, _ := strconv.Atoi(m[2])
	var rows *sql.Rows
	var err error
	projRef := strings.TrimSpace(m[1])
	switch {
	case strings.EqualFold(projRef, "me"):
		rows, err = q.QueryContext(ctx, `SELECT r.id, r.session_id, r.project_id FROM requests r WHERE r.project_id IS NULL AND r.user_id = ? AND r.number = ? AND `+vis,
			append([]any{actor.ID(), number}, vargs...)...)
	case projRef != "":
		p, perr := s.projectByRefVisible(ctx, q, actor, projRef, ref)
		if perr != nil {
			return 0, perr
		}
		rows, err = q.QueryContext(ctx, `SELECT r.id, r.session_id, r.project_id FROM requests r
			WHERE r.project_id = ? AND r.number = ? AND `+vis, append([]any{p.ID, number}, vargs...)...)
	default:
		rows, err = q.QueryContext(ctx, `SELECT r.id, r.session_id, r.project_id FROM requests r WHERE r.number = ? AND `+vis+` ORDER BY r.id DESC LIMIT 20`,
			append([]any{number}, vargs...)...)
	}
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var cands []requestCand
	for rows.Next() {
		var c requestCand
		if err := rows.Scan(&c.id, &c.session, &c.project); err != nil {
			return 0, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(cands) == 0 {
		return 0, notFound("request " + ref)
	}
	if len(cands) == 1 {
		return cands[0].id, nil
	}
	for _, c := range cands {
		if actor.Session != 0 && c.session.Valid && c.session.Int64 == actor.Session {
			return c.id, nil
		}
	}
	if projRef == "" {
		if projHint := requestProjectFrom(ctx); projHint != "" {
			if id, ok := s.matchRequestProject(ctx, q, actor, cands, projHint, ref, number, vis, vargs); ok {
				return id, nil
			}
		}
	}
	if projRef == "" && actor.Session != 0 {
		var sessProj sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT project_id FROM agent_sessions WHERE id = ?`, actor.Session).Scan(&sessProj); err == nil && sessProj.Valid {
			for _, c := range cands {
				if c.project.Valid && c.project.Int64 == sessProj.Int64 {
					return c.id, nil
				}
			}
		}
	}
	var keys []string
	for _, c := range cands {
		var key string
		if c.project.Valid {
			_ = q.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = ?`, c.project.Int64).Scan(&key)
		}
		keys = append(keys, requestRef(key, number))
	}
	return 0, invalid("%s could be %s; use the full reference", strings.ToUpper(ref), strings.Join(keys, " or "))
}

const requestCols = `r.id, r.project_id, r.number, r.user_id, r.session_id, r.issue_id, r.agent, r.kind, r.title, r.body, r.state, r.payload,
	r.answer, r.decision, r.note, r.via, r.decided_by, r.decided_at, r.delivered_at, r.snoozed_until, r.apply_path, r.result, r.error, r.created_at, r.updated_at, r.source, r.followup, r.followup_on, r.blocking`

func (s *Service) scanRequest(sc interface{ Scan(...any) error }) (*Request, error) {
	var r Request
	var payload, result string
	var decidedBy, decidedAt, deliveredAt, snoozed sql.NullInt64
	var created, updated int64
	var source, followOn string
	if err := sc.Scan(&r.ID, &r.projectID, &r.Number, &r.userID, &r.sessionID, &r.issueID, &r.Agent, &r.Kind, &r.Title, &r.Body, &r.State, &payload,
		&r.Answer, &r.Decision, &r.Note, &r.Via, &decidedBy, &decidedAt, &deliveredAt, &snoozed, &r.ApplyPath, &result, &r.Error, &created, &updated, &source, &r.Followup, &followOn, &r.Blocking); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(followOn), &r.FollowupOn)
	r.Auto = source == requestAuto
	var p requestPayload
	_ = json.Unmarshal([]byte(payload), &p)
	r.Questions, r.Answers, r.Message, r.Tool, r.files, r.EnvRead = p.Questions, p.Answers, p.Message, p.Tool, p.Files, p.EnvRead
	r.filerRunnerJob, r.filerScoped, r.filerScope = p.FilerRunnerJob, p.FilerScoped, p.FilerScope
	_ = json.Unmarshal([]byte(result), &r.Result)
	if decidedBy.Valid {
		r.DecidedBy = &UserRef{ID: decidedBy.Int64}
	}
	r.DecidedAt, r.DeliveredAt, r.SnoozedUntil = ptrTime(decidedAt), ptrTime(deliveredAt), ptrTime(snoozed)
	r.CreatedAt, r.UpdatedAt = msTime(created), msTime(updated)
	r.Quiet = r.quiet()
	return &r, nil
}

// loadRequests runs a query selecting requestCols (from requests r) and
// fills people, projects, sessions, tasks and cells in batched queries. full
// adds diffs and every cell run.
func (s *Service) loadRequests(ctx context.Context, actor *Actor, full bool, where string, args ...any) ([]*Request, error) {
	// #nosec G202 -- requestCols is a constant and where is built from fixed clauses with bound args
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+requestCols+` FROM requests r WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	var list []*Request
	for rows.Next() {
		r, err := s.scanRequest(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return list, s.fillRequests(ctx, actor, full, list)
}

// requestRefs looks up the projects, sessions and issues requests (and
// refused calls) name, by id; issues the actor mayn't see are left out.
func (s *Service) requestRefs(ctx context.Context, actor *Actor, projects, sessions, issues []int64) (map[int64]*SessionProject, map[int64]*RequestSession, map[int64]*IssueRef, error) {
	pnames := map[int64]*SessionProject{}
	if len(projects) > 0 {
		// #nosec G202 -- only ? placeholders are joined in
		rows, err := s.db.R.QueryContext(ctx, `SELECT id, key, name FROM projects WHERE id IN (`+placeholders(len(projects))+`)`, int64Args(projects)...)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var p SessionProject
			if err := rows.Scan(&p.ID, &p.Key, &p.Name); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			pnames[p.ID] = &p
		}
		rows.Close()
	}
	snames := map[int64]*RequestSession{}
	if len(sessions) > 0 {
		now := s.nowMS()
		// #nosec G202 -- only ? placeholders are joined in
		rows, err := s.db.R.QueryContext(ctx, `SELECT id, machine, repo, branch, cwd, title, state, last_seen_at FROM agent_sessions WHERE id IN (`+placeholders(len(sessions))+`)`, int64Args(sessions)...)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var x RequestSession
			var stored string
			var seen int64
			if err := rows.Scan(&x.ID, &x.Machine, &x.Repo, &x.Branch, &x.Cwd, &x.Title, &stored, &seen); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			x.State = sessionState(stored, seen, now)
			snames[x.ID] = &x
		}
		rows.Close()
	}
	irefs := map[int64]*IssueRef{}
	if len(issues) > 0 {
		// #nosec G202 -- only ? placeholders are joined in
		rows, err := s.db.R.QueryContext(ctx, `SELECT i.id, p.key || '-' || i.number, i.title, i.type FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id IN (`+placeholders(len(issues))+`) AND `+draftsHidden(actor, "i"), int64Args(issues)...)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var ir IssueRef
			if err := rows.Scan(&ir.ID, &ir.Key, &ir.Title, &ir.Type); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			irefs[ir.ID] = &ir
		}
		rows.Close()
	}
	return pnames, snames, irefs, nil
}

func (s *Service) fillRequests(ctx context.Context, actor *Actor, full bool, list []*Request) error {
	if len(list) == 0 {
		return nil
	}
	var projects, sessions, issues, ids []int64
	for _, r := range list {
		ids = append(ids, r.ID)
		if r.projectID.Valid {
			projects = append(projects, r.projectID.Int64)
		}
		if r.sessionID.Valid {
			sessions = append(sessions, r.sessionID.Int64)
		}
		if r.issueID.Valid {
			issues = append(issues, r.issueID.Int64)
		}
	}
	pnames, snames, irefs, err := s.requestRefs(ctx, actor, projects, sessions, issues)
	if err != nil {
		return err
	}
	people := map[int64]*UserRef{}
	roles := map[int64]int{}
	byID := map[int64]*Request{}
	for _, r := range list {
		byID[r.ID] = r
		r.User = s.cachedUser(ctx, people, sql.NullInt64{Int64: r.userID, Valid: true})
		if r.DecidedBy != nil {
			r.DecidedBy = s.cachedUser(ctx, people, sql.NullInt64{Int64: r.DecidedBy.ID, Valid: true})
		}
		key := ""
		if r.projectID.Valid {
			r.Project = pnames[r.projectID.Int64]
			if r.Project != nil {
				key = r.Project.Key
			}
		}
		r.Code = fmt.Sprintf("R-%d", r.Number)
		r.Ref = requestRef(key, r.Number)
		r.URL = "/requests/" + r.Ref
		if r.sessionID.Valid {
			r.Session = snames[r.sessionID.Int64]
		}
		if r.Kind == RequestPermission && r.State == RequestOpen && r.Tool != nil && r.Session != nil && r.Session.Repo != "" {
			if r.Rules = permissionRules(r.Tool.Name, r.Tool.Input); len(r.Rules) > 0 {
				r.RuleRepo = r.Session.Repo
			}
		}
		if r.issueID.Valid {
			r.Issue = irefs[r.issueID.Int64]
		}
		r.CanDecide = s.canDecide(ctx, actor, r, roles)
		r.Files = nil
		for _, f := range r.files {
			rf := f.RequestFile
			if !full {
				rf.Diff = ""
			}
			r.Files = append(r.Files, rf)
		}
	}
	// #nosec G202 -- only ? placeholders are joined in
	crows, err := s.db.R.QueryContext(ctx, `SELECT id, request_id, n, command, dir, machine FROM request_cells WHERE request_id IN (`+placeholders(len(ids))+`) ORDER BY request_id, n`, int64Args(ids)...)
	if err != nil {
		return err
	}
	cells := map[int64]*RequestCell{}
	var cellIDs []int64
	for crows.Next() {
		var c RequestCell
		var rid int64
		if err := crows.Scan(&c.id, &rid, &c.N, &c.Command, &c.Dir, &c.Machine); err != nil {
			crows.Close()
			return err
		}
		c.Runs = []*CellRun{}
		cells[c.id] = &c
		cellIDs = append(cellIDs, c.id)
		byID[rid].Cells = append(byID[rid].Cells, &c)
	}
	crows.Close()
	if err := s.fillRunsIn(ctx, actor, list); err != nil {
		return err
	}
	if len(cellIDs) > 0 {
		// #nosec G202 -- only ? placeholders are joined in
		q := `SELECT x.id, x.cell_id, x.command, x.state, x.exit_code, x.output, x.truncated, x.error, x.run_by, x.created_at, x.finished_at, x.job_id,
			COALESCE(CASE WHEN json_valid(j.input) THEN json_extract(j.input, '$.dir') END, '')
			FROM request_cell_runs x LEFT JOIN runner_jobs j ON j.id = x.job_id WHERE x.cell_id IN (` + placeholders(len(cellIDs)) + `) ORDER BY x.id DESC`
		rrows, err := s.db.R.QueryContext(ctx, q, int64Args(cellIDs)...)
		if err != nil {
			return err
		}
		defer rrows.Close()
		for rrows.Next() {
			var run CellRun
			var cid int64
			var exit, runBy, finished, job sql.NullInt64
			var trunc int
			var created int64
			if err := rrows.Scan(&run.ID, &cid, &run.Command, &run.State, &exit, &run.Output, &trunc, &run.Error, &runBy, &created, &finished, &job, &run.Dir); err != nil {
				return err
			}
			c := cells[cid]
			if !full && len(c.Runs) >= 1 {
				continue
			}
			if len(c.Runs) >= 10 {
				continue
			}
			run.Truncated, run.CreatedAt, run.FinishedAt = trunc != 0, msTime(created), ptrTime(finished)
			if exit.Valid {
				e := int(exit.Int64)
				run.ExitCode = &e
			}
			if finished.Valid {
				run.DurationMS = finished.Int64 - created
			}
			run.RunBy = s.cachedUser(ctx, people, runBy)
			if run.State == "queued" && job.Valid {
				run.Waiting = s.jobWaiting(ctx, job.Int64)
			}
			c.Runs = append(c.Runs, &run)
		}
		if err := rrows.Err(); err != nil {
			return err
		}
	}
	if full && !actor.IsAgent() {
		for _, r := range list {
			if r.Refused, err = s.refusalsBefore(ctx, actor, r); err != nil {
				return err
			}
		}
	}
	if err := s.fillWatches(ctx, ids, byID); err != nil {
		return err
	}
	if err := s.fillRequestSafety(ctx, list); err != nil {
		return err
	}
	return s.fillRequestReviews(ctx, ids, byID)
}

// canDecide: a person (never an agent) may decide a request when it is
// theirs, or they edit its project.
func (s *Service) canDecide(ctx context.Context, actor *Actor, r *Request, roles map[int64]int) bool {
	return s.canDecideWith(ctx, s.db.R, actor, r, roles)
}

func (s *Service) canDecideWith(ctx context.Context, q queryer, actor *Actor, r *Request, roles map[int64]int) bool {
	if actor == nil || actor.User == nil || actor.IsAgent() || actor.ReadOnly {
		return false
	}
	if r.userID == actor.ID() || actor.IsAdmin() {
		return true
	}
	if !r.projectID.Valid {
		return false
	}
	role, ok := roles[r.projectID.Int64]
	if !ok {
		var rerr error
		role, rerr = s.projectRole(ctx, q, actor, r.projectID.Int64)
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "project role failed", "projectid", r.projectID.Int64, "err", rerr)
			}
		}
		if roles != nil {
			roles[r.projectID.Int64] = role
		}
	}
	return role >= RoleEditor
}

// RequestQuery narrows a request list.
type RequestQuery struct {
	State   string // open (default), answered (decided, agent not told yet), decided, snoozed, all, or one state
	Mine    bool   // only those for the actor
	Session int64
	Project string
	Kind    string
	Agent   string
	Review  string // clear, flagged, held, unheld, appropriate, concerns, misdirected
	Limit   int
	Offset  int
}

// flaggedReviewSQL matches requests whose persisted adversarial review verdict
// carries actionable objections (concerns or misdirected), regardless of
// request state or asking-session liveness (WP-2857, audit #6753.2).
const flaggedReviewSQL = `EXISTS (SELECT 1 FROM request_reviews rr WHERE rr.request_id = r.id AND rr.verdict IN ('concerns', 'misdirected'))`

// heldReviewSQL matches open requests whose persisted adversarial review
// verdict carries actionable objections (concerns or misdirected) AND whose
// asking session is still live and accepting automated delivery (not ended and
// not /wp stop'd) so a bounce can actually reach an active agent to revise or
// withdraw the request (WP-2857, audits #6700.3, #6753.1). Sessionless
// requests (including babysit-park questions), ended-session requests, and
// /wp stop'd sessions are never held out of the primary human inbox.
func heldReviewSQL(nowMS int64) (string, any) {
	cutoff := nowMS - sessionEndedAfter.Milliseconds()
	return `(r.state = 'open' AND ` + flaggedReviewSQL + ` AND r.session_id IS NOT NULL AND EXISTS (SELECT 1 FROM agent_sessions s WHERE s.id = r.session_id AND s.state != 'ended' AND s.ended_at IS NULL AND s.left_alone_at IS NULL AND s.last_seen_at > ?))`, cutoff
}

// RequestPage is a page of requests, newest first.
type RequestPage struct {
	Requests []*Request `json:"requests"`
	Total    int        `json:"total"`
	Next     int        `json:"next,omitempty"`
}

// ListRequests lists requests the actor may see: theirs, and those in
// projects they edit.
func (s *Service) ListRequests(ctx context.Context, actor *Actor, q RequestQuery) (*RequestPage, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if q.Limit <= 0 || q.Limit > 200 {
		q.Limit = 50
	}
	vis, args := requestVisible(actor, "r")
	where := []string{vis}
	now := s.nowMS()
	switch q.State {
	case "", "open":
		where, args = append(where, "r.state = 'open' AND (r.snoozed_until IS NULL OR r.snoozed_until <= ?)"), append(args, now)
	case "snoozed":
		where, args = append(where, "r.state = 'open' AND r.snoozed_until > ?"), append(args, now)
	case "answered":
		where = append(where, "r.decided_at IS NOT NULL AND r.delivered_at IS NULL AND r.via = '' AND r.state IN ("+placeholders(len(decidedStates))+")")
		for _, st := range decidedStates {
			args = append(args, st)
		}
	case "decided":
		where = append(where, "r.state IN ("+placeholders(len(decidedStates))+")")
		for _, st := range decidedStates {
			args = append(args, st)
		}
	case "all":
	default:
		if !slices.Contains(allRequestStates, q.State) {
			return nil, invalid("state must be open, answered, decided, snoozed, converted, all, or one request state")
		}
		where, args = append(where, "r.state = ?"), append(args, q.State)
	}
	if q.Mine {
		where, args = append(where, "r.user_id = ?"), append(args, actor.ID())
	}
	if q.Session != 0 {
		where, args = append(where, "r.session_id = ?"), append(args, q.Session)
	}
	if q.Project != "" {
		if strings.EqualFold(q.Project, "me") {
			where = append(where, "r.project_id IS NULL")
		} else {
			p, err := s.projectByRef(ctx, s.db.R, q.Project)
			if err != nil {
				return nil, err
			}
			if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
				return nil, err
			}
			where, args = append(where, "r.project_id = ?"), append(args, p.ID)
		}
	}
	if q.Kind != "" {
		if !slices.Contains(RequestKinds, q.Kind) {
			return nil, invalid("kind must be one of %s", strings.Join(RequestKinds, ", "))
		}
		where, args = append(where, "r.kind = ?"), append(args, q.Kind)
	}
	if q.Agent != "" {
		where, args = append(where, "lower(r.agent) LIKE ?"), append(args, "%"+strings.ToLower(q.Agent)+"%")
	}
	switch strings.ToLower(strings.TrimSpace(q.Review)) {
	case "":
	case "clear":
		where = append(where, "NOT "+flaggedReviewSQL)
	case "flagged":
		where = append(where, flaggedReviewSQL)
	case "unheld":
		held, cutoff := heldReviewSQL(now)
		where, args = append(where, "NOT "+held), append(args, cutoff)
	case "held":
		held, cutoff := heldReviewSQL(now)
		where, args = append(where, held), append(args, cutoff)
	case RequestVerdictAppropriate, RequestVerdictConcerns, RequestVerdictMisdirected:
		where, args = append(where, `EXISTS (SELECT 1 FROM request_reviews rr WHERE rr.request_id = r.id AND rr.verdict = ?)`), append(args, strings.ToLower(strings.TrimSpace(q.Review)))
	default:
		return nil, invalid("review must be clear, flagged, held, unheld, appropriate, concerns, or misdirected")
	}
	cond := strings.Join(where, " AND ")
	page := &RequestPage{Requests: []*Request{}}
	// #nosec G202 -- fixed fragments; values are bound
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests r WHERE `+cond, args...).Scan(&page.Total); err != nil {
		return nil, err
	}
	list, err := s.loadRequests(ctx, actor, false, cond+` ORDER BY r.id DESC LIMIT ? OFFSET ?`, append(args, q.Limit, q.Offset)...)
	if err != nil {
		return nil, err
	}
	if list != nil {
		page.Requests = list
	}
	if q.Offset+len(page.Requests) < page.Total {
		page.Next = q.Offset + len(page.Requests)
	}
	return page, nil
}

// sessionRequests are a session's requests, newest first.
func (s *Service) sessionRequests(ctx context.Context, actor *Actor, sessionID int64) ([]*Request, error) {
	vis, args := requestVisible(actor, "r")
	return s.loadRequests(ctx, actor, false, `r.session_id = ? AND `+vis+` ORDER BY r.id DESC LIMIT 200`, append([]any{sessionID}, args...)...)
}

// GetRequest returns a request the actor may see. An agent reading its own
// decided request counts as being told (the Stop hook won't repeat it). With
// wait, a request that is still open is held for up to that long (at most
// 25 s) until it is decided, for `wp request wait`.
func (s *Service) GetRequest(ctx context.Context, actor *Actor, ref string, wait time.Duration) (*Request, error) {
	return s.getRequest(ctx, actor, ref, wait, true)
}

// PeekRequest is GetRequest without the telling: a lookup that only asks
// whether the request exists (wp show R1 deciding between request R-1 and
// page R1) leaves its answer still to be delivered.
func (s *Service) PeekRequest(ctx context.Context, actor *Actor, ref string) (*Request, error) {
	return s.getRequest(ctx, actor, ref, 0, false)
}

func (s *Service) getRequest(ctx context.Context, actor *Actor, ref string, wait time.Duration, tell bool) (*Request, error) {
	id, err := s.resolveRequestID(ctx, s.db.R, actor, ref)
	if err != nil {
		return nil, err
	}
	if wait > 25*time.Second {
		wait = 25 * time.Second
	}
	start := time.Now()
	for {
		list, err := s.loadRequests(ctx, actor, true, `r.id = ?`, id)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return nil, notFound("request " + ref)
		}
		r := list[0]
		if r.State == RequestOpen && wait > 0 && time.Since(start) < wait {
			select {
			case <-ctx.Done():
				return r, nil
			case <-time.After(time.Second):
				continue
			}
		}
		s.fillRunner(ctx, actor, r)
		if tell && r.IsDecided() && r.DeliveredAt == nil && r.userID == actor.ID() && actor.IsAgent() {
			now := s.nowMS()
			if _, err := s.db.W.ExecContext(ctx, `UPDATE requests SET delivered_at = ? WHERE id = ? AND delivered_at IS NULL`, now, r.ID); err == nil {
				t := msTime(now)
				r.DeliveredAt = &t
			}
		}
		return r, nil
	}
}

// fillRunner says whether the actor has a runner online on the request's
// machine and, for changes, whether the target directory is allowed or a
// temporary runner job worktree (WP-904).
func (s *Service) fillRunner(ctx context.Context, actor *Actor, r *Request) {
	if r.Session == nil || (r.Kind != RequestChange && r.Kind != RequestCommand && r.Kind != RequestAction) || !r.CanDecide {
		return
	}
	rn := s.runnerOnMachine(ctx, actor.ID(), r.Session.Machine)
	online := rn != nil && rn.Online
	if rn == nil {
		// Tests may stub runnerOnline without registering a runner row.
		online = runnerOnline(ctx, s, actor.ID(), r.Session.Machine)
	}
	rr := &RequestRunner{
		Machine: r.Session.Machine,
		Online:  online,
	}
	if rn != nil {
		rr.AllowedDirs = rn.AllowedDirs
	}
	if r.Kind == RequestChange {
		dir, _ := changeTargetDir(r)
		rr.Dir = dir
		if clean, isWT := isJobWorktree(dir, rn); isWT {
			f := false
			rr.Dir = clean
			rr.Allowed = &f
			rr.JobWorktree = true
		} else if rn != nil && dir != "" {
			if clean, valid := cleanDir(dir); valid {
				rr.Dir = clean
				ok := dirAllowed(clean, rn.AllowedDirs)
				rr.Allowed = &ok
			} else {
				ok := dirAllowed(dir, rn.AllowedDirs)
				rr.Allowed = &ok
			}
		}
	}
	r.Runner = rr
}

var toolNameRE = lazyre.New(`^[A-Za-z0-9_.:*-]{1,100}$`)

// isReservedAutoToolUseID reports whether id uses the server-reserved "auto:"
// namespace (babysit, merge-line, CI fault, and automation requests).
func isReservedAutoToolUseID(id string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(id)), "auto:")
}

// CreateRequest files a request for the actor's person. Agents ask; people
// may too (a note to themselves from a script). Returns the request and
// whether it is new (a permission request repeated within ten minutes is the
// same one).
func (s *Service) CreateRequest(ctx context.Context, actor *Actor, in RequestInput) (*Request, bool, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, false, err
	}
	if in.CheckPrecedent && strings.TrimSpace(in.Kind) == RequestQuestion && !in.Force && in.envRead == nil && in.Source != requestAuto && in.ToolUseID == "" &&
		strings.TrimSpace(in.Title) != "" && len(in.Body) <= maxRequestBody && actor.Need(PermRequestsCreate) == nil {
		if _, qerr := checkQuestions(in.Questions); qerr == nil {
			// Run deterministic answered/decision/glossary precedent lookup before filing.
			// Fail closed on lookup errors so transient DB/FTS failures do not silently
			// bypass precedent deflection. When an open duplicate exists, let
			// createRequestTx handle open dedup authoritatively.
			res, lerr := s.LookupPrecedent(ctx, actor, PrecedentLookupInput{
				Title:       in.Title,
				Question:    joinQuestionsText(in.Questions),
				Body:        in.Body,
				Project:     in.Project,
				Issue:       in.Issue,
				RecordCheck: true,
			})
			if lerr != nil {
				return nil, false, lerr
			}
			if res != nil && res.OpenDuplicate == nil && len(res.Hits) > 0 {
				return nil, false, &PrecedentMatchError{Hits: res.Hits, HintText: res.HintText}
			}
		}
	}
	var id int64
	var created bool
	err := s.write(ctx, actor, func(t *tx) error {
		var sess *AgentSession
		if actor.Session != 0 {
			x, err := scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ? AND s.user_id = ?`, actor.Session, actor.ID()), s.nowMS())
			if err == nil {
				sess = x
			}
		}
		var err error
		id, created, err = s.createRequestTx(ctx, t, actor, sess, in, s.nowMS())
		return err
	})
	if err != nil {
		return nil, false, err
	}
	list, err := s.loadRequests(ctx, actor, true, `r.id = ?`, id)
	if err != nil || len(list) == 0 {
		return nil, false, err
	}
	return list[0], created, nil
}

func (s *Service) createRequestTx(ctx context.Context, t *tx, actor *Actor, sess *AgentSession, in RequestInput, at int64) (int64, bool, error) {
	in.Kind = strings.TrimSpace(in.Kind)
	if !slices.Contains(RequestKinds, in.Kind) {
		return 0, false, invalid("kind must be one of %s", strings.Join(RequestKinds, ", "))
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		return 0, false, invalid("a request needs a title")
	}
	fullTitle := in.Title
	if len([]rune(in.Title)) > maxRequestTitle {
		in.Title, in.Body = splitTitle(in.Title, in.Body, true)
	}
	if len(in.Body) > maxRequestBody {
		return 0, false, invalid("the details can be at most %d characters", maxRequestBody)
	}
	pay := requestPayload{
		Message:        strings.TrimSpace(in.Message),
		FilerRunnerJob: actor.RunnerJob,
	}
	if actor.Scope != nil {
		pay.FilerScoped = true
		pay.FilerScope = maps.Clone(actor.Scope)
	}
	if len(pay.Message) > 2000 {
		return 0, false, invalid("the commit message can be at most 2000 characters")
	}
	var cells []CellInput
	dedupe := ""
	switch in.Kind {
	case RequestQuestion:
		if in.envRead != nil {
			in.Questions = []Question{in.envRead.question()}
			pay.EnvRead = in.envRead
			dedupe = in.envRead.dedupe()
		}
		qs, err := checkQuestions(in.Questions)
		if err != nil {
			return 0, false, err
		}
		pay.Questions = qs
	case RequestChange:
		files, err := checkChangeFiles(in.Files)
		if err != nil {
			return 0, false, err
		}
		pay.Files = files
		if pay.Message == "" {
			pay.Message = fullTitle
		}
	case RequestCommand, RequestAction:
		c, err := checkCells(in.Cells)
		if err != nil {
			return 0, false, err
		}
		if in.Kind == RequestCommand && len(c) == 0 {
			return 0, false, invalid("a command request needs at least one command")
		}
		cells = c
	case RequestPermission:
		if !toolNameRE.MatchString(in.Tool) {
			return 0, false, invalid("a permission request needs the tool's name")
		}
		input := in.ToolInput
		if len(input) > 20_000 {
			input = nil
		}
		pay.Tool = &ToolCall{Name: in.Tool, Input: input, Reason: excerpt(in.Reason, 1000)}
		dedupe = toolDedupe(in.Tool, in.ToolInput)
	}
	var projectID sql.NullInt64
	var issueID sql.NullInt64
	if in.Issue != "" {
		i, _, err := s.getIssueFor(ctx, t, actor, in.Issue, RoleViewer, false)
		if err != nil {
			return 0, false, err
		}
		issueID = sql.NullInt64{Int64: i.ID, Valid: true}
		projectID = sql.NullInt64{Int64: i.ProjectID, Valid: true}
	}
	switch {
	case in.Project != "" && !strings.EqualFold(in.Project, "me"):
		p, err := s.projectByRef(ctx, t, in.Project)
		if err != nil {
			return 0, false, err
		}
		if err := s.requireProjectRole(ctx, t, actor, p.ID, RoleViewer); err != nil {
			return 0, false, err
		}
		projectID = sql.NullInt64{Int64: p.ID, Valid: true}
	case strings.EqualFold(in.Project, "me"):
		projectID = sql.NullInt64{}
	case !projectID.Valid && sess != nil && sess.projectID.Valid:
		r, rerr := s.projectRole(ctx, t, actor, sess.projectID.Int64)
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "project role failed", "projectid", sess.projectID.Int64, "err", rerr)
			}
		}
		if r > RoleNone {
			projectID = sess.projectID
		}
	}
	if in.Organization && projectID.Valid {
		var parent sql.NullInt64
		_ = t.QueryRowContext(ctx, `SELECT parent_id FROM projects WHERE id = ?`, projectID.Int64).Scan(&parent)
		if parent.Valid {
			r, rerr := s.projectRole(ctx, t, actor, parent.Int64)
			if rerr != nil {
				if readFault(rerr) {
					s.log.WarnContext(ctx, "project role failed", "project", projectID.Int64, "err", rerr)
				}
			}
			if r > RoleNone {
				projectID = parent
			}
		}
	}
	if !issueID.Valid && in.Issue == "" && !strings.EqualFold(in.Project, "me") && in.Source != requestAuto && in.ToolUseID == "" && in.envRead == nil && !isPostCompletionOrPrereqTitle(in.Title) {
		mustMatchProject := projectID.Valid || in.Organization
		if iss, err := s.resolveSingleTitleIssueTx(ctx, t, actor, projectID, mustMatchProject, in.Title); err != nil {
			return 0, false, err
		} else if iss != nil {
			issueID = sql.NullInt64{Int64: iss.ID, Valid: true}
			if !projectID.Valid {
				projectID = sql.NullInt64{Int64: iss.ProjectID, Valid: true}
			}
		}
	}
	var sessionID sql.NullInt64
	if sess != nil {
		sessionID = sql.NullInt64{Int64: sess.ID, Valid: true}
	}
	if in.envRead != nil && projectID.Valid {
		var dup int64
		err := t.QueryRowContext(ctx, `SELECT id FROM requests WHERE project_id = ? AND dedupe_key = ? AND state = 'open' ORDER BY id DESC LIMIT 1`, projectID.Int64, dedupe).Scan(&dup)
		if err == nil {
			return dup, false, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}
	if sessionID.Valid {
		var dup int64
		var err error
		switch {
		case dedupe != "":
			err = t.QueryRowContext(ctx, `SELECT id FROM requests WHERE session_id = ? AND dedupe_key = ? AND state = 'open' AND created_at > ? ORDER BY id DESC LIMIT 1`,
				sessionID.Int64, dedupe, at-permissionDedupe.Milliseconds()).Scan(&dup)
		case in.ToolUseID != "":
			err = t.QueryRowContext(ctx, `SELECT id FROM requests WHERE session_id = ? AND tool_use_id = ? LIMIT 1`, sessionID.Int64, in.ToolUseID).Scan(&dup)
		default:
			err = sql.ErrNoRows
		}
		if err == nil {
			return dup, false, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}
	if !in.Force && in.Source != requestAuto && in.ToolUseID == "" && in.envRead == nil {
		if err := s.checkFilingMootTx(ctx, t, actor, projectID, issueID, sess, in, cells); err != nil {
			return 0, false, err
		}
	}
	if in.CheckPrecedent && in.Kind == RequestQuestion && !in.Force && in.envRead == nil && in.Source != requestAuto && in.ToolUseID == "" {
		if dupID, ok, err := s.findOpenDuplicateQuestionTx(ctx, t, actor, projectID, issueID, in, at); err != nil {
			return 0, false, err
		} else if ok {
			return dupID, false, nil
		}
	}
	if !in.Force && in.envRead == nil && in.Source != requestAuto && in.ToolUseID == "" && (in.Kind == RequestCommand || in.Kind == RequestAction || in.Kind == RequestChange) {
		machine, sessRepo, sessCwd := "", "", ""
		if sess != nil {
			machine, sessRepo, sessCwd = sess.Machine, sess.Repo, sess.Cwd
		}
		if dupID, _, err := s.findOpenDuplicateNonQuestionTx(ctx, t, actor.ID(), projectID, issueID, in.Kind, in.Title, in.Body, pay.Message, machine, sessRepo, sessCwd, cells, pay.Files, 0, false, at); err != nil {
			return 0, false, err
		} else if dupID != 0 {
			return dupID, false, nil
		}
	}
	var number int
	scope := actor.ID()
	scopeExpr := "-?"
	if projectID.Valid {
		scope, scopeExpr = projectID.Int64, "?"
	}
	if err := t.QueryRowContext(ctx, `SELECT coalesce(max(number), 0) + 1 FROM requests WHERE coalesce(project_id, -user_id) = `+scopeExpr, scope).Scan(&number); err != nil {
		return 0, false, err
	}
	payload, _ := json.Marshal(pay)
	follow, followOn, err := checkFollowup(in.Followup, in.FollowupOn)
	if err != nil {
		return 0, false, err
	}
	if in.Blocking && follow == "never" {
		return 0, false, invalid("blocking is for an answer that wakes you, not followup never")
	}
	var notifyAt, filerPermissions any
	if in.Source == requestAuto {
		if actor.Permissions != nil {
			filerPermissions = permissionsJSON(actor.Permissions.List())
		}
		notifyAt = at + autoQuestionDelay.Milliseconds()
	}
	res, err := t.ExecContext(ctx, `INSERT INTO requests(project_id, number, user_id, session_id, issue_id, agent, kind, title, body, state, payload, tool_use_id, dedupe_key, created_at, updated_at, source, notify_at, followup, followup_on, blocking, filer_permissions)
		VALUES (?,?,?,?,?,?,?,?,?,'open',?,?,?,?,?,?,?,?,?,?,?)`,
		nullInt(ptrInt(projectID)), number, actor.ID(), nullInt(ptrInt(sessionID)), nullInt(ptrInt(issueID)), cmp(actor.AgentName(), agentOf(sess)), in.Kind, in.Title, in.Body,
		string(payload), in.ToolUseID, dedupe, at, at, in.Source, notifyAt, follow, followOn, in.Blocking, filerPermissions)
	if err != nil {
		return 0, false, err
	}
	id, _ := res.LastInsertId()
	machine := ""
	if sess != nil {
		machine = sess.Machine
	}
	for n, c := range cells {
		if _, err := t.ExecContext(ctx, `INSERT INTO request_cells(request_id, n, command, dir, machine) VALUES (?,?,?,?,?)`, id, n+1, c.Command, c.Dir, machine); err != nil {
			return 0, false, err
		}
	}
	if len(in.ClosesWhen) > maxWatches {
		return 0, false, invalid("a request can watch at most %d conditions", maxWatches)
	}
	for _, c := range in.ClosesWhen {
		w, err := s.checkWatch(ctx, t, actor, sess, c)
		if err != nil {
			return 0, false, err
		}
		if err := s.insertWatch(ctx, t, id, w, at); err != nil {
			return 0, false, err
		}
	}
	key := ""
	if projectID.Valid {
		_ = t.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = ?`, projectID.Int64).Scan(&key)
	}
	ref := requestRef(key, number)
	if sessionID.Valid {
		if err := s.sessionTimeline(ctx, t, sessionID.Int64, at, "request", "request", id, fmt.Sprintf("R-%d", number), "/requests/"+ref, in.Title, projectID, map[string]any{"kind": in.Kind}); err != nil {
			return 0, false, err
		}
	}
	if in.Source == requestAuto {
		t.emit(requestEvent(EvRequestUpdated, id, ref, number, in.Kind, RequestOpen, actor.ID(), projectID, sessionID, in.Title, actor.AgentName()))
		return id, true, nil
	}
	t.emit(requestEvent(EvRequestCreated, id, ref, number, in.Kind, RequestOpen, actor.ID(), projectID, sessionID, in.Title, actor.AgentName()))
	return id, true, nil
}

func agentOf(x *AgentSession) string {
	if x == nil {
		return ""
	}
	return x.Agent
}

// canonicalJSON re-encodes JSON with sorted keys, so the same tool input
// hashes the same however it was spelled.
func canonicalJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func requestEvent(kind string, id int64, ref string, number int, rkind, state string, user int64, project, session sql.NullInt64, title, agent string) *Event {
	e := &Event{Kind: kind, UserID: user, Data: map[string]any{
		"request": id, "code": fmt.Sprintf("R-%d", number), "ref": ref, "kind": rkind, "state": state, "title": title, "for": user,
	}}
	if session.Valid {
		e.Data["session"] = session.Int64
	}
	if agent != "" {
		e.Data["agent"] = agent
	}
	if project.Valid {
		e.ProjectID = project.Int64
	}
	return e
}

func checkQuestions(in []Question) ([]Question, error) {
	if len(in) == 0 {
		return nil, invalid("a question request needs at least one question")
	}
	if len(in) > maxRequestQuestions {
		return nil, invalid("at most %d questions in one request", maxRequestQuestions)
	}
	out := make([]Question, 0, len(in))
	for _, q := range in {
		q.Question = strings.TrimSpace(q.Question)
		if q.Question == "" {
			return nil, invalid("a question can't be empty")
		}
		if len(q.Question) > 4000 {
			return nil, invalid("a question can be at most 4000 characters")
		}
		if len(q.Choices) > 30 {
			return nil, invalid("at most 30 choices")
		}
		seen := map[string]bool{}
		for i := range q.Choices {
			q.Choices[i].Label = strings.TrimSpace(q.Choices[i].Label)
			if q.Choices[i].Label == "" || len(q.Choices[i].Label) > 300 {
				return nil, invalid("a choice needs a label of up to 300 characters")
			}
			if seen[q.Choices[i].Label] {
				return nil, invalid("%q is listed twice", q.Choices[i].Label)
			}
			seen[q.Choices[i].Label] = true
		}
		if q.Default != "" && len(q.Choices) > 0 && !seen[q.Default] {
			return nil, invalid("the default %q isn't one of the choices", q.Default)
		}
		out = append(out, q)
	}
	return out, nil
}

func checkCells(in []CellInput) ([]CellInput, error) {
	if len(in) > 20 {
		return nil, invalid("at most 20 commands in one request")
	}
	out := make([]CellInput, 0, len(in))
	for _, c := range in {
		c.Command = strings.TrimSpace(c.Command)
		if c.Command == "" {
			return nil, invalid("a command can't be empty")
		}
		if len(c.Command) > 8000 || len(c.Dir) > 1000 {
			return nil, invalid("a command can be at most 8000 characters and its directory 1000")
		}
		out = append(out, c)
	}
	return out, nil
}

// cleanRepoPath validates a path relative to the repo root.
func cleanRepoPath(p string) (string, error) {
	if p == "" || strings.ContainsAny(p, "\x00\\") || strings.HasPrefix(p, "/") {
		return "", invalid("%q isn't a path inside the repository", p)
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || c != p && strings.TrimSuffix(p, "/") != c {
		return "", invalid("%q isn't a path inside the repository", p)
	}
	for _, seg := range strings.Split(c, "/") {
		if seg == ".git" {
			return "", invalid("%q is inside .git", p)
		}
	}
	return c, nil
}

// cleanOutsidePath checks an absolute path of a file outside any repo: no
// "..", no empty or "." segments, nothing inside .git, not a bare root.
func cleanOutsidePath(p string) (string, error) {
	if len(p) > 1000 || strings.ContainsAny(p, "\x00\\") || !strings.HasPrefix(p, "/") {
		return "", invalid("%q isn't an absolute path", p)
	}
	if p == "/" || path.Clean(p) != p {
		return "", invalid("%q isn't a clean absolute path to a file (no .., ., doubled or trailing slashes)", p)
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == ".git" {
			return "", invalid("%q is inside .git", p)
		}
	}
	return p, nil
}

func checkChangeFiles(in []RequestFileInput) ([]storedFile, error) {
	if len(in) == 0 {
		return nil, invalid("a change request needs at least one file")
	}
	if len(in) > maxRequestFiles {
		return nil, invalid("at most %d files in one change", maxRequestFiles)
	}
	total := 0
	seen := map[string]bool{}
	out := make([]storedFile, 0, len(in))
	for _, f := range in {
		var p string
		var err error
		if f.Outside {
			p, err = cleanOutsidePath(f.Path)
		} else {
			p, err = cleanRepoPath(f.Path)
		}
		if err != nil {
			return nil, err
		}
		if f.Outside != in[0].Outside {
			return nil, invalid("a change request names files in the repository or files outside any repository, not both; file one request for each")
		}
		if f.Outside && path.Dir(p) != path.Dir(in[0].Path) {
			return nil, invalid("files outside any repository in one request must share a directory (%s); file one request for each directory", path.Dir(in[0].Path))
		}
		if seen[p] {
			return nil, invalid("%s is listed twice", p)
		}
		seen[p] = true
		if len(f.Content) > maxRequestFile || len(f.Base) > maxRequestFile {
			return nil, invalid("%s is over %d KB; change request files are text up to that size", p, maxRequestFile>>10)
		}
		total += len(f.Content) + len(f.Base)
		if total > maxRequestTotal {
			return nil, invalid("a change request can carry at most %d MB of files", maxRequestTotal>>20)
		}
		if strings.ContainsRune(f.Content, 0) || strings.ContainsRune(f.Base, 0) {
			return nil, invalid("%s looks binary; change requests carry text files", p)
		}
		isNew := f.BaseSHA == ""
		switch {
		case isNew && f.Base != "":
			return nil, invalid("%s has base content but no base_sha", p)
		case !isNew && udiff.GitBlobSHA(f.Base) != strings.ToLower(f.BaseSHA):
			return nil, invalid("%s: base_sha %s isn't the git blob of the base content sent", p, f.BaseSHA)
		case isNew && f.Delete:
			return nil, invalid("%s is new, so there is nothing to delete", p)
		case !f.Delete && f.Content == "" && isNew:
			return nil, invalid("%s: new files need content", p)
		}
		d, add, del := udiff.Unified(p, f.Base, f.Content, isNew, f.Delete)
		if f.Delete {
			f.Content = ""
		}
		out = append(out, storedFile{RequestFile: RequestFile{Path: p, Outside: f.Outside, BaseSHA: strings.ToLower(f.BaseSHA), Delete: f.Delete, New: isNew, Additions: add, Deletions: del, Diff: d}, Content: f.Content})
	}
	return out, nil
}

// toolSummary is the part of a tool call a person recognises: the command
// of Bash, the path of a file tool.
func toolSummary(tool string, input json.RawMessage) (short, full string) {
	var in map[string]any
	if json.Unmarshal(input, &in) != nil {
		return "", ""
	}
	for _, k := range []string{"command", "file_path", "path", "url", "pattern", "query", "description"} {
		if v, ok := in[k].(string); ok && v != "" {
			return excerpt(v, 160), strings.TrimSpace(v)
		}
	}
	return "", ""
}

// requestFromAskUserQuestion files a question request from the agent's
// AskUserQuestion tool call, so it is not lost if the person is away.
func (s *Service) requestFromAskUserQuestion(ctx context.Context, t *tx, actor *Actor, x *AgentSession, ev *HookEvent, at int64) error {
	var in struct {
		Questions []struct {
			Question    string `json:"question"`
			Header      string `json:"header"`
			MultiSelect bool   `json:"multiSelect"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(ev.ToolInput, &in); err != nil || len(in.Questions) == 0 {
		return nil
	}
	var qs []Question
	for _, q := range in.Questions {
		item := Question{Question: q.Question, Header: q.Header, Multi: q.MultiSelect}
		for _, o := range q.Options {
			item.Choices = append(item.Choices, Choice{Label: o.Label, Description: o.Description})
		}
		qs = append(qs, item)
	}
	qs, err := checkQuestions(qs)
	if err != nil {
		return nil
	}
	if isReservedAutoToolUseID(ev.ToolUseID) {
		s.log.WarnContext(ctx, "ask question not filed: tool_use_id uses the reserved auto: prefix")
		return nil
	}
	_, _, err = s.createRequestTx(ctx, t, actor, x, RequestInput{Kind: RequestQuestion, Title: qs[0].Question, Questions: qs, ToolUseID: ev.ToolUseID}, at)
	return err
}

// answeredInTerminal closes the question a person answered in the agent's
// own terminal (PostToolUse of AskUserQuestion).
func (s *Service) answeredInTerminal(ctx context.Context, t *tx, x *AgentSession, ev *HookEvent, at int64) error {
	if ev.ToolUseID == "" {
		return nil
	}
	var id int64
	var ref string
	var number int
	var project sql.NullInt64
	err := t.QueryRowContext(ctx, `SELECT id, number, project_id FROM requests WHERE session_id = ? AND tool_use_id = ? AND state = 'open'`, x.ID, ev.ToolUseID).Scan(&id, &number, &project)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	answer := terminalAnswer(ev.ToolResponse)
	if _, err := t.ExecContext(ctx, `UPDATE requests SET state = 'answered', decision = 'answer', via = 'terminal', answer = ?, decided_at = ?, delivered_at = ?, updated_at = ? WHERE id = ?`,
		answer, at, at, at, id); err != nil {
		return err
	}
	key := ""
	if project.Valid {
		_ = t.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = ?`, project.Int64).Scan(&key)
	}
	ref = requestRef(key, number)
	e := requestEvent(EvRequestUpdated, id, ref, number, RequestQuestion, RequestAnswered, x.userID, project, sql.NullInt64{Int64: x.ID, Valid: true}, "", x.Agent)
	e.Data["decision"] = "answered"
	e.Data["via"] = "terminal"
	t.emit(e)
	return nil
}

// terminalAnswer is the answer text out of an AskUserQuestion tool response.
func terminalAnswer(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "Answered in the terminal."
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "Answered in the terminal."
	}
	var parts []string
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch x := v.(type) {
		case string:
			if x != "" {
				parts = append(parts, strings.TrimSpace(prefix+x))
			}
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				if s, ok := x[k].(string); ok {
					parts = append(parts, k+": "+s)
					continue
				}
				walk("", x[k])
			}
		case []any:
			for _, e := range x {
				walk("", e)
			}
		}
	}
	walk("", v)
	if len(parts) == 0 {
		return "Answered in the terminal."
	}
	return excerpt(strings.Join(parts, "\n"), 1500)
}

// takeDecisions returns the session's undelivered decided requests and marks
// them delivered: those of this session and of ended earlier sessions in the
// same worktree (preserving each request's original session_id attribution and
// never stealing from live sibling sessions).
//
// A decision that needs no follow-up (WP-176: the request said never, or only
// for other answers) is left for bundled calls, the start of a turn (SessionStart,
// UserPromptSubmit), and not used to continue an agent at a Stop.
//
// When room > 0 (hooks with Claude Code's 10k additionalContext cap, WP-1869),
// fitDecisions keeps as many decisions as fit within room bytes of
// DecisionsText; overflow decisions remain undelivered for the next tool call
// or turn. If a lone decision still exceeds room after shedding Details and
// Context, waking ones wait for Stop (which has no 10k cap) while non-waking
// ones are delivered as a bounded excerpt with a `wp request show` pointer so
// they are never stranded.
func (s *Service) takeDecisions(ctx context.Context, t *tx, actor *Actor, x *AgentSession, start, bundled bool, room int) ([]*Request, error) {
	where, args := decisionsWhere(actor, x, start)
	ids, err := queryIDs(ctx, t, `SELECT r.id FROM requests r WHERE `+where+` ORDER BY r.id LIMIT 50`, args...)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	// #nosec G202 -- only ? placeholders are joined in
	list, err := s.loadRequests(ctx, actor, true, `r.id IN (`+placeholders(len(ids))+`) ORDER BY r.id`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	var quiet []int64
	for _, r := range list {
		if r.quiet() {
			quiet = append(quiet, r.ID)
		}
	}
	if len(quiet) > 0 {
		// #nosec G202 -- only ? placeholders are joined in
		if _, err := t.ExecContext(ctx, `UPDATE requests SET delivered_at = ?, batch_until = NULL WHERE id IN (`+placeholders(len(quiet))+`)`, append([]any{s.nowMS()}, int64Args(quiet)...)...); err != nil {
			return nil, err
		}
	}
	if !bundled {
		list = slices.DeleteFunc(list, func(r *Request) bool { return !r.wakes() })
	} else {
		list = slices.DeleteFunc(list, func(r *Request) bool { return r.quiet() })
	}
	if room > 0 && len(list) > 0 {
		list = fitDecisions(list, room)
	}
	ids = ids[:0]
	for _, r := range list {
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// #nosec G202 -- only ? placeholders are joined in
	if _, err := t.ExecContext(ctx, `UPDATE requests SET delivered_at = ?, batch_until = NULL WHERE id IN (`+placeholders(len(ids))+`)`, append([]any{s.nowMS()}, int64Args(ids)...)...); err != nil {
		return nil, err
	}
	return list, nil
}

// decisionSessionScopeSQL matches requests owned by sessionID or by an ended
// earlier session of the same user in the same worktree (machine + cwd), so
// SessionStart overflow from an ended session stays deliverable by later hooks
// without rewriting requests.session_id or stealing from live sibling sessions.
func decisionSessionScopeSQL(col string, sessionID, userID int64) (string, []any) {
	return `(` + col + ` = ? OR ` + col + ` IN (` +
		`SELECT prev.id FROM agent_sessions prev ` +
		`JOIN agent_sessions cur ON cur.id = ? ` +
		`WHERE prev.user_id = ? AND cur.user_id = ? ` +
		`AND cur.cwd != '' AND prev.machine = cur.machine AND prev.cwd = cur.cwd ` +
		`AND prev.state = 'ended'))`, []any{sessionID, sessionID, userID, userID}
}

// decisionsWhere selects the decisions takeDecisions, SessionBundle, and
// SessionOutstanding give: the session's own undelivered decided requests plus
// those of ended earlier sessions in the same worktree.
func decisionsWhere(actor *Actor, x *AgentSession, _ bool) (string, []any) {
	where := `r.user_id = ? AND r.decided_at IS NOT NULL AND r.delivered_at IS NULL AND r.via = '' AND r.state IN (` + placeholders(len(decidedStates)) + `)`
	args := []any{actor.ID()}
	for _, st := range decidedStates {
		args = append(args, st)
	}
	scopeSQL, scopeArgs := decisionSessionScopeSQL("r.session_id", x.ID, actor.ID())
	where += ` AND ` + scopeSQL
	args = append(args, scopeArgs...)
	return where, args
}

// checkFollowup validates a request's follow-up setting.
func checkFollowup(mode string, on []string) (string, string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	var keep []string
	for _, o := range on {
		if o = strings.TrimSpace(o); o != "" {
			keep = append(keep, o)
		}
	}
	switch {
	case mode == "" && len(keep) > 0:
		mode = "on"
	case mode == "":
		mode = "any"
	case mode == "none":
		mode = "never"
	}
	switch mode {
	case "any", "never":
		keep = nil
	case "on":
		if len(keep) == 0 {
			return "", "", invalid("followup on needs the choices or decisions that need a follow-up")
		}
		if len(keep) > 20 {
			return "", "", invalid("at most 20 follow-up choices")
		}
	default:
		return "", "", invalid("followup must be any, never or on")
	}
	raw, _ := json.Marshal(keep)
	if keep == nil {
		raw = []byte("[]")
	}
	return mode, string(raw), nil
}

// wakes: does this decision need the agent to act, so that it continues the
// agent from a stop (WP-176)? A failed or conflicting apply always does: the
// agent must know its change did not land.
func (r *Request) wakes() bool {
	switch r.State {
	case RequestFailed, RequestConflict:
		return true
	}
	if r.quiet() {
		return false
	}
	if r.Kind == RequestPermission && !r.Blocking {
		return false
	}
	if r.Decision == closedByWatch || r.Decision == closedInSession {
		return false
	}
	switch r.Followup {
	case "never":
		return false
	case "on":
		words := []string{strings.ToLower(r.Decision), strings.ToLower(r.State)}
		for _, a := range r.Answers {
			for _, c := range a.Choices {
				words = append(words, strings.ToLower(strings.TrimSpace(c)))
			}
		}
		for _, o := range r.FollowupOn {
			if slices.Contains(words, strings.ToLower(strings.TrimSpace(o))) {
				return true
			}
		}
		return false
	}
	return true
}

// quiet: a person dismissed it without a note for the agent (WP-197). That
// says only "no answer needed; carry on", which is what the agent did when it
// filed it, so the agent isn't told at all: not at a stop, not with its next
// prompt, and it isn't counted as news. It is still told when its other work
// waits on the request (blocking) or it asked to hear of a dismissal
// (--followup-on dismissed). "not a question" is Waypoint's own note, not the
// person's.
func (r *Request) quiet() bool {
	if r.State != RequestDismissed || r.Decision != "dismiss" || (r.Note != "" && r.Note != notAQuestion) || r.Blocking {
		return false
	}
	if r.Followup == "on" {
		for _, o := range r.FollowupOn {
			if o = strings.ToLower(strings.TrimSpace(o)); o == "dismiss" || o == "dismissed" {
				return false
			}
		}
	}
	return true
}

// AnsweredRequests counts the actor's decided requests the agent hasn't been
// told about, for the line `next` prints.
func (s *Service) AnsweredRequests(ctx context.Context, actor *Actor) int {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return 0
	}
	var n int
	// #nosec G202 -- only ? placeholders are joined in
	args := []any{actor.ID()}
	for _, st := range decidedStates {
		args = append(args, st)
	}
	mine := ""
	if actor.Session != 0 {
		mine, args = " AND session_id = ?", append(args, actor.Session)
	}
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE user_id = ? AND decided_at IS NOT NULL AND delivered_at IS NULL AND via = '' AND state IN (`+placeholders(len(decidedStates))+`)`+mine, args...).Scan(&n)
	return n
}

// DecisionsText is what an agent is told about decided requests: one block,
// used as the Stop hook's reason and by SessionStart.
func DecisionsText(list []*Request) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	if len(list) == 1 {
		b.WriteString("Waypoint: a request you filed was decided.\n")
	} else {
		fmt.Fprintf(&b, "Waypoint: %d requests you filed were decided.\n", len(list))
	}
	for _, r := range list {
		who := "a person"
		if r.DecidedBy != nil {
			who = r.DecidedBy.DisplayName
		}
		fmt.Fprintf(&b, "\n%s (%s) %q: ", r.Ref, r.Kind, excerpt(r.Title, 120))
		if r.Decision == closedByWatch || r.Decision == closedInSession {
			fmt.Fprintf(&b, "%s\n", cmp(r.Note, "Waypoint closed it."))
			continue
		}
		switch r.State {
		case RequestAnswered:
			fmt.Fprintf(&b, "%s answered:\n%s\n", who, r.Answer)
		case RequestApproved:
			fmt.Fprintf(&b, "%s approved it.\n", who)
			if r.Kind == RequestPermission && r.Tool != nil {
				b.WriteString(permissionApprovedText(r))
			}
		case RequestDenied:
			fmt.Fprintf(&b, "%s denied it.\n", who)
		case RequestDone:
			fmt.Fprintf(&b, "%s did it.\n", who)
		case RequestDismissed:
			fmt.Fprintf(&b, "%s dismissed it; no answer needed.\n", who)
		case RequestConverted:
			if r.Result.ConvertedToRef != "" {
				fmt.Fprintf(&b, "converted to %s for investigation by %s.\n", r.Result.ConvertedToRef, who)
			} else {
				fmt.Fprintf(&b, "converted to a bug report for investigation by %s.\n", who)
			}
		case RequestApplied:
			switch {
			case r.Result.NoChange:
				fmt.Fprintf(&b, "%s approved it, but it changed nothing: %s Nothing was written and no commit or PR was made, so the fix has NOT landed.\n", who, cmp(r.Result.Reason, "every file already had the requested content."))
			case r.Result.PRURL != "":
				fmt.Fprintf(&b, "%s approved it and Waypoint opened %s on branch %s. The change is on that branch, not in your worktree.\n", who, r.Result.PRURL, r.Result.Branch)
			case r.Result.Commit != "":
				fmt.Fprintf(&b, "%s approved it and it was applied in your worktree as commit %s.\n", who, shortSHA(r.Result.Commit))
			default:
				fmt.Fprintf(&b, "%s approved it and it was applied.\n", who)
			}
		case RequestFailed:
			if r.Kind == RequestCommand {
				fmt.Fprintf(&b, "%s ran it and it failed (%s), so it came back to you.\n", who, cmp(r.Error, "no exit code"))
				break
			}
			fmt.Fprintf(&b, "%s approved it but applying failed: %s\n", who, cmp(r.Error, "no reason given"))
		case RequestConflict:
			fmt.Fprintf(&b, "%s approved it, but the files changed since you made it, so nothing was written (%s).\n", who, cmp(r.Result.Reason, r.Error))
		}
		if r.Note != "" {
			fmt.Fprintf(&b, "Their note: %s\n", r.Note)
		}
		writeDecisionContext(&b, r)
		ranCells := false
		if r.Kind == RequestCommand || r.Kind == RequestAction {
			for _, c := range r.Cells {
				if len(c.Runs) == 0 {
					continue
				}
				run := c.Runs[0]
				if run.State == "queued" || run.State == "running" {
					continue
				}
				ranCells = true
				code := "?"
				if run.ExitCode != nil {
					code = strconv.Itoa(*run.ExitCode)
				}
				fmt.Fprintf(&b, "$ %s  (exit %s)\n%s\n", excerpt(run.Command, 200), code, tail(run.Output, 1500))
			}
		}
		if !ranCells && (r.Kind == RequestCommand || r.Kind == RequestAction) && len(r.Cells) > 0 {
			for _, c := range r.Cells[:min(len(r.Cells), 5)] {
				if cmd := strings.TrimSpace(c.Command); cmd != "" {
					fmt.Fprintf(&b, "Command: %s\n", excerpt(cmd, 200))
				}
			}
		}
	}
	out := b.String()
	if len(list) == 1 && list[0].truncateDecisionTo > 0 && len(out) > list[0].truncateDecisionTo {
		ref := cmp(list[0].Code, list[0].Ref)
		suffix := fmt.Sprintf("\n... (truncated to fit hook context; run `wp request show %s` for the full decision)\n", ref)
		if keep := list[0].truncateDecisionTo - len(suffix); keep > 0 {
			out = trimBytesUTF8(out, keep) + suffix
		}
	}
	return out
}

// decisionDetailsMax bounds the request body included in DecisionsText so the
// agent has the context it filed (saving a follow-up `wp request show` turn,
// WP-1869) while multiple decisions still fit comfortably within hook context
// limits.
const decisionDetailsMax = 1200

// writeDecisionContext appends concise request context (linked task, session
// branch/worktree, request body details, and changed file paths) so the agent
// can act on a decision without spending a turn calling `wp request show`.
func writeDecisionContext(b *strings.Builder, r *Request) {
	if r.omitDecisionContext {
		return
	}
	var meta []string
	if r.Issue != nil && r.Issue.Key != "" {
		meta = append(meta, "task "+r.Issue.Key)
	}
	if r.Session != nil {
		if r.Session.Branch != "" {
			meta = append(meta, "branch "+r.Session.Branch)
		}
		if r.Session.Cwd != "" {
			meta = append(meta, r.Session.Cwd)
		}
	}
	if len(meta) > 0 {
		fmt.Fprintf(b, "Context: %s\n", strings.Join(meta, " · "))
	}
	if !r.Auto && !r.omitDecisionDetails {
		if body := strings.TrimSpace(r.Body); body != "" {
			fmt.Fprintf(b, "Details: %s\n", excerpt(body, decisionDetailsMax))
		}
	}
	if r.Kind == RequestChange && len(r.Files) > 0 {
		shown := min(len(r.Files), 10)
		paths := make([]string, 0, shown)
		for _, f := range r.Files[:shown] {
			tag := ""
			switch {
			case f.Delete:
				tag = " (delete)"
			case f.New:
				tag = " (new)"
			case f.Additions > 0 || f.Deletions > 0:
				tag = fmt.Sprintf(" (+%d/-%d)", f.Additions, f.Deletions)
			}
			paths = append(paths, f.Path+tag)
		}
		line := strings.Join(paths, ", ")
		if len(r.Files) > shown {
			line += fmt.Sprintf(" and %d more", len(r.Files)-shown)
		}
		fmt.Fprintf(b, "Files: %s\n", line)
	}
}

// tail is the last n bytes of s, on a line boundary where possible.
func tail(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	return "…\n" + s
}

// RequestDecision is what a person decides.
type RequestDecision struct {
	Decision string   `json:"decision"` // answer, approve, deny, done, dismiss
	Answers  []Answer `json:"answers,omitempty"`
	Text     string   `json:"text,omitempty"` // a one-question answer, typed
	Note     string   `json:"note,omitempty"`
	// NotAQuestion marks a dismissal of an auto-filed question that wasn't
	// one (WP-96), so false positives can be counted.
	NotAQuestion bool   `json:"not_a_question,omitempty"`
	ApplyPath    string `json:"apply_path,omitempty"` // runner, pr; "" picks the runner if online, else a pull request
	// Rule: approving a permission request also adds this allow rule to the
	// repo's .claude/settings.json, by pull request (WP-233).
	Rule string `json:"rule,omitempty"`
}

// allowed decisions per kind.
var requestDecisions = map[string][]string{
	RequestQuestion:   {"answer", "dismiss"},
	RequestChange:     {"approve", "deny", "dismiss"},
	RequestPermission: {"approve", "deny", "dismiss"},
	RequestCommand:    {"done", "dismiss"},
	RequestAction:     {"done", "dismiss"},
}

// DecideRequest records a person's decision and, for an approved change,
// applies it. Only people decide: agents can't answer, approve or run a
// request. An agent closing one (done, dismiss) means it no longer needs
// it, so its own request is withdrawn, the note kept as the reason (WP-198).
func (s *Service) DecideRequest(ctx context.Context, actor *Actor, ref string, in RequestDecision) (*Request, error) {
	in.Decision = strings.ToLower(strings.TrimSpace(in.Decision))
	if !actor.ActsAsPerson() {
		if in.Decision == "done" || in.Decision == "dismiss" {
			r, err := s.withdrawRequest(ctx, actor, ref, in.Note, withdrawOwnOnly)
			var perm *PermissionError
			if errors.Is(err, ErrForbidden) && !errors.As(err, &perm) {
				return nil, fmt.Errorf("deciding a request is for people, not agents: %w", err)
			}
			return r, err
		}
		if err := actor.RequirePersonDirect("deciding a request"); err != nil {
			return nil, fmt.Errorf("%w; the agent that asked can take it back: wp request withdraw %s -m WHY", err, ref)
		}
	}
	if err := actor.Need(PermRequestsAnswer); err != nil {
		return nil, err
	}
	if err := actor.RequirePersonDirect("deciding a request"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	id, err := s.resolveRequestID(ctx, s.db.R, actor, ref)
	if err != nil {
		return nil, err
	}
	in.Note = strings.TrimSpace(in.Note)
	if len(in.Note) > 2000 {
		return nil, invalid("a note can be at most 2000 characters")
	}
	if in.NotAQuestion && in.Decision == "dismiss" && in.Note == "" {
		in.Note = notAQuestion
	}
	in.Rule = strings.TrimSpace(in.Rule)
	var ruleRepo *setupRepo
	if in.Rule != "" {
		if in.Decision != "approve" {
			return nil, invalid("a rule goes with an approval")
		}
		list, err := s.loadRequests(ctx, actor, false, `r.id = ?`, id)
		if err != nil {
			return nil, err
		}
		if len(list) != 1 {
			return nil, notFound("request")
		}
		if list[0].State != RequestOpen {
			return nil, invalid("%s is already %s", list[0].Code, list[0].State)
		}
		if ruleRepo, err = s.checkRuleTarget(ctx, actor, list[0], in.Rule); err != nil {
			return nil, err
		}
	}
	if in.Decision == "answer" {
		list, err := s.loadRequests(ctx, actor, true, `r.id = ?`, id)
		if err != nil {
			return nil, err
		}
		if len(list) == 1 && list[0].State == RequestOpen && list[0].EnvRead != nil {
			r := list[0]
			if !s.canDecide(ctx, actor, r, map[int64]int{}) {
				return nil, fmt.Errorf("only %s or an editor of the project can decide this: %w", userName(r.User), ErrForbidden)
			}
			answers, _, err := checkAnswers(r.Questions, in)
			if err != nil {
				return nil, err
			}
			if len(answers) != 1 || len(answers[0].Choices) == 0 {
				return nil, invalid("pick %q or %q: a typed answer records nothing", EnvReadAllow, envReadDeny)
			}
			if err := s.vouchAnswered(ctx, actor, r, answers); err != nil {
				return nil, err
			}
		}
	}
	var applyChange bool
	var tmp *Request
	var decidedState string
	var decidedNow int64
	err = s.write(ctx, actor, func(t *tx) error {
		list, err := s.loadRequestsTx(ctx, t, actor, id)
		if err != nil {
			return err
		}
		r := list
		tmp = r
		if !s.canDecide(ctx, actor, r, map[int64]int{}) {
			return fmt.Errorf("only %s or an editor of the project can decide this: %w", userName(r.User), ErrForbidden)
		}
		retry := r.State == RequestFailed && r.Kind == RequestChange && in.Decision == "approve"
		if r.State != RequestOpen && !retry {
			return invalid("%s is already %s", r.Code, r.State)
		}
		if !slices.Contains(requestDecisions[r.Kind], in.Decision) {
			return invalid("a %s request is decided with: %s", r.Kind, strings.Join(requestDecisions[r.Kind], ", "))
		}
		now := s.nowMS()
		state, answer := "", ""
		var answers []Answer
		switch in.Decision {
		case "answer":
			answers, answer, err = checkAnswers(r.Questions, in)
			if err != nil {
				return err
			}
			state = RequestAnswered
		case "approve":
			state = RequestApproved
			if r.Kind == RequestChange {
				state = RequestApplying
				applyChange = true
				switch in.ApplyPath {
				case "", "runner", "pr":
				default:
					return invalid("apply_path must be runner or pr")
				}
				if in.ApplyPath == "pr" && len(r.files) > 0 && r.files[0].Outside {
					return invalid("%s changes files outside any git repository, so there is no pull request to open; approve it with --apply runner", r.Code)
				}
				// A job worktree is gone when its job ends, so the runner can
				// never apply there, and an online runner that doesn't allow
				// the directory can't either (audit 5211.2). Refuse that
				// choice only while a pull request can be opened instead: with
				// nowhere else to send the person, the approval is recorded
				// and applying fails with the reason, which the agent is told
				// (audit 5211.1).
				if in.ApplyPath == "runner" && s.canOpenPR(ctx, t, actor, r) {
					var machine, dir string
					if r.sessionID.Valid {
						if err := t.QueryRowContext(ctx, `SELECT machine, cwd FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).Scan(&machine, &dir); err != nil && !errors.Is(err, sql.ErrNoRows) {
							return err
						}
					}
					var rn *Runner
					if machine != "" {
						rn = s.runnerOnMachine(ctx, actor.ID(), machine)
					}
					if clean, isWT := isJobWorktree(dir, rn); isWT {
						return invalid("%s was filed from temporary runner job worktree %s, which is removed when the job ends; open a pull request instead (--apply pr)", r.Code, clean)
					}
					if rn != nil && rn.Online && dir != "" && !dirAllowed(dir, rn.AllowedDirs) {
						return invalid("%s can't be applied on %s, whose runner doesn't allow %s (it allows %s); open a pull request instead (--apply pr), or start the runner with --allow and approve again", r.Code, rn.Name, dir, orNone(rn.AllowedDirs))
					}
				}
			}
		case "deny":
			state = RequestDenied
		case "done":
			state = RequestDone
		case "dismiss":
			state = RequestDismissed
		}
		if answers != nil {
			var p requestPayload
			var raw string
			if err := t.QueryRowContext(ctx, `SELECT payload FROM requests WHERE id = ?`, r.ID).Scan(&raw); err != nil {
				return err
			}
			_ = json.Unmarshal([]byte(raw), &p)
			p.Answers = answers
			b, _ := json.Marshal(p)
			if _, err := t.ExecContext(ctx, `UPDATE requests SET payload = ? WHERE id = ?`, string(b), r.ID); err != nil {
				return err
			}
		}
		r.State, r.Decision, r.Note = state, in.Decision, in.Note
		var delivered any
		if r.quiet() {
			delivered = now
		}
		if _, err := t.ExecContext(ctx, `UPDATE requests SET state = ?, decision = ?, note = ?, answer = ?, decided_by = ?, decided_at = ?, delivered_at = ?, snoozed_until = NULL,
			apply_path = ?, error = '', updated_at = ? WHERE id = ?`,
			state, in.Decision, in.Note, answer, actor.ID(), now, delivered, in.ApplyPath, now, r.ID); err != nil {
			return err
		}
		decidedState, decidedNow = state, now
		e := requestEvent(EvRequestUpdated, r.ID, r.Ref, r.Number, r.Kind, state, r.userID, r.projectID, r.sessionID, r.Title, r.Agent)
		e.Data["decision"] = decisionWord(in.Decision, state)
		if ruleRepo != nil {
			kernel.Attach(e, &permRuleJob{request: r.ID, repo: ruleRepo, rule: in.Rule})
		}
		t.emit(e)
		t.audit(AuditEntry{Action: "request." + in.Decision, Category: AuditApproval, ProjectID: derefInt(ptrInt(r.projectID)), TargetType: "request", TargetID: r.ID,
			Target: r.Ref + " " + r.Title, URL: r.URL, Detail: excerpt(cmp(answer, in.Note), 200), About: r.Agent})
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.snapshotRequestSafetyDecision(ctx, id, decidedState, decidedNow)
	if applyChange && tmp != nil {
		s.applyChange(ctx, actor, tmp.ID, in.ApplyPath)
	} else if tmp != nil {
		s.tellDecision(ctx, id)
	}
	return s.GetRequest(ctx, actor, strconv.FormatInt(id, 10), 0)
}

func userName(u *UserRef) string {
	if u == nil {
		return "the person it is for"
	}
	return u.DisplayName
}

func decisionWord(decision, state string) string {
	switch decision {
	case "answer":
		return "answered"
	case "approve":
		return cmp(map[string]string{RequestApplying: "approved"}[state], "approved")
	case "deny":
		return "denied"
	case "done":
		return "done"
	case RequestDecisionConvert, RequestConverted:
		return RequestConverted
	}
	return "dismissed"
}

// markRequestConvertedTx transitions an open request to RequestConverted inside
// the caller's write transaction, recording convertedToRef in requests.result
// JSON (WP-ADR172). Only a direct person who can decide the request may
// convert it (WP-ADR96): agents, agent shells, sessions, scoped jobs, and
// automations are always rejected. This is the Wave 1 prerequisite consumed by
// Service.ConvertRequestToBugReport (WP-2531); callers should invoke
// s.tellDecision(ctx, r.ID) after the write transaction commits so the asking
// session is notified.
func (s *Service) markRequestConvertedTx(ctx context.Context, t *tx, actor *Actor, requestID int64, convertedToRef, note string) (*Request, error) {
	if t == nil {
		return nil, errors.New("markRequestConvertedTx requires a transaction")
	}
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermRequestsAnswer); err != nil {
		return nil, err
	}
	if err := requireUnscopedDirectPerson(actor, "converting a request"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	convertedToRef = strings.TrimSpace(convertedToRef)
	if convertedToRef == "" || len(convertedToRef) > 100 || strings.ContainsAny(convertedToRef, " \t\r\n") || hasControlChar(convertedToRef) {
		return nil, invalid("converting a request needs a valid bug report reference")
	}
	note = strings.TrimSpace(note)
	if len(note) > 2000 {
		return nil, invalid("a note can be at most 2000 characters")
	}
	r, err := s.loadRequestsTx(ctx, t, actor, requestID)
	if err != nil {
		return nil, err
	}
	if !s.canDecideWith(ctx, t, actor, r, map[int64]int{}) {
		return nil, fmt.Errorf("only %s or an editor of the project can decide this: %w", userName(r.User), ErrForbidden)
	}
	if r.State != RequestOpen {
		return nil, invalid("%s is already %s", r.Code, r.State)
	}
	resObj := r.Result
	resObj.ConvertedToRef = convertedToRef
	rawResult, err := json.Marshal(resObj)
	if err != nil {
		return nil, err
	}
	now := s.nowMS()
	r.State = RequestConverted
	r.Decision = RequestDecisionConvert
	r.Note = note
	r.Result = resObj
	r.Quiet = false
	res, err := t.ExecContext(ctx, `UPDATE requests SET state = ?, decision = ?, note = ?, result = ?, decided_by = ?, decided_at = ?, delivered_at = NULL, snoozed_until = NULL, error = '', updated_at = ? WHERE id = ? AND state = 'open'`,
		RequestConverted, RequestDecisionConvert, note, string(rawResult), actor.ID(), now, now, r.ID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, invalid("%s is no longer open", r.Code)
	}
	decidedBy := actor.User.Ref()
	r.DecidedBy = &decidedBy
	decidedAt := msTime(now)
	r.DecidedAt = &decidedAt
	r.DeliveredAt = nil
	r.SnoozedUntil = nil
	r.Error = ""
	r.UpdatedAt = decidedAt
	e := requestEvent(EvRequestUpdated, r.ID, r.Ref, r.Number, r.Kind, RequestConverted, r.userID, r.projectID, r.sessionID, r.Title, r.Agent)
	e.Data["decision"] = decisionWord(RequestDecisionConvert, RequestConverted)
	e.Data["converted_to_ref"] = convertedToRef
	t.emit(e)
	detail := convertedToRef
	if note != "" {
		detail = convertedToRef + " — " + note
	}
	t.audit(AuditEntry{
		Action:     "request.convert",
		Category:   AuditApproval,
		ProjectID:  derefInt(ptrInt(r.projectID)),
		TargetType: "request",
		TargetID:   r.ID,
		Target:     r.Ref + " " + r.Title,
		URL:        r.URL,
		Detail:     excerpt(detail, 200),
		About:      r.Agent,
	})
	return r, nil
}

func hasControlChar(s string) bool {
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// loadRequestsQ loads one request using any queryer (s.db.R or *tx).
func (s *Service) loadRequestsQ(ctx context.Context, q queryer, actor *Actor, id int64) (*Request, error) {
	r, err := s.scanRequest(q.QueryRowContext(ctx, `SELECT `+requestCols+` FROM requests r WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("request")
	}
	if err != nil {
		return nil, err
	}
	var key string
	if r.projectID.Valid {
		_ = q.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = ?`, r.projectID.Int64).Scan(&key)
	}
	r.Code = fmt.Sprintf("R-%d", r.Number)
	r.Ref = requestRef(key, r.Number)
	r.URL = "/requests/" + r.Ref
	r.User = &UserRef{ID: r.userID}
	if u, err := s.userByID(ctx, q, r.userID); err == nil {
		ref := u.Ref()
		r.User = &ref
	}
	return r, nil
}

// loadRequestsTx loads one request inside a transaction (so it sees the
// state the writer holds).
func (s *Service) loadRequestsTx(ctx context.Context, t *tx, actor *Actor, id int64) (*Request, error) {
	return s.loadRequestsQ(ctx, t, actor, id)
}

// checkAnswers validates a person's answers against the questions and
// composes the text the agent reads.
func checkAnswers(qs []Question, in RequestDecision) ([]Answer, string, error) {
	answers := in.Answers
	if len(answers) == 0 && strings.TrimSpace(in.Text) != "" && len(qs) == 1 {
		answers = []Answer{{Text: in.Text}}
	}
	if len(answers) != len(qs) {
		return nil, "", invalid("answer all %d question%s", len(qs), plural(len(qs)))
	}
	for i, a := range answers {
		q := qs[i]
		a.Text = strings.TrimSpace(a.Text)
		if len(a.Text) > 20_000 {
			return nil, "", invalid("an answer can be at most 20000 characters")
		}
		if len(a.Choices) == 0 && a.Text == "" {
			return nil, "", invalid("answer %q", excerpt(q.Question, 80))
		}
		if len(a.Choices) > 1 && !q.Multi {
			return nil, "", invalid("%q takes one choice", excerpt(q.Question, 80))
		}
		for _, c := range a.Choices {
			if !slices.ContainsFunc(q.Choices, func(x Choice) bool { return x.Label == c }) {
				return nil, "", invalid("%q isn't a choice of %q", c, excerpt(q.Question, 80))
			}
		}
		answers[i] = a
	}
	var parts []string
	for i, a := range answers {
		line := strings.Join(a.Choices, ", ")
		if a.Text != "" {
			if line != "" {
				line += ": "
			}
			line += a.Text
		}
		if len(qs) == 1 {
			parts = append(parts, line)
		} else {
			parts = append(parts, qs[i].Question+"\n→ "+line)
		}
	}
	return answers, strings.Join(parts, "\n\n"), nil
}

// SnoozeRequest hides an open request until a time (nil brings it back).
func (s *Service) SnoozeRequest(ctx context.Context, actor *Actor, ref string, until *time.Time) (*Request, error) {
	if err := actor.Need(PermRequestsAnswer); err != nil {
		return nil, err
	}
	if err := actor.RequirePersonDirect("snoozing a request"); err != nil {
		return nil, err
	}
	if until != nil && (until.Before(s.now()) || until.After(s.now().AddDate(1, 0, 0))) {
		return nil, invalid("snooze until a time within the next year")
	}
	id, err := s.resolveRequestID(ctx, s.db.R, actor, ref)
	if err != nil {
		return nil, err
	}
	err = s.write(ctx, actor, func(t *tx) error {
		r, err := s.loadRequestsTx(ctx, t, actor, id)
		if err != nil {
			return err
		}
		if !s.canDecide(ctx, actor, r, map[int64]int{}) {
			return ErrForbidden
		}
		if r.State != RequestOpen {
			return invalid("%s is already %s", r.Code, r.State)
		}
		var v any
		if until != nil {
			v = until.UnixMilli()
		}
		if _, err := t.ExecContext(ctx, `UPDATE requests SET snoozed_until = ?, updated_at = ? WHERE id = ?`, v, s.nowMS(), r.ID); err != nil {
			return err
		}
		e := requestEvent(EvRequestUpdated, r.ID, r.Ref, r.Number, r.Kind, r.State, r.userID, r.projectID, r.sessionID, r.Title, r.Agent)
		e.Data["decision"] = "snoozed"
		t.emit(e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetRequest(ctx, actor, strconv.FormatInt(id, 10), 0)
}

// withdrawScope controls whether withdrawRequest accepts only the asking
// agent/person (DecideRequest done/dismiss) or also another unrestricted agent
// withdrawing an ended-session moot question (WithdrawRequest).
type withdrawScope int

const (
	withdrawOwnOnly withdrawScope = iota
	withdrawEndedMootAsk
)

// isServerAgent reports whether name uses a reserved Waypoint server-subsystem
// prefix (case-insensitive).
func isServerAgent(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(low, "waypoint/") || strings.HasPrefix(low, "automation/")
}

// canWithdrawEndedAsk reports whether actor (a different agent on the same
// user's account) may withdraw r as a moot agent-filed question whose asking
// session has ended (WP-2459). Fails closed if the asking session row is missing.
func (s *Service) canWithdrawEndedAsk(ctx context.Context, q queryer, actor *Actor, r *Request, now int64) (bool, error) {
	if actor == nil || actor.User == nil || r.userID != actor.ID() {
		return false, nil
	}
	if actor.Restricted() || actor.Scope != nil || actor.RunnerJob != 0 || actor.Automation != nil || actor.MCP {
		return false, nil
	}
	if r.Kind != RequestQuestion || r.EnvRead != nil {
		return false, nil
	}
	if r.Agent == "" || isServerAgent(r.Agent) || !r.sessionID.Valid {
		return false, nil
	}
	var toolUseID string
	if err := q.QueryRowContext(ctx, `SELECT tool_use_id FROM requests WHERE id = ?`, r.ID).Scan(&toolUseID); err != nil {
		return false, err
	}
	if isReservedAutoToolUseID(toolUseID) {
		return false, nil
	}
	var state string
	var lastSeen int64
	var endedAt sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT state, last_seen_at, ended_at FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).Scan(&state, &lastSeen, &endedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return endedAt.Valid || sessionState(state, lastSeen, now) == SessionEnded, nil
}

// isSameRequestAsker reports whether actor is the exact authenticated agent
// (and, when session-bound, the exact session) that filed r, an in-process
// server subsystem withdrawing its own server-filed request (e.g.
// waypoint/babysit withdrawing a settled park question), or the person
// themselves acting directly (not from an agent shell, session, automation, or
// scoped runner job).
func isSameRequestAsker(actor *Actor, r *Request) bool {
	if actor == nil || actor.User == nil || r.userID != actor.ID() {
		return false
	}
	if actor.ActsAsPerson() && actor.Scope == nil && actor.RunnerJob == 0 {
		return true
	}
	// Person-filed requests (r.Agent == "") are never withdrawn by agents or agent shells.
	if r.Agent == "" {
		return false
	}
	// In-process server subsystems (e.g. waypoint/babysit in babysit_assess.go)
	// have TokenID == 0 and no external agent/session/job/MCP/automation context.
	if isServerAgent(r.Agent) {
		return actor.TokenID == 0 && actor.AgentEnv == "" && actor.Session == 0 && !actor.Restricted() && actor.Scope == nil && actor.RunnerJob == 0 && actor.Automation == nil && !actor.MCP && strings.EqualFold(actor.AgentName(), r.Agent)
	}
	// External agent callers must never claim a server agent identity, and
	// MCP/automation/scoped/job actors cannot bypass via name matching.
	if isServerAgent(actor.AgentName()) || actor.MCP || actor.Automation != nil {
		return false
	}
	if actor.AgentName() != r.Agent {
		return false
	}
	// When the request was filed from a session, require the exact same session ID.
	// When sessionless, require the caller also be sessionless and unrestricted so
	// a weaker agent session sharing a generic harness name cannot bypass gates.
	if r.sessionID.Valid {
		return actor.Session == r.sessionID.Int64
	}
	return actor.Session == 0 && !actor.Restricted() && actor.Scope == nil && actor.RunnerJob == 0
}

// isEligibleCrossAgentWithdrawer reports whether actor passes the baseline
// account and privilege requirements for cross-agent withdrawal on r.
func isEligibleCrossAgentWithdrawer(actor *Actor, r *Request) bool {
	if actor == nil || actor.User == nil || r.userID != actor.ID() {
		return false
	}
	if actor.Restricted() || actor.Scope != nil || actor.RunnerJob != 0 || actor.Automation != nil || actor.MCP {
		return false
	}
	// Person-filed requests (r.Agent == "") are never withdrawn by agents.
	return r.Agent != ""
}

// requireUnscopedDirectPerson enforces that actor is a signed-in person acting
// directly, not an agent, permission token, agent shell, session, automation,
// or scoped runner job (WP-ADR96).
func requireUnscopedDirectPerson(actor *Actor, what string) error {
	if actor == nil || actor.User == nil {
		return ErrUnauthorized
	}
	if err := actor.RequirePersonDirect(what); err != nil {
		return err
	}
	if actor.Scope != nil || actor.RunnerJob != 0 {
		return kernel.Forbidden("%s is for people, not scoped jobs", what)
	}
	return nil
}

// canWithdrawOwnerOrAdmin reports whether actor is a direct person who is a
// global admin or an owner of r's project (WP-1983, WP-ADR172). Agents, agent
// shells, sessions, scoped jobs, and automations are always rejected.
func (s *Service) canWithdrawOwnerOrAdmin(ctx context.Context, t *tx, actor *Actor, r *Request) (bool, error) {
	if requireUnscopedDirectPerson(actor, "withdrawing another user's request") != nil {
		return false, nil
	}
	if actor.IsAdmin() {
		return true, nil
	}
	if !r.projectID.Valid {
		return false, nil
	}
	role, err := s.projectRole(ctx, t, actor, r.projectID.Int64)
	if err != nil {
		return false, err
	}
	return role >= RoleOwner, nil
}

// prepareCrossAgentWithdrawal runs OUTSIDE any SQLite write transaction
// (wplint writeclosure) when a non-owner agent calls WithdrawRequest on a
// same-account request. Request kind does NOT restrict withdrawal (WP-2858
// #7947): any agent-filed request may be withdrawn when:
//   - server-verified objective mootness holds (fast, deterministic), OR
//   - it is an ended-session agent question (WP-2459 fast path), OR
//   - the withdrawing agent's authoritative model & reasoning effort are at
//     least as strong as the filer's (and >= TierMid; TierFlagship+ for
//     waypoint/ or unrecorded filers) AND an independent cross-family
//     safety/reason assessor approves the stated -m WHY reason.
func (s *Service) prepareCrossAgentWithdrawal(ctx context.Context, actor *Actor, r *Request, reason string) (*withdrawGateApproval, error) {
	if !isEligibleCrossAgentWithdrawer(actor, r) {
		return nil, fmt.Errorf("only the agent that asked, the person it is for, a project owner, or an admin can withdraw %s: %w", r.Code, ErrForbidden)
	}
	now := s.nowMS()

	// Fast path 1: ended-session agent-filed question (WP-2459).
	if endedAsk, err := s.canWithdrawEndedAsk(ctx, s.db.R, actor, r, now); err != nil {
		return nil, err
	} else if endedAsk {
		if r.State != RequestOpen {
			return nil, invalid("%s is already %s", r.Code, r.State)
		}
		if reason == "" {
			return nil, invalid("withdrawing another agent's moot question %s requires a reason (-m WHY)", r.Code)
		}
		app := &withdrawGateApproval{endedAsk: true}
		if wm, werr := rejecterModel(ctx, s.db.R, actor); werr == nil && wm.Known() {
			app.withdrawerModel = wm.Name
			app.withdrawerEffort = wm.Effort
		}
		return app, nil
	}

	// Fast path 2: server-verified objective mootness (any request kind, zero LLM).
	if moot, err := s.evaluateObjectiveMootnessTx(ctx, s.db.R, actor, r, now); err != nil {
		return nil, err
	} else if moot != nil {
		if r.State != RequestOpen {
			return nil, invalid("%s is already %s", r.Code, r.State)
		}
		if reason == "" {
			return nil, invalid("withdrawing another agent's moot %s request %s requires a reason (-m WHY)", r.Kind, r.Code)
		}
		app := &withdrawGateApproval{moot: moot, strengthLabel: "objective_moot"}
		if wm, werr := rejecterModel(ctx, s.db.R, actor); werr == nil && wm.Known() {
			app.withdrawerModel = wm.Name
			app.withdrawerEffort = wm.Effort
		}
		return app, nil
	}

	// Path 3 (WP-2858 #7947): competent model + reasoning effort AND independent
	// cross-family assessment of the prose reason & safety. Works for any
	// request kind (question, command, action, change, permission, env-vouch,
	// waypoint/).
	withdrawer, err := rejecterModel(ctx, s.db.R, actor)
	if err != nil {
		return nil, err
	}
	filer, err := filerStrengthTx(ctx, s.db.R, r)
	if err != nil {
		return nil, err
	}
	isWP := isServerAgent(r.Agent)
	ok, strengthLabel, why := checkWithdrawerCompetence(withdrawer, filer, isWP)
	if !ok {
		return nil, fmt.Errorf("cannot withdraw %s: %s (and no server-verified objective mootness predicate holds): %w", r.Code, why, ErrForbidden)
	}
	if r.State != RequestOpen {
		return nil, invalid("%s is already %s", r.Code, r.State)
	}
	if reason == "" {
		return nil, invalid("withdrawing another agent's %s request %s requires a solid reason (-m WHY)", r.Kind, r.Code)
	}
	verdict, assessorStrength, err := s.assessAgentWithdrawal(ctx, actor, r, reason, withdrawer, filer, strengthLabel)
	if err != nil {
		return nil, err
	}
	return &withdrawGateApproval{
		withdrawerModel:  withdrawer.Name,
		withdrawerEffort: withdrawer.Effort,
		strengthLabel:    strengthLabel,
		assessorModel:    verdict.AssessorModel,
		assessorStrength: assessorStrength,
		assessment:       verdict.Assessment,
	}, nil
}

// WithdrawRequest takes back an open request: the asking session, the person
// it is for, or a project owner / global admin acting directly as a person
// (WP-1983, WP-ADR172) may withdraw it. Another unrestricted agent on the same
// user's account may withdraw any agent-filed request (regardless of kind)
// with a mandatory -m WHY reason when either:
//   - the server verifies an objective mootness predicate (command already
//     exited 0, audit findings settled, issue closed/superseded, PR merged/
//     closed, deleted ephemeral worktree, or exact duplicate), OR
//   - it is an ended-session agent question (WP-2459), OR
//   - the withdrawing agent's authoritative model & reasoning effort are at
//     least as strong as the filer's (and >= TierMid; TierFlagship+ for
//     waypoint/ or unrecorded filers) AND an independent cross-family safety
//     and reason assessor approves the withdrawal (WP-2858, Jess #7947).
//
// Full provenance (withdrawer model/strength, mootness proof or assessor
// verdict) is persisted on the request result and audited.
func (s *Service) WithdrawRequest(ctx context.Context, actor *Actor, ref, reason string) (*Request, error) {
	return s.withdrawRequest(ctx, actor, ref, reason, withdrawEndedMootAsk)
}

func (s *Service) withdrawRequest(ctx context.Context, actor *Actor, ref, reason string, scope withdrawScope) (*Request, error) {
	if err := actor.Need(PermRequestsCreate); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > 2000 {
		return nil, invalid("a reason can be at most 2000 characters")
	}
	id, err := s.resolveRequestID(ctx, s.db.R, actor, ref)
	if err != nil {
		return nil, err
	}

	// Pre-flight check outside the write transaction so cross-family reason &
	// safety assessment never holds the SQLite write lock (wplint writeclosure).
	var preApproval *withdrawGateApproval
	if scope == withdrawEndedMootAsk {
		preReq, perr := s.loadRequestsQ(ctx, s.db.R, actor, id)
		if perr != nil {
			return nil, perr
		}
		if preReq.userID == actor.ID() && !isSameRequestAsker(actor, preReq) {
			preApproval, err = s.prepareCrossAgentWithdrawal(ctx, actor, preReq, reason)
			if err != nil {
				return nil, err
			}
		}
	}

	var withdrawnNow int64
	err = s.write(ctx, actor, func(t *tx) error {
		r, err := s.loadRequestsTx(ctx, t, actor, id)
		if err != nil {
			return err
		}
		now := s.nowMS()
		withdrawnNow = now
		crossAgent := false
		ownerOverride := false
		var approval *withdrawGateApproval
		if r.userID != actor.ID() {
			ok := false
			if scope == withdrawEndedMootAsk {
				ok, err = s.canWithdrawOwnerOrAdmin(ctx, t, actor, r)
				if err != nil {
					return err
				}
			}
			if !ok {
				return fmt.Errorf("only the agent that asked, the person it is for, a project owner, or an admin can withdraw %s: %w", r.Code, ErrForbidden)
			}
			ownerOverride = true
		} else if !isSameRequestAsker(actor, r) {
			if scope != withdrawEndedMootAsk || preApproval == nil || !isEligibleCrossAgentWithdrawer(actor, r) {
				return fmt.Errorf("only the agent that asked, the person it is for, a project owner, or an admin can withdraw %s: %w", r.Code, ErrForbidden)
			}
			// Re-verify gates inside the write transaction to prevent TOCTOU.
			switch {
			case preApproval.endedAsk:
				ok, err := s.canWithdrawEndedAsk(ctx, t, actor, r, now)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("only the agent that asked, the person it is for, a project owner, or an admin can withdraw %s: %w", r.Code, ErrForbidden)
				}
			case preApproval.moot != nil:
				moot, err := s.evaluateObjectiveMootnessTx(ctx, t, actor, r, now)
				if err != nil {
					return err
				}
				if moot == nil {
					return fmt.Errorf("cannot withdraw %s: objective mootness condition no longer holds: %w", r.Code, ErrForbidden)
				}
				preApproval.moot = moot
			default:
				withdrawer, err := rejecterModel(ctx, t, actor)
				if err != nil {
					return err
				}
				filer, err := filerStrengthTx(ctx, t, r)
				if err != nil {
					return err
				}
				ok, strengthLabel, why := checkWithdrawerCompetence(withdrawer, filer, isServerAgent(r.Agent))
				if !ok {
					return fmt.Errorf("cannot withdraw %s: %s: %w", r.Code, why, ErrForbidden)
				}
				if okA, whyA := verifyWithdrawalAssessorInvariant(preApproval.assessorModel, preApproval.assessorStrength, withdrawer, effectiveWithdrawalFiler(filer, isServerAgent(r.Agent))); !okA {
					return fmt.Errorf("cannot withdraw %s: %s: %w", r.Code, whyA, ErrForbidden)
				}
				preApproval.strengthLabel = strengthLabel
			}
			approval = preApproval
			crossAgent = true
		}
		if r.State != RequestOpen {
			return invalid("%s is already %s", r.Code, r.State)
		}
		if crossAgent && reason == "" {
			return invalid("withdrawing another agent's %s request %s requires a reason (-m WHY)", r.Kind, r.Code)
		}
		var decidedBy, decidedAt any
		if ownerOverride {
			decidedBy = actor.ID()
			decidedAt = now
		}
		if approval != nil && (approval.moot != nil || approval.assessorModel != "" || approval.strengthLabel != "") {
			resObj := r.Result
			resObj.WithdrawnBy = cmp(actor.AgentName(), approval.withdrawerModel)
			if approval.strengthLabel != "" {
				resObj.WithdrawerStrength = approval.strengthLabel
			}
			if approval.moot != nil {
				resObj.MootPredicate = approval.moot.Predicate
				resObj.MootProof = approval.moot.Proof
			}
			if approval.assessorModel != "" {
				resObj.WithdrawalAssessor = approval.assessorModel
				resObj.WithdrawalAssessment = approval.assessment
			}
			rawResult, err := json.Marshal(resObj)
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE requests SET state = 'withdrawn', decision = 'withdraw', note = CASE WHEN ? != '' THEN ? ELSE note END, result = ?, decided_by = ?, decided_at = ?, delivered_at = ?, snoozed_until = NULL, updated_at = ? WHERE id = ?`,
				reason, reason, string(rawResult), decidedBy, decidedAt, now, now, r.ID); err != nil {
				return err
			}
		} else {
			if _, err := t.ExecContext(ctx, `UPDATE requests SET state = 'withdrawn', decision = 'withdraw', note = CASE WHEN ? != '' THEN ? ELSE note END, decided_by = ?, decided_at = ?, delivered_at = ?, snoozed_until = NULL, updated_at = ? WHERE id = ?`,
				reason, reason, decidedBy, decidedAt, now, now, r.ID); err != nil {
				return err
			}
		}
		e := requestEvent(EvRequestUpdated, r.ID, r.Ref, r.Number, r.Kind, RequestWithdrawn, r.userID, r.projectID, r.sessionID, r.Title, r.Agent)
		e.Data["decision"] = "withdrawn"
		if crossAgent {
			e.Data["withdrawn_by"] = actor.AgentName()
			if approval != nil {
				if approval.withdrawerModel != "" {
					e.Data["withdrawer_model"] = approval.withdrawerModel
				}
				if approval.strengthLabel != "" {
					e.Data["withdrawer_strength"] = approval.strengthLabel
				}
				if approval.moot != nil {
					e.Data["moot_predicate"] = approval.moot.Predicate
					e.Data["moot_proof"] = approval.moot.Proof
				}
				if approval.assessorModel != "" {
					e.Data["withdrawal_assessor"] = approval.assessorModel
				}
			}
		} else if ownerOverride && actor.User != nil && actor.User.Username != "" {
			e.Data["withdrawn_by_user"] = actor.User.Username
		}
		t.emit(e)
		auditDetail := reason
		if approval != nil {
			switch {
			case approval.moot != nil:
				auditDetail = fmt.Sprintf("[%s] %s (%s)", approval.moot.Predicate, reason, approval.moot.Proof)
			case approval.assessorModel != "":
				auditDetail = fmt.Sprintf("[%s | assessed by %s] %s (%s)", approval.strengthLabel, approval.assessorModel, reason, approval.assessment)
			}
		}
		t.audit(AuditEntry{Action: "request.withdraw", Category: AuditApproval, ProjectID: derefInt(ptrInt(r.projectID)), TargetType: "request", TargetID: r.ID,
			Target: r.Ref + " " + r.Title, URL: r.URL, Detail: excerpt(auditDetail, 200), About: r.Agent})
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.snapshotRequestSafetyDecision(ctx, id, RequestWithdrawn, withdrawnNow)
	return s.GetRequest(ctx, actor, strconv.FormatInt(id, 10), 0)
}

// Waiting is everything waiting on the actor, in one place (WP-D16).
type Waiting struct {
	Requests []*Request `json:"requests"` // open requests clear of adversarial review flags, newest first
	// FlaggedRequests holds open requests whose adversarial review returned
	// concerns or misdirected (WP-2857). They are held out of the primary inbox
	// and Total badge while awaiting agent revision, while remaining reachable
	// for human inspection or override.
	FlaggedRequests []*Request `json:"flagged_requests,omitempty"`
	FlaggedCount    int        `json:"flagged_count,omitempty"`
	// Design counts the design notes and edits to approve; Review the
	// agent-written content to review. Pulls would count pull requests
	// asking for your review; Waypoint doesn't hold that yet, so it is 0.
	Design int `json:"design"`
	Review int `json:"review"`
	Pulls  int `json:"pulls"`
	// Closes counts the issues agents closed that no person has reviewed
	// the close of (WP-272). A person may review them; nothing waits on it,
	// so they don't count in Total.
	Closes int `json:"closes"`
	// Outside counts the issues holding text from outside (WP-279) for you
	// to read and approve.
	Outside int `json:"outside"`
	// OutsidePulls counts the open pull requests holding text from outside
	// (WP-281) for you to read and approve.
	OutsidePulls int `json:"outside_pulls"`
	// Hooks are the repos of projects you own whose webhook isn't getting
	// through (WP-31); they count once, as one fix usually mends them all.
	Hooks []*HookProblem `json:"hooks"`
	// Total is what the Inbox badge counts, besides unread notifications.
	Total int `json:"total"`
}

// WaitingOnYou gathers what waits on the actor.
func (s *Service) WaitingOnYou(ctx context.Context, actor *Actor) (*Waiting, error) {
	return s.waitingOnYou(ctx, actor, "", "")
}

// waitingOnYou is WaitingOnYou narrowed to a project (a key) and an agent
// (a spec), for the Agents overview. Narrowed, the counts are of what the
// narrowing leaves.
func (s *Service) waitingOnYou(ctx context.Context, actor *Actor, project, agent string) (*Waiting, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	w := &Waiting{Requests: []*Request{}, Hooks: []*HookProblem{}}
	now := s.nowMS()
	baseWhere := `r.user_id = ? AND r.state = 'open' AND (r.snoozed_until IS NULL OR r.snoozed_until <= ?)`
	baseArgs := []any{actor.ID(), now}
	if project != "" {
		baseWhere += ` AND EXISTS (SELECT 1 FROM projects p WHERE p.id = r.project_id AND lower(p.key) = lower(?))`
		baseArgs = append(baseArgs, project)
	}
	if agent != "" {
		agSQL, agArgs := agentMatchSQL("r.agent", agent)
		baseWhere += ` AND ` + agSQL
		baseArgs = append(baseArgs, agArgs...)
	}
	heldSQL, heldCutoff := heldReviewSQL(now)
	queryArgs := append(slices.Clone(baseArgs), heldCutoff)
	list, err := s.loadRequests(ctx, actor, false, baseWhere+` AND NOT `+heldSQL+` ORDER BY r.id DESC LIMIT 50`, queryArgs...)
	if err != nil {
		return nil, err
	}
	if list != nil {
		w.Requests = list
	}
	flaggedList, err := s.loadRequests(ctx, actor, false, baseWhere+` AND `+heldSQL+` ORDER BY r.id DESC LIMIT 50`, queryArgs...)
	if err != nil {
		return nil, err
	}
	if flaggedList != nil {
		w.FlaggedRequests = flaggedList
	}
	var open int
	// #nosec G202 -- baseWhere and heldReviewSQL are fixed fragments with ? args
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests r WHERE `+baseWhere+` AND NOT `+heldSQL, queryArgs...).Scan(&open); err != nil {
		return nil, err
	}
	// #nosec G202 -- baseWhere and heldReviewSQL are fixed fragments with ? args
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests r WHERE `+baseWhere+` AND `+heldSQL, queryArgs...).Scan(&w.FlaggedCount); err != nil {
		return nil, err
	}
	if items, err := s.DesignReview(ctx, actor, project); err == nil {
		for _, it := range items {
			by := it.Agent
			if by == "" && it.Revision != nil {
				by = it.Revision.Agent
			}
			if agent == "" || AgentMatches(agent, by) {
				w.Design++
			}
		}
	}
	if items, err := s.listUnreviewed(ctx, actor, project, 500, []string{ReviewIssue, ReviewComment, ReviewPage, ReviewGlossary}); err == nil {
		for _, it := range items {
			if agent == "" || AgentMatches(agent, it.Agent) {
				w.Review++
			}
		}
	}
	if items, err := s.listUnreviewed(ctx, actor, project, 500, []string{ReviewClose}); err == nil {
		for _, it := range items {
			if agent == "" || AgentMatches(agent, it.Agent) {
				w.Closes++
			}
		}
	}
	if agent == "" {
		if w.Hooks, err = s.hookProblems(ctx, actor, project); err != nil {
			return nil, err
		}
		w.Outside = s.outsideWaiting(ctx, actor, project)
		w.OutsidePulls = s.outsidePullsWaiting(ctx, actor, project)
	}
	w.Total = open + w.Design + w.Review + w.Pulls + w.Outside + w.OutsidePulls
	if len(w.Hooks) > 0 {
		w.Total++
	}
	return w, nil
}
