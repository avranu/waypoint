package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/transcriptreview"
)

const (
	transcriptQualityCheckName = "transcript_quality"
	// transcriptReviewTimeout bounds the unlocked cross-family LLM call well
	// below audit/runner timeouts while leaving room for gateway fallback hops
	// on long session digests (WP-1936, audit 3780.19).
	transcriptReviewTimeout = 90 * time.Second
)

// transcriptReviewSchema is the package-level JSON Schema sent to the
// cross-family transcript reviewer so TestModelSchemasStrict walks it and
// wplint's schemachain can see it (WP-662). Built at init like the other
// schemas: about 4 KB, well inside the WP-1398 init budget.
var transcriptReviewSchema = transcriptreview.ReviewSchema()

type transcriptSessionRef struct {
	userID  int64
	machine string
	cli     string
	cliID   string
	model   string
	fromMS  int64
	toMS    int64
}

// shipTranscriptTDDSnapshot builds the deterministic TranscriptTDDSnapshot for
// PreflightShip and OpenPullRequest (evalShipDeterministic). Returns nil when
// transcripts are disabled or no archived transcript exists for the session.
func (s *Service) shipTranscriptTDDSnapshot(ctx context.Context, actor *Actor, issueID int64) *pipeline.TranscriptTDDSnapshot {
	if s.cfg.TranscriptDir == "" || actor == nil || actor.User == nil {
		return nil
	}
	ref := s.resolveActorTranscriptSession(ctx, actor, issueID)
	if ref == nil {
		return nil
	}
	dig, ok := s.loadTranscriptDigest(ctx, *ref, transcriptreview.DefaultAuditDigestMaxBytes)
	if !ok || !dig.TDD.HasTranscript {
		return nil
	}
	return &pipeline.TranscriptTDDSnapshot{
		Status:                dig.TDD.Status,
		HasTranscript:         dig.TDD.HasTranscript,
		CodeEdits:             dig.TDD.CodeEdits,
		TestEdits:             dig.TDD.TestEdits,
		TestRuns:              dig.TDD.TestRuns,
		FailedTestRuns:        dig.TDD.FailedTestRuns,
		PassedTestRuns:        dig.TDD.PassedTestRuns,
		RedBeforeGreen:        dig.TDD.RedBeforeGreen,
		TestEditedBeforeCode:  dig.TDD.TestEditedBeforeCode,
		ConsideredFailureMode: dig.TDD.ConsideredFailureMode,
		CodeFiles:             dig.TDD.CodeFiles,
		Summary:               dig.TDD.Summary,
	}
}

// resolveActorTranscriptSession is the shipping session itself, and only
// that: the ship gate judges whoever ships. Guessing (the latest session for
// the issue, or a trace) can pick one that only ran the tests while the code
// and its red phase were in another (audit 3855.1), so with no session of its
// own the gate skips.
func (s *Service) resolveActorTranscriptSession(ctx context.Context, actor *Actor, issueID int64) *transcriptSessionRef {
	if actor == nil || actor.User == nil || actor.Session <= 0 {
		return nil
	}
	return s.sessionRefByID(ctx, actor.Session, actor.User.ID, issueID, 0)
}

func (s *Service) resolveRoundTranscriptSession(ctx context.Context, review *roundRow) *transcriptSessionRef {
	if review == nil {
		return nil
	}
	var runID int64
	if review.runID.Valid {
		runID = review.runID.Int64
	}
	return s.roundSessionRef(ctx, review, runID)
}

func (s *Service) roundSessionRef(ctx context.Context, review *roundRow, runID int64) *transcriptSessionRef {
	if review.sessionID.Valid && review.sessionID.Int64 > 0 {
		if ref := s.sessionRefByID(ctx, review.sessionID.Int64, 0, review.issueID, runID); ref != nil {
			return ref
		}
	}
	if review.issueID > 0 {
		var userID int64
		if review.sessionID.Valid && review.sessionID.Int64 > 0 {
			_ = s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, review.sessionID.Int64).Scan(&userID)
		}
		if userID > 0 {
			return s.traceSessionRef(ctx, userID, review.issueID)
		}
	}
	return nil
}

