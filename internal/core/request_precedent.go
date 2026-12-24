package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/precedent"
)

// Re-exported precedent types so internal/api imports only internal/core (WP-ADR151).
type (
	PrecedentQuery        = precedent.Query
	PrecedentCandidate    = precedent.Candidate
	PrecedentHit          = precedent.Hit
	PrecedentLookupResult = precedent.LookupResult
	AnsweredSummary       = precedent.AnsweredSummary
	RequestsReportQuery   = precedent.ReportQuery
	RequestsReport        = precedent.RequestsReport
)

// PrecedentLookupInput describes a question or topic being checked before filing
// a human request or while building a brief (WP-2515).
type PrecedentLookupInput struct {
	Title        string `json:"title"`
	Question     string `json:"question"`
	Body         string `json:"body"`
	Project      string `json:"project"`
	Issue        string `json:"issue"`
	Limit        int    `json:"limit"`
	AnsweredOnly bool   `json:"answered_only"`
	RecordCheck  bool   `json:"record_check"`
}

// RelevantAnsweredQuery asks for compact decided/answered requests relevant to
// the current actor (undelivered answers) or task/topic.
type RelevantAnsweredQuery struct {
	Issue           string
	Project         string
	Title           string
	Query           string
	Limit           int
	UndeliveredOnly bool
}

// PromoteRequestInput turns a decided request into durable Waypoint knowledge
// (a decision note, glossary entry, or agent instruction) linked back to the request.
type PromoteRequestInput struct {
	To      string   `json:"to"`      // decision, glossary, instruction
	Title   string   `json:"title"`   // optional override (decision/instruction)
	Term    string   `json:"term"`    // optional override (glossary)
	Body    string   `json:"body"`    // optional override (body/definition)
	Project string   `json:"project"` // optional project override
	Aliases []string `json:"aliases"` // glossary only
	Avoid   []string `json:"avoid"`   // glossary only
	Scope   string   `json:"scope"`   // instruction only: any, main, subagent
	Moment  string   `json:"moment"`  // instruction only: start, compact
}

// PromoteResult reports what PromoteRequest created and linked.
type PromoteResult struct {
	To          string `json:"to"`
	TargetType  string `json:"target_type"`
	TargetID    int64  `json:"target_id"`
	TargetCode  string `json:"target_code,omitempty"`
	TargetTitle string `json:"target_title"`
	Approved    bool   `json:"approved"`
	LinkID      int64  `json:"link_id"`
	RequestRef  string `json:"request_ref"`
}

// PrecedentMatchError is returned by CreateRequest when a new question matches
// existing answered precedent (answered request, active decision, or glossary
// term) and Force is false (WP-2515).
type PrecedentMatchError struct {
	Hits     []PrecedentHit
	HintText string
}

func (e *PrecedentMatchError) Error() string {
	if e == nil || e.HintText == "" {
		return "existing precedent matches this question; pass force to file a new request anyway"
	}
	return "existing precedent matches this question (not filed):\n" + e.HintText + "\nApply the precedent above, or re-run with force/--new to file a new request anyway."
}

// Unwrap allows callers checking errors.Is(err, ErrConflict) to treat precedent deflection as a conflict.
func (e *PrecedentMatchError) Unwrap() error { return ErrConflict }

// FormatPrecedentHints formats precedent hits within strict char bounds.
func FormatPrecedentHints(hits []PrecedentHit, maxHits, maxChars int) string {
	return precedent.FormatHints(hits, maxHits, maxChars)
}

// FormatAnsweredBlock formats compact answered request summaries within strict char bounds.
func FormatAnsweredBlock(header string, items []AnsweredSummary, maxItems, maxChars int) string {
	return precedent.FormatAnsweredBlock(header, items, maxItems, maxChars)
}

// FormatAnsweredBlockForProject formats compact answered request summaries,
// shortening refs that belong to currentProject.
func FormatAnsweredBlockForProject(header, currentProject string, items []AnsweredSummary, maxItems, maxChars int) string {
	return precedent.FormatAnsweredBlockForProject(header, currentProject, items, maxItems, maxChars)
}

func (s *Service) requestKItem(ctx context.Context, q queryer, actor *Actor, id int64) (*KItem, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	vis, vargs := requestVisible(actor, "r")
	var number int
	var title, kind, state, projKey string
	// #nosec G202 -- vis is built from fixed SQL fragments with bound args
	err := q.QueryRowContext(ctx, `SELECT r.number, r.title, r.kind, r.state, coalesce(p.key, '')
		FROM requests r LEFT JOIN projects p ON p.id = r.project_id
		WHERE r.id = ? AND `+vis, append([]any{id}, vargs...)...).Scan(&number, &title, &kind, &state, &projKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("request")
	}
	if err != nil {
		return nil, err
	}
	return &KItem{
		Type:       KRequest,
		ID:         id,
		Key:        requestRef(projKey, number),
		Title:      title,
		Kind:       kind,
		State:      state,
		ProjectKey: projKey,
	}, nil
}

func (s *Service) canEditRequestSource(ctx context.Context, q queryer, actor *Actor, id int64) (*int64, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	vis, vargs := requestVisible(actor, "r")
	var userID int64
	var projID sql.NullInt64
	// #nosec G202 -- vis is built from fixed SQL fragments with bound args
	err := q.QueryRowContext(ctx, `SELECT r.user_id, r.project_id FROM requests r WHERE r.id = ? AND `+vis,
		append([]any{id}, vargs...)...).Scan(&userID, &projID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("request")
	}
	if err != nil {
		return nil, err
	}
	if userID == actor.ID() || actor.IsAdmin() {
		return ptrInt(projID), nil
	}
	if projID.Valid {
		if err := s.requireProjectRole(ctx, q, actor, projID.Int64, RoleEditor); err != nil {
			return nil, err
		}
		return ptrInt(projID), nil
	}
	return nil, ErrForbidden
}

