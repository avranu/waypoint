// Package escape is Waypoint's bug-escape ledger: tracing merged bug fixes back
// to the changes that introduced them and recording regression-test proofs.
// It imports only kernel, project, lazyre, and the standard library (WP-ADR151, WP-2497).
package escape

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/project"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	escapesDueMax    = 60
	escapesDuePerRep = 15
	escapesDueSlow   = 5 * time.Second
	escapeLateMax    = 200
	escapeRowsMax    = 5000
	escapeDaysMax    = 3650
	escapeConfident  = 0.5
	contextWeight    = 0.4
)

// Event kinds read from the events table (matching core.EvIssueCreated / core.EvIssueStatus).
const (
	evIssueCreated = "issue.created"
	evIssueStatus  = "issue.status_changed"
)

// Where a bug was found.
const (
	foundReview  = "review"
	foundPRCI    = "pr_ci"
	foundMainCI  = "main_ci"
	foundProdLog = "production_log"
	foundPerson  = "person"
	foundAudit   = "audit"
	foundUse     = "use"
)

// IssueIsBugSQL matches issue rows i that represent bugs or bugfixes.
const IssueIsBugSQL = `(i.type = 'bug' OR i.category = 'bugfix')`

// PullLinkSQL joins a pull request p to a link el. Only for queries whose other
// predicates pick the rows first; the two forms below are for ones that start
// from p or from el.
const PullLinkSQL = `el.kind = 'pull' AND (el.url = p.url OR (el.repo = p.repo COLLATE NOCASE AND el.number = p.number))`

// PullLinkFromPullSQL is PullLinkSQL for queries that start from the pull
// request p (CROSS JOIN external_links el ON ...): SQLite 3.53 scanned every
// link per pull request with the OR form (WP-999).
const PullLinkFromPullSQL = `el.id IN (SELECT id FROM external_links WHERE kind = 'pull' AND url = p.url
	UNION SELECT id FROM external_links WHERE kind = 'pull' AND repo = p.repo COLLATE NOCASE AND number = p.number)`

// PullLinkFromLinkSQL is PullLinkSQL for queries that start from the link el
// (CROSS JOIN pull_requests p ON ...). The OR form made SQLite 3.53 scan every
// pull request per link; this one looks p up by primary key from two index
// searches (WP-999).
const PullLinkFromLinkSQL = `el.kind = 'pull' AND p.id IN (SELECT id FROM pull_requests WHERE url = el.url
	UNION SELECT id FROM pull_requests WHERE repo = el.repo COLLATE NOCASE AND number = el.number)`

// FixUntracedSQL says pull request p still needs a trace: it has none, or the
// last one couldn't place the fix and the merge commit it looked for has
// since changed (a forge can report it after the runner's first look).
const FixUntracedSQL = `NOT EXISTS (SELECT 1 FROM fix_traces ft WHERE ft.pr_id = p.id AND (ft.fix_sha != '' OR ft.tried_merge = p.merge_sha))`

// MachinePlace is an allowed runner checkout on a machine for a project and repo.
type MachinePlace struct {
	ProjectID int64
	Repo      string
	Dir       string
}

// Hooks are what the escape domain needs of domains above it (WP-ADR151 §3).
// A nil hook is skipped (treated as no places). An event won't do because
// EscapesDue and EscapeProofsDue synchronously read a user's runner checkouts
// when filtering due fixes by machine.
type Hooks struct {
	// MachinePlaces returns a user's allowed runner checkouts on machine so
	// EscapesDue and EscapeProofsDue can filter fixes to mounted repos on that
	// machine.
	MachinePlaces func(ctx context.Context, userID int64, machine string) ([]MachinePlace, error)
}

// Service is the checked escape-ledger operations; core.Service embeds it, so
// every exported method takes *kernel.Actor and Service has no exported fields.
type Service struct {
	k        *kernel.Kernel
	projects *project.Store
	projSvc  *project.Service
	hooks    Hooks
}

// New returns the checked escape-ledger operations backed by k, projects,
// projSvc, and hooks.
func New(k *kernel.Kernel, projects *project.Store, projSvc *project.Service, hooks Hooks) *Service {
	return &Service{k: k, projects: projects, projSvc: projSvc, hooks: hooks}
}

// EscapeDue is a merged fix waiting for its trace.
type EscapeDue struct {
	PR      int64  `json:"pr_id"`
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	Merge   string `json:"merge"`
	Head    string `json:"head"`
	Base    string `json:"base"`
	Commits int    `json:"commits"`
	FiledAt int64  `json:"filed_at"` // ms: the latest of its bug tasks' creation; each task's own row applies its own
	Dir     string `json:"dir,omitempty"`
	// Dirs are the other checkouts on the machine for the fix's project. The
	// places may not say which repo they hold, so the runner picks the one whose
	// origin is the fix's repo.
	Dirs []string `json:"dirs,omitempty"`
}

type escapePlace struct {
	project int64
	repo    string
	dir     string
}

func (s *Service) escapeDuePlaces(ctx context.Context, a *kernel.Actor, machine string) ([]escapePlace, error) {
	var out []escapePlace
	if machine == "" {
		projects, err := s.projSvc.ListProjects(ctx, a, false)
		if err != nil {
			return nil, err
		}
		for _, p := range projects {
			out = append(out, escapePlace{project: p.ID})
		}
		return out, nil
	}
	if s.hooks.MachinePlaces == nil {
		return out, nil
	}
	places, err := s.hooks.MachinePlaces(ctx, a.User.ID, machine)
	if err != nil {
		return nil, err
	}
	hasTaggedRepo := map[int64]bool{}
	for _, pl := range places {
		repo := strings.TrimSpace(pl.Repo)
		if repo != "" {
			hasTaggedRepo[pl.ProjectID] = true
		}
		out = append(out, escapePlace{project: pl.ProjectID, repo: repo, dir: pl.Dir})
	}
	// If a project has repo-tagged checkouts on this machine, drop legacy
	// repo-less session rows for that project so historical records cannot
	// trigger broad repo-unfiltered queries that pull in unmounted repos.
	if len(hasTaggedRepo) > 0 {
		filtered := out[:0]
		for _, pl := range out {
			if pl.repo == "" && hasTaggedRepo[pl.project] {
				continue
			}
			filtered = append(filtered, pl)
		}
		out = filtered
	}
	return out, nil
}