func (s *Service) sessionRefByID(ctx context.Context, sessionID, expectUserID, issueID, runID int64) *transcriptSessionRef {
	var ref transcriptSessionRef
	err := s.db.R.QueryRowContext(ctx, `SELECT user_id, coalesce(machine, ''), coalesce(cli, ''), coalesce(cli_id, ''), coalesce(model, '') FROM agent_sessions WHERE id = ?`, sessionID).
		Scan(&ref.userID, &ref.machine, &ref.cli, &ref.cliID, &ref.model)
	if err != nil || ref.userID == 0 || strings.TrimSpace(ref.cliID) == "" {
		return nil
	}
	if expectUserID != 0 && ref.userID != expectUserID {
		return nil
	}
	// The window starts at the session's first run on the issue, not its
	// latest: a pause or an expired claim closes a run, and the red phase
	// may be in the one before (audit 4091.11, PR #756 c9681).
	var started int64
	if issueID > 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(started_at), 0) FROM agent_runs WHERE session_id = ? AND issue_id = ?`, sessionID, issueID).Scan(&started)
	}
	if started <= 0 && runID > 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT started_at FROM agent_runs WHERE id = ?`, runID).Scan(&started)
	}
	if started > 0 {
		ref.fromMS = started
	}
	return &ref
}

func (s *Service) traceSessionRef(ctx context.Context, userID, issueID int64) *transcriptSessionRef {
	traces, err := s.taskTraces(ctx, issueID)
	if err != nil || len(traces) == 0 {
		return nil
	}
	for i := len(traces) - 1; i >= 0; i-- {
		tr := traces[i]
		if tr.UserID != userID || strings.TrimSpace(tr.Session) == "" {
			continue
		}
		ref := &transcriptSessionRef{
			userID:  tr.UserID,
			machine: tr.Machine,
			cliID:   tr.Session,
			fromMS:  tr.Started,
		}
		if tr.Ended != "" && tr.Last > 0 {
			ref.toMS = tr.Last + 1
		}
		return ref
	}
	return nil
}

// loadTranscriptDigest reads the latest complete, redacted main transcript file
// archived for ref (strictly scoped to ref.userID) and builds a sanitized Digest.
func (s *Service) loadTranscriptDigest(ctx context.Context, ref transcriptSessionRef, maxBytes int) (transcriptreview.Digest, bool) {
	if s.cfg.TranscriptDir == "" || ref.userID == 0 || strings.TrimSpace(ref.cliID) == "" {
		return transcriptreview.Digest{}, false
	}
	pieces, err := s.archivedSessionPieces(ctx, ref)
	if err != nil || len(pieces) == 0 {
		return transcriptreview.Digest{}, false
	}
	groups := groupSessionTranscriptPieces(pieces)
	chosen := pickMainTranscriptGroup(groups)
	if len(chosen) == 0 {
		return transcriptreview.Digest{}, false
	}
	desc := describeTranscript(chosen)
	sourceHint := transcriptSourceHint(desc.File, ref.cli)

	pr, pw := io.Pipe()
	copyErrCh := make(chan error, 1)
	go func() {
		err := s.copyPieces(chosen, pw)
		_ = pw.CloseWithError(err)
		copyErrCh <- err
	}()
	events, parseErr := transcriptreview.ParseEvents(pr, transcriptreview.ParseOptions{
		FromMS:     ref.fromMS,
		ToMS:       ref.toMS,
		SourceHint: sourceHint,
	})
	_ = pr.CloseWithError(parseErr)
	copyErr := <-copyErrCh
	if parseErr != nil || copyErr != nil || len(events) == 0 {
		return transcriptreview.Digest{}, false
	}
	tdd := transcriptreview.AnalyzeTDD(events)
	return transcriptreview.BuildDigest(events, tdd, maxBytes), true
}

