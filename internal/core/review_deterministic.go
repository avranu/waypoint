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

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// PreflightShipInput is what wp ship sends BEFORE git push so deterministic
// pre-ship gates (secrets, diff hygiene, UI screenshots, targeted tests, test
// coverage delta) can block before anything reaches the remote forge (WP-2069).
type PreflightShipInput struct {
	Project string       `json:"project"`
	Repo    string       `json:"repo"`
	Head    string       `json:"head"`
	Base    string       `json:"base"`
	Issue   string       `json:"issue"`
	For     string       `json:"for"`
	HeadSHA string       `json:"head_sha"`
	Change  *ChangeFacts `json:"change"`
}

// ShipBaseSyncInput is what wp ship sends before mutating HEAD to check
// whether the branch has an existing PR base or an active/completed pre-PR
// review round that locks headSHA.
type ShipBaseSyncInput struct {
	Project string `json:"project"`
	Repo    string `json:"repo"`
	Head    string `json:"head"`
	HeadSHA string `json:"head_sha"`
}

// ShipBaseSyncInfo reports server-side base-sync eligibility for wp ship.
type ShipBaseSyncInfo struct {
	ExistingBase string `json:"existing_base,omitempty"`
	SkipBaseSync bool   `json:"skip_base_sync,omitempty"`
}

// ShipBaseSync resolves whether wp ship may auto-merge base into headSHA and
// which base branch an existing open PR for head already targets, without
// evaluating quality gates (which run after any clean base merge).
func (s *Service) ShipBaseSync(ctx context.Context, actor *Actor, in ShipBaseSyncInput) (*ShipBaseSyncInfo, error) {
	_, repo, forgeID, err := s.resolveShipPreflightRepo(ctx, actor, in.Project, in.Repo)
	if err != nil {
		return nil, err
	}
	return s.shipBaseSyncInfo(ctx, forgeID, repo, in.Head, in.HeadSHA), nil
}

func (s *Service) resolveShipPreflightRepo(ctx context.Context, actor *Actor, projectRef, rawRepo string) (*Project, string, int64, error) {
	if actor == nil || actor.User == nil {
		return nil, "", 0, ErrUnauthorized
	}
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, "", 0, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return nil, "", 0, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, "", 0, err
	}
	repo := strings.TrimSpace(rawRepo)
	repos, err := s.ListProjectRepos(ctx, actor, p.Key)
	if err != nil {
		return nil, "", 0, err
	}
	var forgeID int64
	if repo == "" {
		if len(repos) == 1 {
			repo = repos[0].Repo
			forgeID = repos[0].ForgeID
		}
	} else {
		matched := ""
		for _, r := range repos {
			if strings.EqualFold(r.Repo, repo) {
				matched = r.Repo
				forgeID = r.ForgeID
				break
			}
		}
		repo = matched
	}
	return p, repo, forgeID, nil
}

