package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Deterministic session handoff triggers (WP-2522, WP-1459, WP-ADR110 D4).
const (
	HandoffTriggerPause   = "pause"
	HandoffTriggerRelease = "release"
	HandoffTriggerLapsed  = "lapsed"
	HandoffTriggerResume  = "resume"
	HandoffTriggerManual  = "manual"
)

const (
	// SessionHandoffMaxChars is the default strict character budget (~650 tokens)
	// for the compact handoff state injected on AgentResume and `wp session state`.
	SessionHandoffMaxChars = 2400
	handoffMinChars        = 256
	handoffHardMaxChars    = 8000
	handoffKeepPerIssue    = 10
	handoffMaxPRs          = 6
	handoffMaxFindings     = 12
	handoffMaxFiles        = 20
	handoffMaxLinked       = 10
	handoffMaxDecisions    = 8
	handoffMaxCommands     = 4
)

// HandoffCheckout carries local git/worktree facts observed by the CLI or
// recorded on the session's last hook stop. Purely local/deterministic data;
// transcripts are never read or sent to any model (WP-ADR110 D4).
type HandoffCheckout struct {
	Repo      string   `json:"repo,omitempty"`
	Branch    string   `json:"branch,omitempty"`
	Worktree  string   `json:"worktree,omitempty"`
	HeadSHA   string   `json:"head_sha,omitempty"`
	TreeHash  string   `json:"tree_hash,omitempty"`
	Files     []string `json:"files,omitempty"`
	FileCount int      `json:"file_count,omitempty"`
	Unpushed  int      `json:"unpushed,omitempty"`
}

// HandoffPR is one pull request's compact state in a session handoff snapshot.
type HandoffPR struct {
	Number       int    `json:"number"`
	Repo         string `json:"repo"`
	State        string `json:"state"`
	BaseRef      string `json:"base_ref,omitempty"`
	HeadRef      string `json:"head_ref,omitempty"`
	HeadSHA      string `json:"head_sha,omitempty"`
	CIState      string `json:"ci_state,omitempty"`
	GateState    string `json:"gate_state,omitempty"`
	Mergeable    *bool  `json:"mergeable,omitempty"`
	AuditStatus  string `json:"audit_status,omitempty"`
	AuditModel   string `json:"audit_model,omitempty"`
	OpenFindings int    `json:"open_findings,omitempty"`
	URL          string `json:"url,omitempty"`
}

// HandoffFinding is one unsettled code audit finding carried across sessions.
type HandoffFinding struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	State    string `json:"state"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Title    string `json:"title"`
}

// HandoffTestEvidence is the last recorded test_evidence for the task/tree.
type HandoffTestEvidence struct {
	Outcome     string    `json:"outcome"`
	Line        string    `json:"line"`
	SHA         string    `json:"sha,omitempty"`
	Tree        string    `json:"tree,omitempty"`
	TreeMatched bool      `json:"tree_matched"`
	Commands    []string  `json:"commands,omitempty"`
	At          time.Time `json:"at"`
}

// HandoffLinkedTask is a related or session-filed task referenced by the handoff.
type HandoffLinkedTask struct {
	Key      string `json:"key"`
	Title    string `json:"title"`
	Relation string `json:"relation"`
	Status   string `json:"status,omitempty"`
}

// HandoffDecision is a linked design note / ADR touched by the task.
type HandoffDecision struct {
	ID       int64  `json:"id"`
	Code     string `json:"code,omitempty"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	Approved bool   `json:"approved,omitempty"`
}

// SessionHandoffState is a deterministic, zero-LLM structured handoff record
// surviving compaction, pause, release, lapsed claims, and resume.
type SessionHandoffState struct {
	ID               int64                `json:"id,omitempty"`
	IssueKey         string               `json:"issue_key"`
	IssueTitle       string               `json:"issue_title"`
	Status           string               `json:"status,omitempty"`
	Step             string               `json:"step,omitempty"`
	Agent            string               `json:"agent,omitempty"`
	SessionID        int64                `json:"session_id,omitempty"`
	Trigger          string               `json:"trigger"`
	CapturedAt       time.Time            `json:"captured_at"`
	Repo             string               `json:"repo,omitempty"`
	Branch           string               `json:"branch,omitempty"`
	Worktree         string               `json:"worktree,omitempty"`
	HeadSHA          string               `json:"head_sha,omitempty"`
	TreeHash         string               `json:"tree_hash,omitempty"`
	Unpushed         int                  `json:"unpushed,omitempty"`
	PullRequests     []HandoffPR          `json:"pull_requests,omitempty"`
	OpenFindings     []HandoffFinding     `json:"open_findings,omitempty"`
	TestEvidence     *HandoffTestEvidence `json:"test_evidence,omitempty"`
	Uncommitted      []string             `json:"uncommitted,omitempty"`
	UncommittedCount int                  `json:"uncommitted_count,omitempty"`
	LinkedTasks      []HandoffLinkedTask  `json:"linked_tasks,omitempty"`
	Decisions        []HandoffDecision    `json:"decisions,omitempty"`
	CompactText      string               `json:"compact_text"`
	Truncated        bool                 `json:"truncated,omitempty"`
}