func (s *Service) archivedSessionPieces(ctx context.Context, ref transcriptSessionRef) ([]transcriptPiece, error) {
	cliID := strings.TrimSpace(ref.cliID)
	cands := []string{cliID}
	for _, pref := range []string{"agy-", "codex-", "opencode-", "gemini-"} {
		if !strings.HasPrefix(cliID, pref) {
			cands = append(cands, pref+cliID)
		}
	}
	escapedCLIID := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(cliID)
	codexPattern := "codex-%-" + escapedCLIID
	geminiPattern := "gemini-%-" + escapedCLIID

	query := func(withMachine bool) ([]transcriptPiece, error) {
		var args []any
		args = append(args, ref.userID)
		// #nosec G202 -- placeholders(len(cands)) emits only "?,?" and every value is bound
		q := `SELECT p.id, p.machine, p.session, p.file, p.kind, p.gen, p.from_off, p.to_off, p.raw_bytes, p.stored_bytes, p.sha256, p.path, p.created_at, p.redacted
			FROM transcript_pieces p
			WHERE p.user_id = ? AND (p.session IN (` + placeholders(len(cands)) + `) OR p.session LIKE ? ESCAPE '\' OR p.session LIKE ? ESCAPE '\')`
		for _, c := range cands {
			args = append(args, c)
		}
		args = append(args, codexPattern, geminiPattern)
		if withMachine && strings.TrimSpace(ref.machine) != "" {
			q += ` AND p.machine = ?`
			args = append(args, ref.machine)
		}
		q += ` ORDER BY p.session, p.machine, p.file, p.gen DESC, p.from_off`
		rows, err := s.db.R.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out []transcriptPiece
		for rows.Next() {
			var p transcriptPiece
			if err := rows.Scan(&p.id, &p.machine, &p.session, &p.file, &p.kind, &p.gen, &p.from, &p.to, &p.raw, &p.stored, &p.sha, &p.path, &p.at, &p.redacted); err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, rows.Err()
	}

	ps, err := query(true)
	if err != nil || len(ps) > 0 || strings.TrimSpace(ref.machine) == "" {
		return ps, err
	}
	return query(false)
}

// groupSessionTranscriptPieces groups pieces strictly by (session, machine,
// file, gen) so pieces from distinct sessions or machines can never interleave.
func groupSessionTranscriptPieces(ps []transcriptPiece) [][]transcriptPiece {
	type key struct {
		session, machine, file string
		gen                    int
	}
	byKey := map[key]int{}
	var groups [][]transcriptPiece
	for _, p := range ps {
		k := key{session: p.session, machine: p.machine, file: p.file, gen: p.gen}
		if idx, ok := byKey[k]; ok {
			groups[idx] = append(groups[idx], p)
		} else {
			byKey[k] = len(groups)
			groups = append(groups, []transcriptPiece{p})
		}
	}
	return groups
}

// pickMainTranscriptGroup chooses the highest-ranked complete, redacted main
// transcript group, falling back cleanly if a top-ranked file or generation has
// a gap or unredacted piece.
func pickMainTranscriptGroup(groups [][]transcriptPiece) []transcriptPiece {
	rank := func(file string) int {
		switch file {
		case "main":
			return 0
		case "antigravity/transcript_full.jsonl":
			return 1
		case "antigravity/transcript.jsonl":
			return 2
		case "codex/main.jsonl":
			return 3
		case "opencode/session.jsonl":
			return 4
		default:
			if strings.HasPrefix(file, "gemini-cli/") {
				return 5
			}
			if strings.HasPrefix(file, "subagents/") {
				return 100
			}
			return 10
		}
	}
	var best []transcriptPiece
	bestRank := 999
	bestGen := -1
	var bestLastAt int64 = -1
	for _, g := range groups {
		if len(g) == 0 {
			continue
		}
		r := rank(g[0].file)
		if r >= 100 {
			continue
		}
		desc := describeTranscript(g)
		if !desc.Complete || !desc.Redacted {
			continue
		}
		if r < bestRank || (r == bestRank && (g[0].gen > bestGen || (g[0].gen == bestGen && desc.LastAt > bestLastAt))) {
			best = g
			bestRank = r
			bestGen = g[0].gen
			bestLastAt = desc.LastAt
		}
	}
	return best
}

func transcriptSourceHint(file, cli string) string {
	switch {
	case strings.HasPrefix(file, "antigravity/"), strings.EqualFold(cli, "antigravity"):
		return "antigravity"
	case strings.HasPrefix(file, "codex/"), strings.EqualFold(cli, "codex"):
		return "codex"
	case strings.HasPrefix(file, "opencode/"), strings.EqualFold(cli, "opencode"):
		return "opencode"
	case strings.HasPrefix(file, "gemini-cli/"), strings.EqualFold(cli, "gemini-cli"):
		return "gemini-cli"
	default:
		return "claude"
	}
}

func transcriptAuthorFamily(authorModel, sessionModel, sessionCLI string) string {
	for _, m := range []string{authorModel, sessionModel} {
		if fam := modelFamilyOf(m); fam != "" {
			return fam
		}
	}
	switch strings.ToLower(strings.TrimSpace(sessionCLI)) {
	case "claude":
		return "claude"
	case "codex":
		return "gpt"
	case "antigravity", "gemini-cli":
		return "gemini"
	}
	return ""
}

// transcriptReviewPrep holds lightweight metadata loaded under the short audit
// lock so transcript disk I/O, JSONL streaming, and the outbound cross-family
// LLM request all execute completely unlocked (audit 3780.20).
type transcriptReviewPrep struct {
	auditID       int64
	roundID       int64
	fromSHA       string
	toSHA         string
	diffType      string
	diffFiles     []string
	taskKey       string
	taskTitle     string
	taskDesc      string
	authorClaims  string
	authorFam     string
	modelOverride string
	ref           *transcriptSessionRef
	gwExcludeID   int64
	startedAt     time.Time
}

type transcriptReviewOutcome struct {
	run      AuditHelperRun
	findings []CodeAuditFinding
}

// prepareTranscriptQualityReview checks eligibility and deduplicates per review
// run/round under the short audit lock so disk I/O, JSONL parsing, and the LLM
// call itself all execute without holding s.auditLocks.
func (s *Service) prepareTranscriptQualityReview(ctx context.Context, a *CodeAudit) (*transcriptReviewPrep, func()) {
	if a == nil || a.Purpose != AuditReview || isFamilyAuditKey(a.requestKey) {
		return nil, nil
	}
	roundID := roundOfKey(a.requestKey)
	if roundID == 0 {
		return nil, nil
	}
	review, err := s.roundByID(ctx, roundID)
	if err != nil || review == nil {
		return nil, nil
	}

	bp := roundBeforePR(ctx, s.db.R, review.id)
	repo := a.Repo
	if repo == "" && bp != nil {
		repo = bp.Repo
	}
	var userID int64
	if review.sessionID.Valid && review.sessionID.Int64 > 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, review.sessionID.Int64).Scan(&userID)
	}
	cfg := pipeline.SystemDefaults()
	if s.pipelines != nil && a.projectID > 0 {
		if resolved, rerr := s.pipelines.Resolve(ctx, userID, a.projectID, repo); rerr == nil && resolved != nil {
			cfg = resolved.Effective
		}
	}
	if !cfg.Runs(transcriptQualityCheckName) {
		return nil, nil
	}

	var uiGlobs []string
	if dc, ok := cfg.Deterministic["ui_screenshots"]; ok {
		uiGlobs = dc.UIGlobs
	}
	prof := s.roundDiffProfile(ctx, review, bp, uiGlobs)
	if meta, ok := pipeline.CheckMetaByID(transcriptQualityCheckName); ok {
		if !prof.Unknown && !meta.AppliesToDiff(prof.DiffType) {
			return nil, nil
		}
	}

	// Skip if an earlier round in this run OR another sibling audit in this
	// exact round already recorded a settled transcript_quality run (done,
	// partial, failed, or non-missing-transcript skip; audit 3780.3).
	if s.transcriptReviewRanInRun(ctx, review) || s.transcriptReviewRanInRound(ctx, roundID) {
		return nil, nil
	}
	if _, busy := s.transcriptReviewInFlight.LoadOrStore(roundID, struct{}{}); busy {
		return nil, nil
	}
	release := func() { s.transcriptReviewInFlight.Delete(roundID) }

	start := s.now()
	ref := s.resolveRoundTranscriptSession(ctx, review)
	var sessModel, sessCLI string
	if ref != nil {
		sessModel, sessCLI = ref.model, ref.cli
	}
	authorFam := transcriptAuthorFamily(a.authorModel, sessModel, sessCLI)
	modelOverride := ""
	if cc, ok := cfg.Checks[transcriptQualityCheckName]; ok {
		modelOverride = strings.TrimSpace(cc.Model)
	}
	taskKey, taskTitle, taskDesc := s.roundTaskInfo(ctx, review.issueID)
	diffFiles := make([]string, 0, len(prof.CodeFiles)+len(prof.TestFiles))
	diffFiles = append(diffFiles, prof.CodeFiles...)
	diffFiles = append(diffFiles, prof.TestFiles...)

	return &transcriptReviewPrep{
		auditID:       a.ID,
		roundID:       roundID,
		fromSHA:       a.FromSHA,
		toSHA:         a.ToSHA,
		diffType:      prof.DiffType,
		diffFiles:     diffFiles,
		taskKey:       taskKey,
		taskTitle:     taskTitle,
		taskDesc:      taskDesc,
		authorClaims:  authorClaimsBlock(bp),
		authorFam:     authorFam,
		modelOverride: modelOverride,
		ref:           ref,
		gwExcludeID:   s.gatewayWith(ctx, GatewayExclude),
		startedAt:     start,
	}, release
}

