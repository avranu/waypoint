package core

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/transcript"
	"git.jmann.me/claude/waypoint/internal/transcript/wire"
)

// CrossSessionFactsQuery filters and groups derived per-session facts across
// sessions (WP-2386 Req 2, WP-2845).
type CrossSessionFactsQuery struct {
	User        string // "" = actor's own user; admins (person direct): username or "all"
	Machine     string // optional machine filter
	Harness     string // optional: claude, antigravity, codex, opencode
	SessionKind string // optional: human, autopilot, review, subagent, runner, automation, unknown
	Repo        string // optional repo filter (e.g. acme/app)
	Tool        string // optional: only sessions calling this canonical tool (including by_script=1)
	Skill       string // optional: only sessions loading this skill
	ByScript    *bool  // optional: true = only sessions with by_script=1 calls; false = only without
	Since       *int64 // optional Unix ms lower bound (session event timestamps >= Since)
	Until       *int64 // optional Unix ms upper bound (session event timestamps < Until)
	GroupBy     string // optional: session_kind, harness, machine, repo, tool, skill, model
	Limit       int    // max sessions returned (default 50, max 500)
}

// CrossSessionFactsFilters echoes the normalized filters applied to the query.
type CrossSessionFactsFilters struct {
	User        string `json:"user,omitempty"`
	Machine     string `json:"machine,omitempty"`
	Harness     string `json:"harness,omitempty"`
	SessionKind string `json:"session_kind,omitempty"`
	Repo        string `json:"repo,omitempty"`
	Tool        string `json:"tool,omitempty"`
	Skill       string `json:"skill,omitempty"`
	ByScript    *bool  `json:"by_script,omitempty"`
	Since       *int64 `json:"since,omitempty"`
	Until       *int64 `json:"until,omitempty"`
	GroupBy     string `json:"group_by,omitempty"`
}