// SessionHandoffInput is the payload for on-demand `wp session state`.
type SessionHandoffInput struct {
	IssueKey string           `json:"issue_key,omitempty"`
	Trigger  string           `json:"trigger,omitempty"`
	MaxChars int              `json:"max_chars,omitempty"`
	Checkout *HandoffCheckout `json:"checkout,omitempty"`
}

// sanitizeHandoffCheckout bounds and trims caller-supplied checkout metadata.
func sanitizeHandoffCheckout(in *HandoffCheckout) *HandoffCheckout {
	if in == nil {
		return nil
	}
	c := &HandoffCheckout{
		Repo:      handoffLine(in.Repo, 200),
		Branch:    handoffLine(in.Branch, 200),
		Worktree:  handoffLine(in.Worktree, 500),
		HeadSHA:   handoffLine(in.HeadSHA, 64),
		TreeHash:  handoffLine(in.TreeHash, 64),
		FileCount: max(in.FileCount, 0),
		Unpushed:  max(in.Unpushed, 0),
	}
	if len(in.Files) > 0 {
		lim := min(len(in.Files), handoffMaxFiles)
		c.Files = make([]string, 0, lim)
		for _, f := range in.Files[:lim] {
			if s := handoffLine(f, 240); s != "" {
				c.Files = append(c.Files, s)
			}
		}
		if c.FileCount < len(c.Files) {
			c.FileCount = len(c.Files)
		}
	}
	return c
}

// handoffLine flattens newlines/tabs and clips to maxRunes so external strings
// (file names, PR titles, finding titles) cannot inject fake section lines.
func handoffLine(s string, maxRunes int) string {
	s = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(strings.TrimSpace(s))
	if maxRunes > 0 && utf8.RuneCountInString(s) > maxRunes {
		return clipRunes(s, maxRunes)
	}
	return s
}

func normalizeHandoffBudget(maxChars int) int {
	if maxChars <= 0 {
		return SessionHandoffMaxChars
	}
	if maxChars < handoffMinChars {
		return handoffMinChars
	}
	if maxChars > handoffHardMaxChars {
		return handoffHardMaxChars
	}
	return maxChars
}