// transcriptReviewSettledSQL matches any prior transcript_quality run that
// should prevent repeating the check on subsequent rounds of the same run:
// done, partial (deterministic/degraded), failed, or skipped for config/family
// reasons. Only a "no archived session transcript" skip allows a later round
// to retry once the transcript arrives (audit 3780.3).
const transcriptReviewSettledSQL = `(h.state IN ('done', 'partial', 'failed') OR (h.state = 'skipped' AND coalesce(h.error, '') != 'no archived session transcript'))`

const (
	transcriptReviewRanInRunSQL = `SELECT EXISTS (
		SELECT 1 FROM work_log w
		CROSS JOIN code_audits a ON (a.request_key IN ('review-round:' || w.id, 'review-round:' || w.id || ':sonnet', 'review-round:' || w.id || ':other')
			OR (a.request_key >= ('review-round:' || w.id || ':family:') AND a.request_key < ('review-round:' || w.id || ':family;')))
		CROSS JOIN audit_helper_runs h ON h.audit_id = a.id
		WHERE w.run_id = ? AND w.kind = 'review' AND w.id < ?
		  AND h.check_name = ? AND ` + transcriptReviewSettledSQL + `
	)`
	transcriptReviewRanInRoundSQL = `SELECT EXISTS (
		SELECT 1 FROM code_audits a
		CROSS JOIN audit_helper_runs h ON h.audit_id = a.id
		WHERE (a.request_key IN (?, ?, ?) OR (a.request_key >= ? AND a.request_key < ?))
		  AND h.check_name = ? AND ` + transcriptReviewSettledSQL + `
	)`
)