type escapePlaceGroup struct {
	project int64
	repo    string
	dir     string
	dirs    []string
}

func (g *escapePlaceGroup) addDir(dir string) {
	if dir == "" {
		return
	}
	if g.dir == "" {
		g.dir = dir
		return
	}
	if dir != g.dir && !slices.Contains(g.dirs, dir) {
		g.dirs = append(g.dirs, dir)
	}
}

func addDueDir(d *EscapeDue, dir string) {
	if dir == "" {
		return
	}
	if d.Dir == "" {
		d.Dir = dir
		return
	}
	if dir != d.Dir && !slices.Contains(d.Dirs, dir) {
		d.Dirs = append(d.Dirs, dir)
	}
}

// dedupeEscapePlaces checks project access once per project and collapses
// place rows sharing (project, lower(repo)) so due queries run at most once
// per pair while preserving the primary (first non-empty) Dir and all other
// distinct non-empty Dirs.
func (s *Service) dedupeEscapePlaces(ctx context.Context, a *kernel.Actor, places []escapePlace, repo string) []escapePlaceGroup {
	type key struct {
		project int64
		repo    string
	}
	canEdit := map[int64]bool{}
	idx := map[key]int{}
	var groups []escapePlaceGroup
	for _, pl := range places {
		ok, checked := canEdit[pl.project]
		if !checked {
			ok = s.projects.RequireRole(ctx, s.k.DB.R, a, pl.project, kernel.RoleEditor) == nil
			canEdit[pl.project] = ok
		}
		if !ok {
			continue
		}
		wantRepo := repo
		if pl.repo != "" {
			if wantRepo != "" && !strings.EqualFold(wantRepo, pl.repo) {
				continue
			}
			wantRepo = pl.repo
		}
		k := key{project: pl.project, repo: strings.ToLower(wantRepo)}
		if i, exists := idx[k]; exists {
			groups[i].addDir(pl.dir)
			continue
		}
		idx[k] = len(groups)
		g := escapePlaceGroup{project: pl.project, repo: wantRepo}
		g.addDir(pl.dir)
		groups = append(groups, g)
	}
	return groups
}

// EscapesDue lists fixes for a runner to trace, on a machine (each with the
// checkout to use) or for one repo (a person running it in a checkout). Each
// repo gets its own slots: a project attaching a repo no runner has must not
// use up the round.
func (s *Service) EscapesDue(ctx context.Context, a *kernel.Actor, machine, repo string, limit int) ([]*EscapeDue, error) {
	out := []*EscapeDue{}
	if err := a.RequireHuman("tracing fixes on a machine"); err != nil {
		return nil, err
	}
	if a.User == nil || a.User.ID == 0 || (machine == "" && repo == "") {
		return out, nil
	}
	if limit <= 0 || limit > escapesDueMax {
		limit = escapesDueMax
	}
	began := time.Now()
	var tLate, tPlaces, tDue, tTrace time.Duration
	var nPlaces, nGroups, nDue int
	defer func() {
		if total := time.Since(began); total > escapesDueSlow {
			s.k.Log.WarnContext(ctx, "escapes due slow", "total", total.Round(time.Millisecond), "late", tLate.Round(time.Millisecond),
				"places", tPlaces.Round(time.Millisecond), "due_queries", tDue.Round(time.Millisecond), "may_trace", tTrace.Round(time.Millisecond),
				"place_rows", nPlaces, "place_groups", nGroups, "due_rows", nDue, "out_rows", len(out), "machine", machine, "repo", repo)
		}
	}()
	if err := s.fillLateEscapes(ctx, a); err != nil {
		return nil, err
	}
	tLate = time.Since(began)
	mark := time.Now()
	places, err := s.escapeDuePlaces(ctx, a, machine)
	if err != nil {
		return nil, err
	}
	nPlaces = len(places)
	groups := s.dedupeEscapePlaces(ctx, a, places, repo)
	nGroups = len(groups)
	tPlaces = time.Since(mark)
	seen := map[int64]*EscapeDue{}
	for _, g := range groups {
		if len(out) >= limit {
			break
		}
		mark = time.Now()
		due, err := s.escapesDueIn(ctx, g.project, g.repo)
		tDue += time.Since(mark)
		if err != nil {
			return nil, err
		}
		nDue += len(due)
		for _, d := range due {
			if first, known := seen[d.PR]; known {
				if first != nil {
					addDueDir(first, g.dir)
					for _, dir := range g.dirs {
						addDueDir(first, dir)
					}
				}
				continue
			}
			if len(out) >= limit {
				break
			}
			mark = time.Now()
			ok, err := s.mayTraceFix(ctx, a, d.PR)
			tTrace += time.Since(mark)
			if err != nil {
				return nil, err
			}
			if ok {
				d.Dir = g.dir
				d.Dirs = slices.Clone(g.dirs)
				seen[d.PR] = d
				out = append(out, d)
			} else {
				seen[d.PR] = nil
			}
		}
	}
	return out, nil
}

const mayTraceFixSQL = `SELECT DISTINCT i.project_id FROM pull_requests p
	CROSS JOIN external_links el ON ` + PullLinkFromPullSQL + ` JOIN issues i ON i.id = el.issue_id
	WHERE p.id = ? AND ` + IssueIsBugSQL