// FormatCompact renders st as a strictly bounded, zero-LLM plain-text summary.
// Every line is single-line sanitized; when the rendered output exceeds maxChars,
// lower-priority lines are omitted cleanly at line boundaries and truncated is true.
func (st *SessionHandoffState) FormatCompact(maxChars int) (string, bool) {
	if st == nil {
		return "", false
	}
	budget := normalizeHandoffBudget(maxChars)

	var lines []string
	header := fmt.Sprintf("Session handoff (%s", st.IssueKey)
	if st.Trigger != "" {
		header += ", " + st.Trigger
	}
	header += "):"
	lines = append(lines, header)

	task := fmt.Sprintf("Task: %s %q", st.IssueKey, handoffLine(st.IssueTitle, 100))
	if st.Status != "" {
		task += " [" + handoffLine(st.Status, 40) + "]"
	}
	if st.Step != "" {
		task += " step=" + handoffLine(st.Step, 40)
	}
	lines = append(lines, task)

	var where []string
	if st.Branch != "" {
		where = append(where, "branch="+handoffLine(st.Branch, 120))
	}
	if st.Worktree != "" {
		where = append(where, "worktree="+handoffLine(st.Worktree, 160))
	}
	if st.HeadSHA != "" {
		where = append(where, "head="+short(st.HeadSHA))
	}
	if st.Unpushed > 0 {
		where = append(where, fmt.Sprintf("unpushed=%d", st.Unpushed))
	}
	if len(where) > 0 {
		lines = append(lines, "Checkout: "+strings.Join(where, " · "))
	}

	for _, pr := range st.PullRequests {
		var parts []string
		parts = append(parts, fmt.Sprintf("#%d (%s)", pr.Number, pr.State))
		if pr.CIState != "" {
			parts = append(parts, "ci="+pr.CIState)
		}
		if pr.GateState != "" {
			parts = append(parts, "gate="+pr.GateState)
		}
		if pr.Mergeable != nil && !*pr.Mergeable {
			parts = append(parts, "conflict")
		}
		if pr.AuditStatus != "" {
			a := "audit=" + pr.AuditStatus
			if pr.AuditModel != "" {
				a += "(" + handoffLine(pr.AuditModel, 32) + ")"
			}
			parts = append(parts, a)
		}
		if pr.OpenFindings > 0 {
			parts = append(parts, fmt.Sprintf("open_findings=%d", pr.OpenFindings))
		}
		lines = append(lines, "PR: "+strings.Join(parts, " · "))
	}

	if len(st.OpenFindings) > 0 {
		lines = append(lines, fmt.Sprintf("Open findings (%d):", len(st.OpenFindings)))
		for _, f := range st.OpenFindings {
			loc := ""
			if f.Path != "" {
				loc = " " + handoffLine(f.Path, 80)
				if f.Line > 0 {
					loc += fmt.Sprintf(":%d", f.Line)
				}
			}
			lines = append(lines, fmt.Sprintf("  - [%s] %s%s %s", f.Severity, f.ID, loc, handoffLine(f.Title, 90)))
		}
	}

	if te := st.TestEvidence; te != nil {
		match := "stale"
		if te.TreeMatched {
			match = "tree-matched"
		}
		ref := ""
		if te.Tree != "" {
			ref = " tree=" + short(te.Tree)
		} else if te.SHA != "" {
			ref = " sha=" + short(te.SHA)
		}
		lines = append(lines, fmt.Sprintf("Tests: %s (%s%s): %s", te.Outcome, match, ref, handoffLine(te.Line, 140)))
	}

	if st.UncommittedCount > 0 || len(st.Uncommitted) > 0 {
		cnt := max(st.UncommittedCount, len(st.Uncommitted))
		shown := st.Uncommitted[:min(len(st.Uncommitted), 8)]
		summary := strings.Join(shown, ", ")
		if cnt > len(shown) {
			if summary != "" {
				summary += fmt.Sprintf(" (+%d more)", cnt-len(shown))
			} else {
				summary = fmt.Sprintf("%d files", cnt)
			}
		}
		lines = append(lines, fmt.Sprintf("Uncommitted (%d): %s", cnt, summary))
	}

	if len(st.LinkedTasks) > 0 {
		var parts []string
		for _, lt := range st.LinkedTasks[:min(len(st.LinkedTasks), 6)] {
			item := lt.Key
			if lt.Relation != "" {
				item += "(" + lt.Relation + ")"
			}
			if lt.Status != "" {
				item += "[" + lt.Status + "]"
			}
			parts = append(parts, item)
		}
		lines = append(lines, "Linked tasks: "+strings.Join(parts, ", "))
	}

	if len(st.Decisions) > 0 {
		var parts []string
		for _, d := range st.Decisions[:min(len(st.Decisions), 6)] {
			label := fmt.Sprintf("#%d", d.ID)
			if d.Code != "" {
				label = d.Code
			}
			parts = append(parts, label+" "+handoffLine(d.Title, 50))
		}
		lines = append(lines, "Decisions: "+strings.Join(parts, "; "))
	}

	full := strings.Join(lines, "\n")
	if len(full) <= budget {
		return full, false
	}

	const suffix = "\n… (truncated; run `wp session state --json` for full state)"
	limit := max(budget-len(suffix), 64)
	var b strings.Builder
	for i, line := range lines {
		addLen := len(line)
		if i > 0 {
			addLen++
		}
		if b.Len()+addLen > limit {
			if b.Len() == 0 {
				b.WriteString(clipUTF8Bytes(line, limit))
			}
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	return b.String() + suffix, true
}

func clipUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out
}

// GetSessionHandoff builds a deterministic, zero-LLM handoff state snapshot for
// ref (or the caller's active session task when ref is empty) without writing.
func (s *Service) GetSessionHandoff(ctx context.Context, actor *Actor, ref string, checkout *HandoffCheckout, maxChars int) (*SessionHandoffState, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return nil, ErrUnauthorized
	}
	issue, err := s.resolveHandoffIssue(ctx, s.db.R, actor, ref, RoleViewer)
	if err != nil {
		return nil, err
	}
	agent := agentLabel(actor, "")
	return s.buildHandoffState(ctx, s.db.R, actor, issue, agent, actor.Session, HandoffTriggerManual, sanitizeHandoffCheckout(checkout), maxChars)
}

// SaveSessionHandoff builds and persists an on-demand deterministic handoff snapshot.
func (s *Service) SaveSessionHandoff(ctx context.Context, actor *Actor, in SessionHandoffInput) (*SessionHandoffState, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return nil, ErrUnauthorized
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	trigger := strings.TrimSpace(in.Trigger)
	switch trigger {
	case "", HandoffTriggerManual, HandoffTriggerPause, HandoffTriggerRelease, HandoffTriggerLapsed, HandoffTriggerResume:
		if trigger == "" {
			trigger = HandoffTriggerManual
		}
	default:
		return nil, invalid("unknown handoff trigger %q", trigger)
	}
	agent := agentLabel(actor, "")
	co := sanitizeHandoffCheckout(in.Checkout)
	var st *SessionHandoffState
	err := s.write(ctx, actor, func(t *tx) error {
		issue, err := s.resolveHandoffIssue(ctx, t, actor, in.IssueKey, RoleEditor)
		if err != nil {
			return err
		}
		st, err = s.persistHandoffStateTx(ctx, t, actor, issue, agent, actor.Session, trigger, co, in.MaxChars)
		return err
	})
	if err != nil {
		return nil, err
	}
	return st, nil
}