func (s *Service) transcriptReviewRanInRun(ctx context.Context, review *roundRow) bool {
	if review == nil || !review.runID.Valid || review.runID.Int64 == 0 {
		return false
	}
	var exists bool
	_ = s.db.R.QueryRowContext(ctx, transcriptReviewRanInRunSQL, review.runID.Int64, review.id, transcriptQualityCheckName).Scan(&exists)
	return exists
}

func (s *Service) transcriptReviewRanInRound(ctx context.Context, roundID int64) bool {
	k1, k2, k3 := roundAuditKeys(roundID)
	famLo, famHi := roundFamilyRange(roundID)
	var exists bool
	_ = s.db.R.QueryRowContext(ctx, transcriptReviewRanInRoundSQL, k1, k2, k3, famLo, famHi, transcriptQualityCheckName).Scan(&exists)
	return exists
}

// executeTranscriptQualityReview loads the session transcript digest and
// performs the cross-family LLM call (or deterministic TDD fallback)
// completely outside s.auditLocks.
func (s *Service) executeTranscriptQualityReview(ctx context.Context, prep *transcriptReviewPrep) *transcriptReviewOutcome {
	if prep == nil {
		return nil
	}
	var digest transcriptreview.Digest
	hasTranscript := false
	if prep.ref != nil {
		digest, hasTranscript = s.loadTranscriptDigest(ctx, *prep.ref, transcriptreview.DefaultReviewDigestMaxBytes)
	}
	if !hasTranscript || !digest.TDD.HasTranscript {
		return &transcriptReviewOutcome{
			run: AuditHelperRun{
				Check:    transcriptQualityCheckName,
				State:    "skipped",
				Error:    "no archived session transcript",
				From:     prep.fromSHA,
				To:       prep.toSHA,
				DiffType: prep.diffType,
				MS:       s.now().Sub(prep.startedAt).Milliseconds(),
			},
		}
	}

	// Fail closed when the author's model family cannot be determined: never run
	// unfiltered LLM reasoning/judgement that could be same-family.
	if prep.authorFam == "" {
		if det := transcriptreview.DeterministicTDDFinding(digest.TDD); det != nil {
			return s.buildTranscriptOutcome(prep, digest.Text, []transcriptreview.Finding{*det}, "deterministic/tdd", "partial", "author model family unknown; deterministic TDD check only")
		}
		return &transcriptReviewOutcome{
			run: AuditHelperRun{
				Check:    transcriptQualityCheckName,
				State:    "skipped",
				Error:    "author model family unknown; skipped cross-family judgment",
				From:     prep.fromSHA,
				To:       prep.toSHA,
				DiffType: prep.diffType,
				MS:       s.now().Sub(prep.startedAt).Milliseconds(),
			},
		}
	}

	chain, gwID, excludeGlobs := s.transcriptReviewChain(ctx, prep.authorFam, prep.modelOverride)

	var findings []transcriptreview.Finding
	var servedModel string
	var runErr error
	var familyDegraded bool
	// answered, not servedModel, says the cross-family model ran: a provider
	// routed with the author family excluded may answer without naming the
	// model it served, and its findings still count (PR #756 review).
	answered := false

	if len(chain) > 0 {
		diffSummary := strings.Join(prep.diffFiles, "\n")
		userPrompt := transcriptreview.BuildReviewPrompt(prep.taskKey, prep.taskTitle, prep.taskDesc, prep.authorClaims, diffSummary, digest)

		rctx, cancel := context.WithTimeout(ctx, transcriptReviewTimeout)
		rctx = aiContext(rctx, "review")
		if len(excludeGlobs) > 0 {
			rctx = withGatewayExclude(rctx, excludeGlobs)
		}
		if gwID != 0 {
			rctx = withGatewayRouting(rctx, &gatewayRouting{
				prefix:  fmt.Sprintf("wp-transcript-%d", prep.auditID),
				weakest: reviewFloorBar,
			})
		}
		var ans transcriptreview.ReviewResult
		used, _, err := s.runChain(rctx, chain, transcriptreview.ReviewSystemPrompt, userPrompt, transcriptReviewSchema, &ans, transcriptReviewTimeout)
		cancel()
		if err != nil {
			runErr = err
			s.log.WarnContext(ctx, "cross-family transcript quality review failed", "audit", prep.auditID, "round", prep.roundID, "err", err)
		} else {
			answered = true
			servedModel = strings.TrimSpace(used.Model)
			// runChain already decoded the answer against the schema; it is
			// normalized here, not re-marshalled and parsed again (c9442).
			parsed := transcriptreview.NormalizeReview(ans)
			providerHasExclude := prep.gwExcludeID != 0 && used.ProviderID == prep.gwExcludeID
			findings, familyDegraded = filterCrossFamilyFindings(parsed.Findings, prep.authorFam, servedModel, providerHasExclude)
		}
	}

	// If provider ignored exclude and returned the author's own family (or an
	// unverified generic route), never record a clean "done" cross-family pass.
	if familyDegraded {
		hasTDD := slices.ContainsFunc(findings, func(f transcriptreview.Finding) bool { return f.Category == transcriptreview.CatTDD })
		if !hasTDD {
			if det := transcriptreview.DeterministicTDDFinding(digest.TDD); det != nil {
				findings = append(findings, *det)
			}
		}
		note := fmt.Sprintf("provider returned same-family or unverified model (%s); judgment categories dropped", cmp(servedModel, "unknown"))
		if len(findings) == 0 {
			return &transcriptReviewOutcome{
				run: AuditHelperRun{
					Check:    transcriptQualityCheckName,
					State:    "skipped",
					Error:    note,
					Model:    servedModel,
					From:     prep.fromSHA,
					To:       prep.toSHA,
					DiffType: prep.diffType,
					MS:       s.now().Sub(prep.startedAt).Milliseconds(),
				},
			}
		}
		return s.buildTranscriptOutcome(prep, digest.Text, findings, servedModel, "partial", note)
	}

	// Deterministic TDD fallback when no cross-family LLM answered.
	if !answered {
		if det := transcriptreview.DeterministicTDDFinding(digest.TDD); det != nil {
			note := "no separate-family model configured; deterministic TDD check only"
			if runErr != nil {
				note = "cross-family LLM failed (" + excerpt(runErr.Error(), 180) + "); deterministic TDD check only"
			}
			return s.buildTranscriptOutcome(prep, digest.Text, []transcriptreview.Finding{*det}, "deterministic/tdd", "partial", note)
		}
		state := "skipped"
		why := "no separate-family model configured for transcript review"
		if runErr != nil {
			state = "failed"
			why = excerpt(runErr.Error(), 300)
		}
		return &transcriptReviewOutcome{
			run: AuditHelperRun{
				Check:    transcriptQualityCheckName,
				State:    state,
				Error:    why,
				From:     prep.fromSHA,
				To:       prep.toSHA,
				DiffType: prep.diffType,
				MS:       s.now().Sub(prep.startedAt).Milliseconds(),
			},
		}
	}

	return s.buildTranscriptOutcome(prep, digest.Text, findings, servedModel, "done", "")
}

