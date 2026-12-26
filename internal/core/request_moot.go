package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/precedent"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Server-verified objective mootness predicates (WP-2856, WP-2858).
// Each predicate is verified strictly from authoritative database state or
// structural filesystem paths—never by regex-parsing natural-language prose
// titles or arbitrary shell/CLI flags (semantic mootness is handled by the
// competence + cross-family LLM withdrawal assessor in request_withdraw_assess.go).
const (
	MootCommandSucceeded      = "command_succeeded"
	MootIssueClosed           = "issue_closed"
	MootIssueSuperseded       = "issue_superseded"
	MootPRClosedOrMerged      = "pr_closed_or_merged"
	MootEphemeralWorktreeGone = "ephemeral_worktree_gone"
	MootExactDuplicate        = "exact_duplicate"
)

// mootProof is a server-verified objective reason an open request is moot.
type mootProof struct {
	Predicate string
	Proof     string
}

// commandPathTokenRE extracts absolute filesystem path tokens inside a command
// string so findEmbeddedJobWorktree can detect hardcoded temporary runner job
// worktree paths via structural jobWorktreeSubdir checks.
var commandPathTokenRE = lazyre.New(`/[^\s'"` + "`" + `;&|<>(),\[\]{}$]+`)

// isCodeScopedRequestKind reports whether kind is tied to code/PR delivery
// (question, permission, change) rather than an external action or command
// that may still need a person even after a PR merges or an issue is Done.
func isCodeScopedRequestKind(kind string) bool {
	return kind == RequestQuestion || kind == RequestPermission || kind == RequestChange
}