// LatestSessionHandoff returns the most recently persisted handoff snapshot for
// the issue (or nil when none has been persisted yet).
func (s *Service) LatestSessionHandoff(ctx context.Context, actor *Actor, ref string) (*SessionHandoffState, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return nil, ErrUnauthorized
	}
	issue, err := s.resolveHandoffIssue(ctx, s.db.R, actor, ref, RoleViewer)
	if err != nil {
		return nil, err
	}
	return s.loadLatestHandoffState(ctx, s.db.R, issue.ID)
}

// resolveHandoffIssue resolves ref, or falls back to the caller's active session
// issue or currently claimed issue when ref is empty.
func (s *Service) resolveHandoffIssue(ctx context.Context, q queryer, actor *Actor, ref string, role int) (*Issue, error) {
	if strings.TrimSpace(ref) != "" {
		i, _, err := s.getIssueFor(ctx, q, actor, ref, role, false)
		return i, err
	}
	if actor.Session > 0 {
		var issueID sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT issue_id FROM agent_sessions WHERE id = ? AND user_id = ?`, actor.Session, actor.ID()).Scan(&issueID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if issueID.Valid && issueID.Int64 > 0 {
			i, _, err := s.getIssueFor(ctx, q, actor, itoa64(issueID.Int64), role, false)
			return i, err
		}
	}
	if id := agentLabel(actor, ""); id != "" {
		var issueID int64
		err := q.QueryRowContext(ctx, `SELECT id FROM issues WHERE claimed_by = ? AND claimed_until > ? ORDER BY claimed_at DESC, id DESC LIMIT 1`, id, s.nowMS()).Scan(&issueID)
		if err == nil && issueID > 0 {
			i, _, err := s.getIssueFor(ctx, q, actor, itoa64(issueID), role, false)
			return i, err
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return nil, invalid("no active task found for this session; pass a task key (e.g. `wp session state WP-123`)")
}

// persistHandoffStateTx builds and stores a deterministic handoff snapshot inside
// an existing write transaction, keeping at most handoffKeepPerIssue rows per issue.
func (s *Service) persistHandoffStateTx(ctx context.Context, t *tx, actor *Actor, issue *Issue, agent string, sessionID int64, trigger string, checkout *HandoffCheckout, maxChars int) (*SessionHandoffState, error) {
	st, err := s.buildHandoffState(ctx, t, actor, issue, agent, sessionID, trigger, checkout, maxChars)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("marshal session handoff state: %w", err)
	}
	now := s.nowMS()
	var sid any
	if st.SessionID > 0 {
		sid = st.SessionID
	}
	res, err := t.ExecContext(ctx, `INSERT INTO session_handoff_states
		(project_id, issue_id, session_id, agent, trigger, branch, worktree, head_sha, tree_hash, state_json, compact_text, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		issue.ProjectID, issue.ID, sid, st.Agent, st.Trigger, st.Branch, st.Worktree, st.HeadSHA, st.TreeHash, string(raw), st.CompactText, now)
	if err != nil {
		return nil, err
	}
	if id, err := res.LastInsertId(); err == nil {
		st.ID = id
	}
	// Prune older snapshots for this issue beyond handoffKeepPerIssue.
	if _, err := t.ExecContext(ctx, `DELETE FROM session_handoff_states
		WHERE issue_id = ? AND id NOT IN (
			SELECT id FROM session_handoff_states WHERE issue_id = ? ORDER BY created_at DESC, id DESC LIMIT ?
		)`, issue.ID, issue.ID, handoffKeepPerIssue); err != nil {
		return nil, err
	}
	return st, nil
}

// loadLatestHandoffState loads the most recent persisted snapshot for issueID.
func (s *Service) loadLatestHandoffState(ctx context.Context, q queryer, issueID int64) (*SessionHandoffState, error) {
	var id int64
	var raw, compact string
	err := q.QueryRowContext(ctx, `SELECT id, state_json, compact_text FROM session_handoff_states
		WHERE issue_id = ? ORDER BY created_at DESC, id DESC LIMIT 1`, issueID).Scan(&id, &raw, &compact)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st SessionHandoffState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, fmt.Errorf("decode session handoff state %d: %w", id, err)
	}
	st.ID = id
	if st.CompactText == "" {
		st.CompactText = compact
	}
	return &st, nil
}