func (s *Service) shipBaseSyncInfo(ctx context.Context, forgeID int64, repo, head, headSHA string) *ShipBaseSyncInfo {
	info := &ShipBaseSyncInfo{}
	headBranch := strings.TrimSpace(head)
	if repo == "" || headBranch == "" {
		return info
	}
	if forgeID > 0 {
		var existingBase string
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT base_ref FROM pull_requests
			WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open','draft')
			  AND (head_repo = '' OR head_repo = repo COLLATE NOCASE)
			ORDER BY id DESC LIMIT 1`, forgeID, repo, headBranch).Scan(&existingBase); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) && readFault(qerr) {
			s.log.WarnContext(ctx, "read existing pull request base for preflight", "repo", repo, "head", headBranch, "err", qerr)
		}
		info.ExistingBase = strings.TrimSpace(existingBase)
	}
	info.SkipBaseSync = s.reviewLocksHeadForBaseSync(ctx, repo, headBranch, headSHA)
	return info
}

// PreflightShip runs the resolved 3-tier deterministic pre-ship gates without
// recording check_runs (OpenPullRequest records the authoritative run).
func (s *Service) PreflightShip(ctx context.Context, actor *Actor, in PreflightShipInput) (*pipeline.DeterministicReport, error) {
	p, repo, forgeID, err := s.resolveShipPreflightRepo(ctx, actor, in.Project, in.Repo)
	if err != nil {
		return nil, err
	}
	rep, err := s.evalShipDeterministic(ctx, actor, p.ID, repo, cmp(in.For, in.Issue), in.Head, in.HeadSHA, in.Change, false)
	if err != nil {
		return nil, err
	}
	if rep != nil {
		syncInfo := s.shipBaseSyncInfo(ctx, forgeID, repo, in.Head, in.HeadSHA)
		rep.ExistingBase = syncInfo.ExistingBase
		rep.SkipBaseSync = syncInfo.SkipBaseSync
	}
	return rep, nil
}

// reviewLocksHeadForBaseSync reports whether repo/branch has a non-closed
// pre-PR review round that owns or has already reviewed headSHA (or is still
// pending/running on this branch), so wp ship / wp pr open must not auto-merge
// base and move the reviewed head before posting OpenPullRequest.
func (s *Service) reviewLocksHeadForBaseSync(ctx context.Context, repo, branch, headSHA string) bool {
	if repo == "" || branch == "" {
		return false
	}
	headSHA = strings.TrimSpace(headSHA)
	var found int
	err := s.db.R.QueryRowContext(ctx, `SELECT 1 FROM work_log w
		WHERE w.kind = 'review'
		  AND w.state IN ('pending', 'running', 'done')
		  AND w.before_pr != ''
		  AND json_valid(w.before_pr)
		  AND json_extract(w.before_pr, '$.repo') = ? COLLATE NOCASE
		  AND `+roundBranchSQL("w")+` = ?
		  AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
		  AND coalesce(json_extract(w.before_pr, '$.quota_deferred'), 0) = 0
		  AND NOT EXISTS (
		      SELECT 1 FROM pull_requests p
		      WHERE p.repo = json_extract(w.before_pr, '$.repo') COLLATE NOCASE
		        AND p.head_ref = ?
		        AND p.state IN ('merged', 'closed')
		        AND p.updated_at >= w.created_at
		  )
		  AND (
		      (w.state IN ('pending', 'running') AND (? = '' OR coalesce(json_extract(w.before_pr, '$.head_sha'), '') = '' OR lower(json_extract(w.before_pr, '$.head_sha')) = lower(?)))
		      OR (? != '' AND (
		          lower(coalesce(json_extract(w.before_pr, '$.head_sha'), '')) = lower(?)
		          OR lower(coalesce(json_extract(w.before_pr, '$.decided_head_sha'), '')) = lower(?)
		          OR EXISTS (SELECT 1 FROM code_audits a WHERE `+reviewRoundKeyMatchSQL+` AND a.to_sha != '' AND lower(a.to_sha) = lower(?))
		      ))
		  )
		LIMIT 1`,
		repo, branch, branch, headSHA, headSHA, headSHA, headSHA, headSHA, headSHA).Scan(&found)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && readFault(err) {
			s.log.WarnContext(ctx, "read active review round for preflight", "repo", repo, "head", branch, "err", err)
			return true
		}
		return false
	}
	return found == 1
}

// evalShipDeterministic evaluates all configured deterministic pre-ship gates
// for a ship or PR open. When record is true, it records server-derived
// quality_check_runs rows for each non-skipped check.
func (s *Service) evalShipDeterministic(ctx context.Context, actor *Actor, projectID int64, repo, issueRef, branch, headSHA string, change *ChangeFacts, record bool) (*pipeline.DeterministicReport, error) {
	cfg := pipeline.SystemDefaults()
	if s.pipelines != nil && projectID > 0 {
		resolved, err := s.pipelines.Resolve(ctx, actor.ID(), projectID, repo)
		if err != nil {
			return nil, fmt.Errorf("resolve quality pipeline for pre-ship gates: %w", err)
		}
		cfg = resolved.Effective
	}

	detIn := pipeline.DeterministicInput{}
	if change != nil {
		detIn.Numstat = change.Numstat
		detIn.Diff = change.Diff
		detIn.Clipped = change.Clipped
	}

	var issueID int64
	issueRef = strings.TrimSpace(issueRef)
	if issueRef != "" {
		if iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueRef, RoleViewer, false); err == nil && iss != nil {
			issueID = iss.ID
			detIn.HasLinkedIssue = true
			detIn.IssueKey = iss.Key
			detIn.IssueCreatedAt = iss.CreatedAt
		}
	}

	// For held PR opens (byWaypoint) or ships without inline ChangeFacts, fall
	// back to the branch's latest stored review_triage paths (never crossing
	// branches) so UI/coverage/test checks still evaluate accurately.
	if change == nil && issueID > 0 && strings.TrimSpace(branch) != "" {
		if paths, domains := s.latestBranchDiffMetadata(ctx, issueID, repo, branch); len(paths) > 0 || len(domains) > 0 {
			detIn.Paths = paths
			detIn.Domains = domains
		}
	}

	if issueID > 0 {
		detIn.WorkStartedAt = s.issueWorkStart(ctx, issueID)
		shots, err := s.issueImageAttachments(ctx, issueID)
		if err != nil {
			return nil, fmt.Errorf("read issue image attachments for pre-ship gate: %w", err)
		}
		detIn.Screenshots = shots
	}

	// An automation names the commit it checks: without one, another commit's
	// evidence mustn't stand in for it (audit 2467.9).
	evidenceIssue := issueID
	if actor.Automation != nil {
		evidenceIssue = 0
	}
	ev, err := s.shipTestEvidenceSnapshot(ctx, projectID, repo, headSHA, evidenceIssue)
	if err != nil {
		return nil, fmt.Errorf("read test evidence for pre-ship gate: %w", err)
	}
	detIn.TestEvidence = ev
	if actor.Automation == nil && actor.RunnerJob == 0 && actor.Scope == nil {
		detIn.TranscriptTDD = s.shipTranscriptTDDSnapshot(ctx, actor, issueID)
	}

	rep := pipeline.EvalDeterministic(cfg, detIn)

	if record && s.pipelines != nil && projectID > 0 {
		now := s.now().UTC()
		var iid *int64
		if issueID > 0 {
			v := issueID
			iid = &v
		}
		recs := make([]pipeline.CheckRunRecord, 0, len(rep.Results))
		for _, r := range rep.Results {
			// A transcript TDD skip is kept (why the gate could not judge
			// the run is worth seeing) unless the check is off, which is no
			// skip of a run (audit 4091.15, PR #756 c9689).
			if r.Verdict == pipeline.VerdictSkipped && (r.Check != "tdd_transcript" || r.Mode == pipeline.ModeOff) {
				continue
			}
			recs = append(recs, pipeline.CheckRunRecord{
				ProjectID:     projectID,
				Repo:          repo,
				IssueID:       iid,
				Phase:         pipeline.PhasePreShip,
				Category:      pipeline.CategoryDeterministic,
				CheckName:     r.Check,
				DiffType:      rep.Profile.DiffType,
				Verdict:       r.Verdict,
				FindingsCount: len(r.Findings),
				DurationMS:    r.DurationMS,
				Summary:       r.Summary,
				CreatedAt:     now,
			})
		}
		if err := s.pipelines.RecordCheckRuns(ctx, actor, recs); err != nil {
			s.log.WarnContext(ctx, "record deterministic pre-ship check runs", "project", projectID, "err", err)
		}
	}

	return &rep, nil
}

func (s *Service) issueWorkStart(ctx context.Context, issueID int64) time.Time {
	var startedMS sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT min(started_at) FROM agent_runs WHERE issue_id = ?`, issueID).Scan(&startedMS); err == nil && startedMS.Valid && startedMS.Int64 > 0 {
		return time.UnixMilli(startedMS.Int64).UTC()
	}
	return time.Time{}
}