// lookupIssueSupersededOrDupTx checks whether targetIssueID is superseded by a
// visible non-draft Done issue (or, when checkDuplicates is true, marked a
// duplicate of a visible non-draft Done/Canceled issue). When projectID is valid,
// the superseding/duplicate issue must also belong to that project so shared
// project requests never persist private-project issue keys into notes,
// MootProof, or audit_log readable by other project editors/owners. When
// minTimeMS > 0, requires the relation or target resolution to be at/after
// minTimeMS. Always requires a non-nil actor with a user (fail closed).
func (s *Service) lookupIssueSupersededOrDupTx(ctx context.Context, q queryer, actor *Actor, projectID sql.NullInt64, targetIssueID int64, minTimeMS int64, checkDuplicates bool) (kind, key, status string, found bool, err error) {
	if actor == nil || actor.User == nil || targetIssueID <= 0 {
		return "", "", "", false, nil
	}
	vis, vargs := visibleSQL("s.project_id", actor)
	supConds := []string{
		"ir.kind = 'supersedes'",
		"ir.target_id = ?",
		"st.category = 'done'",
		"s.draft = 0",
		vis,
	}
	supArgs := append([]any{targetIssueID}, vargs...)
	if projectID.Valid {
		supConds = append(supConds, "s.project_id = ?")
		supArgs = append(supArgs, projectID.Int64)
	}
	if minTimeMS > 0 {
		supConds = append(supConds, "max(ir.created_at, coalesce(s.resolved_at, 0)) >= ?")
		supArgs = append(supArgs, minTimeMS)
	}
	// #nosec G202 -- fixed predicates with bound args
	err = q.QueryRowContext(ctx, `SELECT p.key || '-' || s.number, st.name
		FROM issue_relations ir
		JOIN issues s ON s.id = ir.source_id
		JOIN projects p ON p.id = s.project_id
		JOIN statuses st ON st.id = s.status_id
		WHERE `+strings.Join(supConds, " AND ")+`
		ORDER BY s.id DESC LIMIT 1`, supArgs...).Scan(&key, &status)
	if err == nil {
		return "supersedes", key, status, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, err
	}
	if !checkDuplicates {
		return "", "", "", false, nil
	}
	dvis, dvargs := visibleSQL("t2.project_id", actor)
	dupConds := []string{
		"ir.kind = 'duplicates'",
		"ir.source_id = ?",
		"st.category IN ('done', 'canceled')",
		"t2.draft = 0",
		dvis,
	}
	dupArgs := append([]any{targetIssueID}, dvargs...)
	if projectID.Valid {
		dupConds = append(dupConds, "t2.project_id = ?")
		dupArgs = append(dupArgs, projectID.Int64)
	}
	if minTimeMS > 0 {
		dupConds = append(dupConds, "max(ir.created_at, coalesce(t2.resolved_at, 0)) >= ?")
		dupArgs = append(dupArgs, minTimeMS)
	}
	// #nosec G202 -- fixed predicates with bound args
	err = q.QueryRowContext(ctx, `SELECT p.key || '-' || t2.number, st.name
		FROM issue_relations ir
		JOIN issues t2 ON t2.id = ir.target_id
		JOIN projects p ON p.id = t2.project_id
		JOIN statuses st ON st.id = t2.status_id
		WHERE `+strings.Join(dupConds, " AND ")+`
		ORDER BY t2.id DESC LIMIT 1`, dupArgs...).Scan(&key, &status)
	if err == nil {
		return "duplicates", key, status, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	return "", "", "", false, err
}

// findEmbeddedJobWorktree returns the first ephemeral runner job worktree path
// hardcoded directly inside a command string (which commandDirOn cannot remap).
func findEmbeddedJobWorktree(command string, workDirs ...string) string {
	for _, tok := range commandPathTokenRE.FindAllString(command, -1) {
		tok = strings.TrimRight(tok, ".,:")
		c, ok := cleanDir(tok)
		if !ok {
			continue
		}
		if _, isJob := jobWorktreeSubdir(c, workDirs...); isJob {
			return c
		}
	}
	return ""
}

// allCommandCellsSucceededTx reports whether requestID is a command request
// with >= 1 cell where every cell's latest run finished with state='done',
// exit_code=0, and ran the cell's exact trimmed command (not an edited dry-run).
func (s *Service) allCommandCellsSucceededTx(ctx context.Context, q queryer, requestID int64) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.id, c.command FROM request_cells c WHERE c.request_id = ? ORDER BY c.n`, requestID)
	if err != nil {
		return false, err
	}
	type cell struct {
		id  int64
		cmd string
	}
	var cells []cell
	for rows.Next() {
		var c cell
		if err := rows.Scan(&c.id, &c.cmd); err != nil {
			rows.Close()
			return false, err
		}
		cells = append(cells, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(cells) == 0 {
		return false, nil
	}
	for _, c := range cells {
		var state, runCmd string
		var exitCode sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT state, exit_code, command FROM request_cell_runs WHERE cell_id = ? ORDER BY id DESC LIMIT 1`, c.id).
			Scan(&state, &exitCode, &runCmd)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if state != "done" || !exitCode.Valid || exitCode.Int64 != 0 {
			return false, nil
		}
		if strings.TrimSpace(runCmd) != strings.TrimSpace(c.cmd) {
			return false, nil
		}
	}
	return true, nil
}

func normalizeReqDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

func normalizeCellsKeyWithCwd(cells []CellInput, sessionCwd string) string {
	if len(cells) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cells))
	cwd := normalizeReqDir(sessionCwd)
	for _, c := range cells {
		dir := normalizeReqDir(c.Dir)
		if dir == "" {
			dir = cwd
		}
		parts = append(parts, strings.TrimSpace(c.Command)+"\x1f"+dir)
	}
	return strings.Join(parts, "\x1e")
}

func changeFilesFingerprint(files []storedFile, message string) string {
	if len(files) == 0 {
		return ""
	}
	parts := make([]string, 0, len(files)+1)
	for _, f := range files {
		sum := sha256.Sum256([]byte(f.Content))
		parts = append(parts, fmt.Sprintf("%s\x1f%t\x1f%t\x1f%s\x1f%s",
			f.Path, f.Outside, f.Delete, strings.ToLower(f.BaseSHA), hex.EncodeToString(sum[:8])))
	}
	slices.Sort(parts)
	parts = append(parts, "msg:"+strings.TrimSpace(message))
	return strings.Join(parts, "\x1e")
}