// buildHandoffState assembles a deterministic, zero-LLM handoff state from
// authoritative DB tables plus any caller-supplied/session/prior checkout facts.
func (s *Service) buildHandoffState(ctx context.Context, q queryer, actor *Actor, issue *Issue, agent string, sessionID int64, trigger string, checkout *HandoffCheckout, maxChars int) (*SessionHandoffState, error) {
	st := &SessionHandoffState{
		IssueKey:   issue.Key,
		IssueTitle: issue.Title,
		Status:     issue.Status.Name,
		Step:       issue.Step,
		Agent:      agent,
		SessionID:  sessionID,
		Trigger:    trigger,
		CapturedAt: s.now().UTC(),
	}
	if st.Agent == "" {
		st.Agent = issue.ClaimedBy
	}

	// Merge checkout context: caller-supplied > live agent_sessions/work_state > latest persisted snapshot.
	prev, err := s.loadLatestHandoffState(ctx, q, issue.ID)
	if err != nil {
		return nil, err
	}
	s.fillHandoffCheckout(ctx, q, issue.ID, sessionID, checkout, prev, st)

	// Linked PRs and their latest review/audit state.
	prs, prIDs, err := s.handoffPRs(ctx, q, issue, st.Repo, st.Branch)
	if err != nil {
		return nil, err
	}
	st.PullRequests = prs

	// Open review/audit findings from the PRs or review rounds of this issue.
	findings, byPR, err := s.handoffOpenFindings(ctx, q, issue.ID, prIDs)
	if err != nil {
		return nil, err
	}
	st.OpenFindings = findings
	for idx := range st.PullRequests {
		if idx < len(prIDs) {
			st.PullRequests[idx].OpenFindings = byPR[prIDs[idx]]
		}
	}

	// Last tree-matched test_evidence (falling back to head SHA, then issue latest).
	te, err := s.handoffTestEvidence(ctx, q, issue.ProjectID, issue.ID, st.Repo, st.HeadSHA, st.TreeHash)
	if err != nil {
		return nil, err
	}
	st.TestEvidence = te

	// Linked tasks (issue_relations + session-created issues) and linked decisions.
	linked, err := s.handoffLinkedTasks(ctx, q, actor, issue.ID, st.SessionID)
	if err != nil {
		return nil, err
	}
	st.LinkedTasks = linked

	decisions, err := s.handoffDecisions(ctx, q, actor, issue.ID)
	if err != nil {
		return nil, err
	}
	st.Decisions = decisions

	st.CompactText, st.Truncated = st.FormatCompact(maxChars)
	return st, nil
}

func (s *Service) fillHandoffCheckout(ctx context.Context, q queryer, issueID, sessionID int64, co *HandoffCheckout, prev *SessionHandoffState, st *SessionHandoffState) {
	// 1. Caller-supplied live checkout facts win.
	if co != nil {
		st.Repo = co.Repo
		st.Branch = co.Branch
		st.Worktree = co.Worktree
		st.HeadSHA = co.HeadSHA
		st.TreeHash = co.TreeHash
		st.Unpushed = co.Unpushed
		if len(co.Files) > 0 || co.FileCount > 0 {
			st.Uncommitted = co.Files
			st.UncommittedCount = max(co.FileCount, len(co.Files))
		}
	}

	// 2. Fill missing fields from agent_sessions (caller's session, else latest session on issue).
	var sessID int64
	var cwd, repo, branch, rawWS string
	var row *sql.Row
	if sessionID > 0 {
		row = q.QueryRowContext(ctx, `SELECT id, cwd, repo, branch, work_state FROM agent_sessions WHERE id = ?`, sessionID)
	} else {
		row = q.QueryRowContext(ctx, `SELECT id, cwd, repo, branch, work_state FROM agent_sessions WHERE issue_id = ? ORDER BY last_seen_at DESC, id DESC LIMIT 1`, issueID)
	}
	if err := row.Scan(&sessID, &cwd, &repo, &branch, &rawWS); err == nil {
		if st.SessionID == 0 {
			st.SessionID = sessID
		}
		if st.Repo == "" {
			st.Repo = repo
		}
		if st.Branch == "" {
			st.Branch = branch
		}
		if st.Worktree == "" {
			st.Worktree = cwd
		}
		if rawWS != "" {
			var ws workState
			if json.Unmarshal([]byte(rawWS), &ws) == nil && len(ws.Checkouts) > 0 {
				pick := ws.Checkouts[0]
				for _, c := range ws.Checkouts {
					if (st.Branch != "" && c.Branch == st.Branch) || (st.Worktree != "" && c.Top == st.Worktree) {
						pick = c
						break
					}
				}
				if st.Branch == "" {
					st.Branch = pick.Branch
				}
				if st.Worktree == "" {
					st.Worktree = pick.Top
				}
				if co == nil {
					if st.Unpushed == 0 {
						st.Unpushed = pick.Unpushed
					}
					if len(st.Uncommitted) == 0 && (len(pick.Files) > 0 || pick.FileCount > 0) {
						lim := min(len(pick.Files), handoffMaxFiles)
						st.Uncommitted = append([]string(nil), pick.Files[:lim]...)
						st.UncommittedCount = max(pick.FileCount, len(st.Uncommitted))
					}
				}
			}
		}
	}

	// 3. Carry forward checkout metadata from the latest persisted snapshot when still absent.
	if prev != nil {
		if st.Repo == "" {
			st.Repo = prev.Repo
		}
		if st.Branch == "" {
			st.Branch = prev.Branch
		}
		if st.Worktree == "" {
			st.Worktree = prev.Worktree
		}
		if st.HeadSHA == "" {
			st.HeadSHA = prev.HeadSHA
		}
		if st.TreeHash == "" {
			st.TreeHash = prev.TreeHash
		}
		if co == nil {
			if st.Unpushed == 0 {
				st.Unpushed = prev.Unpushed
			}
			if len(st.Uncommitted) == 0 && st.UncommittedCount == 0 && (len(prev.Uncommitted) > 0 || prev.UncommittedCount > 0) {
				lim := min(len(prev.Uncommitted), handoffMaxFiles)
				st.Uncommitted = append([]string(nil), prev.Uncommitted[:lim]...)
				st.UncommittedCount = max(prev.UncommittedCount, len(st.Uncommitted))
			}
		}
	}
}