func (s *Service) issueImageAttachments(ctx context.Context, issueID int64) ([]pipeline.ScreenshotInfo, error) {
	rows, err := s.db.R.QueryContext(ctx,
		`SELECT id, name, content_type, review, agent, created_at FROM attachments WHERE issue_id = ? AND lower(content_type) LIKE 'image/%' ORDER BY id ASC`,
		issueID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []pipeline.ScreenshotInfo
	for rows.Next() {
		var si pipeline.ScreenshotInfo
		var rev int
		var createdMS int64
		if err := rows.Scan(&si.ID, &si.Name, &si.ContentType, &rev, &si.Agent, &createdMS); err != nil {
			return nil, err
		}
		si.Review = rev != 0
		if createdMS > 0 {
			si.CreatedAt = time.UnixMilli(createdMS).UTC()
		}
		out = append(out, si)
	}
	return out, rows.Err()
}

func (s *Service) shipTestEvidenceSnapshot(ctx context.Context, projectID int64, repo, headSHA string, issueID int64) (*pipeline.TestEvidenceSnapshot, error) {
	var outcome, line, runsJSON string
	var err error
	normRepo := strings.TrimSpace(repo)
	headSHA = strings.TrimSpace(headSHA)
	if projectID > 0 && normRepo != "" && headSHA != "" {
		err = s.db.R.QueryRowContext(ctx,
			`SELECT outcome, line, runs FROM test_evidence WHERE project_id = ? AND repo = ? COLLATE NOCASE AND sha = ? ORDER BY updated_at DESC LIMIT 1`,
			projectID, normRepo, headSHA).Scan(&outcome, &line, &runsJSON)
	} else {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) && projectID > 0 && issueID > 0 && headSHA == "" {
		// Fallback only when no headSHA was provided (e.g. held replay without SHA).
		err = s.db.R.QueryRowContext(ctx,
			`SELECT outcome, line, runs FROM test_evidence WHERE project_id = ? AND issue_id = ? ORDER BY updated_at DESC LIMIT 1`,
			projectID, issueID).Scan(&outcome, &line, &runsJSON)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	snap := &pipeline.TestEvidenceSnapshot{
		Outcome:     outcome,
		Line:        line,
		HasRunOnSHA: outcome != "" && outcome != EvidenceNone,
	}
	var runs []TestRun
	if runsJSON != "" && json.Unmarshal([]byte(runsJSON), &runs) == nil {
		for _, r := range runs {
			snap.Passed += r.Passed
			snap.Failed += r.Failed
			snap.Skipped += r.Skipped
			snap.Units += r.Units
			if r.Command != "" && !slices.Contains(snap.Commands, r.Command) {
				snap.Commands = append(snap.Commands, r.Command)
			}
			for _, p := range r.Packages {
				if p != "" && !slices.Contains(snap.Packages, p) {
					snap.Packages = append(snap.Packages, p)
				}
			}
		}
	}
	return snap, nil
}

// latestBranchDiffMetadata reads the latest recorded diff paths and domains for
// (issueID, repo, branch) strictly matching branch (never falling back across
// branches). It checks work_log.before_pr first (which captures round 2+
// updates from reviewAgain) and falls back to review_triage for that branch.
func (s *Service) latestBranchDiffMetadata(ctx context.Context, issueID int64, repo, branch string) (paths, domains []string) {
	branch = strings.TrimSpace(branch)
	repo = strings.TrimSpace(repo)
	if issueID <= 0 || branch == "" {
		return nil, nil
	}
	if rows, err := s.db.R.QueryContext(ctx,
		`SELECT before_pr FROM work_log WHERE kind = 'review' AND issue_id = ? AND before_pr != '' ORDER BY id DESC LIMIT 10`,
		issueID); err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			if rows.Scan(&raw) != nil || raw == "" {
				continue
			}
			var bp beforePR
			if json.Unmarshal([]byte(raw), &bp) != nil {
				continue
			}
			if bp.Branch != branch {
				continue
			}
			if repo != "" && bp.Repo != "" && !strings.EqualFold(bp.Repo, repo) {
				continue
			}
			if len(bp.Paths) > 0 || len(bp.Domains) > 0 {
				return bp.Paths, bp.Domains
			}
		}
	}
	var raw string
	var err error
	if repo != "" {
		err = s.db.R.QueryRowContext(ctx,
			`SELECT features FROM review_triage WHERE issue_id = ? AND head = ? AND (repo = '' OR repo = ? COLLATE NOCASE) ORDER BY id DESC LIMIT 1`,
			issueID, branch, repo).Scan(&raw)
	} else {
		err = s.db.R.QueryRowContext(ctx,
			`SELECT features FROM review_triage WHERE issue_id = ? AND head = ? ORDER BY id DESC LIMIT 1`,
			issueID, branch).Scan(&raw)
	}
	if err != nil || raw == "" {
		return nil, nil
	}
	var f TriageFeatures
	if json.Unmarshal([]byte(raw), &f) != nil {
		return nil, nil
	}
	return f.Paths, f.Domains
}