// mayTraceFix says whether a may record this fix's trace. Its result becomes
// the ledger of every project with a bug task on the fix, so a must be able
// to edit them all.
func (s *Service) mayTraceFix(ctx context.Context, a *kernel.Actor, pr int64) (bool, error) {
	rows, err := s.k.DB.R.QueryContext(ctx, mayTraceFixSQL, pr)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var projects []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		projects = append(projects, id)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, id := range projects {
		if s.projects.RequireRole(ctx, s.k.DB.R, a, id, kernel.RoleEditor) != nil {
			return false, nil
		}
	}
	return len(projects) > 0, nil
}

// escapeRepoSQL limits the due and pending queries to one repo. The unary
// plus keeps the planner from driving the join with the repo index: it then
// walked every pull request of the repo once per link, links x pull requests
// (WP-999). It is fixed text.
const escapeRepoSQL = ` AND +p.repo = ? COLLATE NOCASE`

// escapesDueSQL lists a project's merged, untraced fixes of bug tasks, at most
// escapesDuePerRep per repo. It starts from the project's issues: from the
// pull requests it scanned them all, once per project (WP-999). The CROSS
// JOINs pin that order. repoSQL is fixed text.
func escapesDueSQL(repoSQL string) string {
	return `SELECT id, repo, number, merge_sha, head_sha, base_ref, commits, filed FROM (
		SELECT id, repo, number, merge_sha, head_sha, base_ref, commits, filed,
			ROW_NUMBER() OVER (PARTITION BY lower(repo) ORDER BY at DESC, id DESC) AS rn FROM (
		SELECT p.id, p.repo, p.number, p.merge_sha, p.head_sha, p.base_ref, COALESCE(p.commits, 0) AS commits, MAX(i.created_at) AS filed,
			COALESCE(p.merged_at, p.landed_at, p.updated_at) AS at
		FROM issues i CROSS JOIN external_links el ON el.issue_id = i.id
		CROSS JOIN pull_requests p ON ` + PullLinkFromLinkSQL + `
		WHERE i.project_id = ? AND ` + IssueIsBugSQL + ` AND (p.state = 'merged' OR p.landed_at IS NOT NULL)` + repoSQL + `
			AND ` + FixUntracedSQL + `
		GROUP BY p.id)) WHERE rn <= ` + strconv.Itoa(escapesDuePerRep) + ` ORDER BY rn, id DESC`
}