func (s *Service) buildTranscriptOutcome(prep *transcriptReviewPrep, digestText string, findings []transcriptreview.Finding, model, state, errNote string) *transcriptReviewOutcome {
	leads := make([]PanelLead, 0, len(findings))
	auditFindings := make([]CodeAuditFinding, 0, len(findings))
	isDeterministic := strings.HasPrefix(model, "deterministic/")
	for i, f := range findings {
		leadID := fmt.Sprintf("%s.%d", transcriptQualityCheckName, i+1)
		path, line := cleanAuditPath(f.Path, f.Line)
		title := fmt.Sprintf("[Transcript/%s] %s", f.Category, f.Title)
		if f.Category == transcriptreview.CatDeferredWork && f.ActionableBySonnet {
			title = fmt.Sprintf("[Transcript/deferred_work · Sonnet-actionable] %s", f.Title)
		}
		problem := f.Problem
		if f.Evidence != "" {
			label := "Reviewer-cited transcript notes (unverified excerpt):"
			if isDeterministic {
				label = "Transcript timeline:"
			} else if transcriptEvidenceGrounded(f.Evidence, digestText) {
				label = "Transcript evidence (matched in digest):"
			}
			problem += "\n\n" + label + "\n" + f.Evidence
		}
		// Never stamp Confirmed=true or Verdict=VerdictConfirmed without a
		// second-read verify pass (audit 3780.1). PanelSource still attributes
		// these findings to cross-family transcript review.
		leads = append(leads, PanelLead{
			ID:        leadID,
			Title:     excerpt(title, 200),
			Severity:  f.Severity,
			Path:      path,
			Line:      line,
			Problem:   excerpt(problem, 2000),
			Confirmed: false,
			Evidence:  excerpt(f.Evidence, 1000),
		})
		auditFindings = append(auditFindings, CodeAuditFinding{
			Title:    excerpt(title, 200),
			Path:     path,
			Line:     line,
			Severity: f.Severity,
			Problem:  excerpt(problem, 4000),
			Confirm:  excerpt(f.Confirm, 2000),
			Lead:     leadID,
		})
	}
	return &transcriptReviewOutcome{
		run: AuditHelperRun{
			Check:    transcriptQualityCheckName,
			State:    state,
			Error:    errNote,
			Leads:    leads,
			Model:    model,
			From:     prep.fromSHA,
			To:       prep.toSHA,
			DiffType: prep.diffType,
			MS:       s.now().Sub(prep.startedAt).Milliseconds(),
		},
		findings: auditFindings,
	}
}