func loadRequestCellsTx(ctx context.Context, q queryer, requestID int64) ([]CellInput, string, error) {
	rows, err := q.QueryContext(ctx, `SELECT command, dir, machine FROM request_cells WHERE request_id = ? ORDER BY n`, requestID)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []CellInput
	var machine string
	for rows.Next() {
		var c CellInput
		var m string
		if err := rows.Scan(&c.Command, &c.Dir, &m); err != nil {
			return nil, "", err
		}
		if machine == "" && m != "" {
			machine = m
		}
		out = append(out, c)
	}
	return out, machine, rows.Err()
}

// findOpenDuplicateNonQuestionTx checks whether an identical visible open
// command, action, or change request already exists for userID in the same
// project, issue, repo, machine, and worktree cwd scope (excluding snoozed
// requests, matching question dedup). excludeID (>0) skips a specific row
// (used by WP-2858). strictBody requires normalized body equality (used by
// WP-2858 exact_duplicate so distinct details/context are never silently lost).
func (s *Service) findOpenDuplicateNonQuestionTx(ctx context.Context, q queryer, userID int64, projectID, issueID sql.NullInt64, kind, title, body, message, machine, sessionRepo, sessionCwd string, cells []CellInput, files []storedFile, excludeID int64, strictBody bool, now int64) (int64, string, error) {
	if kind != RequestCommand && kind != RequestAction && kind != RequestChange {
		return 0, "", nil
	}
	where := []string{
		"r.state = 'open'",
		"(r.snoozed_until IS NULL OR r.snoozed_until <= ?)",
		"r.user_id = ?",
		"r.kind = ?",
		"r.tool_use_id = ''",
		"r.source != 'auto'",
	}
	args := []any{now, userID, kind}
	if excludeID > 0 {
		where = append(where, "r.id != ?")
		args = append(args, excludeID)
	}
	if projectID.Valid {
		where = append(where, "r.project_id = ?")
		args = append(args, projectID.Int64)
	} else {
		where = append(where, "r.project_id IS NULL")
	}
	if issueID.Valid {
		where = append(where, "r.issue_id = ?")
		args = append(args, issueID.Int64)
	} else {
		where = append(where, "r.issue_id IS NULL")
	}
	type cand struct {
		id             int64
		ref            string
		title          string
		body           string
		payload        string
		issueID        sql.NullInt64
		sessionRepo    string
		sessionMachine string
		sessionCwd     string
	}

	wantBody := precedent.Normalize(body)
	bodiesCompatible := func(candBody string) bool {
		cBody := precedent.Normalize(candBody)
		if strictBody {
			return wantBody == cBody
		}
		// At filing time, differing non-empty bodies mean distinct details/context
		// and must not be silently dropped.
		return wantBody == cBody || wantBody == ""
	}
	wantTitle := precedent.Normalize(title)
	if kind == RequestAction && wantTitle == "" {
		return 0, "", nil
	}
	wantCells := normalizeCellsKeyWithCwd(cells, sessionCwd)
	wantFP := changeFilesFingerprint(files, message)
	if kind == RequestChange && wantFP == "" {
		return 0, "", nil
	}
	wantCwd := normalizeReqDir(sessionCwd)

	const batchSize = 200
	var cursor int64
	cond := strings.Join(where, " AND ")
	for {
		batchArgs := append(slices.Clone(args), cursor, batchSize)
		// #nosec G202 -- fixed predicates with bound args
		rows, err := q.QueryContext(ctx, `SELECT r.id, r.number, coalesce(p.key, ''), r.title, r.body, r.payload, r.issue_id, coalesce(x.repo, ''), coalesce(x.machine, ''), coalesce(x.cwd, '')
			FROM requests r
			LEFT JOIN projects p ON p.id = r.project_id
			LEFT JOIN agent_sessions x ON x.id = r.session_id
			WHERE `+cond+` AND r.id > ? ORDER BY r.id ASC LIMIT ?`, batchArgs...)
		if err != nil {
			return 0, "", err
		}
		var cands []cand
		for rows.Next() {
			var c cand
			var num int
			var pkey string
			if err := rows.Scan(&c.id, &num, &pkey, &c.title, &c.body, &c.payload, &c.issueID, &c.sessionRepo, &c.sessionMachine, &c.sessionCwd); err != nil {
				rows.Close()
				return 0, "", err
			}
			c.ref = requestRef(pkey, num)
			cands = append(cands, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, "", err
		}
		if len(cands) == 0 {
			return 0, "", nil
		}
		cursor = cands[len(cands)-1].id

		switch kind {
		case RequestCommand:
			for _, c := range cands {
				cCells, cMachine, err := loadRequestCellsTx(ctx, q, c.id)
				if err != nil {
					return 0, "", err
				}
				if !strings.EqualFold(cmp(cMachine, c.sessionMachine), machine) {
					continue
				}
				if !strings.EqualFold(c.sessionRepo, sessionRepo) {
					continue
				}
				if normalizeCellsKeyWithCwd(cCells, c.sessionCwd) != wantCells {
					continue
				}
				if !bodiesCompatible(c.body) {
					continue
				}
				// On the same issue, identical command cells+body are a duplicate.
				// Without an issue, also require matching normalized title so two
				// intentionally distinct standalone runs of the same command (e.g.
				// before/after steps with different titles) stay separate.
				if issueID.Valid || precedent.Normalize(c.title) == wantTitle {
					return c.id, c.ref, nil
				}
			}
		case RequestAction:
			for _, c := range cands {
				if issueID.Valid != c.issueID.Valid || (issueID.Valid && issueID.Int64 != c.issueID.Int64) {
					continue
				}
				if precedent.Normalize(c.title) != wantTitle {
					continue
				}
				cCells, cMachine, err := loadRequestCellsTx(ctx, q, c.id)
				if err != nil {
					return 0, "", err
				}
				if !strings.EqualFold(cmp(cMachine, c.sessionMachine), machine) {
					continue
				}
				if !strings.EqualFold(c.sessionRepo, sessionRepo) {
					continue
				}
				if normalizeCellsKeyWithCwd(cCells, c.sessionCwd) != wantCells {
					continue
				}
				if !bodiesCompatible(c.body) {
					continue
				}
				return c.id, c.ref, nil
			}
		case RequestChange:
			for _, c := range cands {
				if !strings.EqualFold(c.sessionRepo, sessionRepo) || !strings.EqualFold(c.sessionMachine, machine) {
					continue
				}
				if normalizeReqDir(c.sessionCwd) != wantCwd {
					continue
				}
				var p requestPayload
				if err := json.Unmarshal([]byte(c.payload), &p); err != nil {
					continue
				}
				if changeFilesFingerprint(p.Files, p.Message) == wantFP && bodiesCompatible(c.body) {
					return c.id, c.ref, nil
				}
			}
		}
		if len(cands) < batchSize {
			return 0, "", nil
		}
	}
}

// lookupIssueTerminalPRTx finds a merged or closed PR linked to issueID (after
// createdAt), enforcing actor visibility and (when projectID is valid) scoping
// strictly to PRs attached to projectID so private-project PRs linked via
// external_links never leak to non-admin owners or shared-project editors.
// For closed PRs, requires no other open PR linked to the same issue.
func (s *Service) lookupIssueTerminalPRTx(ctx context.Context, q queryer, actor *Actor, projectID sql.NullInt64, issueID, createdAt int64) (repo string, num int, state string, ok bool, err error) {
	if actor == nil || actor.User == nil || issueID <= 0 {
		return "", 0, "", false, nil
	}
	where := []string{
		"l.issue_id = ?",
		"l.kind = 'pull'",
		"pr.state IN ('merged', 'closed')",
		"pr.outside = 0",
		"COALESCE(pr.merged_at, pr.closed_at) >= ?",
		`(pr.state = 'merged' OR NOT EXISTS (
			SELECT 1 FROM external_links ol
			JOIN pull_requests opr ON opr.repo = ol.repo COLLATE NOCASE AND opr.number = ol.number AND opr.forge_id = pr.forge_id
			WHERE ol.issue_id = l.issue_id AND ol.kind = 'pull' AND opr.state IN ('open', 'draft')
		))`,
	}
	args := []any{issueID, createdAt}
	if projectID.Valid {
		vis, vargs := visibleSQL("rr.project_id", actor)
		where = append(where, `EXISTS (SELECT 1 FROM project_repos rr WHERE rr.project_id = ? AND rr.forge_id = pr.forge_id AND rr.repo = pr.repo COLLATE NOCASE AND `+vis+`)`)
		args = append(args, projectID.Int64)
		args = append(args, vargs...)
	} else {
		vis, vargs := visibleSQL("vr.project_id", actor)
		where = append(where,
			`EXISTS (SELECT 1 FROM project_repos vr WHERE vr.forge_id = pr.forge_id AND vr.repo = pr.repo COLLATE NOCASE AND `+vis+`)`,
			`NOT EXISTS (SELECT 1 FROM pull_requests ofp WHERE ofp.repo = pr.repo COLLATE NOCASE AND ofp.forge_id != pr.forge_id)`,
		)
		args = append(args, vargs...)
	}
	// #nosec G202 -- fixed predicates with bound args
	err = q.QueryRowContext(ctx, `SELECT pr.repo, pr.number, pr.state
		FROM external_links l
		JOIN pull_requests pr ON pr.repo = l.repo COLLATE NOCASE AND pr.number = l.number
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY (pr.state = 'merged') DESC, pr.id DESC LIMIT 1`, args...).Scan(&repo, &num, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, "", false, nil
	}
	if err != nil {
		return "", 0, "", false, err
	}
	return repo, num, state, true, nil
}

// checkFilingMootTx rejects requests that are already objectively moot or
// unrunnable at the moment they are filed based solely on authoritative
// server state and structural path checks (WP-2856, WP-504). Only called for
// manual requests when !in.Force && in.Source != requestAuto && in.ToolUseID == ""
// && in.envRead == nil.
func (s *Service) checkFilingMootTx(ctx context.Context, t *tx, actor *Actor, projectID, issueID sql.NullInt64, sess *AgentSession, in RequestInput, cells []CellInput) error {
	// 1. Hardcoded ephemeral runner job worktree paths inside command strings
	// can never be remapped by commandDirOn and break the instant the job ends.
	if in.Kind == RequestCommand || in.Kind == RequestAction {
		var workDirs []string
		if sess != nil && sess.Machine != "" {
			if rn := s.runnerOnMachine(ctx, actor.ID(), sess.Machine); rn != nil && rn.WorkDir != "" {
				workDirs = append(workDirs, rn.WorkDir)
			}
		}
		for _, c := range cells {
			if bad := findEmbeddedJobWorktree(c.Command, workDirs...); bad != "" {
				return invalid("command references temporary runner job worktree %s, which is removed when the job ends; use a persistent checkout or relative path instead", bad)
			}
		}
	}

	// 2. Explicitly linked issue is already Cancelled (Won't Do) or superseded
	// by a visible non-draft Done issue in the same project.
	if issueID.Valid {
		var key, stName, stCat string
		if err := t.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, st.name, st.category
			FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.id = ?`, issueID.Int64).Scan(&key, &stName, &stCat); err == nil {
			if stCat == "canceled" {
				return invalid("cannot file request for %s: it is already %s (pass --new to file anyway)", key, stName)
			}
			if _, supKey, supStatus, found, err := s.lookupIssueSupersededOrDupTx(ctx, t, actor, projectID, issueID.Int64, 0, false); err != nil {
				return err
			} else if found {
				return invalid("cannot file request for %s: it was superseded by %s (%s) (pass --new to file anyway)", key, supKey, supStatus)
			}
		}
	}

	return nil
}

// askingSessionEndedTx reports whether r's asking session has ended (or gone
// quiet past sessionEndedAfter). Fails closed when session_id is NULL or missing.
func (s *Service) askingSessionEndedTx(ctx context.Context, q queryer, r *Request, now int64) (bool, *AgentSession, error) {
	if !r.sessionID.Valid {
		return false, nil, nil
	}
	sess, err := scanSession(q.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, r.sessionID.Int64), now)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	ended := sess.EndedAt != nil || sess.State == SessionEnded
	return ended, sess, nil
}

// evaluateObjectiveMootnessTx verifies, purely from authoritative server state,
// whether an open agent-filed request (of any kind) is objectively moot and
// therefore eligible for guardrailed cross-agent withdrawal (WP-2858).
// Person-filed requests (r.Agent == "") are never withdrawn by agents.
// Returns (nil, nil) if no objective mootness predicate holds (fail closed);
// semantic mootness falls through to the competence + cross-family LLM assessor.
func (s *Service) evaluateObjectiveMootnessTx(ctx context.Context, q queryer, actor *Actor, r *Request, now int64) (*mootProof, error) {
	if r == nil || r.Agent == "" {
		return nil, nil
	}
	cells, machine, err := loadRequestCellsTx(ctx, q, r.ID)
	if err != nil {
		return nil, err
	}
	sessEnded, sess, err := s.askingSessionEndedTx(ctx, q, r, now)
	if err != nil {
		return nil, err
	}
	createdMS := r.CreatedAt.UnixMilli()

	// 1. Command request where every cell already ran with state='done' and exit 0.
	if r.Kind == RequestCommand {
		if ok, err := s.allCommandCellsSucceededTx(ctx, q, r.ID); err != nil {
			return nil, err
		} else if ok {
			return &mootProof{
				Predicate: MootCommandSucceeded,
				Proof:     "every requested command already ran and exited 0",
			}, nil
		}
	}

	// 2. Explicitly linked non-draft issue is cancelled, superseded/duplicated
	// by a resolved issue, or (for code-scoped kinds) done since asked.
	if r.issueID.Valid {
		var key, stName, stCat string
		var resolvedAt sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, st.name, st.category, i.resolved_at
			FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.id = ? AND i.draft = 0`, r.issueID.Int64).Scan(&key, &stName, &stCat, &resolvedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			resolvedAfterAsk := resolvedAt.Valid && resolvedAt.Int64 >= createdMS
			if stCat == "canceled" && resolvedAfterAsk {
				return &mootProof{
					Predicate: MootIssueClosed,
					Proof:     fmt.Sprintf("%s is %s", key, stName),
				}, nil
			}
			// Superseded by a visible non-draft Done issue, or marked duplicate
			// of a visible non-draft resolved issue (since the request was filed).
			if relKind, relKey, relStatus, found, err := s.lookupIssueSupersededOrDupTx(ctx, q, actor, r.projectID, r.issueID.Int64, createdMS, true); err != nil {
				return nil, err
			} else if found {
				proof := fmt.Sprintf("%s is superseded by %s (%s)", key, relKey, relStatus)
				if relKind == "duplicates" {
					proof = fmt.Sprintf("%s duplicates %s (%s)", key, relKey, relStatus)
				}
				return &mootProof{
					Predicate: MootIssueSuperseded,
					Proof:     proof,
				}, nil
			}
			if stCat == "done" && resolvedAfterAsk && isCodeScopedRequestKind(r.Kind) {
				return &mootProof{
					Predicate: MootIssueClosed,
					Proof:     fmt.Sprintf("%s is %s", key, stName),
				}, nil
			}
		}
	}

	// 3. Linked issue PR or ended session's branch PR merged/closed AFTER the
	// request was filed for code-scoped requests (question, permission, change).
	if isCodeScopedRequestKind(r.Kind) {
		if r.issueID.Valid {
			if prRepo, prNum, prState, found, err := s.lookupIssueTerminalPRTx(ctx, q, actor, r.projectID, r.issueID.Int64, createdMS); err != nil {
				return nil, err
			} else if found {
				return &mootProof{
					Predicate: MootPRClosedOrMerged,
					Proof:     fmt.Sprintf("linked pull request %s#%d is %s", prRepo, prNum, prState),
				}, nil
			}
		}
		if sessEnded && sess != nil && sess.Repo != "" && sess.Branch != "" {
			var prRepo, prState string
			var prNum int
			err := q.QueryRowContext(ctx, `SELECT pr.repo, pr.number, pr.state
				FROM requests r
				JOIN agent_sessions x ON x.id = r.session_id
				JOIN pull_requests pr ON pr.repo = x.repo COLLATE NOCASE AND pr.head_ref = x.branch
				WHERE r.id = ?
				  AND pr.state IN ('merged', 'closed')
				  AND COALESCE(pr.merged_at, pr.closed_at) >= r.created_at
				  AND x.branch != pr.base_ref
				  AND (pr.head_repo = '' OR pr.head_repo = pr.repo COLLATE NOCASE)
				  AND pr.outside = 0
				  AND `+sessionBranchForgeMatchSQL+`
				  AND (pr.state = 'merged' OR NOT EXISTS (
				    SELECT 1 FROM pull_requests op
				    WHERE op.forge_id = pr.forge_id AND op.repo = pr.repo COLLATE NOCASE AND op.head_ref = pr.head_ref AND op.state IN ('open', 'draft')
				      AND (op.head_repo = '' OR op.head_repo = op.repo COLLATE NOCASE) AND op.outside = 0
				  ))
				ORDER BY (pr.state = 'merged') DESC, pr.id DESC LIMIT 1`, r.ID).Scan(&prRepo, &prNum, &prState)
			if err == nil {
				return &mootProof{
					Predicate: MootPRClosedOrMerged,
					Proof:     fmt.Sprintf("session branch pull request %s#%d is %s", prRepo, prNum, prState),
				}, nil
			}
		}
	}

	// 4. Ephemeral runner job worktree command whose asking session ended and
	// whose target directory/command is gone and cannot run in an allowed checkout.
	if r.Kind == RequestCommand && sessEnded && sess != nil {
		rn := s.runnerOnMachine(ctx, r.userID, cmp(machine, sess.Machine))
		var workDirs []string
		if rn != nil && rn.WorkDir != "" {
			workDirs = append(workDirs, rn.WorkDir)
		}
		for _, c := range cells {
			if bad := findEmbeddedJobWorktree(c.Command, workDirs...); bad != "" {
				return &mootProof{
					Predicate: MootEphemeralWorktreeGone,
					Proof:     fmt.Sprintf("command references deleted runner job worktree %s (asking session ended)", bad),
				}, nil
			}
			dir := cmp(c.Dir, sess.Cwd)
			if clean, isJob := isJobWorktree(dir, rn); isJob {
				if _, derr := s.commandDirOn(ctx, r.userID, rn, dir, sess.Repo); derr != nil {
					return &mootProof{
						Predicate: MootEphemeralWorktreeGone,
						Proof:     fmt.Sprintf("filed in deleted runner job worktree %s with no runnable checkout", clean),
					}, nil
				}
			}
		}
	}

	// 5. Exact duplicate (matching body, commit message, repo, machine, and cwd)
	// of another still-open request in the same scope (withdrawing r always
	// leaves at least one open copy for the human).
	sessRepo, sessCwd := "", ""
	if sess != nil {
		sessRepo, sessCwd = sess.Repo, sess.Cwd
		if machine == "" {
			machine = sess.Machine
		}
	}
	dupID, dupRef, err := s.findOpenDuplicateNonQuestionTx(ctx, q, r.userID, r.projectID, r.issueID, r.Kind, r.Title, r.Body, r.Message, machine, sessRepo, sessCwd, cells, r.files, r.ID, true, now)
	if err != nil {
		return nil, err
	}
	if dupID != 0 {
		return &mootProof{
			Predicate: MootExactDuplicate,
			Proof:     fmt.Sprintf("exact duplicate of still-open request %s", dupRef),
		}, nil
	}

	return nil, nil
}