// CrossSessionTotals aggregates facts across all matching sessions.
type CrossSessionTotals struct {
	Sessions         int   `json:"sessions"`
	Turns            int   `json:"turns"`
	ModelCalls       int   `json:"model_calls"`
	ToolCalls        int   `json:"tool_calls"`
	ByScriptCalls    int   `json:"by_script_calls"`
	ToolErrors       int   `json:"tool_errors"`
	Edits            int   `json:"edits"`
	ShellEdits       int   `json:"shell_edits"`
	SkillLoads       int   `json:"skill_loads"`
	Subagents        int   `json:"subagents"`
	Compactions      int   `json:"compactions"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
}

// FactsGroupRow is one grouped bucket returned when GroupBy is set.
type FactsGroupRow struct {
	Key           string `json:"key"`
	Sessions      int    `json:"sessions"`
	Turns         int    `json:"turns"`
	ModelCalls    int    `json:"model_calls"`
	ToolCalls     int    `json:"tool_calls"`
	ByScriptCalls int    `json:"by_script_calls"`
	Edits         int    `json:"edits"`
	ShellEdits    int    `json:"shell_edits"`
	SkillLoads    int    `json:"skill_loads"`
	OutputTokens  int64  `json:"output_tokens"`
}

// SessionFactSummary summarizes one matching session in a cross-session query.
type SessionFactSummary struct {
	User             string         `json:"user"`
	Machine          string         `json:"machine"`
	Session          string         `json:"session"`
	CanonicalSession string         `json:"canonical_session"`
	Harness          string         `json:"harness"`
	SessionKind      string         `json:"session_kind"`
	Repo             string         `json:"repo,omitempty"`
	FirstAt          *int64         `json:"first_at,omitempty"`
	LastAt           *int64         `json:"last_at,omitempty"`
	Turns            int            `json:"turns"`
	ModelCalls       int            `json:"model_calls"`
	ToolCalls        int            `json:"tool_calls"`
	ByScriptCalls    int            `json:"by_script_calls"`
	ToolErrors       int            `json:"tool_errors"`
	Edits            int            `json:"edits"`
	ShellEdits       int            `json:"shell_edits"`
	SkillLoads       int            `json:"skill_loads"`
	Subagents        int            `json:"subagents"`
	Compactions      int            `json:"compactions"`
	InputTokens      int64          `json:"input_tokens"`
	OutputTokens     int64          `json:"output_tokens"`
	Skills           []string       `json:"skills,omitempty"`
	TopToolTarget    string         `json:"top_tool_target,omitempty"`
	Tools            map[string]int `json:"tools,omitempty"`
}

// CrossSessionCoverage reports how much of the authorized archive has derived facts.
type CrossSessionCoverage struct {
	FilesArchived int `json:"files_archived"`
	FilesDerived  int `json:"files_derived"`
	FilesWaiting  int `json:"files_waiting"`
	FilesFailed   int `json:"files_failed"`
}

// CrossSessionFactsResult is returned by GET /api/v1/usage/facts/query.
type CrossSessionFactsResult struct {
	Filters  CrossSessionFactsFilters `json:"filters"`
	Totals   CrossSessionTotals       `json:"totals"`
	Groups   []FactsGroupRow          `json:"groups,omitempty"`
	Sessions []SessionFactSummary     `json:"sessions"`
	Coverage CrossSessionCoverage     `json:"coverage"`
}

// QuerySessionFacts filters and groups derived per-session facts across
// sessions (Claude + Antigravity + Codex + OpenCode), strictly enforcing
// refuseAutomationTranscripts, RequirePersonDirect on cross-user queries,
// usageWho, PermTranscriptsRead, and HidesCommandText().
func (s *Service) QuerySessionFacts(ctx context.Context, actor *Actor, q CrossSessionFactsQuery) (*CrossSessionFactsResult, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := refuseAutomationTranscripts(actor, "querying session facts"); err != nil {
		return nil, err
	}
	if actor.RunnerJob != 0 || actor.Scope != nil {
		return nil, forbidden("a runner job's token reaches its project; session facts span the person's")
	}
	if actor.Automation != nil {
		if err := actor.RequirePersonDirect("querying session facts"); err != nil {
			return nil, err
		}
	}
	// Enforce RequirePersonDirect BEFORE usageWho when naming another user or
	// "all" so an admin's agent shell cannot probe user existence (403, not 404).
	if reqUser := strings.TrimSpace(q.User); reqUser != "" && !strings.EqualFold(reqUser, actor.User.Username) {
		if err := actor.RequirePersonDirect("reading another person's session facts"); err != nil {
			return nil, forbidden("%v; read your own person's sessions by leaving out --user", err)
		}
	}
	uids, everyone, whoLabel, err := s.usageWho(ctx, actor, q.User)
	if err != nil {
		if actor.HidesCommandText() && errors.Is(err, kernel.ErrForbidden) && strings.TrimSpace(q.User) != "" {
			if _, _, _, own := s.usageWho(ctx, actor, ""); own == nil {
				return nil, kernel.Forbidden("%v; read your own person's sessions by leaving out --user", err)
			}
		}
		return nil, err
	}
	// Re-check on resolved UIDs so aliases or case differences cannot bypass it.
	if everyone || len(uids) != 1 || uids[0] != actor.User.ID {
		if err := actor.RequirePersonDirect("reading another person's session facts"); err != nil {
			return nil, forbidden("%v; read your own person's sessions by leaving out --user", err)
		}
	}
	if err := actor.Need(PermTranscriptsRead); err != nil {
		return nil, err
	}

	q.Machine = strings.TrimSpace(q.Machine)
	q.Harness = strings.ToLower(strings.TrimSpace(q.Harness))
	q.SessionKind = strings.ToLower(strings.TrimSpace(q.SessionKind))
	q.Repo = strings.TrimSpace(q.Repo)
	q.Tool = strings.TrimSpace(q.Tool)
	q.Skill = strings.TrimSpace(q.Skill)
	q.GroupBy = strings.ToLower(strings.TrimSpace(q.GroupBy))

	if q.Harness != "" && q.Harness != "claude" && q.Harness != "antigravity" && q.Harness != "codex" && q.Harness != "opencode" {
		return nil, invalid("harness must be claude, antigravity, codex or opencode")
	}
	if q.SessionKind != "" && !IsValidSessionKind(q.SessionKind) {
		return nil, invalid("session_kind must be one of: %s", strings.Join(ValidSessionKinds, ", "))
	}
	if q.GroupBy != "" {
		switch q.GroupBy {
		case "session_kind", "harness", "machine", "repo", "tool", "skill", "model":
		default:
			return nil, invalid("group_by must be session_kind, harness, machine, repo, tool, skill or model")
		}
	}
	if q.Limit <= 0 {
		q.Limit = 50
	}
	if q.Limit > 500 {
		q.Limit = 500
	}

	hideCommands := actor.HidesCommandText()

	out := &CrossSessionFactsResult{
		Filters: CrossSessionFactsFilters{
			User:        whoLabel,
			Machine:     q.Machine,
			Harness:     q.Harness,
			SessionKind: q.SessionKind,
			Repo:        q.Repo,
			Tool:        q.Tool,
			Skill:       q.Skill,
			ByScript:    q.ByScript,
			Since:       q.Since,
			Until:       q.Until,
			GroupBy:     q.GroupBy,
		},
		Sessions: []SessionFactSummary{},
	}

	// 1. Archive coverage for the authorized user(s) + machine filter.
	if err := s.crossSessionCoverage(ctx, uids, everyone, q.Machine, &out.Coverage); err != nil {
		return nil, err
	}

	// 2. Select derived session_fact_files rows using SARGable predicates (no
	// coalesce(...) wrappers on indexed columns, and filtering by actual
	// session event timestamps first_at/last_at rather than derived_at).
	var where []string
	var args []any
	where = append(where, "f.derived_to IS NOT NULL")
	if !everyone {
		where = append(where, "f.user_id IN ("+placeholders(len(uids))+")")
		args = append(args, int64Args(uids)...)
	}
	if q.Machine != "" {
		where = append(where, "f.machine = ?")
		args = append(args, q.Machine)
	}
	if q.Harness != "" {
		if q.Harness == wire.HarnessClaude {
			where = append(where, "(f.harness = 'claude' OR (f.harness IS NULL AND f.file NOT LIKE 'antigravity/%' AND f.file NOT LIKE 'codex/%' AND f.file NOT LIKE 'opencode/%'))")
		} else {
			where = append(where, "(f.harness = ? OR (f.harness IS NULL AND f.file LIKE ?))")
			args = append(args, q.Harness, q.Harness+"/%")
		}
	}
	if q.Repo != "" {
		where = append(where, "f.repo = ? COLLATE NOCASE")
		args = append(args, q.Repo)
	}

	// #nosec G202 -- where is built from fixed column predicates; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT f.user_id, coalesce(u.username, ''), f.machine, f.session, f.file,
			f.canonical_session, f.harness, f.session_kind, f.repo, f.first_at, f.last_at, f.derived_at
		FROM session_fact_files f
		LEFT JOIN users u ON u.id = f.user_id
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY coalesce(f.last_at, f.derived_at, 0) DESC`, args...)
	if err != nil {
		return nil, err
	}

	type sessKey struct {
		userID  int64
		machine string
		session string
	}
	type sessAcc struct {
		key           sessKey
		summary       SessionFactSummary
		primaryRank   int
		derivedAt     int64
		maxDerivedAt  int64
		allTools      map[string]int // both model and by_script=1 calls (for --tool matching)
		byScriptTools map[string]int // by_script=1 calls per tool (for group_by=tool parity)
		skillSet      map[string]bool
		skillCount    map[string]int
		modelCalls    map[string]int
		modelOut      map[string]int64
		cmdTargets    map[string]int
		cacheRead     int64
		cacheWrite    int64
	}
	fileKindRank := func(file, sk string) int {
		if file == "main" {
			return 0
		}
		if !strings.HasPrefix(file, "subagents/") && sk != SessionKindSubagent {
			return 1
		}
		if !strings.HasPrefix(file, "subagents/") {
			return 2
		}
		return 3
	}

	var order []sessKey
	byKey := map[sessKey]*sessAcc{}
	for rows.Next() {
		var uid int64
		var uname, mach, sess, file string
		var canon, har, sk, repo sql.NullString
		var firstAt, lastAt, derivedAt sql.NullInt64
		if err := rows.Scan(&uid, &uname, &mach, &sess, &file, &canon, &har, &sk, &repo, &firstAt, &lastAt, &derivedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		h := har.String
		if h == "" {
			h = wire.DetectHarness(file, "", nil)
		}
		cSess := canon.String
		if cSess == "" {
			cSess = wire.CanonicalSession(h, sess)
		}
		sKind := sk.String
		if sKind == "" {
			if wire.IsSubagentFile(file, "") {
				sKind = SessionKindSubagent
			} else {
				sKind = SessionKindUnknown
			}
		}
		rank := fileKindRank(file, sKind)

		k := sessKey{uid, mach, sess}
		acc := byKey[k]
		if acc == nil {
			acc = &sessAcc{
				key:          k,
				primaryRank:  rank,
				derivedAt:    derivedAt.Int64,
				maxDerivedAt: derivedAt.Int64,
				summary: SessionFactSummary{
					User:             uname,
					Machine:          mach,
					Session:          sess,
					CanonicalSession: cSess,
					Harness:          h,
					SessionKind:      sKind,
					Repo:             repo.String,
					Tools:            map[string]int{},
				},
				allTools:      map[string]int{},
				byScriptTools: map[string]int{},
				skillSet:      map[string]bool{},
				skillCount:    map[string]int{},
				modelCalls:    map[string]int{},
				modelOut:      map[string]int64{},
				cmdTargets:    map[string]int{},
			}
			order = append(order, k)
			byKey[k] = acc
		} else {
			// Primary file wins for session_kind/canonical_session/harness so a
			// Claude human/autopilot/review session with subagents/* files is
			// NEVER misclassified as "subagent".
			if rank < acc.primaryRank || (rank == acc.primaryRank && derivedAt.Int64 > acc.derivedAt) {
				acc.primaryRank = rank
				acc.derivedAt = derivedAt.Int64
				acc.summary.SessionKind = sKind
				acc.summary.CanonicalSession = cSess
				acc.summary.Harness = h
			}
			if derivedAt.Int64 > acc.maxDerivedAt {
				acc.maxDerivedAt = derivedAt.Int64
			}
			if acc.summary.Repo == "" && repo.String != "" {
				acc.summary.Repo = repo.String
			}
		}
		if firstAt.Valid && (acc.summary.FirstAt == nil || firstAt.Int64 < *acc.summary.FirstAt) {
			v := firstAt.Int64
			acc.summary.FirstAt = &v
		}
		if lastAt.Valid && (acc.summary.LastAt == nil || lastAt.Int64 > *acc.summary.LastAt) {
			v := lastAt.Int64
			acc.summary.LastAt = &v
		}
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	// Filter resolved sessions by primary SessionKind and actual session event
	// timestamps AFTER merging all files of a session (so a subagent file with
	// NULL event timestamps cannot bypass Since/Until or override the main
	// file's SessionKind).
	if q.SessionKind != "" || q.Since != nil || q.Until != nil {
		filtered := make([]sessKey, 0, len(order))
		for _, k := range order {
			acc := byKey[k]
			if q.SessionKind != "" && acc.summary.SessionKind != q.SessionKind {
				delete(byKey, k)
				continue
			}
			effFirst := acc.maxDerivedAt
			if acc.summary.FirstAt != nil {
				effFirst = *acc.summary.FirstAt
			} else if acc.summary.LastAt != nil {
				effFirst = *acc.summary.LastAt
			}
			effLast := acc.maxDerivedAt
			if acc.summary.LastAt != nil {
				effLast = *acc.summary.LastAt
			} else if acc.summary.FirstAt != nil {
				effLast = *acc.summary.FirstAt
			}
			if q.Since != nil && effLast < *q.Since {
				delete(byKey, k)
				continue
			}
			if q.Until != nil && effFirst >= *q.Until {
				delete(byKey, k)
				continue
			}
			filtered = append(filtered, k)
		}
		order = filtered
	}
	if len(order) == 0 {
		return out, nil
	}

	// Collect unique matched session IDs so EVERY fact_* query leads with
	// `session IN (...)` and uses the `fact_*_uid(session, user_id, machine, uid)`
	// B-tree index (zero full-table scans).
	uniqSess := make([]string, 0, len(order))
	seenSess := make(map[string]bool, len(order))
	for _, k := range order {
		if !seenSess[k.session] {
			seenSess[k.session] = true
			uniqSess = append(uniqSess, k.session)
		}
	}

	const sessChunkSize = 200
	runChunked := func(fn func(where string, args []any) error) error {
		for start := 0; start < len(uniqSess); start += sessChunkSize {
			end := min(start+sessChunkSize, len(uniqSess))
			chunk := uniqSess[start:end]
			var fw []string
			var fargs []any
			fw = append(fw, "session IN ("+placeholders(len(chunk))+")")
			for _, s := range chunk {
				fargs = append(fargs, s)
			}
			if !everyone {
				fw = append(fw, "user_id IN ("+placeholders(len(uids))+")")
				fargs = append(fargs, int64Args(uids)...)
			}
			if q.Machine != "" {
				fw = append(fw, "machine = ?")
				fargs = append(fargs, q.Machine)
			}
			if err := fn(strings.Join(fw, " AND "), fargs); err != nil {
				return err
			}
		}
		return nil
	}

	// Turns
	if err := runChunked(func(fwhere string, fargs []any) error {
		// #nosec G202 -- fwhere is built from fixed predicates; values are bound
		trows, err := s.db.R.QueryContext(ctx, `SELECT user_id, machine, session, COUNT(*), MIN(at), MAX(at) FROM fact_turns WHERE `+fwhere+` GROUP BY user_id, machine, session`, fargs...)
		if err != nil {
			return err
		}
		for trows.Next() {
			var uid int64
			var mach, sess string
			var cnt int
			var minAt, maxAt sql.NullInt64
			if err := trows.Scan(&uid, &mach, &sess, &cnt, &minAt, &maxAt); err != nil {
				_ = trows.Close()
				return err
			}
			if acc := byKey[sessKey{uid, mach, sess}]; acc != nil {
				acc.summary.Turns += cnt
				if minAt.Valid && (acc.summary.FirstAt == nil || minAt.Int64 < *acc.summary.FirstAt) {
					v := minAt.Int64
					acc.summary.FirstAt = &v
				}
				if maxAt.Valid && (acc.summary.LastAt == nil || maxAt.Int64 > *acc.summary.LastAt) {
					v := maxAt.Int64
					acc.summary.LastAt = &v
				}
			}
		}
		return closeRows(trows)
	}); err != nil {
		return nil, err
	}

	// Model calls
	if err := runChunked(func(fwhere string, fargs []any) error {
		// #nosec G202 -- fwhere is built from fixed predicates; values are bound
		mrows, err := s.db.R.QueryContext(ctx, `SELECT user_id, machine, session, coalesce(model, 'unknown'), COUNT(*),
				coalesce(SUM(input_tokens), 0), coalesce(SUM(output_tokens), 0),
				coalesce(SUM(cache_read), 0), coalesce(SUM(cache_write), 0)
			FROM fact_model_calls WHERE `+fwhere+` GROUP BY user_id, machine, session, coalesce(model, 'unknown')`, fargs...)
		if err != nil {
			return err
		}
		for mrows.Next() {
			var uid int64
			var mach, sess, model string
			var cnt int
			var inTok, outTok, crTok, cwTok int64
			if err := mrows.Scan(&uid, &mach, &sess, &model, &cnt, &inTok, &outTok, &crTok, &cwTok); err != nil {
				_ = mrows.Close()
				return err
			}
			if acc := byKey[sessKey{uid, mach, sess}]; acc != nil {
				acc.summary.ModelCalls += cnt
				acc.summary.InputTokens += inTok
				acc.summary.OutputTokens += outTok
				acc.cacheRead += crTok
				acc.cacheWrite += cwTok
				acc.modelCalls[model] += cnt
				acc.modelOut[model] += outTok
			}
		}
		return closeRows(mrows)
	}); err != nil {
		return nil, err
	}

	// Tool calls aggregated in SQL per (session, tool, target, flags) to avoid
	// streaming raw tool-call rows, while respecting HidesCommandText() on
	// Bash/PowerShell targets and tracking both model and by_script=1 tools in
	// allTools for --tool filtering.
	if err := runChunked(func(fwhere string, fargs []any) error {
		// #nosec G202 -- fwhere is built from fixed predicates; values are bound
		tcrows, err := s.db.R.QueryContext(ctx, `SELECT user_id, machine, session, tool, target, target_kind, is_error, by_script, shell_write, COUNT(*)
			FROM fact_tool_calls WHERE `+fwhere+`
			GROUP BY user_id, machine, session, tool, target, target_kind, is_error, by_script, shell_write`, fargs...)
		if err != nil {
			return err
		}
		for tcrows.Next() {
			var uid int64
			var mach, sess, tool string
			var target, targetKind sql.NullString
			var isErr, shellWrite sql.NullInt64
			var byScript, cnt int
			if err := tcrows.Scan(&uid, &mach, &sess, &tool, &target, &targetKind, &isErr, &byScript, &shellWrite, &cnt); err != nil {
				_ = tcrows.Close()
				return err
			}
			acc := byKey[sessKey{uid, mach, sess}]
			if acc == nil {
				continue
			}
			acc.allTools[tool] += cnt
			if byScript == 1 {
				acc.summary.ByScriptCalls += cnt
				acc.byScriptTools[tool] += cnt
			} else {
				acc.summary.ToolCalls += cnt
				acc.summary.Tools[tool] += cnt
				if isErr.Valid && isErr.Int64 == 1 {
					acc.summary.ToolErrors += cnt
				}
				if transcript.IsEditTool(tool) && (!isErr.Valid || isErr.Int64 == 0) {
					acc.summary.Edits += cnt
				}
				if tool == "Bash" && shellWrite.Valid && shellWrite.Int64 == 1 {
					acc.summary.ShellEdits += cnt
				}
			}
			if tool == "Skill" && target.Valid && strings.TrimSpace(target.String) != "" {
				sk := strings.TrimSpace(target.String)
				acc.skillSet[sk] = true
				acc.skillCount[sk] += cnt
			}
			if target.Valid && strings.TrimSpace(target.String) != "" {
				isCmd := tool == "Bash" || tool == "PowerShell" || targetKind.String == "command"
				if !hideCommands || !isCmd {
					acc.cmdTargets[tool+": "+target.String] += cnt
				}
			}
		}
		return closeRows(tcrows)
	}); err != nil {
		return nil, err
	}

	// Injected skill loads (fact_injected_files kind='skill')
	if err := runChunked(func(fwhere string, fargs []any) error {
		// #nosec G202 -- fwhere is built from fixed predicates; values are bound
		irows, err := s.db.R.QueryContext(ctx, `SELECT user_id, machine, session, coalesce(name, 'unknown'), COUNT(*)
			FROM fact_injected_files WHERE `+fwhere+` AND kind = 'skill' GROUP BY user_id, machine, session, coalesce(name, 'unknown')`, fargs...)
		if err != nil {
			return err
		}
		for irows.Next() {
			var uid int64
			var mach, sess, name string
			var cnt int
			if err := irows.Scan(&uid, &mach, &sess, &name, &cnt); err != nil {
				_ = irows.Close()
				return err
			}
			if acc := byKey[sessKey{uid, mach, sess}]; acc != nil {
				acc.skillSet[name] = true
				if acc.skillCount[name] < cnt {
					acc.skillCount[name] = cnt
				}
			}
		}
		return closeRows(irows)
	}); err != nil {
		return nil, err
	}

	// Compactions & subagent spawns
	if err := runChunked(func(fwhere string, fargs []any) error {
		// #nosec G202 -- fwhere is built from fixed predicates; values are bound
		crows, err := s.db.R.QueryContext(ctx, `SELECT user_id, machine, session, COUNT(*) FROM fact_compactions WHERE `+fwhere+` GROUP BY user_id, machine, session`, fargs...)
		if err != nil {
			return err
		}
		for crows.Next() {
			var uid int64
			var mach, sess string
			var cnt int
			if err := crows.Scan(&uid, &mach, &sess, &cnt); err != nil {
				_ = crows.Close()
				return err
			}
			if acc := byKey[sessKey{uid, mach, sess}]; acc != nil {
				acc.summary.Compactions += cnt
			}
		}
		return closeRows(crows)
	}); err != nil {
		return nil, err
	}
	if err := runChunked(func(fwhere string, fargs []any) error {
		// #nosec G202 -- fwhere is built from fixed predicates; values are bound
		srows, err := s.db.R.QueryContext(ctx, `SELECT user_id, machine, session, COUNT(*) FROM fact_spawns WHERE `+fwhere+` GROUP BY user_id, machine, session`, fargs...)
		if err != nil {
			return err
		}
		for srows.Next() {
			var uid int64
			var mach, sess string
			var cnt int
			if err := srows.Scan(&uid, &mach, &sess, &cnt); err != nil {
				_ = srows.Close()
				return err
			}
			if acc := byKey[sessKey{uid, mach, sess}]; acc != nil {
				acc.summary.Subagents += cnt
			}
		}
		return closeRows(srows)
	}); err != nil {
		return nil, err
	}

	// 3. Apply session-level behavioral filters (tool, skill, by_script) and aggregate.
	var matched []*sessAcc
	for _, k := range order {
		acc := byKey[k]
		if acc.summary.LastAt == nil && acc.derivedAt > 0 {
			v := acc.derivedAt
			acc.summary.LastAt = &v
		}
		for sk, n := range acc.skillCount {
			acc.summary.SkillLoads += n
			acc.summary.Skills = append(acc.summary.Skills, sk)
		}
		sort.Strings(acc.summary.Skills)
		if !hideCommands && len(acc.cmdTargets) > 0 {
			best := topN(acc.cmdTargets, 1, func(a, b string) bool { return a < b })
			if len(best) > 0 {
				acc.summary.TopToolTarget = best[0]
			}
		}
		if q.Tool != "" {
			hasTool := false
			for tname := range acc.allTools {
				if strings.EqualFold(tname, q.Tool) {
					hasTool = true
					break
				}
			}
			if !hasTool {
				continue
			}
		}
		if q.Skill != "" {
			hasSkill := false
			for sk := range acc.skillSet {
				if strings.EqualFold(sk, q.Skill) {
					hasSkill = true
					break
				}
			}
			if !hasSkill {
				continue
			}
		}
		if q.ByScript != nil {
			hasScript := acc.summary.ByScriptCalls > 0
			if *q.ByScript != hasScript {
				continue
			}
		}
		matched = append(matched, acc)
	}

	// Sort matched sessions newest first by actual event timestamp.
	sort.SliceStable(matched, func(i, j int) bool {
		var ti, tj int64
		if matched[i].summary.LastAt != nil {
			ti = *matched[i].summary.LastAt
		}
		if matched[j].summary.LastAt != nil {
			tj = *matched[j].summary.LastAt
		}
		if ti != tj {
			return ti > tj
		}
		return matched[i].summary.Session < matched[j].summary.Session
	})

	groups := map[string]*FactsGroupRow{}
	addGroup := func(key string) *FactsGroupRow {
		if strings.TrimSpace(key) == "" {
			key = "unknown"
		}
		g := groups[key]
		if g == nil {
			g = &FactsGroupRow{Key: key}
			groups[key] = g
		}
		return g
	}

	for idx, acc := range matched {
		sm := acc.summary
		out.Totals.Sessions++
		out.Totals.Turns += sm.Turns
		out.Totals.ModelCalls += sm.ModelCalls
		out.Totals.ToolCalls += sm.ToolCalls
		out.Totals.ByScriptCalls += sm.ByScriptCalls
		out.Totals.ToolErrors += sm.ToolErrors
		out.Totals.Edits += sm.Edits
		out.Totals.ShellEdits += sm.ShellEdits
		out.Totals.SkillLoads += sm.SkillLoads
		out.Totals.Subagents += sm.Subagents
		out.Totals.Compactions += sm.Compactions
		out.Totals.InputTokens += sm.InputTokens
		out.Totals.OutputTokens += sm.OutputTokens
		out.Totals.CacheReadTokens += acc.cacheRead
		out.Totals.CacheWriteTokens += acc.cacheWrite

		switch q.GroupBy {
		case "session_kind":
			g := addGroup(sm.SessionKind)
			g.Sessions++
			g.Turns += sm.Turns
			g.ModelCalls += sm.ModelCalls
			g.ToolCalls += sm.ToolCalls
			g.ByScriptCalls += sm.ByScriptCalls
			g.Edits += sm.Edits
			g.ShellEdits += sm.ShellEdits
			g.SkillLoads += sm.SkillLoads
			g.OutputTokens += sm.OutputTokens
		case "harness":
			g := addGroup(sm.Harness)
			g.Sessions++
			g.Turns += sm.Turns
			g.ModelCalls += sm.ModelCalls
			g.ToolCalls += sm.ToolCalls
			g.ByScriptCalls += sm.ByScriptCalls
			g.Edits += sm.Edits
			g.ShellEdits += sm.ShellEdits
			g.SkillLoads += sm.SkillLoads
			g.OutputTokens += sm.OutputTokens
		case "machine":
			g := addGroup(sm.Machine)
			g.Sessions++
			g.Turns += sm.Turns
			g.ModelCalls += sm.ModelCalls
			g.ToolCalls += sm.ToolCalls
			g.ByScriptCalls += sm.ByScriptCalls
			g.Edits += sm.Edits
			g.ShellEdits += sm.ShellEdits
			g.SkillLoads += sm.SkillLoads
			g.OutputTokens += sm.OutputTokens
		case "repo":
			g := addGroup(sm.Repo)
			g.Sessions++
			g.Turns += sm.Turns
			g.ModelCalls += sm.ModelCalls
			g.ToolCalls += sm.ToolCalls
			g.ByScriptCalls += sm.ByScriptCalls
			g.Edits += sm.Edits
			g.ShellEdits += sm.ShellEdits
			g.SkillLoads += sm.SkillLoads
			g.OutputTokens += sm.OutputTokens
		case "tool":
			for tname := range acc.allTools {
				g := addGroup(tname)
				g.Sessions++
				g.ToolCalls += sm.Tools[tname]
				g.ByScriptCalls += acc.byScriptTools[tname]
			}
		case "skill":
			for sk, cnt := range acc.skillCount {
				g := addGroup(sk)
				g.Sessions++
				g.SkillLoads += cnt
			}
		case "model":
			for m, cnt := range acc.modelCalls {
				g := addGroup(m)
				g.Sessions++
				g.ModelCalls += cnt
				g.OutputTokens += acc.modelOut[m]
			}
		}

		if idx < q.Limit {
			if len(sm.Tools) == 0 {
				sm.Tools = nil
			}
			out.Sessions = append(out.Sessions, sm)
		}
	}

	if q.GroupBy != "" && len(groups) > 0 {
		out.Groups = make([]FactsGroupRow, 0, len(groups))
		for _, g := range groups {
			out.Groups = append(out.Groups, *g)
		}
		sort.Slice(out.Groups, func(i, j int) bool {
			if out.Groups[i].Sessions != out.Groups[j].Sessions {
				return out.Groups[i].Sessions > out.Groups[j].Sessions
			}
			if out.Groups[i].ToolCalls != out.Groups[j].ToolCalls {
				return out.Groups[i].ToolCalls > out.Groups[j].ToolCalls
			}
			return out.Groups[i].Key < out.Groups[j].Key
		})
	}

	return out, nil
}

func (s *Service) crossSessionCoverage(ctx context.Context, uids []int64, everyone bool, machine string, cov *CrossSessionCoverage) error {
	var ws []string
	var args []any
	if !everyone {
		ws = append(ws, "p.user_id IN ("+placeholders(len(uids))+")")
		args = append(args, int64Args(uids)...)
	}
	if machine != "" {
		ws = append(ws, "p.machine = ?")
		args = append(args, machine)
	}
	where := "1=1"
	if len(ws) > 0 {
		where = strings.Join(ws, " AND ")
	}
	// #nosec G202 -- where is built from fixed column predicates; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.file, COALESCE(MAX(NULLIF(p.kind, '')), ''), coalesce(f.harness, ''), MAX(p.to_off), f.user_id IS NOT NULL, f.parser_version, f.derived_to, f.error IS NOT NULL
		FROM transcript_pieces p
		LEFT JOIN session_fact_files f ON f.user_id = p.user_id AND f.machine = p.machine AND f.session = p.session AND f.file = p.file AND f.gen = p.gen
		WHERE `+where+`
		GROUP BY p.user_id, p.machine, p.session, p.file, p.gen`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var file, kind, storedHarness string
		var end int64
		var has, failed bool
		var ver, derived sql.NullInt64
		if err := rows.Scan(&file, &kind, &storedHarness, &end, &has, &ver, &derived, &failed); err != nil {
			return err
		}
		cov.FilesArchived++
		wantVer := int64(transcript.ParserVersionFor(resolvedFactHarness(storedHarness, file, kind)))
		current := has && ver.Valid && ver.Int64 == wantVer
		switch {
		case failed:
			cov.FilesFailed++
		case current && derived.Valid && derived.Int64 >= end:
			cov.FilesDerived++
		default:
			cov.FilesWaiting++
		}
	}
	return rows.Err()
}