func (s *Service) handoffPRs(ctx context.Context, q queryer, issue *Issue, repo, branch string) ([]HandoffPR, []int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.id, p.number, p.repo, p.state, p.base_ref, p.head_ref, p.head_sha,
		p.ci_state, p.gate_state, p.mergeable, p.url,
		coalesce((SELECT a.status FROM code_audits a WHERE a.pr_id = p.id ORDER BY a.id DESC LIMIT 1), ''),
		coalesce((SELECT a.model FROM code_audits a WHERE a.pr_id = p.id ORDER BY a.id DESC LIMIT 1), '')
		FROM pull_requests p
		WHERE EXISTS (
			SELECT 1 FROM external_links el
			WHERE el.issue_id = ? AND el.kind = 'pull'
			  AND (el.url = p.url OR (el.repo = p.repo COLLATE NOCASE AND el.number = p.number))
		) OR (
			? != '' AND p.head_ref = ? AND p.state IN ('open', 'draft')
			AND (? = '' OR p.repo = ? COLLATE NOCASE)
			AND EXISTS (SELECT 1 FROM project_repos pr WHERE pr.project_id = ? AND pr.forge_id = p.forge_id AND pr.repo = p.repo COLLATE NOCASE)
		)
		ORDER BY CASE p.state WHEN 'open' THEN 0 WHEN 'draft' THEN 1 ELSE 2 END, p.updated_at DESC, p.id DESC
		LIMIT ?`,
		issue.ID, branch, branch, repo, repo, issue.ProjectID, handoffMaxPRs)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []HandoffPR
	var ids []int64
	for rows.Next() {
		var id int64
		var pr HandoffPR
		var mergeable sql.NullInt64
		if err := rows.Scan(&id, &pr.Number, &pr.Repo, &pr.State, &pr.BaseRef, &pr.HeadRef, &pr.HeadSHA,
			&pr.CIState, &pr.GateState, &mergeable, &pr.URL, &pr.AuditStatus, &pr.AuditModel); err != nil {
			return nil, nil, err
		}
		if mergeable.Valid {
			pr.Mergeable = ptr(mergeable.Int64 != 0)
		}
		out = append(out, pr)
		ids = append(ids, id)
	}
	return out, ids, rows.Err()
}

func (s *Service) handoffOpenFindings(ctx context.Context, q queryer, issueID int64, prIDs []int64) ([]HandoffFinding, map[int64]int, error) {
	byPR := map[int64]int{}
	// Collect audit IDs associated with the issue's review rounds or linked PRs.
	var args []any
	var clauses []string
	clauses = append(clauses, `a.id IN (SELECT audit_id FROM work_log WHERE issue_id = ? AND kind = 'review' AND audit_id IS NOT NULL)`)
	args = append(args, issueID)
	if len(prIDs) > 0 {
		ph := make([]string, len(prIDs))
		for i, id := range prIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		clauses = append(clauses, `a.pr_id IN (`+strings.Join(ph, ",")+`)`)
	}
	query := `SELECT f.audit_id, f.ordinal, f.severity, f.state, f.path, f.line, f.title, a.pr_id
		FROM code_audit_findings f
		JOIN code_audits a ON a.id = f.audit_id
		WHERE a.status = 'done'
		  AND (f.state = 'open' OR (f.state = 'confirmed' AND f.issue_id IS NULL))
		  AND (` + strings.Join(clauses, " OR ") + `)
		ORDER BY CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END,
		         f.audit_id DESC, f.ordinal ASC`
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []HandoffFinding
	for rows.Next() {
		var auditID int64
		var ordinal int
		var f HandoffFinding
		var prID sql.NullInt64
		if err := rows.Scan(&auditID, &ordinal, &f.Severity, &f.State, &f.Path, &f.Line, &f.Title, &prID); err != nil {
			return nil, nil, err
		}
		if prID.Valid {
			byPR[prID.Int64]++
		}
		if len(out) < handoffMaxFindings {
			f.ID = fmt.Sprintf("%d.%d", auditID, ordinal)
			out = append(out, f)
		}
	}
	return out, byPR, rows.Err()
}

func (s *Service) handoffTestEvidence(ctx context.Context, q queryer, projectID, issueID int64, repo, headSHA, treeHash string) (*HandoffTestEvidence, error) {
	var e *TestEvidence
	var err error
	matched := false
	if treeHash != "" {
		e, err = scanEvidence(q.QueryRowContext(ctx, evidenceSelect+`
			WHERE project_id = ? AND tree = ? AND (issue_id = ? OR (? != '' AND repo = ? COLLATE NOCASE))
			ORDER BY updated_at DESC, id DESC LIMIT 1`, projectID, treeHash, issueID, repo, repo))
		if err != nil {
			return nil, err
		}
		if e != nil {
			matched = true
		}
	}
	if e == nil && headSHA != "" {
		e, err = scanEvidence(q.QueryRowContext(ctx, evidenceSelect+`
			WHERE project_id = ? AND sha = ? AND (issue_id = ? OR (? != '' AND repo = ? COLLATE NOCASE))
			ORDER BY updated_at DESC, id DESC LIMIT 1`, projectID, headSHA, issueID, repo, repo))
		if err != nil {
			return nil, err
		}
		if e != nil {
			matched = treeHash == "" || e.Tree == treeHash
		}
	}
	if e == nil {
		e, err = scanEvidence(q.QueryRowContext(ctx, evidenceSelect+`
			WHERE project_id = ? AND issue_id = ?
			ORDER BY updated_at DESC, id DESC LIMIT 1`, projectID, issueID))
		if err != nil {
			return nil, err
		}
		if e != nil {
			matched = treeHash != "" && e.Tree == treeHash
		}
	}
	if e == nil {
		return nil, nil
	}
	out := &HandoffTestEvidence{
		Outcome:     e.Outcome,
		Line:        e.Line,
		SHA:         e.SHA,
		Tree:        e.Tree,
		TreeMatched: matched,
		At:          e.At,
	}
	for _, r := range e.Runs {
		if r.Command != "" && !slices.Contains(out.Commands, r.Command) {
			out.Commands = append(out.Commands, handoffLine(r.Command, 120))
			if len(out.Commands) >= handoffMaxCommands {
				break
			}
		}
	}
	return out, nil
}

func (s *Service) handoffLinkedTasks(ctx context.Context, q queryer, actor *Actor, issueID, sessionID int64) ([]HandoffLinkedTask, error) {
	vis, vargs := visibleSQL("i.project_id", actor)
	draftCond := ""
	if actor != nil && actor.HidesDrafts() {
		draftCond = " AND i.draft = 0"
	}
	seen := map[string]bool{}
	var out []HandoffLinkedTask

	// 1. Explicit relations in issue_relations (both directions).
	args := append([]any{issueID, issueID, issueID, issueID}, vargs...)
	rows, err := q.QueryContext(ctx, `SELECT p.key || '-' || i.number, i.title,
		CASE WHEN r.source_id = ? THEN r.kind
		     WHEN r.kind = 'blocks' THEN 'blocked_by'
		     WHEN r.kind = 'follows' THEN 'followed_by'
		     WHEN r.kind = 'duplicates' THEN 'duplicated_by'
		     WHEN r.kind = 'supersedes' THEN 'superseded_by'
		     ELSE r.kind END,
		coalesce(st.name, '')
		FROM issue_relations r
		JOIN issues i ON i.id = CASE WHEN r.source_id = ? THEN r.target_id ELSE r.source_id END
		JOIN projects p ON p.id = i.project_id
		LEFT JOIN statuses st ON st.id = i.status_id
		WHERE (r.source_id = ? OR r.target_id = ?) AND `+vis+draftCond+`
		ORDER BY r.id DESC LIMIT ?`, append(args, handoffMaxLinked)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var lt HandoffLinkedTask
		if err := rows.Scan(&lt.Key, &lt.Title, &lt.Relation, &lt.Status); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !seen[lt.Key] {
			seen[lt.Key] = true
			out = append(out, lt)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// 2. Tasks filed during this session or originated from this issue.
	if len(out) < handoffMaxLinked {
		rem := handoffMaxLinked - len(out)
		var sargs []any
		cond := `(i.session_issue_id = ? OR i.origin_issue_id = ?)`
		sargs = append(sargs, issueID, issueID)
		if sessionID > 0 {
			cond = `(i.session_id = ? OR i.session_issue_id = ? OR i.origin_issue_id = ?)`
			sargs = []any{sessionID, issueID, issueID}
		}
		sargs = append(sargs, issueID)
		sargs = append(sargs, vargs...)
		sargs = append(sargs, rem)
		srows, err := q.QueryContext(ctx, `SELECT p.key || '-' || i.number, i.title, coalesce(st.name, '')
			FROM issues i
			JOIN projects p ON p.id = i.project_id
			LEFT JOIN statuses st ON st.id = i.status_id
			WHERE `+cond+` AND i.id != ? AND `+vis+draftCond+`
			ORDER BY i.id DESC LIMIT ?`, sargs...)
		if err != nil {
			return nil, err
		}
		for srows.Next() {
			var lt HandoffLinkedTask
			if err := srows.Scan(&lt.Key, &lt.Title, &lt.Status); err != nil {
				_ = srows.Close()
				return nil, err
			}
			lt.Relation = "filed_in_session"
			if !seen[lt.Key] && len(out) < handoffMaxLinked {
				seen[lt.Key] = true
				out = append(out, lt)
			}
		}
		if err := srows.Err(); err != nil {
			_ = srows.Close()
			return nil, err
		}
		if err := srows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) handoffDecisions(ctx context.Context, q queryer, actor *Actor, issueID int64) ([]HandoffDecision, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT n.id, n.project_id, n.kind, n.title, n.approved_at, n.number
		FROM design_notes n
		WHERE n.requested_issue_id = ?
		   OR n.id IN (
				SELECT CASE WHEN src_type = 'design' THEN src_id ELSE dst_id END
				FROM knowledge_links
				WHERE (src_type = 'design' AND dst_type = 'issue' AND dst_id = ?)
				   OR (src_type = 'issue' AND src_id = ? AND dst_type = 'design')
		   )
		ORDER BY n.id DESC LIMIT ?`, issueID, issueID, issueID, handoffMaxDecisions*2)
	if err != nil {
		return nil, err
	}
	type rawNote struct {
		id         int64
		projectID  sql.NullInt64
		kind       string
		title      string
		approvedAt sql.NullInt64
		number     sql.NullInt64
	}
	var notes []rawNote
	for rows.Next() {
		var r rawNote
		if err := rows.Scan(&r.id, &r.projectID, &r.kind, &r.title, &r.approvedAt, &r.number); err != nil {
			_ = rows.Close()
			return nil, err
		}
		notes = append(notes, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []HandoffDecision
	for _, r := range notes {
		if len(out) >= handoffMaxDecisions {
			break
		}
		if actor != nil {
			role, err := s.scopeRole(ctx, q, actor, ptrInt(r.projectID))
			if err != nil || role < RoleViewer {
				continue
			}
		}
		out = append(out, HandoffDecision{
			ID:       r.id,
			Code:     designCodeOf(r.number),
			Kind:     r.kind,
			Title:    r.title,
			Approved: r.approvedAt.Valid,
		})
	}
	return out, nil
}

// captureLapsedHandoffs persists a deterministic "lapsed" handoff snapshot for
// each issue whose claim is about to expire in expireRuns.
func (s *Service) captureLapsedHandoffs(ctx context.Context, now int64) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT i.id, i.claimed_by,
		coalesce((SELECT r.session_id FROM agent_runs r WHERE r.issue_id = i.id AND r.agent = i.claimed_by ORDER BY r.id DESC LIMIT 1), 0)
		FROM issues i
		WHERE i.claimed_by != '' AND i.claimed_until IS NOT NULL AND i.claimed_until <= ?
		  AND NOT EXISTS (SELECT 1 FROM agent_runs WHERE agent_runs.issue_id = i.id AND agent_runs.agent = i.claimed_by AND agent_runs.ended_at IS NULL AND `+runHeldForReview+`)`, now)
	if err != nil {
		s.log.WarnContext(ctx, "handoff: list lapsed claims", "err", err)
		return
	}
	type lapsedItem struct {
		issueID   int64
		agent     string
		sessionID int64
	}
	var items []lapsedItem
	for rows.Next() {
		var it lapsedItem
		if err := rows.Scan(&it.issueID, &it.agent, &it.sessionID); err != nil {
			s.log.WarnContext(ctx, "handoff: scan lapsed claim", "err", err)
			_ = rows.Close()
			return
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "handoff: iterate lapsed claims", "err", err)
		_ = rows.Close()
		return
	}
	_ = rows.Close()
	if len(items) == 0 {
		return
	}
	sys := SystemActor()
	for _, it := range items {
		err := s.write(ctx, sys, func(t *tx) error {
			issue, err := s.issueByID(ctx, t, it.issueID, false)
			if err != nil {
				return err
			}
			_, err = s.persistHandoffStateTx(ctx, t, sys, issue, it.agent, it.sessionID, HandoffTriggerLapsed, nil, SessionHandoffMaxChars)
			return err
		})
		if err != nil {
			s.log.WarnContext(ctx, "handoff: persist lapsed snapshot", "issue_id", it.issueID, "err", err)
		}
	}
}