// transcriptEvidenceGrounded checks whether a reviewer's evidence string
// contains a verbatim substring (>= 12 chars) from the digest it was given so
// unverified paraphrases are not presented as raw quotes (audit 3780.8).
func transcriptEvidenceGrounded(evidence, digestText string) bool {
	if evidence == "" || digestText == "" {
		return false
	}
	if len(evidence) >= 12 && strings.Contains(digestText, evidence) {
		return true
	}
	// Check single- or double-quoted spans inside evidence.
	for _, q := range []byte{'\'', '"'} {
		s := evidence
		for {
			start := strings.IndexByte(s, q)
			if start < 0 {
				break
			}
			s = s[start+1:]
			end := strings.IndexByte(s, q)
			if end < 0 {
				break
			}
			span := strings.TrimSpace(s[:end])
			s = s[end+1:]
			if len(span) >= 12 && strings.Contains(digestText, span) {
				return true
			}
		}
	}
	return false
}

// mergeTranscriptQualityOutcome appends the cross-family transcript review run
// and findings onto (a, found) and re-sorts found.Findings worst-first before
// found.keep(a) applies the findings guard.
func mergeTranscriptQualityOutcome(a *CodeAudit, found *auditAnswer, out *transcriptReviewOutcome) {
	if a == nil || found == nil || out == nil {
		return
	}
	a.HelperRuns = append(a.HelperRuns, out.run)
	if len(out.findings) > 0 {
		found.Findings = append(found.Findings, out.findings...)
		found.raised += len(out.findings)
		slices.SortStableFunc(found.Findings, func(x, y CodeAuditFinding) int {
			return AuditSeverityRank(x.Severity) - AuditSeverityRank(y.Severity)
		})
	}
}