func (s *Service) instructionKItem(ctx context.Context, q queryer, actor *Actor, id int64) (*KItem, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	var projID sql.NullInt64
	var projKey, title string
	var rev int
	err := q.QueryRowContext(ctx, `SELECT i.project_id, coalesce(p.key, ''), i.rev,
		coalesce((SELECT r.title FROM agent_instruction_revisions r WHERE r.instruction_id = i.id
			ORDER BY CASE WHEN i.rev > 0 AND r.rev = i.rev THEN 0 ELSE 1 END, r.rev DESC LIMIT 1), '')
		FROM agent_instructions i LEFT JOIN projects p ON p.id = i.project_id
		WHERE i.id = ?`, id).Scan(&projID, &projKey, &rev, &title)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("instruction")
	}
	if err != nil {
		return nil, err
	}
	if err := s.canReadInstructions(ctx, actor, projID); err != nil {
		return nil, notFound("instruction")
	}
	st := "approved"
	if rev == 0 {
		st = "proposed"
	}
	return &KItem{
		Type:       KInstruction,
		ID:         id,
		Key:        fmt.Sprintf("instruction:%d", id),
		Title:      title,
		State:      st,
		ProjectKey: projKey,
	}, nil
}

func (s *Service) canEditInstructionSource(ctx context.Context, q queryer, actor *Actor, id int64) (*int64, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	var projID sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT project_id FROM agent_instructions WHERE id = ?`, id).Scan(&projID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("instruction")
	}
	if err != nil {
		return nil, err
	}
	if err := s.canWriteInstructions(ctx, actor, projID); err != nil {
		return nil, err
	}
	return ptrInt(projID), nil
}

func joinQuestionsText(qs []Question) string {
	if len(qs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(qs))
	for _, q := range qs {
		txt := strings.TrimSpace(q.Question)
		if len(q.Choices) > 0 {
			labels := make([]string, 0, len(q.Choices))
			for _, ch := range q.Choices {
				if l := strings.TrimSpace(ch.Label); l != "" {
					labels = append(labels, l)
				}
			}
			if len(labels) > 0 {
				txt = strings.TrimSpace(txt + " [" + strings.Join(labels, ", ") + "]")
			}
		}
		if txt != "" {
			parts = append(parts, txt)
		}
	}
	return strings.Join(parts, "\n")
}

func extractQuestionsText(payload string) string {
	if payload == "" {
		return ""
	}
	var p requestPayload
	if json.Unmarshal([]byte(payload), &p) != nil || len(p.Questions) == 0 {
		return ""
	}
	return joinQuestionsText(p.Questions)
}

func mergeQuestionBody(title, body, payload string) string {
	q0 := extractQuestionsText(payload)
	if q0 == "" || precedent.Normalize(q0) == precedent.Normalize(title) {
		return body
	}
	trimmed := strings.TrimSpace(body)
	switch {
	case trimmed == "":
		return q0
	case precedent.Normalize(q0) == precedent.Normalize(trimmed):
		return body
	case precedent.Normalize(q0) == precedent.Normalize(title+" "+trimmed):
		return body
	default:
		return q0 + "\n" + body
	}
}

func (s *Service) loadOpenQuestionCandidates(ctx context.Context, q queryer, actor *Actor, projectID, issueID sql.NullInt64, onlyOwnUser bool, now int64) ([]precedent.Candidate, error) {
	vis, vargs := requestVisible(actor, "r")
	where := []string{vis, "r.kind = ?", "r.state = ?", "(r.snoozed_until IS NULL OR r.snoozed_until <= ?)"}
	args := append(vargs, RequestQuestion, RequestOpen, now)
	if projectID.Valid {
		where = append(where, "r.project_id = ?")
		args = append(args, projectID.Int64)
		if onlyOwnUser {
			where = append(where, "r.user_id = ?")
			args = append(args, actor.ID())
		}
	} else {
		where = append(where, "r.project_id IS NULL AND r.user_id = ?")
		args = append(args, actor.ID())
	}
	if issueID.Valid {
		where = append(where, "r.issue_id = ?")
		args = append(args, issueID.Int64)
	} else {
		where = append(where, "r.issue_id IS NULL")
	}
	// #nosec G202 -- fixed clauses with bound args
	rows, err := q.QueryContext(ctx, `SELECT r.id, r.number, coalesce(p.key, ''), r.title, r.body, r.payload, coalesce(r.issue_id, 0), r.updated_at
		FROM requests r LEFT JOIN projects p ON p.id = r.project_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY r.id DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []precedent.Candidate
	for rows.Next() {
		var c precedent.Candidate
		var number int
		var payload string
		if err := rows.Scan(&c.ID, &number, &c.ProjectKey, &c.Title, &c.Body, &payload, &c.IssueID, &c.UpdatedAt); err != nil {
			return nil, err
		}
		c.Kind = precedent.KindOpenRequest
		c.Ref = requestRef(c.ProjectKey, number)
		c.State = RequestOpen
		c.Body = mergeQuestionBody(c.Title, c.Body, payload)
		out = append(out, c)
	}
	return out, rows.Err()
}

