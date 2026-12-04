package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// safeGitRef reports whether ref is a safe branch name (no leading dash, no
// "..", no control/whitespace/shell metacharacters) so RecommendedBase can
// safely be passed to git rev-parse / worktree add.
func safeGitRef(ref string) bool {
	if ref == "" || len(ref) > 255 || strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return false
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.Contains(ref, "//") {
		return false
	}
	for _, r := range ref {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\\"", r) {
			return false
		}
	}
	return true
}

// GetPreTaskPlan computes the pre-task execution plan for an issue: resolved
// 3-tier pre-task blocks (with server-side C2 trust evaluation for custom
// commands), recommended stackable open PR base branch, prep freshness, and
// actionable baseline notes (WP-2075).
func (s *Service) GetPreTaskPlan(ctx context.Context, actor *Actor, projectKey, issueKey, repo string) (*PipelinePreTaskPlan, error) {
	return s.GetPreTaskPlanWithHost(ctx, actor, projectKey, issueKey, repo, "")
}

// GetPreTaskPlanWithHost is GetPreTaskPlan additionally matching remoteHost
// (from the runner's local remote.origin.url) against the attached forge's
// base_url host so same-named repos on different forges cannot cross-authorize
// custom pre-task commands (audit 2530.2).
func (s *Service) GetPreTaskPlanWithHost(ctx context.Context, actor *Actor, projectKey, issueKey, repo, remoteHost string) (*PipelinePreTaskPlan, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	p, err := s.projectByKey(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	// Use getIssueFor so draft issues remain hidden from agents and automations
	// identically to every other issue read endpoint (audit 2541.8).
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleViewer, true)
	if err != nil {
		return nil, err
	}
	if iss.ProjectID != p.ID {
		return nil, ErrNotFound
	}

	normRepo := pipeline.NormalizeRepo(repo)
	resolved, err := s.pipelines.Resolve(ctx, actor.ID(), p.ID, normRepo)
	if err != nil {
		return nil, err
	}

	// Evaluate C2 trust on every custom_command block:
	// 1) Calling actor must hold RoleEditor or higher (never a demoted viewer).
	// 2) The per-command AuthorID who saved the custom command must be recorded
	//    and STILL be an active (non-disabled) owner of this project or site admin
	//    (never falling back to scope-level updated_by; audit 2455.10, 2472.3).
	callerCanExec := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor) == nil
	authorCache := map[int64]struct {
		ok       bool
		username string
	}{}
	checkOwner := func(uid int64) (bool, string, error) {
		if uid <= 0 {
			return false, "", nil
		}
		if c, ok := authorCache[uid]; ok {
			return c.ok, c.username, nil
		}
		var username string
		var isAdmin, disabled int
		err := s.db.R.QueryRowContext(ctx,
			`SELECT username, is_admin, disabled FROM users WHERE id = ?`, uid).Scan(&username, &isAdmin, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			authorCache[uid] = struct {
				ok       bool
				username string
			}{}
			return false, "", nil
		}
		if err != nil {
			return false, "", err
		}
		if disabled != 0 {
			authorCache[uid] = struct {
				ok       bool
				username string
			}{ok: false, username: username}
			return false, username, nil
		}
		ok := isAdmin != 0
		if !ok {
			var role string
			merr := s.db.R.QueryRowContext(ctx,
				`SELECT role FROM project_members WHERE project_id = ? AND user_id = ?`, p.ID, uid).Scan(&role)
			if merr != nil && !errors.Is(merr, sql.ErrNoRows) {
				return false, username, merr
			}
			ok = role == "owner"
		}
		authorCache[uid] = struct {
			ok       bool
			username string
		}{ok: ok, username: username}
		return ok, username, nil
	}

	// Check whether caller-supplied repo (and optional remoteHost) is attached
	// to this project (audit 2481.1, 2516.5, 2530.2, 2541.5, 2549.1, 2549.2):
	//  1. (p.ID, normRepo) must exist in project_repos.
	//  2. When normHost is provided:
	//     - If normHost matches an attached forge's base_url host (or *.host): attached.
	//     - If normHost matches a DIFFERENT forge's base_url host (or *.host): refused.
	//     - Otherwise (sibling SSH domain, IP base_url, or bare SSH alias): attached
	//       ONLY when normRepo is unambiguously attached to a single forge across
	//       Waypoint; when 2+ distinct forges carry normRepo, fail closed unless
	//       normHost explicitly matches this project's attached forge.
	normHost := strings.ToLower(strings.TrimSpace(remoteHost))
	repoAttached := false
	if normRepo != "" {
		attachedForgeIDs := map[int64]bool{}
		hostMatchesAttached := false
		rows, rerr := s.db.R.QueryContext(ctx,
			`SELECT prp.forge_id, coalesce(f.base_url, '') FROM project_repos prp
			LEFT JOIN forges f ON f.id = prp.forge_id
			WHERE prp.project_id = ? AND prp.repo = ? COLLATE NOCASE`,
			p.ID, normRepo)
		if rerr == nil {
			for rows.Next() {
				var fid int64
				var baseURL string
				if rows.Scan(&fid, &baseURL) != nil {
					continue
				}
				attachedForgeIDs[fid] = true
				if normHost == "" {
					hostMatchesAttached = true
					continue
				}
				if forgeHostMatches(baseURL, normHost) {
					hostMatchesAttached = true
				}
			}
			_ = rows.Close()
		}
		switch {
		case len(attachedForgeIDs) == 0:
			repoAttached = false
		case hostMatchesAttached:
			repoAttached = true
		default:
			// Check whether normHost matches a different configured forge, or
			// whether normRepo is attached on multiple distinct forges.
			matchesOtherForge := false
			frows, ferr := s.db.R.QueryContext(ctx, `SELECT id, coalesce(base_url, '') FROM forges`)
			if ferr == nil {
				for frows.Next() {
					var fid int64
					var baseURL string
					if frows.Scan(&fid, &baseURL) != nil {
						continue
					}
					if !attachedForgeIDs[fid] && forgeHostMatches(baseURL, normHost) {
						matchesOtherForge = true
						break
					}
				}
				_ = frows.Close()
			}
			if !matchesOtherForge {
				var distinctForges int
				if qerr := s.db.R.QueryRowContext(ctx,
					`SELECT count(DISTINCT forge_id) FROM project_repos WHERE repo = ? COLLATE NOCASE`,
					normRepo).Scan(&distinctForges); qerr == nil && distinctForges == 1 {
					repoAttached = true
				}
			}
		}
	}

	blocks := make([]PipelinePreTaskBlock, len(resolved.Effective.PreTask))
	copy(blocks, resolved.Effective.PreTask)
	for i := range blocks {
		if blocks[i].Kind != pipeline.PreTaskCustomCommand {
			continue
		}
		blocks[i].Phase = blocks[i].EffectivePhase()
		// Always compute the SHA-256 directly from Command (audit 2455.1).
		blocks[i].CommandSHA256 = pipeline.CommandDigest(blocks[i].Command)
		// Require explicit per-command AuthorID; never fall back to scope-level
		// updated_by so legacy or unattributed commands cannot be re-authorized
		// by an unrelated scope save (audit 2455.10, 2472.3).
		ownerOK, username, err := checkOwner(blocks[i].AuthorID)
		if err != nil {
			return nil, err
		}
		blocks[i].ConfiguredBy = username
		switch {
		case !callerCanExec:
			blocks[i].Authorized = false
			blocks[i].TrustStatus = pipeline.TrustViewerNotAllowed
			blocks[i].TrustReason = "calling member does not have editor/owner permission on this project"
		case normRepo != "" && !repoAttached:
			blocks[i].Authorized = false
			blocks[i].TrustStatus = pipeline.TrustRepoNotAttached
			blocks[i].TrustReason = fmt.Sprintf("repository %q is not attached to project %s", normRepo, p.Key)
		case blocks[i].AuthorID <= 0:
			blocks[i].Authorized = false
			blocks[i].TrustStatus = pipeline.TrustRevokedAuthor
			blocks[i].TrustReason = "custom pre-task command has no recorded author: an active project owner must change it, or save it disabled and then enabled again"
		case !ownerOK:
			blocks[i].Authorized = false
			blocks[i].TrustStatus = pipeline.TrustRevokedAuthor
			if username != "" {
				blocks[i].TrustReason = fmt.Sprintf("configured by %s, who is no longer an active project owner", username)
			} else {
				blocks[i].TrustReason = "configured by a deleted or unknown user"
			}
		default:
			blocks[i].Authorized = true
			blocks[i].TrustStatus = pipeline.TrustOwnerAuthorized
		}
	}

	// Only a caller who may run a custom command reads its text (audit 2557.1).
	if !callerCanExec {
		for i := range blocks {
			blocks[i].Command = ""
		}
	}

	plan := &PipelinePreTaskPlan{
		ProjectKey:    p.Key,
		IssueKey:      iss.Key,
		Repo:          normRepo,
		Blocks:        blocks,
		BaselineNotes: []string{},
	}

	// 1. Stack-base detection: only query when stack_base_detect is enabled (2455.7).
	// Restrict to same-project related issues, attached project repos (2481.1),
	// explicit (non-inferred) follows relations (2481.3), same-repo non-fork PRs
	// (2455.13), and forge-matched links via linkedPR (2481.11).
	stackEnabled := false
	for _, b := range blocks {
		if b.ID == pipeline.PreTaskStackBase {
			stackEnabled = b.Enabled
			break
		}
	}
	if stackEnabled && (normRepo == "" || repoAttached) {
		var stackBranch, stackTitle, stackReason string
		var stackNum int
		q := `SELECT pr.head_ref, pr.number, pr.title, rel.kind
		FROM (
			SELECT source_id AS target_id, 'blocked_by' AS kind FROM issue_relations WHERE target_id = ? AND kind = 'blocks'
			UNION ALL
			SELECT target_id AS target_id, 'follows' AS kind FROM issue_relations
				WHERE source_id = ? AND kind = 'follows'
				AND coalesce(basis, '') != 'inferred'
				AND coalesce(found, '') NOT IN ('session', 'files')
			UNION ALL
			SELECT parent_id AS target_id, 'parent' AS kind FROM issues WHERE id = ? AND parent_id IS NOT NULL
		) rel
		JOIN issues rel_iss ON rel_iss.id = rel.target_id AND rel_iss.project_id = ?
		JOIN external_links el ON el.issue_id = rel.target_id AND el.kind = 'pull'
		JOIN pull_requests pr ON (pr.url = el.url OR (pr.repo = el.repo COLLATE NOCASE AND pr.number = el.number
			AND el.provider = (SELECT kind FROM forges WHERE id = pr.forge_id)
			AND el.url LIKE (SELECT rtrim(base_url, '/') || '/%' FROM forges WHERE id = pr.forge_id)))
			AND pr.state IN ('open', 'draft')
			AND pr.head_ref != ''
			AND pr.head_repo = pr.repo COLLATE NOCASE
		WHERE EXISTS (SELECT 1 FROM project_repos prp WHERE prp.project_id = ? AND prp.repo = pr.repo COLLATE NOCASE)
			AND (? = '' OR pr.repo = ? COLLATE NOCASE)
		ORDER BY CASE rel.kind WHEN 'blocked_by' THEN 0 WHEN 'parent' THEN 1 ELSE 2 END, pr.updated_at DESC
		LIMIT 1`
		row := s.db.R.QueryRowContext(ctx, q, iss.ID, iss.ID, iss.ID, p.ID, p.ID, normRepo, normRepo)
		if err := row.Scan(&stackBranch, &stackNum, &stackTitle, &stackReason); err == nil && safeGitRef(stackBranch) {
			plan.RecommendedBase = stackBranch
			plan.StackPRNumber = stackNum
			plan.StackPRTitle = stackTitle
			plan.StackReason = fmt.Sprintf("open %s PR #%d (%s)", stackReason, stackNum, stackTitle)
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "pre-task plan: stack base lookup failed", "issue", iss.Key, "err", err)
		}
	}

	// 2. Prep freshness check (respecting project Settings.AutoPrep; audit 2481.8).
	staleHours := pipeline.DefaultPrepStaleHours
	prepRefreshEnabled := true
	for _, b := range blocks {
		if b.ID == pipeline.PreTaskPrepRefresh {
			prepRefreshEnabled = b.Enabled
			if b.StaleHours > 0 {
				staleHours = b.StaleHours
			}
		}
	}
	var prepState, prepHash, prepNotesJSON string
	var prepUpdated int64
	var prepHeldOut bool
	err = s.db.R.QueryRowContext(ctx,
		`SELECT state, text_hash, updated_at, coalesce(notes, ''), held_out FROM task_preps WHERE issue_id = ?`,
		iss.ID).Scan(&prepState, &prepHash, &prepUpdated, &prepNotesJSON, &prepHeldOut)
	if !p.Settings.AutoPrep {
		plan.PrepReason = "automatic prep is disabled for this project"
	} else if errors.Is(err, sql.ErrNoRows) {
		plan.PrepMissing = true
		plan.PrepReason = "no task prep recorded yet"
	} else if err != nil {
		s.log.WarnContext(ctx, "pre-task plan: read task_preps", "issue", iss.Key, "err", err)
	} else {
		_, _, _, curHash, perr := s.prepText(ctx, iss.ID)
		if perr != nil {
			s.log.WarnContext(ctx, "pre-task plan: read prep text", "issue", iss.Key, "err", perr)
		}
		age := s.now().Sub(msTime(prepUpdated))
		textChanged := curHash != "" && prepHash != "" && curHash != prepHash
		switch {
		case prepWaitsOut(prepState, age) && !textChanged:
			// Already being prepared, or failed lately, on the task as it
			// reads now: redoing it would only queue the same work again
			// (audit 2540.52).
			if prepState == "pending" {
				plan.PrepReason = fmt.Sprintf("a prep refresh is already pending (queued %s ago)", age.Round(time.Minute))
			} else {
				plan.PrepReason = fmt.Sprintf("the last prep failed %s ago; it is retried %s after a failure", age.Round(time.Minute), prepRetryFailed)
			}
		case textChanged:
			plan.PrepStale = true
			plan.PrepReason = "task text or comments changed since prep ran"
		case prepState != "ready":
			plan.PrepStale = true
			plan.PrepReason = "task prep state is " + prepState
		case age > time.Duration(staleHours)*time.Hour:
			plan.PrepStale = true
			plan.PrepReason = fmt.Sprintf("task prep is %dh old (limit %dh)", int(age.Hours()), staleHours)
		}
	}
	if p.Settings.AutoPrep && (plan.PrepMissing || plan.PrepStale) && !prepRefreshEnabled {
		plan.BaselineNotes = append(plan.BaselineNotes,
			fmt.Sprintf("Task prep is stale/missing (%s) and automatic prep_refresh is disabled.", plan.PrepReason))
	}

	// Only surface prepped-file hints in BaselineNotes once the task has an
	// assigned non-'none' prep arm (and is not held out), so we never leak
	// prep picks before the comparison arm is drawn or to 'none'-arm tasks
	// (audit 2481.7, 2503.2, 2541.6).
	hidePrepNotes := true
	if !prepHeldOut {
		var arm string
		if aerr := s.db.R.QueryRowContext(ctx,
			`SELECT arm FROM prep_assignments WHERE issue_id = ?`, iss.ID).Scan(&arm); aerr == nil && arm != "" && arm != prepArmNone {
			hidePrepNotes = false
		}
	}

	// 3. Baseline notes from escape ledger + prepped hotspot files.
	var recentEscapes int
	since30 := s.now().Add(-30 * 24 * time.Hour).UnixMilli()
	if err := s.db.R.QueryRowContext(ctx,
		`SELECT count(*) FROM escapes WHERE project_id = ? AND created_at >= ?`,
		p.ID, since30).Scan(&recentEscapes); err == nil && recentEscapes > 0 {
		plan.BaselineNotes = append(plan.BaselineNotes,
			fmt.Sprintf("Project has %d recorded escape(s) in the last 30 days; check `wp code risk` before editing hotspots.", recentEscapes))
	}
	if prepNotesJSON != "" && !hidePrepNotes && (normRepo == "" || repoAttached) {
		var notes struct {
			Files []struct {
				Path string `json:"path"`
			} `json:"files"`
		}
		if json.Unmarshal([]byte(prepNotesJSON), &notes) == nil && len(notes.Files) > 0 {
			var hotspots []string
			for _, f := range notes.Files {
				if f.Path == "" {
					continue
				}
				var hits int
				// Scope hotspot fix counts strictly to this project's attached
				// repositories so unattached/other-project repos never leak (2455.14, 2481.1).
				var qerr error
				if normRepo != "" {
					qerr = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM fix_trace_files ftf
						JOIN pull_requests pr ON pr.id = ftf.pr_id
						WHERE ftf.path = ? AND pr.repo = ? COLLATE NOCASE`, f.Path, normRepo).Scan(&hits)
				} else {
					qerr = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM fix_trace_files ftf
						JOIN pull_requests pr ON pr.id = ftf.pr_id
						WHERE ftf.path = ? AND pr.repo COLLATE NOCASE IN (SELECT repo FROM project_repos WHERE project_id = ?)`, f.Path, p.ID).Scan(&hits)
				}
				if qerr == nil && hits > 0 {
					hotspots = append(hotspots, fmt.Sprintf("%s (%d past fix%s)", f.Path, hits, pluralES(hits)))
					if len(hotspots) >= 4 {
						break
					}
				}
			}
			if len(hotspots) > 0 {
				plan.BaselineNotes = append(plan.BaselineNotes,
					"Prepped escape-prone files: "+strings.Join(hotspots, ", ")+".")
			}
		}
	}

	return plan, nil
}

