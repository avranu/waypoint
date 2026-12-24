package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// MaxRejectionEvidence and MaxFindingNote are how long, in characters, the
// evidence for rejecting an audit finding and the note on a verdict may be.
const (
	MaxRejectionEvidence = 4000
	MaxFindingNote       = 2000
)

// rejectionRecord is what is kept with an agent's rejection of a finding: the
// model and effort it ran as, and how that compared with the finder.
type rejectionRecord struct {
	model, effort, strength string
}

// modelUnknownRefusal is the refusal of a rejection by a session whose model
// Waypoint doesn't know, told apart so the caller can log it.
type modelUnknownRefusal struct{ error }

func (e *modelUnknownRefusal) Unwrap() error { return e.error }

// rejectsOwnRound: the actor is the round's own job, or the session the
// round was started for, rejecting findings of that round's audits. Those
// are the round's to answer and aren't held to the finder's strength (WP-750).
func rejectsOwnRound(ctx context.Context, q queryer, actor *Actor, audit int64, key string) (bool, error) {
	if actor.RunnerJob != 0 {
		ok, err := found(q.QueryRowContext(ctx, `SELECT 1 FROM babysits b JOIN code_audits a ON a.pr_id = b.pr_id
			WHERE b.job_id = ? AND b.ended_at IS NULL AND a.id = ?`, actor.RunnerJob, audit))
		if ok || err != nil {
			return ok, err
		}
	}
	rest, ok := strings.CutPrefix(key, "review-round:")
	if !ok || actor.Session == 0 {
		return false, nil
	}
	num, _, _ := strings.Cut(rest, ":")
	round, err := strconv.ParseInt(num, 10, 64)
	if err != nil {
		return false, nil
	}
	return found(q.QueryRowContext(ctx, `SELECT 1 FROM work_log WHERE id = ? AND kind = 'review' AND session_id = ?`, round, actor.Session))
}