// findOpenDuplicateQuestionTx checks open question requests in the same scope
// for a deterministic duplicate before inserting a new question request.
func (s *Service) findOpenDuplicateQuestionTx(ctx context.Context, t *tx, actor *Actor, projectID, issueID sql.NullInt64, in RequestInput, at int64) (int64, bool, error) {
	openCands, err := s.loadOpenQuestionCandidates(ctx, t, actor, projectID, issueID, true, at)
	if err != nil {
		return 0, false, err
	}
	if len(openCands) == 0 {
		return 0, false, nil
	}
	q := precedent.Query{
		Title:    in.Title,
		Question: joinQuestionsText(in.Questions),
		Body:     in.Body,
		IssueID:  issueID.Int64,
	}
	hit := precedent.MatchOpenDuplicate(q, openCands)
	if hit == nil {
		return 0, false, nil
	}
	sessID, sessTask := t.sessionStamp(ctx)
	if _, err := t.ExecContext(ctx, `INSERT INTO request_precedent_events(project_id, issue_id, request_id, user_id, kind, matched_kind, matched_ref, agent, created_at, session_id, session_issue_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		nullInt(ptrInt(projectID)), nullInt(ptrInt(issueID)), hit.ID, actor.ID(), "open_dedup", precedent.KindOpenRequest, hit.Ref, actor.AgentName(), at, sessID, sessTask); err != nil {
		return 0, false, err
	}
	return hit.ID, true, nil
}

func buildPrecedentFTSQuery(tokens []string) string {
	var parts []string
	for _, tok := range tokens {
		tok = strings.ReplaceAll(tok, `"`, "")
		if len(tok) < 2 {
			continue
		}
		if len(tok) >= 3 {
			parts = append(parts, `"`+tok+`"*`)
		} else {
			parts = append(parts, `"`+tok+`"`)
		}
		if len(parts) >= 8 {
			break
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ftsRaw + strings.Join(parts, " OR ")
}

// LookupPrecedent checks deterministically (zero LLM calls) whether an open
// duplicate request, answered request, active decision, or glossary term
// already answers the proposed question.
func (s *Service) LookupPrecedent(ctx context.Context, actor *Actor, in PrecedentLookupInput) (*PrecedentLookupResult, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	var projectID sql.NullInt64
	var projectKey string
	var issueID, parentIssueID int64
	var issueTitle, issueDesc string

	if ref := strings.TrimSpace(in.Issue); ref != "" {
		iss, _, err := s.getIssueFor(ctx, s.db.R, actor, ref, RoleViewer, false)
		if err != nil {
			return nil, err
		}
		issueID = iss.ID
		issueTitle = iss.Title
		issueDesc = iss.Description
		if iss.ParentID != nil {
			parentIssueID = *iss.ParentID
		}
		projectID = sql.NullInt64{Int64: iss.ProjectID, Valid: true}
		projectKey = iss.ProjectKey
	}
	if pref := strings.TrimSpace(in.Project); pref != "" && !strings.EqualFold(pref, "me") {
		p, err := s.projectByRef(ctx, s.db.R, pref)
		if err != nil {
			return nil, err
		}
		if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
			return nil, err
		}
		projectID = sql.NullInt64{Int64: p.ID, Valid: true}
		projectKey = p.Key
	} else if strings.EqualFold(pref, "me") {
		projectID = sql.NullInt64{}
		projectKey = ""
	} else if !projectID.Valid && actor.Session != 0 {
		var spid sql.NullInt64
		err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM agent_sessions WHERE id = ? AND user_id = ?`, actor.Session, actor.ID()).Scan(&spid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if spid.Valid {
			role, rerr := s.projectRole(ctx, s.db.R, actor, spid.Int64)
			if rerr != nil {
				return nil, rerr
			}
			if role > RoleNone {
				if p, perr := s.projectByID(ctx, s.db.R, spid.Int64); perr == nil {
					projectID = spid
					projectKey = p.Key
				}
			}
		}
	}

	limit := in.Limit
	if limit <= 0 || limit > precedent.DefaultMaxHits {
		limit = precedent.DefaultMaxHits
	}
	var ancestorProjects []string
	if projectKey != "" {
		chain, err := s.scopeChain(ctx, s.db.R, actor, projectKey)
		if err != nil {
			return nil, err
		}
		for _, lvl := range chain[1:] {
			if lvl.key != "" {
				ancestorProjects = append(ancestorProjects, lvl.key)
			}
		}
	}
	title := strings.TrimSpace(in.Title)
	body := in.Body
	if len([]rune(title)) > maxRequestTitle {
		title, body = splitTitle(title, body, true)
	}
	q := precedent.Query{
		Title:            title,
		Question:         strings.TrimSpace(in.Question),
		Body:             strings.TrimSpace(body),
		ProjectKey:       projectKey,
		AncestorProjects: ancestorProjects,
		IssueID:          issueID,
		ParentIssueID:    parentIssueID,
	}
	if issueID > 0 && q.Title == "" && q.Question == "" {
		q.Title = strings.TrimSpace(issueTitle)
		if q.Body == "" {
			q.Body = precedent.TruncRunes(strings.TrimSpace(issueDesc), 400)
		}
	}
	res := &PrecedentLookupResult{Hits: []PrecedentHit{}}

	if !in.AnsweredOnly {
		issueNull := sql.NullInt64{Int64: issueID, Valid: issueID > 0}
		openCands, err := s.loadOpenQuestionCandidates(ctx, s.db.R, actor, projectID, issueNull, true, s.nowMS())
		if err != nil {
			return nil, err
		}
		res.OpenDuplicate = precedent.MatchOpenDuplicate(q, openCands)
	}

	toks := precedent.Tokens(q.Title + " " + q.Question + " " + precedent.TruncRunes(q.Body, 400))
	cands, err := s.gatherAnsweredRequestCandidates(ctx, actor, projectID, projectKey, issueID, parentIssueID, toks)
	if err != nil {
		return nil, err
	}

	if !in.AnsweredOnly {
		ftsQ := buildPrecedentFTSQuery(toks)
		if ftsQ != "" {
			if actor.Need(PermDesignRead) == nil {
				designCands, err := s.gatherDesignPrecedentCandidates(ctx, actor, projectKey, ftsQ)
				if err != nil {
					return nil, err
				}
				cands = append(cands, designCands...)
			}
			if actor.Need(PermGlossaryRead) == nil {
				glossCands, err := s.gatherGlossaryPrecedentCandidates(ctx, actor, projectKey, ftsQ)
				if err != nil {
					return nil, err
				}
				cands = append(cands, glossCands...)
			}
		}
	}

	hits := precedent.RankPrecedents(q, cands, precedent.RankOptions{
		MaxHits:          limit,
		IncludeSameIssue: in.AnsweredOnly,
	})
	if hits != nil {
		res.Hits = hits
	}
	res.HintText = precedent.FormatHints(res.Hits, limit, precedent.DefaultMaxHintChars)

	if in.RecordCheck && !actor.ReadOnly && actor.Need(PermRequestsCreate) == nil && res.OpenDuplicate == nil && len(res.Hits) > 0 {
		top := res.Hits[0]
		matchedRef := cmp(top.Ref, top.Title)
		var issueArg any
		if issueID > 0 {
			issueArg = issueID
		}
		if err := s.write(ctx, actor, func(t *tx) error {
			sessID, sessTask := t.sessionStamp(ctx)
			_, werr := t.ExecContext(ctx, `INSERT INTO request_precedent_events(project_id, issue_id, request_id, user_id, kind, matched_kind, matched_ref, agent, created_at, session_id, session_issue_id)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				nullInt(ptrInt(projectID)), issueArg, nil, actor.ID(), "precedent_hit", top.Kind, matchedRef, actor.AgentName(), s.nowMS(), sessID, sessTask)
			return werr
		}); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (s *Service) gatherAnsweredRequestCandidates(ctx context.Context, actor *Actor, projectID sql.NullInt64, projectKey string, issueID, parentIssueID int64, toks []string) ([]precedent.Candidate, error) {
	vis, vargs := requestVisible(actor, "r")
	seen := map[int64]bool{}
	var out []precedent.Candidate

	scanRows := func(where string, args []any, limit int) error {
		// #nosec G202 -- fixed clauses with bound args
		rows, err := s.db.R.QueryContext(ctx, `SELECT r.id, r.number, coalesce(p.key, ''), r.title, r.body, r.payload, r.answer, r.note, r.state, coalesce(r.issue_id, 0), coalesce(ip.key || '-' || i.number, ''), r.updated_at
			FROM requests r
			LEFT JOIN projects p ON p.id = r.project_id
			LEFT JOIN issues i ON i.id = r.issue_id AND `+draftsHidden(actor, "i")+`
			LEFT JOIN projects ip ON ip.id = i.project_id
			WHERE `+where+` ORDER BY r.updated_at DESC, r.id DESC LIMIT ?`, append(args, limit)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c precedent.Candidate
			var number int
			var payload, answer, note string
			if err := rows.Scan(&c.ID, &number, &c.ProjectKey, &c.Title, &c.Body, &payload, &answer, &note, &c.State, &c.IssueID, &c.IssueKey, &c.UpdatedAt); err != nil {
				return err
			}
			if seen[c.ID] {
				continue
			}
			ans := strings.TrimSpace(answer)
			if ans == "" {
				ans = strings.TrimSpace(note)
			}
			if ans == "" {
				continue
			}
			seen[c.ID] = true
			c.Kind = precedent.KindAnsweredRequest
			c.Ref = requestRef(c.ProjectKey, number)
			c.Answer = ans
			c.Body = mergeQuestionBody(c.Title, c.Body, payload)
			out = append(out, c)
		}
		return rows.Err()
	}

	answeredFilter := `r.kind = 'question' AND r.state = 'answered' AND r.decision NOT IN (?, ?) AND (trim(r.answer) != '' OR (trim(r.note) != '' AND r.note != ?))`
	answeredArgs := []any{closedByWatch, closedInSession, notAQuestion}

	// 1. Same issue or parent issue answered requests.
	if issueID > 0 || parentIssueID > 0 {
		var ids []int64
		if issueID > 0 {
			ids = append(ids, issueID)
		}
		if parentIssueID > 0 && parentIssueID != issueID {
			ids = append(ids, parentIssueID)
		}
		args := append(append(slices.Clone(vargs), answeredArgs...), int64Args(ids)...)
		if err := scanRows(vis+` AND `+answeredFilter+` AND r.issue_id IN (`+placeholders(len(ids))+`)`, args, 30); err != nil {
			return nil, err
		}
	}

	// 2. Recent answered requests in project (or visible scope).
	if projectID.Valid {
		args := append(append(slices.Clone(vargs), answeredArgs...), projectID.Int64)
		if err := scanRows(vis+` AND `+answeredFilter+` AND r.project_id = ?`, args, 150); err != nil {
			return nil, err
		}
	} else {
		if err := scanRows(vis+` AND `+answeredFilter, append(slices.Clone(vargs), answeredArgs...), 150); err != nil {
			return nil, err
		}
	}

	// 3. Keyword-matched older answered requests via existing searchRequestsFor.
	if len(toks) > 0 {
		var projs []*Project
		if projectID.Valid {
			projs = []*Project{{ID: projectID.Int64, Key: projectKey}}
		}
		qWords := strings.Join(toks[:min(len(toks), 4)], " OR ")
		grp, err := s.searchRequestsFor(ctx, actor, qWords, projs, 30)
		if err != nil {
			return nil, err
		}
		var extraIDs []int64
		for _, h := range grp.Hits {
			if !seen[h.ID] {
				extraIDs = append(extraIDs, h.ID)
			}
		}
		if len(extraIDs) > 0 {
			args := append(append(slices.Clone(vargs), answeredArgs...), int64Args(extraIDs)...)
			if err := scanRows(vis+` AND `+answeredFilter+` AND r.id IN (`+placeholders(len(extraIDs))+`)`, args, len(extraIDs)); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func (s *Service) gatherDesignPrecedentCandidates(ctx context.Context, actor *Actor, projectKey, ftsQ string) ([]precedent.Candidate, error) {
	var notes []*DesignNote
	seen := map[int64]bool{}
	appendApproved := func(list []*DesignNote) {
		for _, n := range list {
			// Only surface approved / requested active decisions as authoritative precedent.
			if n.Approved && !seen[n.ID] {
				seen[n.ID] = true
				notes = append(notes, n)
			}
		}
	}
	for _, kind := range []struct {
		name  string
		limit int
	}{{"decision", 200}, {"principle", 100}} {
		list, err := s.ListDesign(ctx, actor, DesignQuery{
			Project: projectKey,
			Kind:    kind.name,
			Status:  "active",
			Text:    ftsQ,
			Limit:   kind.limit,
		})
		if err != nil {
			return nil, err
		}
		appendApproved(list)
		// If FTS hit the cap, also scan active notes in scope without FTS so an
		// exact-title decision is not missed behind higher-bm25 body mentions.
		if len(list) >= kind.limit {
			allLimit := 500
			if kind.name == "principle" {
				allLimit = 200
			}
			all, err := s.ListDesign(ctx, actor, DesignQuery{
				Project: projectKey,
				Kind:    kind.name,
				Status:  "active",
				Limit:   allLimit,
			})
			if err != nil {
				return nil, err
			}
			appendApproved(all)
		}
	}
	if len(notes) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(notes))
	for i, n := range notes {
		ids[i] = n.ID
	}
	bodies := map[int64]string{}
	// #nosec G202 -- only ? placeholders are joined in
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, body FROM design_notes WHERE id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var body string
		if err := rows.Scan(&id, &body); err != nil {
			rows.Close()
			return nil, err
		}
		bodies[id] = body
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]precedent.Candidate, 0, len(notes))
	for idx, n := range notes {
		body := bodies[n.ID]
		if body == "" {
			body = n.Snippet
		}
		out = append(out, precedent.Candidate{
			Kind:       precedent.KindDecision,
			ID:         n.ID,
			Ref:        n.Code,
			Title:      n.Title,
			Body:       body,
			State:      n.Status,
			ProjectKey: n.ProjectKey,
			UpdatedAt:  n.UpdatedAt.UnixMilli(),
			FTSRank:    float64(max(1, len(notes)-idx)) / float64(len(notes)),
		})
	}
	return out, nil
}