func (s *Service) escapesDueIn(ctx context.Context, projectID int64, repo string) ([]*EscapeDue, error) {
	args := []any{projectID}
	repoSQL := ""
	if repo != "" {
		repoSQL = escapeRepoSQL
		args = append(args, repo)
	}
	// #nosec G202 -- repoSQL is fixed text and the cap a constant; values are bound
	rows, err := s.k.DB.R.QueryContext(ctx, escapesDueSQL(repoSQL), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*EscapeDue
	for rows.Next() {
		d := &EscapeDue{}
		if err := rows.Scan(&d.PR, &d.Repo, &d.Number, &d.Merge, &d.Head, &d.Base, &d.Commits, &d.FiledAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// FixIntroducerInput is one candidate cause in an uploaded trace.
type FixIntroducerInput struct {
	Merge  string  `json:"merge"`
	Commit string  `json:"commit"`
	PR     int     `json:"pr"`
	Lines  int     `json:"lines"`
	Share  float64 `json:"share"`
	At     int64   `json:"at"`
}

// FixFileInput is a code file an uploaded trace says the fix changed.
type FixFileInput struct {
	Path  string `json:"path"`
	Lines int    `json:"lines"`
}

// FixTraceInput is what a runner uploads for one fix.
type FixTraceInput struct {
	PR          int64                `json:"pr_id"`
	Machine     string               `json:"machine"`
	TriedMerge  string               `json:"tried_merge"` // the merge commit the runner was told to look for
	Commit      string               `json:"commit"`
	LandedAt    int64                `json:"landed_at"`
	Method      string               `json:"method"`
	Note        string               `json:"note"`
	Lines       int                  `json:"lines"`
	Dropped     int                  `json:"dropped"`
	Introducers []FixIntroducerInput `json:"introducers"`
	Files       []FixFileInput       `json:"files"`
}

func (in *FixTraceInput) validate() error {
	switch in.Method {
	case "szz", "context", "none":
	default:
		return kernel.Invalid("method must be szz, context or none")
	}
	if len(in.Introducers) > 50 || len(in.Files) > 1000 || len(in.Note) > 2000 || len(in.Machine) > 200 || len(in.Commit) > 64 || len(in.TriedMerge) > 64 {
		return kernel.Invalid("trace is too large")
	}
	if in.Lines < 0 || in.Dropped < 0 {
		return kernel.Invalid("lines can't be negative")
	}
	for _, it := range in.Introducers {
		if it.Merge == "" || len(it.Merge) > 64 || len(it.Commit) > 64 || it.Lines < 0 || it.Share < 0 || it.Share > 1 || it.At < 0 {
			return kernel.Invalid("introducers has an invalid entry")
		}
	}
	for _, f := range in.Files {
		if f.Path == "" || len(f.Path) > 1024 || f.Lines < 0 {
			return kernel.Invalid("files has an invalid entry")
		}
	}
	return nil
}

// RecordFixTrace stores a runner's trace and the escapes it completes. A
// later upload replaces an earlier one and the escapes made from it.
func (s *Service) RecordFixTrace(ctx context.Context, a *kernel.Actor, in FixTraceInput) error {
	if err := a.RequireHuman("recording a fix's trace"); err != nil {
		return err
	}
	if err := in.validate(); err != nil {
		return err
	}
	allowed, err := s.mayTraceFix(ctx, a, in.PR)
	if err != nil {
		return err
	}
	if !allowed {
		return kernel.NotFound("pull request")
	}
	tags, err := json.Marshal(escapeTags(in.Files))
	if err != nil {
		return err
	}
	return s.k.Write(ctx, a, func(t *kernel.Tx) error {
		var forge int64
		var repo string
		if err := t.QueryRowContext(ctx, `SELECT forge_id, repo FROM pull_requests WHERE id = ?`, in.PR).Scan(&forge, &repo); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM fix_traces WHERE pr_id = ?`, in.PR); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM escapes WHERE pr_id = ?`, in.PR); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM fix_proofs WHERE pr_id = ? AND fix_sha != ?`, in.PR, in.Commit); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO fix_traces(pr_id, fix_sha, tried_merge, landed_at, method, note, lines, dropped, tags, machine, traced_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, in.PR, in.Commit, in.TriedMerge, in.LandedAt, in.Method, in.Note, in.Lines, in.Dropped, string(tags), in.Machine, s.k.NowMS()); err != nil {
			return err
		}
		for _, it := range in.Introducers {
			intro, err := findIntroPR(ctx, t, in.PR, forge, repo, it)
			if err != nil {
				return err
			}
			conf := it.Share
			if in.Method == "context" {
				conf *= contextWeight
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO fix_trace_introducers(pr_id, merge_sha, commit_sha, intro_pr_id, intro_number, lines, share, confidence, at)
				VALUES (?,?,?,?,?,?,?,?,?)`, in.PR, it.Merge, it.Commit, intro, it.PR, it.Lines, it.Share, conf, it.At); err != nil {
				return err
			}
		}
		for _, f := range in.Files {
			if _, err := t.ExecContext(ctx, `INSERT INTO fix_trace_files(pr_id, path, lines) VALUES (?,?,?)`, in.PR, f.Path, f.Lines); err != nil {
				return err
			}
		}
		if err := applyProof(ctx, t, in.PR); err != nil {
			return err
		}
		return fillEscapes(ctx, t, s.k.NowMS(), in.PR)
	})
}

// findIntroPR finds the pull request behind a candidate: by what it merged
// as, else by the number in the commit's subject.
func findIntroPR(ctx context.Context, t *kernel.Tx, fix, forge int64, repo string, it FixIntroducerInput) (any, error) {
	var id int64
	err := t.QueryRowContext(ctx, `SELECT id FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND merge_sha = ? LIMIT 1`, forge, repo, it.Merge).Scan(&id)
	if err == sql.ErrNoRows && it.PR > 0 {
		err = t.QueryRowContext(ctx, `SELECT id FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND number = ? LIMIT 1`, forge, repo, it.PR).Scan(&id)
	}
	if err == sql.ErrNoRows || (err == nil && id == fix) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return id, nil
}

type missingEscape struct {
	issue, project, pr       int64
	textAgent, reporterAgent string
	outside                  bool
	title, description       string
	fixedAt, filedAt         int64
}

// RowQueryer is the minimal read-query surface shared by *sql.DB and *kernel.Tx.
type RowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func missingEscapesSQL(prSQL string) string {
	return `SELECT DISTINCT i.id, i.project_id, p.id, i.text_agent, i.reporter_agent, i.outside, i.title, i.description,
			COALESCE(p.merged_at, p.landed_at, NULLIF(ft.landed_at, 0), ft.traced_at), i.created_at
		FROM fix_traces ft CROSS JOIN pull_requests p ON p.id = ft.pr_id
		CROSS JOIN external_links el ON ` + PullLinkFromPullSQL + ` JOIN issues i ON i.id = el.issue_id
		WHERE ft.fix_sha != '' AND ` + IssueIsBugSQL + prSQL + `
			AND NOT EXISTS (SELECT 1 FROM escapes e WHERE e.issue_id = i.id AND e.pr_id = p.id)
		LIMIT ` + strconv.Itoa(escapeLateMax)
}

// missingEscapes are bug-task links to traced fixes with no escape yet. pr 0
// means any fix.
func missingEscapes(ctx context.Context, q RowQueryer, pr int64) ([]*missingEscape, error) {
	args := []any{}
	prSQL := ""
	if pr != 0 {
		prSQL = ` AND ft.pr_id = ?`
		args = append(args, pr)
	}
	// #nosec G202 -- prSQL is fixed text; values are bound
	rows, err := q.QueryContext(ctx, missingEscapesSQL(prSQL), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*missingEscape
	for rows.Next() {
		m := &missingEscape{}
		if err := rows.Scan(&m.issue, &m.project, &m.pr, &m.textAgent, &m.reporterAgent, &m.outside, &m.title, &m.description, &m.fixedAt, &m.filedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Service) fillLateEscapes(ctx context.Context, a *kernel.Actor) error {
	late, err := missingEscapes(ctx, s.k.DB.R, 0)
	if err != nil || len(late) == 0 {
		return err
	}
	var prs []int64
	seen := map[int64]bool{}
	for _, m := range late {
		if seen[m.pr] {
			continue
		}
		seen[m.pr] = true
		ok, err := s.mayTraceFix(ctx, a, m.pr)
		if err != nil {
			return err
		}
		if ok {
			prs = append(prs, m.pr)
		}
	}
	if len(prs) == 0 {
		return nil
	}
	return s.k.Write(ctx, a, func(t *kernel.Tx) error {
		for _, pr := range prs {
			if err := fillEscapes(ctx, t, s.k.NowMS(), pr); err != nil {
				return err
			}
		}
		return nil
	})
}

// fillEscapes adds the escapes a trace (or a late link to one) completes.
func fillEscapes(ctx context.Context, t *kernel.Tx, now, pr int64) error {
	todo, err := missingEscapes(ctx, t, pr)
	if err != nil {
		return err
	}
	for _, m := range todo {
		facts, err := findingFactsOf(ctx, t, m)
		if err != nil {
			return err
		}
		stage, detector := classifyFinding(facts)
		var merge string
		var introPR, introAt any
		var conf float64
		var days any
		var at int64
		var intro sql.NullInt64
		err = t.QueryRowContext(ctx, `SELECT merge_sha, intro_pr_id, confidence, at FROM fix_trace_introducers
			WHERE pr_id = ? AND at <= ? ORDER BY confidence DESC, at DESC, merge_sha LIMIT 1`, m.pr, m.filedAt).Scan(&merge, &intro, &conf, &at)
		switch {
		case err == nil:
			introAt = at
			if intro.Valid {
				introPR = intro.Int64
			}
			days = max(float64(m.fixedAt-at)/float64(24*time.Hour/time.Millisecond), 0)
		case err != sql.ErrNoRows:
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO escapes(issue_id, pr_id, project_id, stage, detector, intro_merge, intro_pr_id, intro_at, confidence, days_lived, fixed_at, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT (issue_id, pr_id) DO NOTHING`,
			m.issue, m.pr, m.project, stage, detector, merge, introPR, introAt, conf, days, m.fixedAt, now); err != nil {
			return err
		}
	}
	return nil
}

func findingFactsOf(ctx context.Context, t *kernel.Tx, m *missingEscape) (findingFacts, error) {
	f := findingFacts{textAgent: m.textAgent, reporterAgent: m.reporterAgent, outside: m.outside, title: m.title, description: m.description}
	rows, err := t.QueryContext(ctx, `SELECT l.name FROM issue_labels il JOIN labels l ON l.id = il.label_id WHERE il.issue_id = ?`, m.issue)
	if err != nil {
		return f, err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			_ = rows.Close()
			return f, err
		}
		f.labels = append(f.labels, strings.ToLower(n))
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return f, err
	}
	var name sql.NullString
	err = t.QueryRowContext(ctx, `SELECT a.name FROM events e JOIN automations a ON a.id = e.via_automation
		WHERE e.issue_id = ? AND e.kind = ? ORDER BY e.id LIMIT 1`, m.issue, evIssueCreated).Scan(&name)
	if err != nil && err != sql.ErrNoRows {
		return f, err
	}
	f.automation = name.String
	return f, nil
}

// findingFacts is what is known about how a bug task came to be filed.
type findingFacts struct {
	labels                   []string
	textAgent, reporterAgent string
	outside                  bool
	automation               string
	title, description       string
}

var (
	prodLogWords = lazyre.New(`(?i)\b(server logs?|production logs?|prod logs?|wp server log)\b`)
	warnWord     = lazyre.New(`\bWARN\b`)
	reviewWords  = lazyre.New(`(?i)\b(coderabbit|grok|adversarial review|post-merge review|code review|review bot|review finding)`)
	mainCIWords  = lazyre.New(`(?i)\b(ci on main|main'?s (ci|build)|main (has )?fail|fail\w* on main|broke main|red on main)\b`)
)

// classifyFinding reads where a bug was found and what found it. The labels
// and filers Waypoint sets itself are facts. For text an agent wrote, its
// words are only a hint, so nothing is called pr_ci on words alone and what
// says nothing counts as found in use.
func classifyFinding(f findingFacts) (stage, detector string) {
	switch {
	case slices.Contains(f.labels, "audit"):
		return foundAudit, "audit"
	case slices.Contains(f.labels, "flaky"):
		return foundPRCI, "ci_flake"
	case slices.Contains(f.labels, "ci") && f.textAgent == "waypoint":
		return foundPRCI, "ci_fault"
	}
	if f.automation != "" {
		return stageFromText(f), "automation:" + f.automation
	}
	if f.outside || f.textAgent == "forge" {
		return foundPerson, "forge"
	}
	if f.textAgent == "" && f.reporterAgent == "" {
		return foundPerson, "person"
	}
	if f.textAgent == "waypoint" {
		return stageFromText(f), "waypoint"
	}
	return stageFromText(f), "agent"
}

func stageFromText(f findingFacts) string {
	text := f.title + "\n" + f.description
	switch {
	case prodLogWords.MatchString(text), warnWord.MatchString(text):
		return foundProdLog
	case reviewWords.MatchString(text):
		return foundReview
	case mainCIWords.MatchString(text):
		return foundMainCI
	}
	return foundUse
}

// escapeTags names the classes of a fix from the files it changed.
func escapeTags(files []FixFileInput) []string {
	has := map[string]bool{}
	for _, f := range files {
		p := f.Path
		switch {
		case strings.HasPrefix(p, "internal/core/forge"), strings.HasPrefix(p, "internal/forge"):
			has["forge"] = true
		case strings.HasPrefix(p, "internal/db/migrations"):
			has["migration"] = true
		case strings.HasPrefix(p, ".forgejo/workflows"), strings.HasPrefix(p, ".forgejo/scripts"):
			has["ci"] = true
		case strings.HasPrefix(p, "web/"):
			has["web"] = true
		case strings.HasPrefix(p, "cmd/wp"):
			has["cli"] = true
		}
	}
	out := make([]string, 0, len(has))
	for t := range has {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// EscapeIntroducer is one candidate cause of an escape.
type EscapeIntroducer struct {
	Merge      string    `json:"merge"`
	Commit     string    `json:"commit"`
	Number     int       `json:"number,omitempty"`
	Lines      int       `json:"lines"`
	Share      float64   `json:"share"`
	Confidence float64   `json:"confidence"`
	At         time.Time `json:"at"`
}

// Escape is one bug task's fix in the ledger.
type Escape struct {
	Key         string             `json:"key"`
	Title       string             `json:"title"`
	Repo        string             `json:"repo"`
	Number      int                `json:"number"`
	Stage       string             `json:"stage"`
	Detector    string             `json:"detector"`
	Method      string             `json:"method"`
	Note        string             `json:"note,omitempty"`
	Tags        []string           `json:"tags"`
	IntroMerge  string             `json:"intro_merge,omitempty"`
	IntroNumber int                `json:"intro_number,omitempty"`
	Confidence  float64            `json:"confidence"`
	DaysLived   *float64           `json:"days_lived,omitempty"`
	FixedAt     time.Time          `json:"fixed_at"`
	Introducers []EscapeIntroducer `json:"introducers,omitempty"`
	// Proof: what running the fix's tests without it found (WP-709); ""
	// until a runner proves it.
	Proof       string   `json:"proof,omitempty"`
	ProofFailed []string `json:"proof_failed,omitempty"`
	ProofIntro  string   `json:"proof_intro,omitempty"`
	IntroCheck  string   `json:"intro_check,omitempty"`
	ProofNote   string   `json:"proof_note,omitempty"`

	issue, pr int64
	introPR   int64
	fixedMS   int64
}

func (e *Escape) confident() bool { return e.Confidence >= escapeConfident && e.DaysLived != nil }

// EscapeQuery narrows the ledger.
type EscapeQuery struct {
	Project string
	Repo    string
	Key     string
	Days    int
	Limit   int
}

func (s *Service) escapeProjects(ctx context.Context, a *kernel.Actor, key string) ([]int64, error) {
	if key != "" {
		p, err := s.projects.ByKey(ctx, s.k.DB.R, key)
		if err != nil {
			if errors.Is(err, kernel.ErrNotFound) {
				return nil, kernel.NotFound("project")
			}
			return nil, err
		}
		if err := s.projects.RequireRole(ctx, s.k.DB.R, a, p.ID, kernel.RoleViewer); err != nil {
			return nil, err
		}
		return []int64{p.ID}, nil
	}
	projects, err := s.projSvc.ListProjects(ctx, a, true)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, p := range projects {
		ids = append(ids, p.ID)
	}
	return ids, nil
}

// escapeRows loads the ledger, newest first. A task since retyped away from
// bug drops out, and each project is the reader's to see.
func (s *Service) escapeRows(ctx context.Context, a *kernel.Actor, q EscapeQuery) ([]*Escape, error) {
	ids, err := s.escapeProjects(ctx, a, q.Project)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	days := q.Days
	if days <= 0 {
		days = 90
	}
	if days > escapeDaysMax {
		days = escapeDaysMax
	}
	limit := q.Limit
	if limit <= 0 || limit > escapeRowsMax {
		limit = escapeRowsMax
	}
	args := append(kernel.Int64Args(ids), s.k.Now().AddDate(0, 0, -days).UnixMilli())
	where := ""
	if q.Repo != "" {
		where += ` AND p.repo = ? COLLATE NOCASE`
		args = append(args, q.Repo)
	}
	if q.Key != "" {
		cut := strings.LastIndex(q.Key, "-")
		if cut < 1 {
			return nil, kernel.Invalid("key must look like WP-12")
		}
		where += ` AND pj.key = ? AND i.number = ?`
		args = append(args, q.Key[:cut], q.Key[cut+1:])
	}
	args = append(args, limit)
	// #nosec G202 -- where is built from fixed conditions; values are bound
	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT e.issue_id, e.pr_id, pj.key || '-' || i.number, i.title, p.repo, p.number, e.stage, e.detector,
			COALESCE(ft.method, ''), COALESCE(ft.note, ''), COALESCE(ft.tags, '[]'), e.intro_merge, COALESCE(e.intro_pr_id, 0),
			COALESCE(ip.number, (SELECT fi.intro_number FROM fix_trace_introducers fi WHERE fi.pr_id = e.pr_id AND fi.merge_sha = e.intro_merge), 0),
			e.confidence, e.days_lived, e.fixed_at, COALESCE(fp.outcome, ''), COALESCE(fp.failed, '[]'),
			COALESCE(fp.intro_merge, ''), COALESCE(fp.intro_check, ''), COALESCE(fp.note, '')
		FROM escapes e JOIN issues i ON i.id = e.issue_id JOIN projects pj ON pj.id = e.project_id
		JOIN pull_requests p ON p.id = e.pr_id LEFT JOIN fix_traces ft ON ft.pr_id = e.pr_id
		LEFT JOIN pull_requests ip ON ip.id = e.intro_pr_id LEFT JOIN fix_proofs fp ON fp.pr_id = e.pr_id
		WHERE e.project_id IN (`+kernel.Placeholders(len(ids))+`) AND `+IssueIsBugSQL+` AND e.fixed_at >= ?`+where+`
		ORDER BY e.fixed_at DESC, e.id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*Escape{}
	for rows.Next() {
		e := &Escape{}
		var tags, failed string
		var days sql.NullFloat64
		if err := rows.Scan(&e.issue, &e.pr, &e.Key, &e.Title, &e.Repo, &e.Number, &e.Stage, &e.Detector, &e.Method, &e.Note, &tags,
			&e.IntroMerge, &e.introPR, &e.IntroNumber, &e.Confidence, &days, &e.fixedMS, &e.Proof, &failed, &e.ProofIntro, &e.IntroCheck, &e.ProofNote); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(failed), &e.ProofFailed); err != nil {
			e.ProofFailed = nil
		}
		e.FixedAt = time.UnixMilli(e.fixedMS).UTC()
		if err := json.Unmarshal([]byte(tags), &e.Tags); err != nil {
			e.Tags = nil
		}
		if days.Valid {
			d := days.Float64
			e.DaysLived = &d
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EscapeList is the ledger's rows, with every candidate cause when asked for
// one task.
func (s *Service) EscapeList(ctx context.Context, a *kernel.Actor, q EscapeQuery) ([]*Escape, error) {
	if q.Key != "" && q.Days <= 0 {
		q.Days = escapeDaysMax
	}
	if q.Limit <= 0 {
		q.Limit = 50
	}
	list, err := s.escapeRows(ctx, a, q)
	if err != nil || q.Key == "" {
		return list, err
	}
	for _, e := range list {
		rows, err := s.k.DB.R.QueryContext(ctx, `SELECT merge_sha, commit_sha, COALESCE((SELECT p.number FROM pull_requests p WHERE p.id = fi.intro_pr_id), fi.intro_number),
			lines, share, confidence, at FROM fix_trace_introducers fi WHERE fi.pr_id = ? ORDER BY confidence DESC, at DESC`, e.pr)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var it EscapeIntroducer
			var at int64
			if err := rows.Scan(&it.Merge, &it.Commit, &it.Number, &it.Lines, &it.Share, &it.Confidence, &at); err != nil {
				_ = rows.Close()
				return nil, err
			}
			it.At = time.UnixMilli(at).UTC()
			e.Introducers = append(e.Introducers, it)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// EscapeWeek is one week's fixes, by the Monday it starts (UTC).
type EscapeWeek struct {
	Start  string   `json:"start"`
	Count  int      `json:"count"`
	Median *float64 `json:"median_days"`
}

// EscapeGroup is the split by one value of stage, detector or class.
type EscapeGroup struct {
	Name   string   `json:"name"`
	Count  int      `json:"count"`
	Median *float64 `json:"median_days"`
}

// EscapeStats answers "how many, how long, found by what".
type EscapeStats struct {
	Days          int           `json:"days"`
	Total         int           `json:"total"`
	Traced        int           `json:"traced"`
	Confident     int           `json:"confident"`
	MedianDays    *float64      `json:"median_days"`
	MedianAllDays *float64      `json:"median_all_days"`
	Weeks         []EscapeWeek  `json:"weeks"`
	Stages        []EscapeGroup `json:"stages"`
	Detectors     []EscapeGroup `json:"detectors"`
	Tags          []EscapeGroup `json:"tags"`
	Reopens       int           `json:"reopens"`
	FixOfFix      int           `json:"fix_of_fix"`
	Chains        [][]string    `json:"chains"`
	Pending       int           `json:"pending"`
	// Proofs: the fixes by proof outcome, with how many were fixed again
	// (WP-709); ProofsPending of them have no proof yet.
	Proofs        []EscapeProof `json:"proofs"`
	ProofsPending int           `json:"proofs_pending"`
	NoBuildCauses []EscapeProof `json:"no_build_causes,omitempty"`
}

func medianDays(v []float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	s := slices.Clone(v)
	slices.Sort(s)
	m := s[len(s)/2]
	if len(s)%2 == 0 {
		m = (s[len(s)/2-1] + s[len(s)/2]) / 2
	}
	return &m
}

func escapeGroups(rows []*Escape, names func(*Escape) []string) []EscapeGroup {
	count := map[string]int{}
	lives := map[string][]float64{}
	for _, e := range rows {
		for _, n := range names(e) {
			count[n]++
			if e.confident() {
				lives[n] = append(lives[n], *e.DaysLived)
			}
		}
	}
	out := make([]EscapeGroup, 0, len(count))
	for n, c := range count {
		out = append(out, EscapeGroup{Name: n, Count: c, Median: medianDays(lives[n])})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// escapeChains follows confident causes that were themselves fixes: a bug
// fixed by a change that had to be fixed in turn. Chains read oldest first.
func escapeChains(rows []*Escape) (int, [][]string) {
	byPR := map[int64]*Escape{}
	for _, e := range rows {
		if byPR[e.pr] == nil {
			byPR[e.pr] = e
		}
	}
	next := map[int64]int64{}
	blamed := map[int64]bool{}
	for _, e := range rows {
		if e.introPR == 0 || !e.confident() || byPR[e.introPR] == nil {
			continue
		}
		next[e.pr] = e.introPR
		blamed[e.introPR] = true
	}
	var chains [][]string
	for pr := range next {
		if blamed[pr] {
			continue
		}
		seen := map[int64]bool{}
		var keys []string
		for cur, ok := pr, true; ok && !seen[cur]; cur, ok = next[cur] {
			seen[cur] = true
			keys = append(keys, byPR[cur].Key)
		}
		slices.Reverse(keys)
		chains = append(chains, keys)
	}
	sort.Slice(chains, func(i, j int) bool {
		if len(chains[i]) != len(chains[j]) {
			return len(chains[i]) > len(chains[j])
		}
		return strings.Join(chains[i], " ") < strings.Join(chains[j], " ")
	})
	if len(chains) > 10 {
		chains = chains[:10]
	}
	return len(next), chains
}

// EscapeSummary is the ledger's numbers over the last q.Days days.
func (s *Service) EscapeSummary(ctx context.Context, a *kernel.Actor, q EscapeQuery) (*EscapeStats, error) {
	q.Key, q.Limit = "", escapeRowsMax
	if q.Days <= 0 {
		q.Days = 90
	}
	rows, err := s.escapeRows(ctx, a, q)
	if err != nil {
		return nil, err
	}
	st := &EscapeStats{Days: q.Days, Total: len(rows), Weeks: []EscapeWeek{}, Chains: [][]string{}, Proofs: []EscapeProof{}}
	var confident, all []float64
	type week struct {
		count int
		lives []float64
	}
	weeks := map[string]*week{}
	for _, e := range rows {
		if e.IntroMerge != "" {
			st.Traced++
		}
		if e.DaysLived != nil {
			all = append(all, *e.DaysLived)
		}
		monday := e.FixedAt.AddDate(0, 0, -((int(e.FixedAt.Weekday()) + 6) % 7)).Format("2006-01-02")
		w := weeks[monday]
		if w == nil {
			w = &week{}
			weeks[monday] = w
		}
		w.count++
		if e.confident() {
			st.Confident++
			confident = append(confident, *e.DaysLived)
			w.lives = append(w.lives, *e.DaysLived)
		}
	}
	st.MedianDays, st.MedianAllDays = medianDays(confident), medianDays(all)
	for start, w := range weeks {
		st.Weeks = append(st.Weeks, EscapeWeek{Start: start, Count: w.count, Median: medianDays(w.lives)})
	}
	sort.Slice(st.Weeks, func(i, j int) bool { return st.Weeks[i].Start < st.Weeks[j].Start })
	st.Stages = escapeGroups(rows, func(e *Escape) []string { return []string{e.Stage} })
	st.Detectors = escapeGroups(rows, func(e *Escape) []string { return []string{e.Detector} })
	st.Tags = escapeGroups(rows, func(e *Escape) []string { return e.Tags })
	st.FixOfFix, st.Chains = escapeChains(rows)
	if st.Chains == nil {
		st.Chains = [][]string{}
	}
	st.Proofs, st.ProofsPending = escapeProofs(rows)
	st.NoBuildCauses = escapeNoBuildCauses(rows)
	if st.Reopens, err = s.escapeReopens(ctx, rows); err != nil {
		return nil, err
	}
	if st.Pending, err = s.escapesPending(ctx, a, q); err != nil {
		return nil, err
	}
	return st, nil
}

// escapeReopens counts tasks moved back open after their fix landed.
func (s *Service) escapeReopens(ctx context.Context, rows []*Escape) (int, error) {
	first := map[int64]int64{}
	for _, e := range rows {
		if at, ok := first[e.issue]; !ok || e.fixedMS < at {
			first[e.issue] = e.fixedMS
		}
	}
	if len(first) == 0 {
		return 0, nil
	}
	ids := make([]int64, 0, len(first))
	for id := range first {
		ids = append(ids, id)
	}
	args := append([]any{evIssueStatus, project.CatDone, project.CatCanceled, project.CatDone, project.CatCanceled}, kernel.Int64Args(ids)...)
	// #nosec G202 -- only placeholders are added
	res, err := s.k.DB.R.QueryContext(ctx, `SELECT issue_id, created_at FROM events WHERE kind = ?
		AND json_extract(data, '$.old_category') IN (?, ?) AND json_extract(data, '$.new_category') NOT IN (?, ?)
		AND issue_id IN (`+kernel.Placeholders(len(ids))+`)`, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Close() }()
	n := 0
	for res.Next() {
		var id, at int64
		if err := res.Scan(&id, &at); err != nil {
			return 0, err
		}
		if at > first[id] {
			n++
		}
	}
	return n, res.Err()
}

// escapesPendingSQL counts the fixes escapesDueSQL would list, in n projects.
func escapesPendingSQL(n int, repoSQL string) string {
	return `SELECT COUNT(DISTINCT p.id) FROM issues i CROSS JOIN external_links el ON el.issue_id = i.id
		CROSS JOIN pull_requests p ON ` + PullLinkFromLinkSQL + `
		WHERE i.project_id IN (` + kernel.Placeholders(n) + `) AND ` + IssueIsBugSQL + ` AND (p.state = 'merged' OR p.landed_at IS NOT NULL)` + repoSQL + `
			AND ` + FixUntracedSQL
}

func (s *Service) escapesPending(ctx context.Context, a *kernel.Actor, q EscapeQuery) (int, error) {
	ids, err := s.escapeProjects(ctx, a, q.Project)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	args := kernel.Int64Args(ids)
	repo := ""
	if q.Repo != "" {
		repo = escapeRepoSQL
		args = append(args, q.Repo)
	}
	n := 0
	// #nosec G202 -- repo is fixed text; values are bound
	err = s.k.DB.R.QueryRowContext(ctx, escapesPendingSQL(len(ids), repo), args...).Scan(&n)
	return n, err
}

// EscapeFile is one file's history in the ledger.
type EscapeFile struct {
	Path    string `json:"path"`
	Escapes int    `json:"escapes"`
	LastAt  int64  `json:"last_at"` // ms
}

// EscapeFiles is what wp code risk reads: per file, the bug fixes that
// touched it, and how many fixes the repo has in the ledger at all.
type EscapeFiles struct {
	Total int          `json:"total"`
	Files []EscapeFile `json:"files"`
}

// EscapeFilesFor reports the ledger's per-file counts for one repo.
func (s *Service) EscapeFilesFor(ctx context.Context, a *kernel.Actor, repo string) (*EscapeFiles, error) {
	if repo == "" {
		return nil, kernel.Invalid("repo is required")
	}
	out := &EscapeFiles{Files: []EscapeFile{}}
	ids, err := s.escapeProjects(ctx, a, "")
	if err != nil || len(ids) == 0 {
		return out, err
	}
	base := `FROM escapes e JOIN issues i ON i.id = e.issue_id JOIN pull_requests p ON p.id = e.pr_id
		WHERE e.project_id IN (` + kernel.Placeholders(len(ids)) + `) AND ` + IssueIsBugSQL + ` AND p.repo = ? COLLATE NOCASE`
	args := append(kernel.Int64Args(ids), repo)
	if err := s.k.DB.R.QueryRowContext(ctx, `SELECT COUNT(DISTINCT e.pr_id) `+base+`
		AND EXISTS (SELECT 1 FROM fix_trace_files tf WHERE tf.pr_id = e.pr_id)`, args...).Scan(&out.Total); err != nil {
		return nil, err
	}
	// #nosec G202 -- only placeholders and the fixed bug condition are added; values are bound
	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT f.path, COUNT(DISTINCT e.pr_id), MAX(e.fixed_at) FROM fix_trace_files f
		JOIN (SELECT e.pr_id, e.fixed_at `+base+`) e ON e.pr_id = f.pr_id GROUP BY f.path`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f EscapeFile
		if err := rows.Scan(&f.Path, &f.Escapes, &f.LastAt); err != nil {
			return nil, err
		}
		out.Files = append(out.Files, f)
	}
	return out, rows.Err()
}

// EscapeShortDays renders a lifetime for text output.
func EscapeShortDays(d *float64) string {
	switch {
	case d == nil:
		return "-"
	case *d < 1:
		return "<1d"
	}
	return fmt.Sprintf("%.0fd", *d)
}
