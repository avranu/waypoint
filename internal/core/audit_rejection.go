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

	"git.jmann.me/claude/waypoint/internal/core/auditreject"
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
	return rejectsOwnReviewRound(ctx, q, actor, key)
}

func rejectsOwnReviewRound(ctx context.Context, q queryer, actor *Actor, key string) (bool, error) {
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
	err = q.QueryRowContext(ctx, `SELECT coalesce(nullif(oa.model, ''), a.model),
			CASE WHEN oa.model IS NOT NULL AND oa.model != '' THEN coalesce(oa.weakest, '') ELSE coalesce(a.weakest, '') END,
			coalesce(nullif(oa.request_key, ''), a.request_key), f.lead, f.origin_audit_id
		FROM code_audit_findings f
		JOIN code_audits a ON a.id = f.audit_id
		LEFT JOIN code_audits oa ON oa.id = f.origin_audit_id
		WHERE f.audit_id = ? AND f.ordinal = ?`, audit, n).Scan(&model, &weakest, &key, &lead, &originAudit)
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
	return currentVersion(strength.Parse(model, "")), currentVersion(strength.Parse(weakest, "")), nil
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
// finding's finder.
func strongerFinder(cand, cur strength.Model) bool {
	if cand.Known() && cur.Known() {
		v, _ := strength.Compare(cur, cand)
		return v == strength.Weaker
	}
	return cand.EffectiveFinderTier(strength.Model{}) > cur.EffectiveFinderTier(strength.Model{})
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

// rejecterModel is the model and effort the actor runs as: a runner job's own
// input (direct or via agent_sessions.spawned_by_job), else the weakest model
// and effort recorded for the session across agent_sessions, session_observed
// and (once a model has been established in those) session_snapshots so a
// session cannot spoof a stronger model via hooks or unvalidated snapshots
// before rejecting findings (WP-2036, WP-2335).
func rejecterModel(ctx context.Context, q queryer, actor *Actor) (strength.Model, error) {
	var model, effort string
	if actor.RunnerJob != 0 {
		var err error
		model, effort, err = runnerJobModel(ctx, q, actor.RunnerJob)
		if err != nil {
			return strength.Model{}, err
		}
	}
	if actor.Session != 0 {
		var sessModel string
		var spawnedBy sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT model, spawned_by_job FROM agent_sessions WHERE id = ?`, actor.Session).Scan(&sessModel, &spawnedBy)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return strength.Model{}, err
		}
		if spawnedBy.Valid && spawnedBy.Int64 != 0 && (model == "" || effort == "") {
			jm, je, err := runnerJobModel(ctx, q, spawnedBy.Int64)
			if err != nil {
				return strength.Model{}, err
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
			// Claude sessions are never locked (recordObserved, WP-2335).
			if locked, err = found(q.QueryRowContext(ctx, `SELECT 1 FROM session_observed WHERE session_id = ? AND kind = 'model_unknown' LIMIT 1`, actor.Session)); err != nil {
				return strength.Model{}, err
			}
		}
		if model == "" && !locked {
			var candidates []string
			if m := strings.TrimSpace(sessModel); m != "" {
				candidates = append(candidates, m)
			}
			rows, err := q.QueryContext(ctx, `SELECT value FROM session_observed WHERE session_id = ? AND kind = 'model' AND value != ''`, actor.Session)
			if err != nil {
				return strength.Model{}, err
			}
			for rows.Next() {
				var m string
				if err := rows.Scan(&m); err != nil {
					_ = rows.Close()
					return strength.Model{}, err
				}
				if m = strings.TrimSpace(m); m != "" {
					candidates = append(candidates, m)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return strength.Model{}, err
			}
			_ = rows.Close()
			// Only include session_snapshots.model once a model has been
			// established in agent_sessions or session_observed, so an
			// unvalidated snapshot cannot grant rejection authority to an
			// empty-model session while a weaker snapshot still lowers rank.
			if len(candidates) > 0 {
				srows, err := q.QueryContext(ctx, `SELECT model FROM session_snapshots WHERE session_id = ? AND model IS NOT NULL AND model != ''`, actor.Session)
				if err != nil {
					return strength.Model{}, err
				}
				for srows.Next() {
					var m string
					if err := srows.Scan(&m); err != nil {
						_ = srows.Close()
						return strength.Model{}, err
					}
					if m = strings.TrimSpace(m); m != "" {
						candidates = append(candidates, m)
					}
				}
				if err := srows.Err(); err != nil {
					_ = srows.Close()
					return strength.Model{}, err
				}
				_ = srows.Close()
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
				return strength.Model{}, err
			}
			bestIdx := -1
			for rows.Next() {
				var e string
				if err := rows.Scan(&e); err != nil {
					_ = rows.Close()
					return strength.Model{}, err
				}
				e = strings.ToLower(strings.TrimSpace(e))
				if idx := slices.Index(strength.Efforts, e); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
					bestIdx = idx
					effort = e
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return strength.Model{}, err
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
	return parsed, nil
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

// verdictMark is what a mark would write on a finding.
type verdictMark struct {
	state, note, evidence string
	// issueID is the issue the mark names, 0 when it names none.
	issueID int64
}

// storedRejectionModel returns the effective model strength protecting a stored
// agent rejection: the stronger of the rejecting model/effort and any
// independent cross-family verifier recorded in decided_strength.
func storedRejectionModel(model, effort, weighed string) strength.Model {
	then := currentVersion(strength.Parse(model, effort))
	if verifier := auditreject.VerifierModelFromStrength(weighed); verifier != "" {
		vm := currentVersion(strength.Parse(verifier, ""))
		if vm.Known() && (!then.Known() || weakerRejecter(then, vm)) {
			then = vm
		}
	}
	return then
}

// standingRejections holds an agent's mark to the rejections already stored
// (WP-2699, WP-2669): it returns the findings the mark leaves as they are, or
// why it can't be made. A rejection that adds nothing to the stored one changes
// nothing. A person's rejection stands against every agent, also once that
// user is deleted (decided_by is then NULL and no agent is named). An agent's
// rejection (weighed, cross-family verified, own-round, or babysit) is changed
// only by an agent at least as strong as the one that recorded or verified it,
// whatever the new state, so reopening it first is no way round; an unweighed
// rejection from an own-round or babysit actor also holds external agents to
// the finding's finder bar, and a legacy agent rejection whose model wasn't
// recorded can't be changed by another agent. The round's own session, which
// isn't weighed, can't replace a weighed rejection with another, nor replace
// evidence with none. A linked finding the caller didn't name keeps a rejection
// of its own rather than taking the other's note, and one the caller may not
// change is kept without refusing the mark.
func standingRejections(ctx context.Context, q queryer, actor *Actor, m verdictMark, refs []findingRef, propagated map[findingRef]bool) (map[findingRef]bool, error) {
	keep := map[findingRef]bool{}
	for _, r := range refs {
		var key, state, note, evidence, agent, model, effort, weighed string
		var person, at, issue sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT a.request_key, f.state, f.note, f.evidence, coalesce(f.decided_agent, ''),
				f.decided_model, f.decided_effort, f.decided_strength, f.decided_by, f.decided_at, f.issue_id
			FROM code_audit_findings f JOIN code_audits a ON a.id = f.audit_id
			WHERE f.audit_id = ? AND f.ordinal = ?`, r.audit, r.n).
			Scan(&key, &state, &note, &evidence, &agent, &model, &effort, &weighed, &person, &at, &issue)
		if errors.Is(err, sql.ErrNoRows) {
			continue // the update says it is not found
		}
		if err != nil {
			return nil, err
		}
		if state != "rejected" {
			continue
		}
		if m.state == "rejected" && (propagated[r] ||
			(m.note == "" || m.note == note) && (m.evidence == "" || m.evidence == evidence) && (m.issueID == 0 || issue.Valid && m.issueID == issue.Int64)) {
			keep[r] = true
			continue
		}
		id := fmt.Sprintf("%d.%d", r.audit, r.n)
		var refusal error
		switch {
		case person.Valid || agent == "" && at.Valid:
			refusal = kernel.Forbidden("finding %s was rejected by a person, whose verdict stands: leave it out", id)
		case agent != "" || model != "" || weighed != "":
			own, err := rejectsOwnRound(ctx, q, actor, r.audit, key)
			if err != nil {
				return nil, err
			}
			then := storedRejectionModel(model, effort, weighed)
			if weighed != "" && own && m.state == "rejected" {
				refusal = kernel.Forbidden("finding %s already has a rejection that was weighed against its finder, and the round's own isn't: leave it out", id)
				break
			}
			now, err := rejecterModel(ctx, q, actor)
			if err != nil {
				return nil, err
			}
			if !then.Known() {
				// A legacy/unmodelled agent rejection stands against every
				// external agent and every babysit job (5747.1). Only the
				// review round's own session (work_log.session_id) that itself
				// has no recorded model (!now.Known()) may update its own
				// unweighed rejection (without stripping evidence).
				ownSession := false
				if own && weighed == "" && !now.Known() {
					ownSession, err = rejectsOwnReviewRound(ctx, q, actor, key)
					if err != nil {
						return nil, err
					}
				}
				if !ownSession {
					refusal = kernel.Forbidden("finding %s was already rejected by an agent whose model wasn't recorded, so another agent can't change that verdict: leave it out", id)
					break
				}
				if m.state == "rejected" && m.evidence == "" && evidence != "" {
					refusal = kernel.Invalid("finding %s is already rejected with evidence: to replace that rejection, give yours too (--evidence)", id)
				}
				break
			}
			if weakerRejecter(now, then) {
				refusal = kernel.Forbidden("finding %s was rejected by %s, and only an agent at least as strong can change that verdict: leave it out", id, then)
				break
			}
			if weighed == "" {
				if own {
					if m.state == "rejected" && m.evidence == "" && evidence != "" {
						refusal = kernel.Invalid("finding %s is already rejected with evidence: to replace that rejection, give yours too (--evidence)", id)
					}
					break
				}
				finder, bar, err := findingFinder(ctx, q, r.audit, r.n)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				if err == nil {
					if verdict, reason := strength.CompareWithBar(now, finder, bar); verdict == strength.Weaker {
						who := now.String()
						if who == "" {
							who = "an agent of unknown model"
						}
						refusal = kernel.Forbidden("finding %s was rejected by the round's own agent (%s); %s can't change that verdict against %s (%s): leave it out", id, then, who, finder, reason)
					}
				}
			}
		}
		if refusal == nil {
			continue
		}
		if !propagated[r] {
			return nil, refusal
		}
		keep[r] = true
	}
	return keep, nil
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
			// Record the rejecting model and effort even for own-round and
			// active babysit rejections (leaving strength empty since they
			// aren't weighed against the finder) so standingRejections can
			// protect their provenance against weaker later agents (5725.1).
			if rejecter == nil {
				m, err := rejecterModel(ctx, q, actor)
				if err != nil {
					return nil, err
				}
				rejecter = &m
			}
			out[r] = rejectionRecord{model: rejecter.Name, effort: rejecter.Effort}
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