// found says whether a SELECT 1 found its row, and the error when the query
// failed for another reason.
func found(row *sql.Row) (bool, error) {
	var one int
	err := row.Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// findingFinder is the model that found a finding (and, when recorded on the
// audit, the gateway capability bar it ran under): the strongest model that
// ran or judged the helper panel checks for a finding made of their leads (as
// PanelFinding reads the lead column: a value naming no panel check is no
// panel finding), else the model that answered the audit; for a review's own
// report, the author session's. Audits don't record an effort. A model that
// isn't known (a round no session started) is left unrecorded.
func findingFinder(ctx context.Context, q queryer, audit int64, n int) (finder, bar strength.Model, err error) {
	var model, weakest, key, lead string
	var originAudit sql.NullInt64
	var createdAt int64
	err = q.QueryRowContext(ctx, `SELECT coalesce(nullif(oa.model, ''), a.model),
			CASE WHEN oa.model IS NOT NULL AND oa.model != '' THEN coalesce(oa.weakest, '') ELSE coalesce(a.weakest, '') END,
			coalesce(nullif(oa.request_key, ''), a.request_key), f.lead, f.origin_audit_id,
			CASE WHEN oa.model IS NOT NULL AND oa.model != '' THEN coalesce(oa.created_at, a.created_at) ELSE a.created_at END
		FROM code_audit_findings f
		JOIN code_audits a ON a.id = f.audit_id
		LEFT JOIN code_audits oa ON oa.id = f.origin_audit_id
		WHERE f.audit_id = ? AND f.ordinal = ?`, audit, n).Scan(&model, &weakest, &key, &lead, &originAudit, &createdAt)
	if err != nil {
		return strength.Model{}, strength.Model{}, err
	}
	if checks := PanelChecksOf(lead); len(checks) > 0 {
		sourceAudit := audit
		if originAudit.Valid && originAudit.Int64 != 0 {
			sourceAudit = originAudit.Int64
		}
		m, err := panelFindingFinder(ctx, q, sourceAudit, key, checks)
		return m, strength.Model{}, err
	}
	if model == ownReportModel {
		if rest, ok := strings.CutPrefix(key, "review-round:"); ok {
			num, _, _ := strings.Cut(rest, ":")
			var sessID sql.NullInt64
			err := q.QueryRowContext(ctx, `SELECT session_id FROM work_log WHERE id = ? AND kind = 'review'`, num).Scan(&sessID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return strength.Model{}, strength.Model{}, err
			}
			if sessID.Valid && sessID.Int64 != 0 {
				m, err := strongestSessionModel(ctx, q, sessID.Int64)
				return m, strength.Model{}, err
			}
		}
		return strength.Model{}, strength.Model{}, nil
	}
	return resolveStrengthAtQ(ctx, q, strength.Parse(model, ""), createdAt), resolveStrengthAtQ(ctx, q, strength.Parse(weakest, ""), createdAt), nil
}

// strongestSessionModel returns the strongest model recorded for a session
// across agent_sessions, session_observed and session_snapshots, used when
// rating a session's own-report findings as a finder (WP-2036).
func strongestSessionModel(ctx context.Context, q queryer, sessionID int64) (strength.Model, error) {
	rows, err := q.QueryContext(ctx, `SELECT model, started_at FROM agent_sessions WHERE id = ? AND model != ''
		UNION ALL
		SELECT value, at FROM session_observed WHERE session_id = ? AND kind = 'model' AND value != ''
		UNION ALL
		SELECT model, at FROM session_snapshots WHERE session_id = ? AND model IS NOT NULL AND model != ''`,
		sessionID, sessionID, sessionID)
	if err != nil {
		return strength.Model{}, err
	}
	defer rows.Close()
	var best strength.Model
	hasAny := false
	for rows.Next() {
		var m string
		var atMS int64
		if err := rows.Scan(&m, &atMS); err != nil {
			return strength.Model{}, err
		}
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		cand := resolveStrengthAtQ(ctx, q, strength.Parse(m, ""), atMS)
		if !hasAny || strongerFinder(cand, best) {
			best = cand
			hasAny = true
		}
	}
	if err := rows.Err(); err != nil {
		return strength.Model{}, err
	}
	return best, nil
}

// panelFindingFinder returns the strongest model that ran or judged any panel
// check contributing to a panel finding, including helper runs reused from an
// earlier attempt of the same review round (insertHelperRuns updates those in
// place without inserting rows on the retry audit), falling back to
// helperModel (haiku) when no helper run records a stronger model or
// judge_model (WP-2036).
func panelFindingFinder(ctx context.Context, q queryer, auditID int64, key string, checks []string) (strength.Model, error) {
	var auditAt int64
	_ = q.QueryRowContext(ctx, `SELECT created_at FROM code_audits WHERE id = ?`, auditID).Scan(&auditAt)
	best := resolveStrengthAtQ(ctx, q, strength.Parse(helperModel, ""), auditAt)
	var rows *sql.Rows
	var err error
	if round := roundOfKey(key); round > 0 {
		k1, k2, k3 := roundAuditKeys(round)
		rows, err = q.QueryContext(ctx, `SELECT h.check_name, coalesce(h.model, ''), coalesce(h.judge_model, ''), coalesce(a.created_at, 0)
			FROM audit_helper_runs h
			LEFT JOIN code_audits a ON a.id = h.audit_id
			WHERE h.audit_id = ?
			   OR h.audit_id IN (SELECT id FROM code_audits WHERE request_key IN (?, ?, ?) OR request_key LIKE ?)`,
			auditID, k1, k2, k3, roundFamilyPrefix(round))
	} else {
		rows, err = q.QueryContext(ctx, `SELECT h.check_name, coalesce(h.model, ''), coalesce(h.judge_model, ''), coalesce(a.created_at, 0)
			FROM audit_helper_runs h
			LEFT JOIN code_audits a ON a.id = h.audit_id
			WHERE h.audit_id = ?`, auditID)
	}
	if err != nil {
		return strength.Model{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var checkName, runModel, judgeModel string
		var atMS int64
		if err := rows.Scan(&checkName, &runModel, &judgeModel, &atMS); err != nil {
			return strength.Model{}, err
		}
		if !slices.Contains(checks, checkName) {
			continue
		}
		if atMS == 0 {
			atMS = auditAt
		}
		for _, name := range []string{runModel, judgeModel} {
			name = strings.TrimSpace(name)
			if name == "" || strings.HasPrefix(name, "deterministic/") {
				continue
			}
			cand := resolveStrengthAtQ(ctx, q, strength.Parse(name, ""), atMS)
			if strongerFinder(cand, best) {
				best = cand
			}
		}
	}
	if err := rows.Err(); err != nil {
		return strength.Model{}, err
	}
	return best, nil
}

// strongerFinder reports whether cand is strictly stronger than cur as a
// finding's finder.
func strongerFinder(cand, cur strength.Model) bool {
	if cand.Known() && cur.Known() {
		v, _ := strength.Compare(cur, cand)
		return v == strength.Weaker
	}
	return cand.EffectiveFinderTier(strength.Model{}) > cur.EffectiveFinderTier(strength.Model{})
}

// weakerEffort returns the weaker of two reasoning efforts (ignoring unknown
// or empty strings), so a candidate's effort suffix and a job's requested
// effort always resolve consistently.
func weakerEffort(a, b string) string {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	ai := slices.Index(strength.Efforts, a)
	bi := slices.Index(strength.Efforts, b)
	switch {
	case ai < 0 && bi < 0:
		return ""
	case ai < 0:
		return b
	case bi < 0:
		return a
	case bi < ai:
		return b
	default:
		return a
	}
}

// weakerRejecter reports whether a is strictly weaker than b as a rejecter.
// An unranked rejecter is weaker than any ranked model.
func weakerRejecter(a, b strength.Model) bool {
	if !a.Known() {
		return b.Known()
	}
	if !b.Known() {
		return false
	}
	v, _ := strength.Compare(a, b)
	return v == strength.Weaker
}

// currentVersion gives a bare haiku, sonnet or opus (the claude CLI's short
// name, as audits and sessions record it) the version it stands for now, so
// an older model can't reject what an unversioned name hides.
func currentVersion(m strength.Model) strength.Model {
	if m.Major == 0 {
		if full, ok := runnerAliases[m.Family]; ok {
			a := strength.Parse(full, m.Effort)
			a.Name = m.Name
			return a
		}
	}
	return m
}

type runnerJobSpec struct {
	model       string
	effort      string
	servedModel string
	createdAt   int64
	finishedAt  int64
}

func runnerJobModel(ctx context.Context, q queryer, jobID int64) (runnerJobSpec, error) {
	var input, result string
	var createdAt, finishedAt int64
	err := q.QueryRowContext(ctx, `SELECT coalesce(input, ''), coalesce(result, ''), coalesce(created_at, 0), coalesce(finished_at, 0) FROM runner_jobs WHERE id = ?`, jobID).
		Scan(&input, &result, &createdAt, &finishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return runnerJobSpec{}, nil
	}
	if err != nil {
		return runnerJobSpec{}, err
	}
	spec := runnerJobSpec{createdAt: createdAt, finishedAt: finishedAt}
	if input != "" {
		var in struct{ Model, Effort string }
		if err := json.Unmarshal([]byte(input), &in); err != nil {
			return runnerJobSpec{}, fmt.Errorf("runner job %d's input: %w", jobID, err)
		}
		spec.model = strings.TrimSpace(in.Model)
		spec.effort = strings.TrimSpace(in.Effort)
	}
	if result != "" {
		var res struct {
			ServedModel string `json:"served_model"`
		}
		if json.Unmarshal([]byte(result), &res) == nil {
			spec.servedModel = strings.TrimSpace(res.ServedModel)
		}
	}
	return spec, nil
}

type sessionModelCand struct {
	model string
	atMS  int64
}

// sessionModelCandidates collects every model recorded for sessionID across
// agent_sessions, session_observed, and (when allowUnanchoredSnapshots is true
// or a model was already established in the first two) session_snapshots.
func sessionModelCandidates(ctx context.Context, q queryer, sessionID int64, allowUnanchoredSnapshots bool) ([]sessionModelCand, error) {
	var sessModel string
	var sessStarted int64
	err := q.QueryRowContext(ctx, `SELECT model, started_at FROM agent_sessions WHERE id = ?`, sessionID).Scan(&sessModel, &sessStarted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var candidates []sessionModelCand
	if m := strings.TrimSpace(sessModel); m != "" {
		candidates = append(candidates, sessionModelCand{model: m, atMS: sessStarted})
	}
	rows, err := q.QueryContext(ctx, `SELECT value, at FROM session_observed WHERE session_id = ? AND kind = 'model' AND value != ''`, sessionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m string
		var at int64
		if err := rows.Scan(&m, &at); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if m = strings.TrimSpace(m); m != "" {
			candidates = append(candidates, sessionModelCand{model: m, atMS: at})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// Only include session_snapshots.model for an empty-model session once a
	// model has been established in agent_sessions or session_observed, so an
	// unvalidated snapshot cannot grant rejection authority while a weaker
	// snapshot still lowers rank (including downgrading a bare job alias).
	if len(candidates) > 0 || allowUnanchoredSnapshots {
		srows, err := q.QueryContext(ctx, `SELECT model, at FROM session_snapshots WHERE session_id = ? AND model IS NOT NULL AND model != ''`, sessionID)
		if err != nil {
			return nil, err
		}
		for srows.Next() {
			var m string
			var at int64
			if err := srows.Scan(&m, &at); err != nil {
				_ = srows.Close()
				return nil, err
			}
			if m = strings.TrimSpace(m); m != "" {
				candidates = append(candidates, sessionModelCand{model: m, atMS: at})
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
	return candidates, nil
}

// sessionWeakestEffort returns the weakest valid effort recorded for sessionID
// across session_observed and session_snapshots, or "" when none is recorded.
func sessionWeakestEffort(ctx context.Context, q queryer, sessionID int64) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT value FROM session_observed WHERE session_id = ? AND kind = 'effort' AND value != ''
		UNION ALL
		SELECT effort FROM session_snapshots WHERE session_id = ? AND effort IS NOT NULL AND effort != ''`, sessionID, sessionID)
	if err != nil {
		return "", err
	}
	var effort string
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			_ = rows.Close()
			return "", err
		}
		effort = weakerEffort(effort, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", err
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	return effort, nil
}

// runnerJobSessions returns the sessions jobID ran. A start_session job's is
// tied by agent_sessions.spawned_by_job. An agent job's (a babysit round) is
// tied by agent_sessions.runner_job, set by the hooks its token posts, and,
// once a person or a later job has taken the session over, by the session_id
// in the job's result (Audit #5989.1).
func runnerJobSessions(ctx context.Context, q queryer, jobID int64) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM agent_sessions WHERE spawned_by_job = ?
		UNION
		SELECT s.id FROM runner_jobs j JOIN agent_sessions s ON s.user_id = j.owner_id
		WHERE j.id = ? AND (s.runner_job = j.id
			OR s.cli_id = CASE WHEN json_valid(j.result) THEN nullif(json_extract(j.result, '$.session_id'), '') END)
		ORDER BY 1`, jobID, jobID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return ids, nil
}

// rejecterModel is the model and effort the actor runs as: a runner job's own
// input (direct or via agent_sessions.spawned_by_job), else the weakest model
// and effort recorded for the session across agent_sessions, session_observed
// and (once a model has been established in those) session_snapshots so a
// session cannot spoof a stronger model via hooks or unvalidated snapshots
// before rejecting findings (WP-2036, WP-2335). When a runner job requested a
// bare alias (such as "sonnet") and its session(s) or recorded served_model
// observed a concrete older version or weaker effort (such as
// "claude-sonnet-5-5"), the weaker concrete version wins (WP-2677, Audit
// #5983.1).
func rejecterModel(ctx context.Context, q queryer, actor *Actor) (strength.Model, error) {
	return resolveRejecterModel(ctx, q, actor.RunnerJob, actor.Session, 0)
}

// runnerJobRejecterModel resolves a runner job's effective strength.Model using
// the same downgrade rules as rejecterModel (input model/effort at created_at,
// falling back to fallbackAtMS when created_at is 0, downgraded by any weaker
// concrete version or effort recorded on the job's sessions (runnerJobSessions)
// or result.served_model) (WP-2677, WP-2741, Audit #5983.1).
func runnerJobRejecterModel(ctx context.Context, q queryer, jobID, fallbackAtMS int64) (strength.Model, error) {
	return resolveRejecterModel(ctx, q, jobID, 0, fallbackAtMS)
}

func resolveRejecterModel(ctx context.Context, q queryer, jobID, sessionID, fallbackJobAt int64) (strength.Model, error) {
	var model, effort, servedModel string
	var modelAt, servedAt int64
	if jobID != 0 {
		spec, err := runnerJobModel(ctx, q, jobID)
		if err != nil {
			return strength.Model{}, err
		}
		model, effort, servedModel = spec.model, spec.effort, spec.servedModel
		modelAt, servedAt = spec.createdAt, spec.finishedAt
	}
	if sessionID != 0 {
		var spawnedBy sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT spawned_by_job FROM agent_sessions WHERE id = ?`, sessionID).Scan(&spawnedBy)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return strength.Model{}, err
		}
		if spawnedBy.Valid && spawnedBy.Int64 != 0 {
			if jobID == 0 {
				jobID = spawnedBy.Int64
			}
			if model == "" || effort == "" || servedModel == "" {
				spec, err := runnerJobModel(ctx, q, spawnedBy.Int64)
				if err != nil {
					return strength.Model{}, err
				}
				if model == "" {
					model = spec.model
					modelAt = spec.createdAt
				}
				if effort == "" {
					effort = spec.effort
				}
				if servedModel == "" {
					servedModel = spec.servedModel
					servedAt = spec.finishedAt
				}
			}
		}
	}
	if model != "" {
		if modelAt == 0 && fallbackJobAt != 0 {
			modelAt = fallbackJobAt
		}
		var sessionIDs []int64
		if sessionID != 0 {
			sessionIDs = append(sessionIDs, sessionID)
		}
		if jobID != 0 {
			ran, err := runnerJobSessions(ctx, q, jobID)
			if err != nil {
				return strength.Model{}, err
			}
			for _, sid := range ran {
				if !slices.Contains(sessionIDs, sid) {
					sessionIDs = append(sessionIDs, sid)
				}
			}
		}
		for _, sid := range sessionIDs {
			se, err := sessionWeakestEffort(ctx, q, sid)
			if err != nil {
				return strength.Model{}, err
			}
			effort = weakerEffort(effort, se)
		}
		rawJob := strength.Parse(model, "")
		jobAliasOnly := rawJob.Major == 0 && rawJob.Known()
		best := parseRejecterModelAt(ctx, q, model, effort, modelAt)
		if jobAliasOnly {
			for _, sid := range sessionIDs {
				candidates, err := sessionModelCandidates(ctx, q, sid, true)
				if err != nil {
					return strength.Model{}, err
				}
				for _, c := range candidates {
					raw := strength.Parse(c.model, "")
					if raw.Major <= 0 || raw.Family != rawJob.Family {
						continue
					}
					cand := parseRejecterModelAt(ctx, q, c.model, effort, c.atMS)
					if weakerRejecter(cand, best) {
						best = cand
					}
				}
			}
		}
		if servedModel != "" {
			sAt := servedAt
			if sAt == 0 {
				sAt = modelAt
			}
			cand := parseRejecterModelAt(ctx, q, servedModel, effort, sAt)
			if weakerRejecter(cand, best) {
				best = cand
			}
		}
		return best, nil
	}
	if sessionID != 0 {
		// A non-Claude session that stopped before any model was known
		// stays unknown, whatever was claimed for it later (WP-2228).
		// Claude sessions are never locked (recordObserved, WP-2335).
		locked, err := found(q.QueryRowContext(ctx, `SELECT 1 FROM session_observed WHERE session_id = ? AND kind = 'model_unknown' LIMIT 1`, sessionID))
		if err != nil {
			return strength.Model{}, err
		}
		if !locked {
			candidates, err := sessionModelCandidates(ctx, q, sessionID, false)
			if err != nil {
				return strength.Model{}, err
			}
			if len(candidates) > 0 {
				weakest := resolveStrengthAtQ(ctx, q, strength.Parse(candidates[0].model, ""), candidates[0].atMS)
				weakestAt := candidates[0].atMS
				for _, c := range candidates[1:] {
					parsed := resolveStrengthAtQ(ctx, q, strength.Parse(c.model, ""), c.atMS)
					if weakerRejecter(parsed, weakest) {
						weakest = parsed
						weakestAt = c.atMS
					}
				}
				model = weakest.Name
				modelAt = weakestAt
			}
		}
		se, err := sessionWeakestEffort(ctx, q, sessionID)
		if err != nil {
			return strength.Model{}, err
		}
		effort = weakerEffort(effort, se)
	}
	return parseRejecterModelAt(ctx, q, model, effort, modelAt), nil
}

// parseRejecterModelAt parses a rejecter's recorded model and effort at atMS,
// resolving bare aliases via the historical model alias timeline (WP-2677)
// and keeping the weaker of embedded vs separately recorded effort (matching
// rejecterModel's anti-spoofing rules, WP-2741).
func parseRejecterModelAt(ctx context.Context, q queryer, model, effort string, atMS int64) strength.Model {
	parsed := resolveStrengthAtQ(ctx, q, strength.Parse(strings.TrimSpace(model), ""), atMS)
	if effort != "" {
		parsed.Effort = weakerEffort(parsed.Effort, effort)
	}
	return parsed
}

// auditTargetSHA returns the commit SHA an audit read (to_sha when recorded,
// else ref when it is a hex commit id).
func auditTargetSHA(toSHA, ref string) string {
	for _, s := range []string{strings.TrimSpace(toSHA), strings.TrimSpace(ref)} {
		if shaRE.MatchString(s) {
			return s
		}
	}
	return ""
}

// weighFixes refuses an agent marking a pull request's audit finding as fixed
// while the pull request is still at the audited commit (or a clean base merge
// carrying the same diff), unless the actor is the pull request's own active
// babysit round job or the review round's own session (WP-2036).
func (s *Service) weighFixes(ctx context.Context, q queryer, actor *Actor, refs []findingRef) error {
	prs := map[int64]*PullRequest{}
	for _, r := range refs {
		var key, ref, toSHA string
		var prID sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT request_key, pr_id, ref, to_sha FROM code_audits WHERE id = ?`, r.audit).Scan(&key, &prID, &ref, &toSHA); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if !prID.Valid || prID.Int64 == 0 {
			continue
		}
		if ok, err := found(q.QueryRowContext(ctx, `SELECT 1 FROM code_audit_findings WHERE audit_id = ? AND ordinal = ?`, r.audit, r.n)); err != nil {
			return err
		} else if !ok {
			continue // let the update report ErrNotFound
		}
		if own, err := rejectsOwnRound(ctx, q, actor, r.audit, key); err != nil || own {
			if err != nil {
				return err
			}
			continue
		}
		auditedSHA := auditTargetSHA(toSHA, ref)
		if auditedSHA == "" {
			continue
		}
		pr := prs[prID.Int64]
		if pr == nil {
			var err error
			pr, err = s.prByID(ctx, q, prID.Int64)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			prs[prID.Int64] = pr
		}
		if pr.State != "open" && pr.State != "draft" {
			continue
		}
		stillAtAudited, err := s.auditCoversPRHead(ctx, q, pr, auditedSHA)
		if err != nil {
			return err
		}
		if stillAtAudited {
			id := fmt.Sprintf("%d.%d", r.audit, r.n)
			return kernel.Forbidden("finding %s can't be marked fixed while pull request #%d is still at the audited commit (%s): push the fix commit first, or if the finding is wrong, reject it with -m WHY --evidence TEXT",
				id, pr.Number, kernel.ShortSHA(pr.HeadSHA))
		}
	}
	return nil
}

// verifiedRejection binds an out-of-transaction cross-family verification
// result to the exact rejecter and finder observed before the write tx,
// preventing TOCTOU races if session rank or linked findings change in flight.
type verifiedRejection struct {
	rejecterName   string
	rejecterEffort string
	finderName     string
	barName        string
	record         rejectionRecord
}

func rejectionRefusal(rejecter, finder strength.Model, id, reason string) error {
	return rejectionRefusalWithVerify(rejecter, finder, id, reason, "")
}

func rejectionRefusalWithVerify(rejecter, finder strength.Model, id, reason, verifyNote string) error {
	who := rejecter.String() + " can't"
	if !rejecter.Known() {
		who = "Waypoint doesn't know which model this session runs, so it can't"
		if rejecter.Name != "" {
			who = fmt.Sprintf("Waypoint doesn't rank %s, the model this session runs, so it can't", rejecter.Name)
		}
	}
	suffix := ""
	if verifyNote != "" {
		suffix = "; " + verifyNote
	}
	refusal := kernel.Forbidden("%s reject %s, found by %s (%s)%s: fix the finding, use a stronger agent, or file a medium/low one (wp audit mark %s confirmed --issue KEY); do not ask a person to run wp audit mark rejected on your behalf", who, id, finder, reason, suffix, id)
	if rejecter.Name == "" {
		return &modelUnknownRefusal{refusal}
	}
	return refusal
}

// weighRejections holds an agent's rejection of findings to the updated
// rejection policy (WP:R-569, WP-1825, WP-2564): outside the round's own, it
// gives evidence and either satisfies strength.CompareWithBar unilaterally or
// carries a verified cross-family confirmation (verified) bound to the exact
// rejecter and finder. It returns what to keep with each verdict. It reads on
// the transaction that writes the verdicts, so what it weighed is what is kept.
func weighRejections(ctx context.Context, q queryer, actor *Actor, evidence string, refs []findingRef, verified map[findingRef]verifiedRejection) (map[findingRef]rejectionRecord, error) {
	out := map[findingRef]rejectionRecord{}
	var rejecter *strength.Model
	for _, r := range refs {
		var key string
		if err := q.QueryRowContext(ctx, `SELECT request_key FROM code_audits WHERE id = ?`, r.audit).Scan(&key); err != nil {
			return nil, err
		}
		if own, err := rejectsOwnRound(ctx, q, actor, r.audit, key); err != nil || own {
			if err != nil {
				return nil, err
			}
			// Own-round rejections are never refused on strength or missing
			// evidence (WP-750). Still record honest model/effort/strength
			// provenance (including "weaker: …" when the rejecter model is
			// unknown) so downstream verifying-audit gates never route new
			// own-round rejections into the pre-WP-2741 babysit fallback
			// (WP-2741, Audit #5827.2, #5827.6).
			finder, bar, err := findingFinder(ctx, q, r.audit, r.n)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if rejecter == nil {
				m, err := rejecterModel(ctx, q, actor)
				if err != nil {
					return nil, err
				}
				rejecter = &m
			}
			verdict, reason := strength.CompareWithBar(*rejecter, finder, bar)
			out[r] = rejectionRecord{model: rejecter.Name, effort: rejecter.Effort, strength: string(verdict) + ": " + reason}
			continue
		}
		finder, bar, err := findingFinder(ctx, q, r.audit, r.n)
		if errors.Is(err, sql.ErrNoRows) {
			continue // the update says it is not found
		}
		if err != nil {
			return nil, err
		}
		id := fmt.Sprintf("%d.%d", r.audit, r.n)
		if evidence == "" {
			return nil, kernel.Invalid("rejecting a finding of a pull request you aren't working on takes evidence: wp audit mark %s rejected -m WHY --evidence \"the file and line, or the command output, that shows it\"", id)
		}
		if rejecter == nil {
			m, err := rejecterModel(ctx, q, actor)
			if err != nil {
				return nil, err
			}
			rejecter = &m
		}
		verdict, reason := strength.CompareWithBar(*rejecter, finder, bar)
		if verdict == strength.Weaker {
			if vr, ok := verified[r]; ok &&
				vr.rejecterName == rejecter.Name &&
				vr.rejecterEffort == rejecter.Effort &&
				vr.finderName == finder.Name &&
				vr.barName == bar.Name {
				out[r] = vr.record
				continue
			}
			return nil, rejectionRefusal(*rejecter, finder, id, reason)
		}
		out[r] = rejectionRecord{model: rejecter.Name, effort: rejecter.Effort, strength: string(verdict) + ": " + reason}
	}
	return out, nil
}

func checkEvidence(evidence string) error {
	if utf8.RuneCountInString(evidence) > MaxRejectionEvidence {
		return kernel.Invalid("evidence is at most %d characters", MaxRejectionEvidence)
	}
	return nil
}

// RejectedAs says what model and effort rejected a finding and how that
// compared with the finder's, for the page that shows the verdict.
func RejectedAs(f CodeAuditFinding) string {
	s := f.DecidedModel
	if f.DecidedEffort != "" {
		s += " (" + f.DecidedEffort + ")"
	}
	if f.DecidedStrength != "" {
		// Stored as "verdict: reason"; only the verdict (at_least, or an
		// older not_compared) is a name to spell out, the reason is shown
		// as is.
		verdict, reason, ok := strings.Cut(f.DecidedStrength, ": ")
		s += ", " + strings.ReplaceAll(verdict, "_", " ")
		if ok {
			s += ": " + reason
		}
	}
	return s
}
