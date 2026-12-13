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
	fromStart               bool // the model is the session's autopilot start's, not one it reported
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

// findingFinder is the model that found a finding: the strongest model that
// ran or judged the helper panel checks for a finding made of their leads (as
// PanelFinding reads the lead column: a value naming no panel check is no
// panel finding), else the model that answered the audit; for a review's own
// report, the author session's. Audits don't record an effort. A model that
// isn't known (a round no session started) is left unknown, which
// strength.Compare counts as the strongest family.
func findingFinder(ctx context.Context, q queryer, audit int64, n int) (strength.Model, error) {
	var model, key, lead string
	var originAudit sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT coalesce(nullif(oa.model, ''), a.model), coalesce(nullif(oa.request_key, ''), a.request_key), f.lead, f.origin_audit_id
		FROM code_audit_findings f
		JOIN code_audits a ON a.id = f.audit_id
		LEFT JOIN code_audits oa ON oa.id = f.origin_audit_id
		WHERE f.audit_id = ? AND f.ordinal = ?`, audit, n).Scan(&model, &key, &lead, &originAudit)
	if err != nil {
		return strength.Model{}, err
	}
	if checks := PanelChecksOf(lead); len(checks) > 0 {
		sourceAudit := audit
		if originAudit.Valid && originAudit.Int64 != 0 {
			sourceAudit = originAudit.Int64
		}
		return panelFindingFinder(ctx, q, sourceAudit, key, checks)
	}
	if model == ownReportModel {
		if rest, ok := strings.CutPrefix(key, "review-round:"); ok {
			num, _, _ := strings.Cut(rest, ":")
			var sessID sql.NullInt64
			err := q.QueryRowContext(ctx, `SELECT session_id FROM work_log WHERE id = ? AND kind = 'review'`, num).Scan(&sessID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return strength.Model{}, err
			}
			if sessID.Valid && sessID.Int64 != 0 {
				return strongestSessionModel(ctx, q, sessID.Int64)
			}
		}
		model = ""
	}
	return currentVersion(strength.Parse(model, "")), nil
}

// strongestSessionModel returns the strongest model recorded for a session
// across agent_sessions, session_observed and session_snapshots, used when
// rating a session's own-report findings as a finder (WP-2036).
func strongestSessionModel(ctx context.Context, q queryer, sessionID int64) (strength.Model, error) {
	rows, err := q.QueryContext(ctx, `SELECT model FROM agent_sessions WHERE id = ? AND model != ''
		UNION ALL
		SELECT value FROM session_observed WHERE session_id = ? AND kind = 'model' AND value != ''
		UNION ALL
		SELECT model FROM session_snapshots WHERE session_id = ? AND model IS NOT NULL AND model != ''`,
		sessionID, sessionID, sessionID)
	if err != nil {
		return strength.Model{}, err
	}
	defer rows.Close()
	var best strength.Model
	hasAny := false
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return strength.Model{}, err
		}
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		cand := currentVersion(strength.Parse(m, ""))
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
	best := currentVersion(strength.Parse(helperModel, ""))
	var rows *sql.Rows
	var err error
	if round := roundOfKey(key); round > 0 {
		k1, k2, k3 := roundAuditKeys(round)
		rows, err = q.QueryContext(ctx, `SELECT check_name, coalesce(model, ''), coalesce(judge_model, '')
			FROM audit_helper_runs
			WHERE audit_id = ?
			   OR audit_id IN (SELECT id FROM code_audits WHERE request_key IN (?, ?, ?) OR request_key LIKE ?)`,
			auditID, k1, k2, k3, roundFamilyPrefix(round))
	} else {
		rows, err = q.QueryContext(ctx, `SELECT check_name, coalesce(model, ''), coalesce(judge_model, '')
			FROM audit_helper_runs WHERE audit_id = ?`, auditID)
	}
	if err != nil {
		return strength.Model{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var checkName, runModel, judgeModel string
		if err := rows.Scan(&checkName, &runModel, &judgeModel); err != nil {
			return strength.Model{}, err
		}
		if !slices.Contains(checks, checkName) {
			continue
		}
		for _, name := range []string{runModel, judgeModel} {
			name = strings.TrimSpace(name)
			if name == "" || strings.HasPrefix(name, "deterministic/") {
				continue
			}
			cand := currentVersion(strength.Parse(name, ""))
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
// finding's finder. An unranked finder already requires the strongest family.
func strongerFinder(cand, cur strength.Model) bool {
	if !cur.Known() {
		return false
	}
	v, _ := strength.Compare(cur, cand)
	return v == strength.Weaker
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

func runnerJobModel(ctx context.Context, q queryer, jobID int64) (model, effort string, err error) {
	var input string
	err = q.QueryRowContext(ctx, `SELECT input FROM runner_jobs WHERE id = ?`, jobID).Scan(&input)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if input == "" {
		return "", "", nil
	}
	var in struct{ Model, Effort string }
	if err := json.Unmarshal([]byte(input), &in); err != nil {
		return "", "", fmt.Errorf("runner job %d's input: %w", jobID, err)
	}
	return strings.TrimSpace(in.Model), strings.TrimSpace(in.Effort), nil
}

// autopilotLaunchModels are the models autopilot started the session with, for
// a session with no model recorded (WP-2335). For Claude Code a model reaches
// the session's row only from the SessionStart that makes it or a model
// switch (applySessionHook): the CLI header WP-2228 added is not read for
// claude (EnsureCLISessionWithModel), and the rows of the T3 Code threads
// autopilot started had none. Why is not established (WP-2344): their
// SessionStart may carry no model, or an earlier hook may have made the row,
// after which a SessionStart's model is not taken. Waypoint chose the model: it is in the input of the
// step's start job, found by the job's kind and source because the step's
// job_id moves on to later jobs that carry no model. Only a step that starts
// a session of its own (session_id NULL) has a start job; a step that moves a
// finished session on, and may restart it and name the new one, has none and
// ranks nothing. The step's state is not asked: what the thread was started
// as does not change with how the step went.
// requested_model in the session's snapshots is not used: it is what the
// session's own hook read from the claude process's arguments, and nothing
// shows a T3 thread's process is given one.
//
// A step counts only when it names the session (next_session, set for such
// a step by its start's result and by bindOwnSessions) and something the
// start made ties the two: the session consumed a kickoff prompt no earlier
// than the step began (typed_prompts records no step, so this is as close as
// it gets; sweepTypedPrompts keeps that record while a step names the
// session), or it began no earlier than the step on the branch the T3 start
// created (WP-2334). bindOwnSessions also binds by a run on the step's task,
// which any session that takes the task could cause, so that alone is not
// enough. The branch and the kickoff are reported by the session's own wp, as
// its model would be (neither is attested, WP-2246), so this is no weaker
// than a model the session reports.
//
// Only Claude Code is ranked this way, by a start that ran Claude Code:
// another harness reports its own model (WP-2228) and is locked as
// model-unknown when it doesn't, and a Claude name started through one (as
// t3/antigravity/claude-opus-5-5) says less about what the thread runs.
// Whether the thread ran the model its start named is checked against its
// transcript (transcriptModels): without one read, the session is not ranked.
//
// Every qualifying start's model is returned, for the caller to take the
// weakest as it does with the models a session reports. None when no step
// qualifies or one of them has no concrete model, whichever is read first; a
// start whose input can't be read is an error.
func autopilotLaunchModels(ctx context.Context, q queryer, sessionID int64) ([]string, error) {
	fail := func(err error) ([]string, error) {
		return nil, fmt.Errorf("autopilot launch model of session %d: %w", sessionID, err)
	}
	rows, err := q.QueryContext(ctx, `SELECT j.id, j.input FROM autopilot_steps st
		JOIN runner_jobs j ON j.source = ? AND j.source_id = st.id AND j.kind = ?
		WHERE st.next_session = ? AND st.session_id IS NULL
		  AND EXISTS (SELECT 1 FROM agent_sessions c WHERE c.id = st.next_session AND c.cli IN ('', 'claude'))
		  AND (EXISTS (SELECT 1 FROM typed_prompts tp WHERE tp.session_id = st.next_session AND tp.kind = ? AND tp.consumed_at >= st.created_at)
		    OR st.next_branch != '' AND EXISTS (SELECT 1 FROM agent_sessions x WHERE x.id = st.next_session AND x.branch = st.next_branch AND x.started_at >= st.created_at))
		ORDER BY j.id`,
		autopilotSource, JobAutopilotStart, sessionID, TypedKickoff)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = rows.Close() }()
	var models []string
	vague := false
	for rows.Next() {
		var job int64
		var input string
		if err := rows.Scan(&job, &input); err != nil {
			return fail(err)
		}
		var in struct{ Model string }
		if err := json.Unmarshal([]byte(input), &in); err != nil {
			return nil, fmt.Errorf("autopilot start job %d's input: %w", job, err)
		}
		// No model (ParseAutopilotModel("") is the default, not this job's), a
		// name that no longer parses (a provider since removed), the tmux
		// default, which names no model, or a start through another harness:
		// the session's model is not known.
		spec, err := ParseAutopilotModel(in.Model)
		if strings.TrimSpace(in.Model) == "" || err != nil || spec.Model == "" || spec.CLI != "claude" {
			vague = true
			continue
		}
		models = append(models, spec.Model)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if vague {
		return nil, nil
	}
	return models, nil
}

// transcriptModels are the models the session's own calls ran with, as its
// transcript recorded them (fact_model_calls); a sub-agent's calls are left
// out. None until the transcript has been read. A session its autopilot start
// would rank is ranked only once there are some, as the weakest of them and
// the start's: the start says what was asked for, the transcript what ran, so
// a thread that ran a weaker model than it was started with is ranked as that
// one, and one whose transcript Waypoint has not read is not ranked.
func transcriptModels(ctx context.Context, q queryer, sessionID int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT f.model FROM agent_sessions x
		JOIN fact_model_calls f ON f.session = x.cli_id AND f.user_id = x.user_id AND f.machine = x.machine
		WHERE x.id = ? AND f.sidechain = 0 AND f.model IS NOT NULL AND f.model NOT IN ('', '<synthetic>') ORDER BY f.model`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("transcript models of session %d: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()
	var models []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		models = append(models, m)
	}
	return models, rows.Err()
}