func (s *Service) gatherGlossaryPrecedentCandidates(ctx context.Context, actor *Actor, projectKey, ftsQ string) ([]precedent.Candidate, error) {
	const ftsLimit = 200
	list, err := s.ListGlossary(ctx, actor, GlossaryQuery{
		Project: projectKey,
		Text:    ftsQ,
		Limit:   ftsLimit,
	})
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(list))
	for _, g := range list {
		seen[g.ID] = true
	}
	if len(list) >= ftsLimit {
		all, err := s.ListGlossary(ctx, actor, GlossaryQuery{
			Project: projectKey,
			Limit:   500,
		})
		if err != nil {
			return nil, err
		}
		for _, g := range all {
			if !seen[g.ID] {
				seen[g.ID] = true
				list = append(list, g)
			}
		}
	}
	out := make([]precedent.Candidate, 0, len(list))
	for idx, g := range list {
		out = append(out, precedent.Candidate{
			Kind:       precedent.KindGlossary,
			ID:         g.ID,
			Title:      g.Term,
			Aliases:    g.Aliases,
			Body:       g.Definition,
			ProjectKey: g.ProjectKey,
			UpdatedAt:  g.UpdatedAt.UnixMilli(),
			FTSRank:    float64(max(1, len(list)-idx)) / float64(len(list)),
		})
	}
	return out, nil
}

