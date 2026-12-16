package alignment

import (
	"context"
	"strings"
)

// Report derives behavioral alignment telemetry from raw alignment_runs rows
// (WP-ADR145): stage counts, backend token/latency spend, human feedback
// precision, and SQL-derived same-session repeat rates per kind and mode.
func (s *Store) Report(ctx context.Context, q AlignmentQuery) (*Report, error) {
	where, args := buildReportFilter(q, "r")

	rep := &Report{
		ByKind:    []KindStats{},
		ByMode:    []ModeStats{},
		ByBackend: []BackendStats{},
	}

	// repeatExpr evaluates to 1 when a flagged run with a session_id and kind
	// is followed by another flagged run of the same (session_id, kind) later
	// in that session.
	const repeatExpr = `EXISTS (
		SELECT 1 FROM alignment_runs r2
		WHERE r2.session_id = r.session_id
		  AND r2.kind = r.kind
		  AND r2.verdict IN ('shadow_flag', 'nudged')
		  AND (r2.created_at > r.created_at OR (r2.created_at = r.created_at AND r2.id > r.id))
	)`

	// 1. Overall totals and derived repeat rate.
	// #nosec G202 -- filter clauses are hardcoded column predicates with ? parameters.
	totalsSQL := `SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN r.verdict = 'clean' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict = 'shadow_flag' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict = 'nudged' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict = 'suppressed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict = 'error' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(r.stage1_ran), 0),
		COALESCE(SUM(r.stage1_escalated), 0),
		COALESCE(SUM(r.stage2_ran), 0),
		COALESCE(SUM(r.stage2_confirmed), 0),
		COALESCE(SUM(r.stage2_suppressed), 0),
		COALESCE(SUM(CASE WHEN r.verdict IN ('shadow_flag', 'nudged') AND r.session_id IS NOT NULL AND r.kind != '' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict IN ('shadow_flag', 'nudged') AND r.session_id IS NOT NULL AND r.kind != '' AND ` + repeatExpr + ` THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.human_feedback = 'helpful' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.human_feedback = 'false_positive' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.human_feedback = 'missed' THEN 1 ELSE 0 END), 0)
	FROM alignment_runs r` + where

	if err := s.k.DB.R.QueryRowContext(ctx, totalsSQL, args...).Scan(
		&rep.TotalRuns,
		&rep.CleanRuns,
		&rep.ShadowFlags,
		&rep.NudgedRuns,
		&rep.SuppressedRuns,
		&rep.ErrorRuns,
		&rep.Stage1Runs,
		&rep.Stage1Escalations,
		&rep.Stage2Runs,
		&rep.Stage2Confirmed,
		&rep.Stage2Suppressed,
		&rep.FlaggedWithSession,
		&rep.RepeatedCount,
		&rep.FeedbackHelpful,
		&rep.FeedbackFalsePositive,
		&rep.FeedbackMissed,
	); err != nil {
		return nil, err
	}
	if rep.FlaggedWithSession > 0 {
		rep.RepeatRate = float64(rep.RepeatedCount) / float64(rep.FlaggedWithSession)
	}
	if denom := rep.FeedbackHelpful + rep.FeedbackFalsePositive; denom > 0 {
		rep.PrecisionRate = float64(rep.FeedbackHelpful) / float64(denom)
	}

	// 2. Per-kind breakdown.
	// #nosec G202 -- filter clauses are hardcoded column predicates with ? parameters.
	kindSQL := `SELECT
		r.kind,
		COUNT(*),
		COALESCE(SUM(CASE WHEN r.verdict = 'shadow_flag' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict = 'nudged' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict = 'suppressed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict IN ('shadow_flag', 'nudged') AND r.session_id IS NOT NULL THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict IN ('shadow_flag', 'nudged') AND r.session_id IS NOT NULL AND ` + repeatExpr + ` THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.human_feedback = 'helpful' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.human_feedback = 'false_positive' THEN 1 ELSE 0 END), 0)
	FROM alignment_runs r` + appendFilter(where, "r.kind != ''") + ` GROUP BY r.kind ORDER BY COUNT(*) DESC, r.kind ASC`

	krows, err := s.k.DB.R.QueryContext(ctx, kindSQL, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = krows.Close() }()
	for krows.Next() {
		var ks KindStats
		var flaggedSess int
		if err := krows.Scan(
			&ks.Kind, &ks.Total, &ks.ShadowFlags, &ks.Nudged, &ks.Suppressed,
			&flaggedSess, &ks.Repeated, &ks.Helpful, &ks.FalsePositive,
		); err != nil {
			return nil, err
		}
		if flaggedSess > 0 {
			ks.RepeatRate = float64(ks.Repeated) / float64(flaggedSess)
		}
		if d := ks.Helpful + ks.FalsePositive; d > 0 {
			ks.PrecisionRate = float64(ks.Helpful) / float64(d)
		}
		rep.ByKind = append(rep.ByKind, ks)
	}
	if err := krows.Err(); err != nil {
		return nil, err
	}

	// 3. Per-mode breakdown.
	// #nosec G202 -- filter clauses are hardcoded column predicates with ? parameters.
	modeSQL := `SELECT
		r.mode,
		COUNT(*),
		COALESCE(SUM(CASE WHEN r.verdict IN ('shadow_flag', 'nudged') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict IN ('shadow_flag', 'nudged') AND r.session_id IS NOT NULL AND r.kind != '' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.verdict IN ('shadow_flag', 'nudged') AND r.session_id IS NOT NULL AND r.kind != '' AND ` + repeatExpr + ` THEN 1 ELSE 0 END), 0)
	FROM alignment_runs r` + where + ` GROUP BY r.mode ORDER BY r.mode ASC`

	mrows, err := s.k.DB.R.QueryContext(ctx, modeSQL, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = mrows.Close() }()
	for mrows.Next() {
		var ms ModeStats
		var flaggedSess int
		if err := mrows.Scan(&ms.Mode, &ms.Total, &ms.Flagged, &flaggedSess, &ms.Repeated); err != nil {
			return nil, err
		}
		if flaggedSess > 0 {
			ms.RepeatRate = float64(ms.Repeated) / float64(flaggedSess)
		}
		rep.ByMode = append(rep.ByMode, ms)
	}
	if err := mrows.Err(); err != nil {
		return nil, err
	}

	// 4. Per-backend Stage-1 and Stage-2 token/latency breakdown.
	// #nosec G202 -- filter clauses are hardcoded column predicates with ? parameters.
	s1SQL := `SELECT
		r.stage1_backend, r.stage1_model, r.stage1_paid,
		COUNT(*), COALESCE(SUM(r.stage1_tokens_in), 0), COALESCE(SUM(r.stage1_tokens_out), 0),
		COALESCE(SUM(r.stage1_ms), 0), COALESCE(SUM(r.stage1_escalated), 0)
	FROM alignment_runs r` + appendFilter(where, "r.stage1_ran = 1") + `
	GROUP BY r.stage1_backend, r.stage1_model, r.stage1_paid
	ORDER BY COUNT(*) DESC, r.stage1_backend ASC, r.stage1_model ASC`

	s1rows, err := s.k.DB.R.QueryContext(ctx, s1SQL, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = s1rows.Close() }()
	for s1rows.Next() {
		var bs BackendStats
		var paid int
		bs.Stage = "stage1"
		if err := s1rows.Scan(&bs.Backend, &bs.Model, &paid, &bs.Calls, &bs.TokensIn, &bs.TokensOut, &bs.TotalMS, &bs.Escalated); err != nil {
			return nil, err
		}
		bs.Paid = paid != 0
		if bs.Calls > 0 {
			bs.AvgMS = float64(bs.TotalMS) / float64(bs.Calls)
		}
		rep.ByBackend = append(rep.ByBackend, bs)
	}
	if err := s1rows.Err(); err != nil {
		return nil, err
	}

	// #nosec G202 -- filter clauses are hardcoded column predicates with ? parameters.
	s2SQL := `SELECT
		r.stage2_model, r.stage2_paid,
		COUNT(*), COALESCE(SUM(r.stage2_tokens_in), 0), COALESCE(SUM(r.stage2_tokens_out), 0),
		COALESCE(SUM(r.stage2_ms), 0), COALESCE(SUM(r.stage2_confirmed), 0), COALESCE(SUM(r.stage2_suppressed), 0)
	FROM alignment_runs r` + appendFilter(where, "r.stage2_ran = 1") + `
	GROUP BY r.stage2_model, r.stage2_paid
	ORDER BY COUNT(*) DESC, r.stage2_model ASC`

	s2rows, err := s.k.DB.R.QueryContext(ctx, s2SQL, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = s2rows.Close() }()
	for s2rows.Next() {
		var bs BackendStats
		var paid int
		bs.Stage = "stage2"
		bs.Backend = "judge"
		if err := s2rows.Scan(&bs.Model, &paid, &bs.Calls, &bs.TokensIn, &bs.TokensOut, &bs.TotalMS, &bs.Confirmed, &bs.Suppressed); err != nil {
			return nil, err
		}
		bs.Paid = paid != 0
		if bs.Calls > 0 {
			bs.AvgMS = float64(bs.TotalMS) / float64(bs.Calls)
		}
		rep.ByBackend = append(rep.ByBackend, bs)
	}
	if err := s2rows.Err(); err != nil {
		return nil, err
	}

	// 5. Optional recent runs (clamped 0..100).
	if q.Recent > 0 {
		limit := min(q.Recent, 100)
		rargs := append(append([]any{}, args...), limit)
		// #nosec G202 -- filter clauses are hardcoded column predicates with ? parameters.
		recentSQL := `SELECT ` + qualifyCols(runCols, "r") + ` FROM alignment_runs r` + where + ` ORDER BY r.created_at DESC, r.id DESC LIMIT ?`
		rrows, err := s.k.DB.R.QueryContext(ctx, recentSQL, rargs...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rrows.Close() }()
		for rrows.Next() {
			rec, err := scanRun(rrows)
			if err != nil {
				return nil, err
			}
			rep.Recent = append(rep.Recent, *rec)
		}
		if err := rrows.Err(); err != nil {
			return nil, err
		}
	}

	return rep, nil
}

func qualifyCols(cols, alias string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

func buildReportFilter(q AlignmentQuery, alias string) (string, []any) {
	var clauses []string
	var args []any
	col := func(name string) string { return alias + "." + name }
	if q.SinceMS > 0 {
		clauses = append(clauses, col("created_at")+" >= ?")
		args = append(args, q.SinceMS)
	}
	if q.UntilMS > 0 {
		clauses = append(clauses, col("created_at")+" <= ?")
		args = append(args, q.UntilMS)
	}
	if q.ProjectID != nil {
		clauses = append(clauses, col("project_id")+" = ?")
		args = append(args, *q.ProjectID)
	}
	if q.Kind != "" {
		clauses = append(clauses, col("kind")+" = ?")
		args = append(args, q.Kind)
	}
	if q.Mode != "" {
		clauses = append(clauses, col("mode")+" = ?")
		args = append(args, q.Mode)
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func appendFilter(where, extra string) string {
	if where == "" {
		return " WHERE " + extra
	}
	return where + " AND " + extra
}