// rejecterModel is the model and effort the actor runs as: a runner job's own
// input (direct or via agent_sessions.spawned_by_job), else the weakest model
// and effort recorded for the session across agent_sessions, session_observed
// and session_snapshots so a session cannot spoof a stronger model via hooks
// before rejecting findings (WP-2036). fromStart says the model is none of
// those but the one autopilot started the session with (autopilotLaunchModels),
// as its transcript bears out (transcriptModels).
func rejecterModel(ctx context.Context, q queryer, actor *Actor) (m strength.Model, fromStart bool, err error) {
	var model, effort string
	if actor.RunnerJob != 0 {
		var err error
		model, effort, err = runnerJobModel(ctx, q, actor.RunnerJob)
		if err != nil {
			return strength.Model{}, false, err
		}
	}
	if actor.Session != 0 {
		var sessModel string
		var spawnedBy sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT model, spawned_by_job FROM agent_sessions WHERE id = ?`, actor.Session).Scan(&sessModel, &spawnedBy)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return strength.Model{}, false, err
		}
		if spawnedBy.Valid && spawnedBy.Int64 != 0 && (model == "" || effort == "") {
			jm, je, err := runnerJobModel(ctx, q, spawnedBy.Int64)
			if err != nil {
				return strength.Model{}, false, err
			}
			if model == "" {
				model = jm
			}
			if effort == "" {
				effort = je
			}
		}
		locked := false
		if model == "" {
			// A non-Claude session that stopped before any model was known
			// stays unknown, whatever was claimed for it later (WP-2228).
			if locked, err = found(q.QueryRowContext(ctx, `SELECT 1 FROM session_observed WHERE session_id = ? AND kind = 'model_unknown' LIMIT 1`, actor.Session)); err != nil {
				return strength.Model{}, false, err
			}
		}
		if model == "" && !locked {
			var candidates []string
			if m := strings.TrimSpace(sessModel); m != "" {
				candidates = append(candidates, m)
			}
			rows, err := q.QueryContext(ctx, `SELECT value FROM session_observed WHERE session_id = ? AND kind = 'model' AND value != ''
				UNION ALL
				SELECT model FROM session_snapshots WHERE session_id = ? AND model IS NOT NULL AND model != ''`, actor.Session, actor.Session)
			if err != nil {
				return strength.Model{}, false, err
			}
			for rows.Next() {
				var m string
				if err := rows.Scan(&m); err != nil {
					_ = rows.Close()
					return strength.Model{}, false, err
				}
				if m = strings.TrimSpace(m); m != "" {
					candidates = append(candidates, m)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return strength.Model{}, false, err
			}
			_ = rows.Close()
			if len(candidates) == 0 {
				if candidates, err = autopilotLaunchModels(ctx, q, actor.Session); err != nil {
					return strength.Model{}, false, err
				}
				fromStart = len(candidates) > 0
				// The start only asked for a model. What the thread's own
				// calls ran with is in its transcript: until that has been
				// read the model stays unknown, and then the weakest of the
				// two counts.
				if fromStart {
					ran, err := transcriptModels(ctx, q, actor.Session)
					if err != nil {
						return strength.Model{}, false, err
					}
					if len(ran) == 0 {
						candidates, fromStart = nil, false
					}
					candidates = append(candidates, ran...)
				}
			}
			if len(candidates) > 0 {
				weakest := currentVersion(strength.Parse(candidates[0], ""))
				for _, c := range candidates[1:] {
					parsed := currentVersion(strength.Parse(c, ""))
					if weakerRejecter(parsed, weakest) {
						weakest = parsed
					}
				}
				model = weakest.Name
			}
		}
		if effort == "" {
			rows, err := q.QueryContext(ctx, `SELECT value FROM session_observed WHERE session_id = ? AND kind = 'effort' AND value != ''
				UNION ALL
				SELECT effort FROM session_snapshots WHERE session_id = ? AND effort IS NOT NULL AND effort != ''`, actor.Session, actor.Session)
			if err != nil {
				return strength.Model{}, false, err
			}
			bestIdx := -1
			for rows.Next() {
				var e string
				if err := rows.Scan(&e); err != nil {
					_ = rows.Close()
					return strength.Model{}, false, err
				}
				e = strings.ToLower(strings.TrimSpace(e))
				if idx := slices.Index(strength.Efforts, e); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
					bestIdx = idx
					effort = e
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return strength.Model{}, false, err
			}
			_ = rows.Close()
		}
	}
	parsed := currentVersion(strength.Parse(model, ""))
	if effort != "" {
		e := strings.ToLower(strings.TrimSpace(effort))
		if eIdx := slices.Index(strength.Efforts, e); eIdx >= 0 {
			if parsed.Effort == "" {
				parsed.Effort = e
			} else if pIdx := slices.Index(strength.Efforts, parsed.Effort); pIdx < 0 || eIdx < pIdx {
				parsed.Effort = e
			}
		}
	}
	return parsed, fromStart, nil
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

// weighRejections holds an agent's rejection of findings to the rule R-569
// decided (WP-1825): outside the round's own, it gives evidence and is as
// strong as the model that found each finding. It returns what to keep with
// each verdict. It reads on the transaction that writes the verdicts, so what
// it weighed is what is kept.
func weighRejections(ctx context.Context, q queryer, actor *Actor, evidence string, refs []findingRef) (map[findingRef]rejectionRecord, error) {
	out := map[findingRef]rejectionRecord{}
	var rejecter *strength.Model
	var rejecterFromStart bool
	for _, r := range refs {
		var key string
		if err := q.QueryRowContext(ctx, `SELECT request_key FROM code_audits WHERE id = ?`, r.audit).Scan(&key); err != nil {
			return nil, err
		}
		if own, err := rejectsOwnRound(ctx, q, actor, r.audit, key); err != nil || own {
			if err != nil {
				return nil, err
			}
			continue
		}
		finder, err := findingFinder(ctx, q, r.audit, r.n)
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
			m, fromStart, err := rejecterModel(ctx, q, actor)
			if err != nil {
				return nil, err
			}
			rejecter, rejecterFromStart = &m, fromStart
		}
		verdict, reason := strength.Compare(*rejecter, finder)
		if verdict == strength.Weaker {
			who := rejecter.String() + " can't"
			if !rejecter.Known() {
				who = "Waypoint doesn't know which model this session runs, so it can't"
				if rejecter.Name != "" {
					who = fmt.Sprintf("Waypoint doesn't rank %s, the model this session runs, so it can't", rejecter.Name)
				}
			}
			refusal := kernel.Forbidden("%s reject %s, found by %s (%s): leave it for a stronger agent or a person (a medium or low one can be filed: wp audit mark %s confirmed --issue KEY)", who, id, finder, reason, id)
			if rejecter.Name == "" {
				return nil, &modelUnknownRefusal{refusal}
			}
			return nil, refusal
		}
		if rejecterFromStart {
			// Kept with the verdict so a rejection ranked by what autopilot
			// started, not by what the session reported, can be told apart.
			reason += "; the session reported no model, so this is the weakest of its autopilot start's model and the models its transcript shows"
		}
		out[r] = rejectionRecord{model: rejecter.Name, effort: rejecter.Effort, strength: string(verdict) + ": " + reason, fromStart: rejecterFromStart}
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
