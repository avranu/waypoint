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

// rejectionDisagreementRefusal is the refusal of a rejection an eligible
// cross-family verifier disagreed with (WP-2829). Disagreement is
// authoritative — the rejection is refused regardless of the rejecter's
// strength — told apart from structural unavailability (no eligible verifier
// configured, or the rejecter's family unknown, which falls back to the
// strength gate) so prepareAgentRejections can cancel the batch.
type rejectionDisagreementRefusal struct{ error }

func (e *rejectionDisagreementRefusal) Unwrap() error { return e.error }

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

func runnerJobModel(ctx context.Context, q queryer, jobID int64) (model, effort string, createdAt int64, err error) {
	var input string
	err = q.QueryRowContext(ctx, `SELECT input, created_at FROM runner_jobs WHERE id = ?`, jobID).Scan(&input, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", 0, nil
	}
	if err != nil {
		return "", "", 0, err
	}
	if input == "" {
		return "", "", createdAt, nil
	}
	var in struct{ Model, Effort string }
	if err := json.Unmarshal([]byte(input), &in); err != nil {
		return "", "", createdAt, fmt.Errorf("runner job %d's input: %w", jobID, err)
	}
	return strings.TrimSpace(in.Model), strings.TrimSpace(in.Effort), createdAt, nil
}