func forgeHostMatches(baseURL, normHost string) bool {
	if normHost == "" {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	fhost := strings.ToLower(u.Hostname())
	return fhost != "" && (fhost == normHost || strings.HasSuffix(normHost, "."+fhost))
}

func pluralES(n int) string {
	if n == 1 {
		return ""
	}
	return "es"
}

// RecordPreTaskRun persists one pre-task step execution in quality_check_runs
// and emits an audit event in events (WP-2075, C2). Requires RoleEditor on the
// project (viewers cannot forge or record runs) and verifies the issue belongs
// to the project and block_id exists in the resolved pipeline.
func (s *Service) RecordPreTaskRun(ctx context.Context, actor *Actor, projectKey, issueKey string, in RecordPreTaskRunInput) error {
	if actor == nil || actor.User == nil {
		return ErrUnauthorized
	}
	p, err := s.projectByKey(ctx, projectKey)
	if err != nil {
		return err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return err
	}
	// Use getIssueFor so agents and automations cannot record runs/events on
	// draft issues they are not allowed to see (audit 2541.8).
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleEditor, false)
	if err != nil {
		return err
	}
	if iss.ProjectID != p.ID {
		return ErrNotFound
	}

	blockID := strings.TrimSpace(in.BlockID)
	if blockID == "" {
		return invalid("block_id is required")
	}
	verdict := strings.TrimSpace(in.Verdict)
	if !pipeline.ValidPreTaskVerdict(verdict) {
		return invalid("invalid verdict %q", in.Verdict)
	}
	if in.DurationMS < 0 {
		return invalid("duration_ms cannot be negative")
	}

	normRepo := pipeline.NormalizeRepo(in.Repo)
	resolved, err := s.pipelines.Resolve(ctx, actor.ID(), p.ID, normRepo)
	if err != nil {
		return err
	}
	var matched *PipelinePreTaskBlock
	for i := range resolved.Effective.PreTask {
		if resolved.Effective.PreTask[i].ID == blockID {
			b := resolved.Effective.PreTask[i]
			matched = &b
			break
		}
	}
	if matched == nil && !pipeline.IsBuiltInPreTask(blockID) {
		return invalid("unknown pre-task block %q for project %s", blockID, p.Key)
	}

	category := pipeline.CategoryPreTask
	eventKind := "pipeline.pretask.ran"
	if matched != nil && matched.Kind == pipeline.PreTaskCustomCommand {
		category = pipeline.CategoryPreTaskCustom
		eventKind = "pipeline.pretask.custom_command"
	}
	phase := strings.TrimSpace(in.Phase)
	if phase == "" && matched != nil {
		phase = matched.EffectivePhase()
	}
	summary := kernel.TruncateBytes(strings.TrimSpace(in.Summary), 500)
	iid := iss.ID

	return s.write(ctx, actor, func(t *tx) error {
		if err := s.pipelines.RecordCheckRunTx(ctx, t, pipeline.CheckRunRecord{
			ProjectID:  p.ID,
			Repo:       normRepo,
			IssueID:    &iid,
			Phase:      pipeline.PhasePreTask,
			Category:   category,
			CheckName:  blockID,
			Verdict:    verdict,
			DurationMS: in.DurationMS,
			Summary:    summary,
		}); err != nil {
			return err
		}
		data := map[string]any{
			"issue_key":   iss.Key,
			"repo":        normRepo,
			"block_id":    blockID,
			"phase":       phase,
			"verdict":     verdict,
			"duration_ms": in.DurationMS,
		}
		if in.CommandSHA256 != "" {
			data["command_sha256"] = kernel.TruncateBytes(strings.TrimSpace(in.CommandSHA256), 64)
		}
		if in.RunnerName != "" {
			data["runner_name"] = kernel.TruncateBytes(strings.TrimSpace(in.RunnerName), 120)
		}
		if in.TrustStatus != "" {
			data["trust_status"] = kernel.TruncateBytes(strings.TrimSpace(in.TrustStatus), 64)
		}
		t.emit(&Event{
			Kind:      eventKind,
			ProjectID: p.ID,
			IssueID:   iid,
			Field:     blockID,
			New:       verdict,
			Data:      data,
		})
		return nil
	})
}