func (s *Service) transcriptReviewChain(ctx context.Context, authorFam, modelOverride string) (chain []ChainModel, gwID int64, exclude []string) {
	if authorFam != "" {
		exclude = gatewayExcludeForFamilies([]string{authorFam})
	}
	overrideOK := modelOverride != "" && (authorFam == "" || modelFamilyOf(modelOverride) != authorFam)
	gwID = s.gatewayID(ctx)
	if gwID != 0 {
		hasRoutes := s.gatewayWith(ctx, GatewayRoutes) == gwID
		// On a routes-capable gateway, DefaultCrossFamilyModel ("deepseek-v4.1-flash")
		// is the routing.weakest floor (matching reviewFloorBar), while any other
		// configured model or any model on a non-routed gateway is requested directly
		// before falling back to routes/default gateway model (audit 3780.5).
		if overrideOK && (!hasRoutes || modelOverride != pipeline.DefaultCrossFamilyModel) {
			chain = append(chain, ChainModel{ProviderID: gwID, Model: modelOverride})
		}
		if hasRoutes {
			chain = append(chain,
				ChainModel{ProviderID: gwID, Model: gatewayReviewRoute},
				ChainModel{ProviderID: gwID, Model: gatewayFreeRoute},
			)
		} else {
			var gwModel string
			_ = s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, settingGatewayModel).Scan(&gwModel)
			gwModel = strings.TrimSpace(gwModel)
			if gwModel != "" && (authorFam == "" || modelFamilyOf(gwModel) != authorFam) && gwModel != modelOverride {
				chain = append(chain, ChainModel{ProviderID: gwID, Model: gwModel})
			}
		}
	}

	if reviewChain, err := s.taskChain(ctx, "review"); err == nil {
		// On non-gateway deployments, honor a configured cross-family modelOverride
		// against a direct provider before falling back to the rest of reviewChain
		// (audit 3780.9).
		if gwID == 0 && overrideOK {
			overrideFam := modelFamilyOf(modelOverride)
			var pickProv int64
			for _, cm := range reviewChain {
				if cm.CLI != "" || cm.ProviderID == 0 {
					continue
				}
				if pickProv == 0 {
					pickProv = cm.ProviderID
				}
				if overrideFam != "" && modelFamilyOf(cm.Model) == overrideFam {
					pickProv = cm.ProviderID
					break
				}
			}
			if pickProv != 0 {
				chain = append(chain, ChainModel{ProviderID: pickProv, Model: modelOverride})
			}
		}
		for _, cm := range reviewChain {
			if cm.CLI != "" || cm.ProviderID == 0 {
				continue
			}
			if gwID != 0 && cm.ProviderID == gwID {
				continue
			}
			if authorFam != "" && modelFamilyOf(cm.Model) == authorFam {
				continue
			}
			if len(chain) > 0 && chain[0].ProviderID == cm.ProviderID && chain[0].Model == cm.Model {
				continue
			}
			chain = append(chain, cm)
		}
	}
	return chain, gwID, exclude
}

// filterCrossFamilyFindings enforces WP-1936's strict separate-model-family
// invariant on reasoning/judgement categories (bullets 3, 4, 5). Returns the
// filtered findings and degraded=true when the provider returned a same-family
// or unverified generic model.
func filterCrossFamilyFindings(findings []transcriptreview.Finding, authorFam, servedModel string, providerHasExclude bool) ([]transcriptreview.Finding, bool) {
	if authorFam == "" {
		return nil, true
	}
	servedFam := modelFamilyOf(servedModel)
	sameFamily := servedFam != "" && servedFam == authorFam
	unverifiedGeneric := servedFam == "" && !providerHasExclude && (servedModel == gatewayReviewRoute || servedModel == gatewayFreeRoute || servedModel == "")
	if !sameFamily && !unverifiedGeneric {
		return findings, false
	}
	out := make([]transcriptreview.Finding, 0, len(findings))
	for _, f := range findings {
		if transcriptreview.IsJudgmentCategory(f.Category) {
			continue
		}
		out = append(out, f)
	}
	return out, true
}

func (s *Service) roundByID(ctx context.Context, roundID int64) (*roundRow, error) {
	r := &roundRow{}
	err := s.db.R.QueryRowContext(ctx, `SELECT w.id, coalesce(w.issue_id, 0), coalesce(w.project_id, 0), w.state, w.read_state, w.created_at, w.started_at, w.ended_at, w.session_id, w.run_id, w.body, w.prompt, coalesce(`+roundBranchSQL("w")+`, '')
		FROM work_log w WHERE w.id = ? AND w.kind = 'review'`, roundID).
		Scan(&r.id, &r.issueID, &r.projectID, &r.state, &r.readState, &r.createdAt, &r.startedAt, &r.ended, &r.sessionID, &r.runID, &r.body, &r.prompt, &r.branch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func (s *Service) roundTaskInfo(ctx context.Context, issueID int64) (key, title, desc string) {
	if issueID <= 0 {
		return "", "", ""
	}
	_ = s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, i.title, i.description FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, issueID).
		Scan(&key, &title, &desc)
	return key, title, desc
}