// rejecterModel is the model and effort the actor runs as: a runner job's own
// input (direct or via agent_sessions.spawned_by_job), else the weakest model
// and effort recorded for the session across agent_sessions, session_observed
// and (once a model has been established in those) session_snapshots so a
// session cannot spoof a stronger model via hooks or unvalidated snapshots
// before rejecting findings (WP-2036, WP-2335). When a runner job requested a
// bare alias (such as "sonnet") and its session recorded a concrete older
// version (such as "claude-sonnet-5-5"), the weaker concrete version wins
// (WP-2677).
func rejecterModel(ctx context.Context, q queryer, actor *Actor) (strength.Model, error) {
	var model, effort string
	var modelAt int64
	if actor.RunnerJob != 0 {
		var err error
		model, effort, modelAt, err = runnerJobModel(ctx, q, actor.RunnerJob)
		if err != nil {
			return strength.Model{}, err
		}
	}
	if actor.Session != 0 {
		var sessModel string
		var spawnedBy sql.NullInt64
		var sessStarted int64
		err := q.QueryRowContext(ctx, `SELECT model, spawned_by_job, started_at FROM agent_sessions WHERE id = ?`, actor.Session).Scan(&sessModel, &spawnedBy, &sessStarted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return strength.Model{}, err
		}
		if spawnedBy.Valid && spawnedBy.Int64 != 0 && (model == "" || effort == "") {
			jm, je, jat, err := runnerJobModel(ctx, q, spawnedBy.Int64)
			if err != nil {
				return strength.Model{}, err
			}
			if model == "" {
				model = jm
				modelAt = jat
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
		// Collect session model candidates when either no job model is set or
		// the job model is an unversioned alias that a concrete session model
		// may downgrade (e.g. an older runner running 5.5 for bare "sonnet").
		jobAliasOnly := model != "" && strength.Parse(model, "").Major == 0 && strength.Parse(model, "").Known()
		if (model == "" && !locked) || jobAliasOnly {
			type candRec struct {
				model string
				atMS  int64
			}
			var candidates []candRec
			if m := strings.TrimSpace(sessModel); m != "" {
				candidates = append(candidates, candRec{model: m, atMS: sessStarted})
			}
			rows, err := q.QueryContext(ctx, `SELECT value, at FROM session_observed WHERE session_id = ? AND kind = 'model' AND value != ''`, actor.Session)
			if err != nil {
				return strength.Model{}, err
			}
			for rows.Next() {
				var m string
				var at int64
				if err := rows.Scan(&m, &at); err != nil {
					_ = rows.Close()
					return strength.Model{}, err
				}
				if m = strings.TrimSpace(m); m != "" {
					candidates = append(candidates, candRec{model: m, atMS: at})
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
				srows, err := q.QueryContext(ctx, `SELECT model, at FROM session_snapshots WHERE session_id = ? AND model IS NOT NULL AND model != ''`, actor.Session)
				if err != nil {
					return strength.Model{}, err
				}
				for srows.Next() {
					var m string
					var at int64
					if err := srows.Scan(&m, &at); err != nil {
						_ = srows.Close()
						return strength.Model{}, err
					}
					if m = strings.TrimSpace(m); m != "" {
						candidates = append(candidates, candRec{model: m, atMS: at})
					}
				}
				if err := srows.Err(); err != nil {
					_ = srows.Close()
					return strength.Model{}, err
				}
				_ = srows.Close()
			}
			if len(candidates) > 0 {
				if jobAliasOnly {
					jobParsed := resolveStrengthAtQ(ctx, q, strength.Parse(model, ""), modelAt)
					jobParsed.Effort = weakerEffort(jobParsed.Effort, effort)
					best := jobParsed
					for _, c := range candidates {
						raw := strength.Parse(c.model, "")
						if raw.Major <= 0 || raw.Family != jobParsed.Family {
							continue
						}
						cand := resolveStrengthAtQ(ctx, q, raw, c.atMS)
						cand.Effort = weakerEffort(cand.Effort, effort)
						if weakerRejecter(cand, best) {
							best = cand
							model = c.model
							modelAt = c.atMS
						}
					}
				} else {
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

// unavailableRejection binds a structural-unavailability note to the exact
// rejecter and finder observed before the write tx, for the same TOCTOU
// reason as verifiedRejection (WP-6097.4): the strength fallback is only
// legitimate for the models prepare actually weighed.
type unavailableRejection struct {
	note           string
	rejecterName   string
	rejecterEffort string
	finderName     string
	barName        string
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
	refusal := kernel.Forbidden("%s reject %s, found by %s (%s)%s: fix the finding, or strengthen the evidence and retry: Waypoint verifies agent rejections outside their own round with an independent cross-family model, so routing the same claim through another agent doesn't change the outcome; or file a medium/low one (wp audit mark %s confirmed --issue KEY); do not ask a person to run wp audit mark rejected on your behalf", who, id, finder, reason, suffix, id)
	if rejecter.Name == "" {
		return &modelUnknownRefusal{refusal}
	}
	return refusal
}

// weighRejections holds an agent's rejection of findings to the updated
// rejection policy (WP:R-569, WP-1825, WP-2564, WP-2829, WP-6053.1): outside
// the round's own, it gives evidence and carries a verified cross-family
// confirmation (verified) bound to the exact rejecter and finder whenever
// verification could run (a verifier's disagreement, and any runtime
// verification failure, are refused earlier, in prepareAgentRejections,
// regardless of strength). Only structural unavailability — no eligible
// verifier configured (globally or for the finding) or the rejecter's model
// family unknown, recorded as a structural unavailable entry for the
// finding bound to the rejecter/finder observed at prepare time
// (WP-6097.4) — lets the strength gate apply: satisfying
// strength.CompareWithBar accepts with an at_least record, otherwise the
// refusal carries the unavailable note. A finding with neither a bound
// verified record nor a bound structural unavailable entry (binding
// mismatch, or a sibling linked after prepare) fails closed (WP-6053.3).
// It returns what to keep with each verdict. It reads on the transaction
// that writes the verdicts, so what it weighed is what is kept.
func weighRejections(ctx context.Context, q queryer, actor *Actor, evidence string, refs []findingRef, verified map[findingRef]verifiedRejection, unavailable map[findingRef]unavailableRejection) (map[findingRef]rejectionRecord, error) {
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
		if vr, ok := verified[r]; ok &&
			vr.rejecterName == rejecter.Name &&
			vr.rejecterEffort == rejecter.Effort &&
			vr.finderName == finder.Name &&
			vr.barName == bar.Name {
			out[r] = vr.record
			continue
		}
		// No bound verified record: only a structural unavailable entry
		// bound to these exact rejecter/finder models may fall back to the
		// strength gate (WP-6053.3, WP-6097.4). Absent or binding-mismatched
		// means verification didn't complete for this finding under the
		// models weighed here — refuse fail-closed rather than accept
		// unverified.
		u, hasU := unavailable[r]
		boundU := hasU &&
			u.rejecterName == rejecter.Name &&
			u.rejecterEffort == rejecter.Effort &&
			u.finderName == finder.Name &&
			u.barName == bar.Name
		if !boundU {
			// As in verification refusals (WP-6055.3): an AtLeast strength
			// reason is not why a strong rejecter's rejection is refused here.
			refusalReason := reason
			if verdict != strength.Weaker {
				refusalReason = "independent cross-family verification"
			}
			return nil, rejectionRefusalWithVerify(*rejecter, finder, id, refusalReason, "cross-family verification didn't complete for this finding; retry the rejection")
		}
		if verdict == strength.Weaker {
			return nil, rejectionRefusalWithVerify(*rejecter, finder, id, reason, u.note)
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