// RelevantAnsweredRequests returns up to Limit (default 3) compact decided requests:
// either the actor's undelivered decided requests (UndeliveredOnly) or answered
// question requests relevant to a task/topic.
func (s *Service) RelevantAnsweredRequests(ctx context.Context, actor *Actor, in RelevantAnsweredQuery) ([]AnsweredSummary, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	limit := in.Limit
	if limit <= 0 || limit > precedent.DefaultMaxAnsweredItems {
		limit = precedent.DefaultMaxAnsweredItems
	}
	if in.UndeliveredOnly {
		vis, vargs := requestVisible(actor, "r")
		args := append(slices.Clone(vargs), actor.ID())
		for _, st := range decidedStates {
			args = append(args, st)
		}
		mine := ""
		if actor.Session != 0 {
			mine, args = " AND r.session_id = ?", append(args, actor.Session)
		}
		list, err := s.loadRequests(ctx, actor, false, vis+` AND r.user_id = ? AND r.decided_at IS NOT NULL AND r.delivered_at IS NULL AND r.via = '' AND r.state IN (`+placeholders(len(decidedStates))+`)`+mine+` ORDER BY r.decided_at DESC, r.id DESC LIMIT 12`, args...)
		if err != nil {
			return nil, err
		}
		out := make([]AnsweredSummary, 0, min(len(list), limit))
		for _, r := range list {
			if r.Quiet {
				continue
			}
			ans := strings.TrimSpace(r.Answer)
			if ans == "" {
				ans = strings.TrimSpace(r.Note)
			}
			if ans == "" {
				ans = r.State
			}
			issueKey := ""
			if r.Issue != nil {
				issueKey = r.Issue.Key
			}
			out = append(out, AnsweredSummary{
				ID:        r.ID,
				Ref:       r.Ref,
				Title:     precedent.TruncRunes(precedent.SingleLine(r.Title), precedent.MaxHitTitleRunes),
				Answer:    precedent.TruncRunes(precedent.SingleLine(ans), precedent.MaxHitSummaryRunes),
				State:     r.State,
				IssueKey:  issueKey,
				UpdatedAt: r.UpdatedAt.UnixMilli(),
			})
			if len(out) >= limit {
				break
			}
		}
		return out, nil
	}

	title := strings.TrimSpace(in.Title)
	query := strings.TrimSpace(in.Query)
	if in.Issue != "" && title == "" {
		iss, _, err := s.getIssueFor(ctx, s.db.R, actor, in.Issue, RoleViewer, false)
		if err != nil {
			return nil, err
		}
		title = iss.Title
		if query == "" {
			query = precedent.TruncRunes(iss.Description, 400)
		}
	}
	res, err := s.LookupPrecedent(ctx, actor, PrecedentLookupInput{
		Title:        title,
		Question:     query,
		Project:      in.Project,
		Issue:        in.Issue,
		Limit:        limit,
		AnsweredOnly: true,
	})
	if err != nil {
		return nil, err
	}
	out := make([]AnsweredSummary, 0, len(res.Hits))
	for _, h := range res.Hits {
		out = append(out, AnsweredSummary{
			ID:       h.ID,
			Ref:      h.Ref,
			Title:    h.Title,
			Answer:   h.Summary,
			State:    h.State,
			IssueKey: h.IssueKey,
		})
	}
	return out, nil
}

// PromoteRequest turns a decided request into a durable decision note, glossary
// term, or agent instruction and links the created item back to the request in
// knowledge_links.
func (s *Service) PromoteRequest(ctx context.Context, actor *Actor, ref string, in PromoteRequestInput) (*PromoteResult, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(PermRequestsRead); err != nil {
		return nil, err
	}
	if err := actor.Need(PermLinksWrite); err != nil {
		return nil, err
	}
	to := strings.ToLower(strings.TrimSpace(in.To))
	switch to {
	case "decision", "instruction":
		if err := actor.Need(PermDesignWrite); err != nil {
			return nil, err
		}
	case "glossary":
		if err := actor.Need(PermGlossaryWrite); err != nil {
			return nil, err
		}
	default:
		return nil, invalid("to must be decision, glossary, or instruction")
	}

	id, err := s.resolveRequestID(ctx, s.db.R, actor, ref)
	if err != nil {
		return nil, err
	}
	vis, vargs := requestVisible(actor, "r")
	list, err := s.loadRequests(ctx, actor, true, `r.id = ? AND `+vis, append([]any{id}, vargs...)...)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, notFound("request " + ref)
	}
	req := list[0]
	if !req.IsDecided() {
		return nil, invalid("request %s is %s; only decided requests can be promoted", req.Ref, req.State)
	}
	if req.Decision == closedByWatch || req.Decision == closedInSession {
		return nil, invalid("request %s was closed automatically and cannot be promoted", req.Ref)
	}
	if req.State == RequestDismissed && (strings.TrimSpace(req.Note) == "" || req.Note == notAQuestion) {
		return nil, invalid("request %s was dismissed without a decision and cannot be promoted", req.Ref)
	}
	answerText := strings.TrimSpace(req.Answer)
	if answerText == "" {
		answerText = strings.TrimSpace(req.Note)
	}
	if answerText == "" && strings.TrimSpace(req.Decision) == "" {
		return nil, invalid("request %s has no recorded answer or decision to promote", req.Ref)
	}

	projKey := strings.TrimSpace(in.Project)
	if projKey == "" && req.Project != nil {
		projKey = req.Project.Key
	}
	if projKey == "" && req.issueID.Valid {
		var ikey string
		// #nosec G202 -- draftsHidden is a fixed SQL condition with bound args
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT p.key FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ? AND `+draftsHidden(actor, "i"), req.issueID.Int64).Scan(&ikey); qerr == nil && ikey != "" {
			projKey = ikey
		}
	}
	if projKey == "" && actor.Session != 0 {
		var spid sql.NullInt64
		if serr := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM agent_sessions WHERE id = ? AND user_id = ?`, actor.Session, actor.ID()).Scan(&spid); serr == nil && spid.Valid {
			if role, rerr := s.projectRole(ctx, s.db.R, actor, spid.Int64); rerr == nil && role >= RoleEditor {
				if p, perr := s.projectByID(ctx, s.db.R, spid.Int64); perr == nil {
					projKey = p.Key
				}
			}
		}
	}
	if projKey == "" && !actor.IsAdmin() {
		return nil, invalid("personal request %s has no project; specify -p PROJECT to promote into a project (only admins can create global knowledge)", req.Ref)
	}

	who := "a person"
	if req.DecidedBy != nil {
		who = cmp(req.DecidedBy.DisplayName, req.DecidedBy.Username)
	}
	decidedSummary := answerText
	if decidedSummary == "" {
		decidedSummary = req.Decision
	}

	var result PromoteResult
	result.To = to
	result.RequestRef = req.Ref

	var (
		designScope   *int64
		designTitle   string
		designReq     *designRequest
		designGoalPro bool
		glossScope    *int64
		glossTerm     string
		linkSrc       KItem
	)

	// Create the target knowledge item, link it back to the request in
	// knowledge_links, and record the promoted telemetry event atomically in one
	// transaction so a linking/telemetry failure never leaves an orphan item.
	if err := s.write(ctx, actor, func(t *tx) error {
		switch to {
		case "decision":
			title := strings.TrimSpace(in.Title)
			if title == "" {
				title = strings.TrimSpace(strings.TrimRight(req.Title, "?"))
				if title == "" {
					title = req.Title
				}
			}
			body := strings.TrimSpace(in.Body)
			if body == "" {
				var b strings.Builder
				fmt.Fprintf(&b, "## Decision\n\n%s\n\n## Provenance\n\nPromoted from request %s (%q), decided by %s.\n", decidedSummary, req.Ref, req.Title, who)
				if strings.TrimSpace(req.Body) != "" {
					fmt.Fprintf(&b, "\n### Original Context\n\n%s\n", strings.TrimSpace(req.Body))
				}
				body = b.String()
			}
			kind := "decision"
			dIn := DesignInput{
				Title: &title,
				Kind:  &kind,
				Body:  &body,
			}
			if projKey != "" {
				dIn.Project = &projKey
			}
			if req.Issue != nil {
				dIn.Links = []string{req.Issue.Key}
			}
			id, scope, savedTitle, dReq, goalPro, err := s.createDesignTx(ctx, t, actor, dIn)
			if err != nil {
				return err
			}
			var num sql.NullInt64
			if err := t.QueryRowContext(ctx, `SELECT number FROM design_notes WHERE id = ?`, id).Scan(&num); err != nil {
				return err
			}
			designScope, designTitle, designReq, designGoalPro = scope, savedTitle, dReq, goalPro
			result.TargetType = KDesign
			result.TargetID = id
			result.TargetCode = designCodeOf(num)
			result.TargetTitle = savedTitle

		case "glossary":
			term := cmp(strings.TrimSpace(in.Term), strings.TrimSpace(in.Title))
			if term == "" {
				term = strings.TrimSpace(strings.TrimRight(req.Title, "?"))
			}
			def := strings.TrimSpace(in.Body)
			if def == "" {
				def = fmt.Sprintf("%s\n\nPromoted from request %s (decided by %s).", decidedSummary, req.Ref, who)
			}
			gIn := GlossaryInput{
				Term:       &term,
				Definition: &def,
			}
			if len(in.Aliases) > 0 {
				al := slices.Clone(in.Aliases)
				gIn.Aliases = &al
			}
			if len(in.Avoid) > 0 {
				av := slices.Clone(in.Avoid)
				gIn.Avoid = &av
			}
			if projKey != "" {
				gIn.Project = &projKey
			}
			if req.Issue != nil {
				gIn.Links = []string{req.Issue.Key}
			}
			id, scope, savedTerm, err := s.createGlossaryTx(ctx, t, actor, gIn)
			if err != nil {
				return err
			}
			glossScope, glossTerm = scope, savedTerm
			result.TargetType = KGlossary
			result.TargetID = id
			result.TargetTitle = savedTerm

		case "instruction":
			title := strings.TrimSpace(in.Title)
			if title == "" {
				title = strings.TrimSpace(strings.TrimRight(req.Title, "?"))
			}
			body := strings.TrimSpace(in.Body)
			if body == "" {
				body = fmt.Sprintf("%s (Promoted from %s, decided by %s.)", decidedSummary, req.Ref, who)
			}
			instrProj := projKey
			if strings.EqualFold(instrProj, "global") {
				instrProj = ""
			}
			iIn := InstructionInput{
				Project: instrProj,
				Title:   &title,
				Body:    &body,
			}
			if sc := strings.TrimSpace(in.Scope); sc != "" {
				iIn.Scope = &sc
			}
			if mo := strings.TrimSpace(in.Moment); mo != "" {
				iIn.Moment = &mo
			}
			id, err := s.createInstructionTx(ctx, t, actor, iIn)
			if err != nil {
				return err
			}
			result.TargetType = KInstruction
			result.TargetID = id
			result.TargetCode = fmt.Sprintf("instruction:%d", id)
			result.TargetTitle = title
		}

		linkID, src, err := s.addLink(ctx, t, actor, LinkInput{
			From: LinkEnd{Type: result.TargetType, ID: result.TargetID},
			To:   LinkEnd{Type: KRequest, ID: req.ID},
			Rel:  "relates",
			Note: "promoted from " + req.Ref,
		})
		if err != nil {
			return err
		}
		result.LinkID = linkID
		linkSrc = src

		matchedRef := cmp(result.TargetCode, result.TargetTitle)
		sessID, sessTask := t.sessionStamp(ctx)
		_, err = t.ExecContext(ctx, `INSERT INTO request_precedent_events(project_id, issue_id, request_id, user_id, kind, matched_kind, matched_ref, agent, created_at, session_id, session_issue_id)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			nullInt(ptrInt(req.projectID)), nullInt(ptrInt(req.issueID)), req.ID, actor.ID(), "promoted", result.TargetType, matchedRef, actor.AgentName(), s.nowMS(), sessID, sessTask)
		return err
	}); err != nil {
		return nil, err
	}

	switch to {
	case "decision":
		s.publishDesignCreated(ctx, actor, result.TargetID, designScope, designTitle, designReq, designGoalPro)
		if note, err := s.GetDesign(ctx, actor, result.TargetID); err == nil {
			result.TargetCode = note.Code
			result.TargetTitle = note.Title
			result.Approved = note.Approved
		}
	case "glossary":
		s.publishGlossaryCreated(ctx, actor, result.TargetID, glossScope, glossTerm)
		if entry, err := s.GetGlossary(ctx, actor, result.TargetID); err == nil {
			result.TargetTitle = entry.Term
			result.Approved = !entry.Unreviewed
		}
	case "instruction":
		if instr, err := s.GetInstruction(ctx, actor, result.TargetID); err == nil {
			result.TargetTitle = instr.Title
			result.Approved = instr.Rev > 0
		}
	}
	s.publishLinkChange(ctx, linkSrc)
	return &result, nil
}

// RequestReport computes request volume, open backlog age, created-to-decided
// latency, precedent/dedup deflections, promotion count, and task autonomy rate
// over the trailing window (WP-2515).
func (s *Service) RequestReport(ctx context.Context, actor *Actor, q RequestsReportQuery) (*RequestsReport, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	days := q.Days
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	now := s.nowMS()
	since := now - int64(days)*86400*1000

	var projFilter *Project
	if pref := strings.TrimSpace(q.Project); pref != "" {
		p, err := s.projectByRef(ctx, s.db.R, pref)
		if err != nil {
			return nil, err
		}
		if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
			return nil, err
		}
		projFilter = p
	}

	rep := &RequestsReport{
		Days:      days,
		ByKind:    []precedent.KindCount{},
		ByProject: []precedent.ProjectCount{},
		ByState:   []precedent.StateCount{},
	}
	if projFilter != nil {
		rep.Project = projFilter.Key
	}

	vis, vargs := requestVisible(actor, "r")
	scopeWhere := vis
	scopeArgs := slices.Clone(vargs)
	if projFilter != nil {
		scopeWhere += " AND r.project_id = ?"
		scopeArgs = append(scopeArgs, projFilter.ID)
	}

	// 1. Volume and created-to-decided latency in window.
	byKind := map[string]int{}
	byProj := map[string]int{}
	byState := map[string]int{}
	var latencies []float64
	questionCreated := 0

	// #nosec G202 -- scopeWhere uses fixed SQL fragments with bound args
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.kind, coalesce(p.key, 'me'), r.state, r.decision, r.created_at, r.decided_at
		FROM requests r LEFT JOIN projects p ON p.id = r.project_id
		WHERE `+scopeWhere+` AND r.created_at >= ?`, append(slices.Clone(scopeArgs), since)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var kind, proj, state, decision string
		var created int64
		var decided sql.NullInt64
		if err := rows.Scan(&kind, &proj, &state, &decision, &created, &decided); err != nil {
			rows.Close()
			return nil, err
		}
		rep.Total++
		byKind[kind]++
		byProj[proj]++
		byState[state]++
		if kind == RequestQuestion {
			questionCreated++
		}
		if decided.Valid && decided.Int64 >= created &&
			slices.Contains(decidedStates, state) &&
			decision != closedByWatch && decision != closedInSession {
			latencies = append(latencies, float64(decided.Int64-created)/1000.0)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for k, n := range byKind {
		rep.ByKind = append(rep.ByKind, precedent.KindCount{Kind: k, Count: n})
	}
	sort.Slice(rep.ByKind, func(i, j int) bool {
		if rep.ByKind[i].Count != rep.ByKind[j].Count {
			return rep.ByKind[i].Count > rep.ByKind[j].Count
		}
		return rep.ByKind[i].Kind < rep.ByKind[j].Kind
	})
	for p, n := range byProj {
		rep.ByProject = append(rep.ByProject, precedent.ProjectCount{Project: p, Count: n})
	}
	sort.Slice(rep.ByProject, func(i, j int) bool {
		if rep.ByProject[i].Count != rep.ByProject[j].Count {
			return rep.ByProject[i].Count > rep.ByProject[j].Count
		}
		return rep.ByProject[i].Project < rep.ByProject[j].Project
	})
	for st, n := range byState {
		rep.ByState = append(rep.ByState, precedent.StateCount{State: st, Count: n})
	}
	sort.Slice(rep.ByState, func(i, j int) bool {
		if rep.ByState[i].Count != rep.ByState[j].Count {
			return rep.ByState[i].Count > rep.ByState[j].Count
		}
		return rep.ByState[i].State < rep.ByState[j].State
	})

	rep.Latency = precedent.LatencyStats{
		Decided:       len(latencies),
		MedianSeconds: precedent.MedianFloat64(latencies),
		P90Seconds:    precedent.PercentileFloat64(latencies, 0.90),
	}

	// 2. Open backlog age (all currently open requests in scope).
	var openAges []float64
	// #nosec G202 -- scopeWhere uses fixed SQL fragments with bound args
	orows, err := s.db.R.QueryContext(ctx, `SELECT r.created_at FROM requests r WHERE `+scopeWhere+` AND r.state = 'open'`, scopeArgs...)
	if err != nil {
		return nil, err
	}
	for orows.Next() {
		var created int64
		if err := orows.Scan(&created); err != nil {
			orows.Close()
			return nil, err
		}
		age := float64(max(int64(0), now-created)) / 1000.0
		openAges = append(openAges, age)
		if age > 86400 {
			rep.Backlog.OlderThan24h++
		}
		if age > 7*86400 {
			rep.Backlog.OlderThan7d++
		}
	}
	orows.Close()
	if err := orows.Err(); err != nil {
		return nil, err
	}
	rep.Backlog.Open = len(openAges)
	rep.Backlog.MedianAgeSeconds = precedent.MedianFloat64(openAges)
	rep.Backlog.OldestAgeSeconds = precedent.PercentileFloat64(openAges, 1.0)

	// 3. Deflections from request_precedent_events in window (always enforcing requestVisible).
	evVis, evArgs := requestVisible(actor, "e")
	evWhere := evVis + " AND e.created_at >= ?"
	evArgs = append(evArgs, since)
	if projFilter != nil {
		evWhere += " AND e.project_id = ?"
		evArgs = append(evArgs, projFilter.ID)
	}
	// #nosec G202 -- fixed clauses with bound args
	erows, err := s.db.R.QueryContext(ctx, `SELECT e.kind, count(*) FROM request_precedent_events e WHERE `+evWhere+` GROUP BY e.kind`, evArgs...)
	if err != nil {
		return nil, err
	}
	for erows.Next() {
		var kind string
		var count int
		if err := erows.Scan(&kind, &count); err != nil {
			erows.Close()
			return nil, err
		}
		switch kind {
		case "open_dedup":
			rep.Deflection.OpenDedupHits = count
		case "precedent_hit":
			rep.Deflection.PrecedentHits = count
		}
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return nil, err
	}
	rep.Deflection.TotalDeflections = rep.Deflection.OpenDedupHits + rep.Deflection.PrecedentHits
	rep.Deflection.DeflectionRate = precedent.RatePercent(rep.Deflection.TotalDeflections, questionCreated+rep.Deflection.TotalDeflections)

	// 4. Promoted requests in window recorded explicitly by PromoteRequest.
	// #nosec G202 -- scopeWhere uses fixed SQL fragments with bound args
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(DISTINCT e.request_id)
		FROM request_precedent_events e
		JOIN requests r ON r.id = e.request_id
		WHERE e.kind = 'promoted' AND `+scopeWhere+` AND e.created_at >= ?`, append(slices.Clone(scopeArgs), since)...).Scan(&rep.Deflection.PromotedCount); err != nil {
		return nil, err
	}

	// 5. Task autonomy rate: completed tasks in window with 0 human escalations.
	// Restrict to projects where the actor can see all project requests (admin or
	// RoleEditor); otherwise unseen escalations filed by other users would falsely
	// count completed tasks as autonomous and inflate AutonomyRatePct.
	canSeeAutonomy := true
	issueWhere := []string{
		"st.category = 'done'",
		"i.resolved_at >= ?",
		"i.resolved_at <= ?",
		draftsHidden(actor, "i"),
	}
	issueArgs := []any{since, now}
	if projFilter != nil {
		if !actor.IsAdmin() {
			role, rerr := s.projectRole(ctx, s.db.R, actor, projFilter.ID)
			if rerr != nil {
				return nil, rerr
			}
			if role < RoleEditor {
				canSeeAutonomy = false
			}
		}
		issueWhere = append(issueWhere, "i.project_id = ?")
		issueArgs = append(issueArgs, projFilter.ID)
	} else if !actor.IsAdmin() {
		editor, eargs := actor.MemberProjects(RoleEditor)
		issueWhere = append(issueWhere, "i.project_id IN "+editor)
		issueArgs = append(issueArgs, eargs...)
	}

	if canSeeAutonomy {
		subArgs := append(slices.Clone(vargs), notAQuestion)
		// #nosec G202 -- fixed clauses with bound args
		arows, err := s.db.R.QueryContext(ctx, `SELECT i.id,
			(SELECT count(*) FROM requests r
			 WHERE `+vis+` AND r.state != 'withdrawn' AND r.note != ? AND (
			   r.issue_id = i.id
			   OR (r.issue_id IS NULL AND r.session_id IS NOT NULL AND EXISTS (
			     SELECT 1 FROM agent_runs ar
			     WHERE ar.issue_id = i.id AND ar.session_id = r.session_id
			       AND r.created_at >= ar.started_at
			       AND (ar.ended_at IS NULL OR r.created_at <= ar.ended_at)
			   ))
			 ))
			FROM issues i
			JOIN statuses st ON st.id = i.status_id
			WHERE `+strings.Join(issueWhere, " AND "), append(subArgs, issueArgs...)...)
		if err != nil {
			return nil, err
		}
		for arows.Next() {
			var iid int64
			var escCount int
			if err := arows.Scan(&iid, &escCount); err != nil {
				arows.Close()
				return nil, err
			}
			rep.Autonomy.CompletedTasks++
			if escCount == 0 {
				rep.Autonomy.AutonomousTasks++
			} else {
				rep.Autonomy.EscalatedTasks++
				rep.Autonomy.TotalEscalations += escCount
			}
		}
		arows.Close()
		if err := arows.Err(); err != nil {
			return nil, err
		}
		rep.Autonomy.AutonomyRatePct = precedent.RatePercent(rep.Autonomy.AutonomousTasks, rep.Autonomy.CompletedTasks)
	}

	return rep, nil
}
