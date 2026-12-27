package project

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/users"
)

// Hooks are what the project domain needs of the domains above it (WP-ADR151 §3).
// A nil hook is skipped. None can be an event: each must run synchronously
// inside the read or write transaction that asks for it.
type Hooks struct {
	// CreateDefaultAutomations seeds the project's default automation rules
	// inside CreateProject's transaction. An event won't do because a failure
	// must roll back project creation and callers expect default automations to
	// exist immediately when CreateProject returns.
	CreateDefaultAutomations func(ctx context.Context, t *kernel.Tx, projectID int64) error
	// GuestOpenCount counts open issues visible to a guest actor via shares.
	// An event won't do because ListProjects and GetProject return the count
	// synchronously in their response.
	GuestOpenCount func(ctx context.Context, actor *kernel.Actor, key string) (int, error)
	// ListSprints returns a project's sprints for GetProject. An event won't
	// do because GetProject populates Project.Sprints synchronously.
	ListSprints func(ctx context.Context, q kernel.Queryer, projectID int64, includeClosed bool) ([]*Sprint, error)
	// MoveStatusIssues moves issues out of a status being deleted via the issue
	// patch pipeline (so history, resolved_at, automations and FTS stay in sync)
	// inside DeleteStatus's transaction. An event won't do because the issues
	// must leave the status before DELETE FROM statuses runs (FK constraint).
	MoveStatusIssues func(ctx context.Context, t *kernel.Tx, actor *kernel.Actor, statusID int64, targetName string) error
	// BeforeDeleteProject runs inside DeleteProject's transaction before rows
	// are deleted so attached forge repo webhooks can be read and queued for
	// removal before ON DELETE CASCADE drops project_repos. An event won't do
	// because project_repos rows are gone after commit.
	BeforeDeleteProject func(ctx context.Context, t *kernel.Tx, projectID int64) error
	// PublishEvent publishes a live-only Hub notification for label mutations
	// that do not open a full kernel.Write transaction. An event on Tx won't do
	// because label CRUD writes directly without Tx.
	PublishEvent func(e *kernel.Event)
}

// Store holds unchecked project lookups and maintenance helpers for other
// domains and core shims.
type Store struct {
	k     *kernel.Kernel
	users *users.Store
	hooks Hooks
}

// NewStore returns a Store over k and u.
func NewStore(k *kernel.Kernel, u *users.Store, hooks Hooks) *Store {
	return &Store{k: k, users: u, hooks: hooks}
}

// Service is the checked project operations; core.Service embeds it, so every
// exported method takes *kernel.Actor and Service has no exported fields.
type Service struct{ st *Store }

// New returns the checked operations over st.
func New(st *Store) *Service { return &Service{st: st} }

const projectCols = `id, key, name, description, color, icon, background, archived, settings, created_at, updated_at, parent_id, look`

func scanProject(sc interface{ Scan(...any) error }) (*Project, error) {
	var p Project
	var settings string
	var c, u int64
	var parent sql.NullInt64
	if err := sc.Scan(&p.ID, &p.Key, &p.Name, &p.Description, &p.Color, &p.Icon, &p.Background, &p.Archived, &settings, &c, &u, &parent, &p.Look); err != nil {
		return nil, err
	}
	p.ParentID = kernel.PtrInt(parent)
	_ = json.Unmarshal([]byte(settings), &p.Settings)
	p.Settings.fill()
	p.CreatedAt, p.UpdatedAt = kernel.MillisToTime(c), kernel.MillisToTime(u)
	return &p, nil
}

func prefixCols(prefix, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = prefix + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// looseName lowercases a name and drops spaces and punctuation.
func looseName(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, v)
}

// projectNamed says whether one part of a reference names p: its key or
// name, any case (names also ignoring spaces and punctuation).
func projectNamed(p *Project, part string) bool {
	return strings.EqualFold(p.Key, part) || strings.EqualFold(p.Name, part) ||
		(looseName(part) != "" && looseName(p.Name) == looseName(part))
}

// MatchRef finds the projects ref names among all: by key, then name, then a
// path of keys or names through parents ("ORG/APP"). Exact keys win over
// names, so a key is never ambiguous.
func MatchRef(all []*Project, ref string) []*Project {
	ref = strings.Trim(strings.TrimSpace(ref), "/")
	var out []*Project
	for _, p := range all {
		if strings.EqualFold(p.Key, ref) {
			return []*Project{p}
		}
	}
	byID := map[int64]*Project{}
	for _, p := range all {
		byID[p.ID] = p
	}
	parts := strings.Split(ref, "/")
	for _, p := range all {
		cur, ok := p, true
		for i := len(parts) - 1; i >= 0 && ok; i-- {
			if cur == nil || !projectNamed(cur, strings.TrimSpace(parts[i])) {
				ok = false
				break
			}
			if i > 0 {
				if cur.ParentID == nil {
					ok = false
					break
				}
				cur = byID[*cur.ParentID]
			}
		}
		if ok {
			out = append(out, p)
		}
	}
	return out
}

// ByID fetches a project by numeric ID without access checks.
func (st *Store) ByID(ctx context.Context, q kernel.Queryer, id int64) (*Project, error) {
	p, err := scanProject(q.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kernel.NotFound("project")
	}
	return p, err
}

// ByKey fetches a project by exact key without access checks.
func (st *Store) ByKey(ctx context.Context, q kernel.Queryer, key string) (*Project, error) {
	p, err := scanProject(q.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects WHERE key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kernel.NotFound("project")
	}
	return p, err
}

// ByRef finds a project by key (any case), id, name, or path of keys and names
// through its parents ("ACME/APP", "Harbor/Harbor"). Access is the caller's to check.
func (st *Store) ByRef(ctx context.Context, q kernel.Queryer, ref string) (*Project, error) {
	ref = strings.TrimSpace(ref)
	p, err := scanProject(q.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects
		WHERE key = ? COLLATE NOCASE OR CAST(id AS TEXT) = ? LIMIT 1`, ref, ref))
	if !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id, key, name, parent_id FROM projects`)
	if err != nil {
		return nil, err
	}
	var all []*Project
	for rows.Next() {
		var p Project
		var parent sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Key, &p.Name, &parent); err != nil {
			_ = rows.Close()
			return nil, err
		}
		p.ParentID = kernel.PtrInt(parent)
		all = append(all, &p)
	}
	rerr := rows.Err()
	_ = rows.Close()
	if rerr != nil {
		return nil, rerr
	}
	hits := MatchRef(all, ref)
	switch len(hits) {
	case 0:
		return nil, kernel.NotFound("project " + ref)
	case 1:
		return st.ByID(ctx, q, hits[0].ID)
	}
	var opts []string
	for _, h := range hits {
		opts = append(opts, h.Key)
	}
	return nil, kernel.Invalid("%q could be %s; use the key", ref, strings.Join(opts, " or "))
}

// Role is the actor's role in a project; admins are owners everywhere.
func (st *Store) Role(ctx context.Context, q kernel.Queryer, actor *kernel.Actor, projectID int64) (int, error) {
	if actor == nil || actor.User == nil {
		return kernel.RoleNone, nil
	}
	if actor.Scope != nil {
		return actor.Scope[projectID], nil
	}
	if actor.IsAdmin() {
		return kernel.RoleOwner, nil
	}
	var role string
	err := q.QueryRowContext(ctx, `SELECT role FROM project_members WHERE project_id = ? AND user_id = ?`, projectID, actor.ID()).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return kernel.RoleNone, nil
	}
	if err != nil {
		return kernel.RoleNone, err
	}
	r, _ := RoleFromName(role)
	return r, nil
}

// HasShare reports whether actor has any shared issue in projectID.
func (st *Store) HasShare(ctx context.Context, q kernel.Queryer, actor *kernel.Actor, projectID int64) bool {
	if actor.Scope != nil {
		return false
	}
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM issue_shares sh JOIN issues i ON i.id = sh.issue_id
		WHERE sh.user_id = ? AND i.project_id = ?`, actor.ID(), projectID).Scan(&n)
	if err != nil {
		if kernel.ReadFault(err) {
			st.k.Log.WarnContext(ctx, "read has share in project", "projectID", projectID, "err", err)
		}
		return false
	}
	return n > 0
}

// RequireRole verifies that actor has at least min role on projectID (and write
// permission when min > RoleViewer).
func (st *Store) RequireRole(ctx context.Context, q kernel.Queryer, actor *kernel.Actor, projectID int64, min int) error {
	if min > kernel.RoleViewer {
		if err := actor.CanWrite(); err != nil {
			return err
		}
	}
	r, err := st.Role(ctx, q, actor, projectID)
	if err != nil {
		return err
	}
	if r == kernel.RoleNone {
		return kernel.NotFound("project")
	}
	if r < min {
		return kernel.ErrForbidden
	}
	return nil
}

// HandOver makes by an owner of every project userID is the only owner of, so
// deleting the account leaves none without one. users.DeleteUser runs it in
// the deleting transaction, before the account's memberships go with its row
// (users.Hooks.BeforeDelete). The system actor (by 0) is no account and can
// own nothing, so its delete is refused while there is such a project.
func (st *Store) HandOver(ctx context.Context, t *kernel.Tx, userID, by int64) error {
	const soleOwned = ` FROM project_members m
		WHERE m.user_id = ? AND m.role = 'owner'
		  AND NOT EXISTS (SELECT 1 FROM project_members o WHERE o.project_id = m.project_id AND o.role = 'owner' AND o.user_id != m.user_id)`
	if by == 0 {
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*)`+soleOwned, userID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return kernel.Invalid("the account is the only owner of %d project(s): give each another owner first", n)
		}
		return nil
	}
	_, err := t.ExecContext(ctx, `INSERT INTO project_members(project_id, user_id, role, created_at)
		SELECT m.project_id, ?, 'owner', ?`+soleOwned+`
		ON CONFLICT(project_id, user_id) DO UPDATE SET role = 'owner'`, by, st.k.NowMS(), userID)
	return err
}

// Statuses returns the statuses of projectID in position order.
func (st *Store) Statuses(ctx context.Context, q kernel.Queryer, projectID int64) ([]Status, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name, category, color, position FROM statuses WHERE project_id = ? ORDER BY position, id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Status{}
	for rows.Next() {
		var s Status
		if err := rows.Scan(&s.ID, &s.Name, &s.Category, &s.Color, &s.Position); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Labels returns the labels of projectID in alphabetical order.
func (st *Store) Labels(ctx context.Context, q kernel.Queryer, projectID int64) ([]Label, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name, color FROM labels WHERE project_id = ? ORDER BY lower(name)`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Label{}
	for rows.Next() {
		var l Label
		if err := rows.Scan(&l.ID, &l.Name, &l.Color); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Members returns the members of projectID ordered by role then display name.
func (st *Store) Members(ctx context.Context, q kernel.Queryer, projectID int64) ([]Member, error) {
	rows, err := q.QueryContext(ctx, `SELECT u.id, u.username, u.display_name, u.avatar_version, m.role
		FROM project_members m JOIN users u ON u.id = m.user_id WHERE m.project_id = ?
		ORDER BY CASE m.role WHEN 'owner' THEN 0 WHEN 'editor' THEN 1 ELSE 2 END, lower(u.display_name)`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		var m Member
		var av int64
		if err := rows.Scan(&m.User.ID, &m.User.Username, &m.User.DisplayName, &av, &m.Role); err != nil {
			return nil, err
		}
		if m.User.DisplayName == "" {
			m.User.DisplayName = m.User.Username
		}
		m.User.AvatarURL = users.AvatarURL(m.User.ID, av)
		out = append(out, m)
	}
	return out, rows.Err()
}

// parentProject resolves a nesting request: a project the actor can see,
// which isn't the project itself or beneath it.
func (st *Store) parentProject(ctx context.Context, q kernel.Queryer, actor *kernel.Actor, childID int64, ref kernel.Opt[string]) (*int64, error) {
	if !ref.Set || ref.Value == nil || strings.TrimSpace(*ref.Value) == "" {
		return nil, nil
	}
	parent, err := st.ByRef(ctx, q, strings.TrimSpace(*ref.Value))
	if err != nil {
		return nil, err
	}
	if err := st.RequireRole(ctx, q, actor, parent.ID, kernel.RoleViewer); err != nil {
		return nil, err
	}
	if childID != 0 {
		var cyc int
		if err := q.QueryRowContext(ctx, `WITH RECURSIVE anc(id, parent_id) AS (SELECT id, parent_id FROM projects WHERE id = ?
			UNION SELECT x.id, x.parent_id FROM projects x JOIN anc a ON x.id = a.parent_id)
			SELECT count(*) FROM anc WHERE id = ?`, parent.ID, childID).Scan(&cyc); err != nil {
			return nil, err
		}
		if cyc > 0 {
			return nil, kernel.Invalid("a project can't be nested under itself or one of its sub-projects")
		}
	}
	return &parent.ID, nil
}

func (st *Store) ensureAnotherOwner(ctx context.Context, t *kernel.Tx, projectID, userID int64) error {
	var owners, isOwner int
	if err := t.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(user_id = ?), 0) FROM project_members WHERE project_id = ? AND role = 'owner'`, userID, projectID).Scan(&owners, &isOwner); err != nil {
		return err
	}
	if isOwner == 1 && owners == 1 {
		return kernel.Invalid("a project needs at least one owner")
	}
	return nil
}

func (st *Store) reorderStatus(ctx context.Context, t *kernel.Tx, projectID, statusID int64, pos int) error {
	sts, err := st.Statuses(ctx, t, projectID)
	if err != nil {
		return err
	}
	ids := []int64{}
	for _, s := range sts {
		if s.ID != statusID {
			ids = append(ids, s.ID)
		}
	}
	pos = min(max(pos, 0), len(ids))
	ids = append(ids[:pos], append([]int64{statusID}, ids[pos:]...)...)
	for i, id := range ids {
		if _, err := t.ExecContext(ctx, `UPDATE statuses SET position = ? WHERE id = ?`, i, id); err != nil {
			return err
		}
	}
	return nil
}

// ListTags returns tag names used in the projects the actor belongs to,
// most used first, so pickers can suggest tags from other projects.
func (s *Service) ListTags(ctx context.Context, actor *kernel.Actor) ([]TagUse, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	member, margs := actor.MemberProjects(kernel.RoleViewer)
	// #nosec G202 -- member is placeholders; values are bound
	rows, err := s.st.k.DB.R.QueryContext(ctx, `WITH mine AS (SELECT id FROM labels
			WHERE ? OR project_id IN `+member+`)
		SELECT l.name, min(l.color), (SELECT count(*) FROM issue_labels il WHERE il.label_id IN
			(SELECT m.id FROM mine m JOIN labels l2 ON l2.id = m.id WHERE lower(l2.name) = lower(l.name)))
		FROM labels l WHERE l.id IN (SELECT id FROM mine)
		GROUP BY lower(l.name) ORDER BY 3 DESC, lower(l.name) LIMIT 500`, append([]any{actor.IsAdmin()}, margs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TagUse{}
	for rows.Next() {
		var t TagUse
		if err := rows.Scan(&t.Name, &t.Color, &t.Count); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListProjects returns projects the actor is a member of, plus projects
// where something has been shared with them.
func (s *Service) ListProjects(ctx context.Context, actor *kernel.Actor, includeArchived bool) ([]*Project, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	// #nosec G202 -- projectCols is a constant; values are bound
	q := `SELECT ` + prefixCols("p.", projectCols) + `,
		COALESCE(m.role, CASE WHEN ? THEN 'owner' ELSE 'guest' END),
		(SELECT count(*) FROM issues i JOIN statuses st ON st.id = i.status_id
		  WHERE i.project_id = p.id AND st.category NOT IN ('done','canceled')),
		max(p.updated_at, COALESCE((SELECT max(i.updated_at) FROM issues i WHERE i.project_id = p.id), 0))
		FROM projects p
		LEFT JOIN project_members m ON m.project_id = p.id AND m.user_id = ?
		WHERE (? OR m.user_id IS NOT NULL OR EXISTS (
			SELECT 1 FROM issue_shares sh JOIN issues i ON i.id = sh.issue_id WHERE sh.user_id = ? AND i.project_id = p.id))
		  AND (? OR p.archived = 0)
		ORDER BY p.archived, lower(p.name)`
	admin := actor.IsAdmin() || actor.Scope != nil
	rows, err := s.st.k.DB.R.QueryContext(ctx, q, admin, actor.ID(), admin, actor.ID(), includeArchived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Project{}
	for rows.Next() {
		var p Project
		var settings string
		var c, u, active int64
		var parent sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Key, &p.Name, &p.Description, &p.Color, &p.Icon, &p.Background, &p.Archived, &settings, &c, &u, &parent, &p.Look, &p.Role, &p.OpenIssues, &active); err != nil {
			return nil, err
		}
		p.ParentID = kernel.PtrInt(parent)
		at := kernel.MillisToTime(active)
		p.ActiveAt = &at
		_ = json.Unmarshal([]byte(settings), &p.Settings)
		p.Settings.fill()
		p.CreatedAt, p.UpdatedAt = kernel.MillisToTime(c), kernel.MillisToTime(u)
		if actor.Scope != nil {
			if actor.Scope[p.ID] == kernel.RoleNone {
				continue
			}
			p.Role = RoleNames[actor.Scope[p.ID]]
		}
		out = append(out, &p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	for _, p := range out {
		if p.Role == "guest" {
			if s.st.hooks.GuestOpenCount != nil {
				if p.OpenIssues, err = s.st.hooks.GuestOpenCount(ctx, actor, p.Key); err != nil {
					return nil, err
				}
			}
			p.ActiveAt = &p.UpdatedAt
		}
	}
	return out, nil
}

// FindProjects resolves what someone calls a project: its key, its name,
// a repo attached to it (owner/name), or that repo's name alone. Only the
// best kind of match counts (key, then name, then repo, then repo name;
// names also match ignoring case, spaces and punctuation), so a project
// called "web" wins over a repo called web. Projects nested under a match
// follow it, marked "sub-project". repoOnly matches attached repos'
// owner/name and nothing else (for a checkout's remote).
func (s *Service) FindProjects(ctx context.Context, actor *kernel.Actor, ref string, repoOnly bool) ([]*Project, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return []*Project{}, nil
	}
	all, err := s.ListProjects(ctx, actor, false)
	if err != nil {
		return nil, err
	}
	rows, err := s.st.k.DB.R.QueryContext(ctx, `SELECT project_id, repo FROM project_repos`)
	if err != nil {
		return nil, err
	}
	repos := map[int64][]string{}
	for rows.Next() {
		var id int64
		var repo string
		if err := rows.Scan(&id, &repo); err != nil {
			_ = rows.Close()
			return nil, err
		}
		repos[id] = append(repos[id], repo)
	}
	rerr := rows.Err()
	_ = rows.Close()
	if rerr != nil {
		return nil, rerr
	}
	loose := looseName
	path := MatchRef(all, ref)
	tiers := []struct {
		by    string
		match func(p *Project) bool
	}{
		{"key", func(p *Project) bool { return strings.EqualFold(p.Key, ref) }},
		{"name", func(p *Project) bool { return strings.EqualFold(p.Name, ref) }},
		{"repo", func(p *Project) bool {
			return slices.ContainsFunc(repos[p.ID], func(r string) bool { return strings.EqualFold(r, ref) })
		}},
		{"path", func(p *Project) bool { return strings.Contains(ref, "/") && slices.Contains(path, p) }},
		{"repo_name", func(p *Project) bool {
			return slices.ContainsFunc(repos[p.ID], func(r string) bool { _, n := repoNamespace(r); return strings.EqualFold(n, ref) })
		}},
		{"name", func(p *Project) bool { return loose(ref) != "" && loose(p.Name) == loose(ref) }},
		{"repo_name", func(p *Project) bool {
			return loose(ref) != "" && slices.ContainsFunc(repos[p.ID], func(r string) bool { _, n := repoNamespace(r); return loose(n) == loose(ref) })
		}},
	}
	if repoOnly {
		tiers = tiers[2:3]
	}
	var out []*Project
	for _, t := range tiers {
		for _, p := range all {
			if t.match(p) {
				p.MatchedBy = t.by
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			break
		}
	}
	seen := map[int64]bool{}
	for _, p := range out {
		seen[p.ID] = true
	}
	for i := 0; i < len(out); i++ {
		for _, p := range all {
			if p.ParentID != nil && *p.ParentID == out[i].ID && !seen[p.ID] {
				seen[p.ID] = true
				p.MatchedBy = "sub-project"
				out = append(out, p)
			}
		}
	}
	if out == nil {
		out = []*Project{}
	}
	return out, nil
}

// GetProject returns a project with its statuses, labels, members and sprints.
func (s *Service) GetProject(ctx context.Context, actor *kernel.Actor, ref string) (*Project, error) {
	p, err := s.st.ByRef(ctx, s.st.k.DB.R, ref)
	if err != nil {
		return nil, err
	}
	role, err := s.st.Role(ctx, s.st.k.DB.R, actor, p.ID)
	if err != nil {
		return nil, err
	}
	p.Role = RoleNames[role]
	if role == kernel.RoleNone {
		if !s.st.HasShare(ctx, s.st.k.DB.R, actor, p.ID) {
			return nil, kernel.NotFound("project " + ref)
		}
		p.Role = "guest"
	}
	if p.Statuses, err = s.st.Statuses(ctx, s.st.k.DB.R, p.ID); err != nil {
		return nil, err
	}
	if p.Labels, err = s.st.Labels(ctx, s.st.k.DB.R, p.ID); err != nil {
		return nil, err
	}
	if s.st.hooks.ListSprints != nil {
		if p.Sprints, err = s.st.hooks.ListSprints(ctx, s.st.k.DB.R, p.ID, false); err != nil {
			return nil, err
		}
	} else {
		p.Sprints = []*Sprint{}
	}
	if role == kernel.RoleNone {
		p.Members = []Member{}
		if s.st.hooks.GuestOpenCount != nil {
			p.OpenIssues, err = s.st.hooks.GuestOpenCount(ctx, actor, p.Key)
			return p, err
		}
		return p, nil
	}
	if p.Members, err = s.st.Members(ctx, s.st.k.DB.R, p.ID); err != nil {
		return nil, err
	}
	if err := s.st.k.DB.R.QueryRowContext(ctx, `SELECT count(*) FROM issues i JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ? AND st.category NOT IN ('done','canceled')`, p.ID).Scan(&p.OpenIssues); err != nil {
		return nil, err
	}
	return p, nil
}

// CreateProject makes a project with default statuses and automations; the
// creator becomes its owner.
func (s *Service) CreateProject(ctx context.Context, actor *kernel.Actor, in Input) (*Project, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if in.Name == nil || strings.TrimSpace(*in.Name) == "" {
		return nil, kernel.Invalid("project name is required")
	}
	name := strings.TrimSpace(*in.Name)
	key := ""
	if in.Key != nil {
		key = strings.ToUpper(strings.TrimSpace(*in.Key))
	}
	autoKey := key == ""
	if autoKey {
		key = SuggestKey(name)
	}
	if !keyRE.MatchString(key) {
		return nil, kernel.Invalid("project key must be 2-10 capital letters or digits, starting with a letter")
	}
	color := ""
	if in.Color != nil && *in.Color != "" {
		if !colorRE.MatchString(*in.Color) {
			return nil, kernel.Invalid("color must be #rrggbb")
		}
		color = *in.Color
	}
	look := LookAuto
	if color != "" || kernel.TrimDeref(in.Icon) != "" || kernel.TrimDeref(in.Background) != "" {
		look = LookCustom
	}
	settings := Settings{}
	if in.Settings != nil {
		settings = *in.Settings
	}
	if in.Settings == nil || (in.settingsJSON != nil && !hasJSONKey(in.settingsJSON, "auto_title")) {
		settings.AutoTitle = true
	}
	if in.Settings == nil || (in.settingsJSON != nil && !hasJSONKey(in.settingsJSON, "auto_prep")) {
		settings.AutoPrep = true
	}
	if err := settings.validate(); err != nil {
		return nil, err
	}
	settings.fill()
	var id int64
	err := s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		now := s.st.k.NowMS()
		if autoKey {
			base := key
			for n := 2; ; n++ {
				var exists int
				if err := t.QueryRowContext(ctx, `SELECT count(*) FROM projects WHERE key = ?`, key).Scan(&exists); err != nil {
					return err
				}
				if exists == 0 {
					break
				}
				key = base + strconv.Itoa(n)
			}
		}
		desc, icon, bg := kernel.TrimDeref(in.Description), kernel.TrimDeref(in.Icon), kernel.TrimDeref(in.Background)
		if color == "" {
			color = DefaultLook(key).Color
		}
		if look == LookAuto {
			taken, err := takenLooks(ctx, t, 0)
			if err != nil {
				return err
			}
			l := PickLook(&Project{Key: key, Name: name, Description: desc}, taken, LookChoice{})
			if err := l.Validate(); err != nil {
				return err
			}
			icon, color, bg, look = l.Icon, l.Color, l.Background, LookGenerated
		}
		var by any
		if actor.ID() != 0 {
			by = actor.ID()
		}
		parent, err := s.st.parentProject(ctx, t, actor, 0, in.Parent)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `INSERT INTO projects(key, name, description, color, icon, background, look, settings, created_by, created_at, updated_at, parent_id)
			VALUES (?,?,?,?,?,?,?,'{}',?,?,?,?)`, key, name, desc, color, icon, bg, look, by, now, now, kernel.NullInt(parent))
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return kernel.Invalid("project key %s is already used", key)
			}
			return err
		}
		id, _ = res.LastInsertId()
		if actor.ID() != 0 {
			if _, err := t.ExecContext(ctx, `INSERT INTO project_members(project_id, user_id, role, created_at) VALUES (?,?,'owner',?)`, id, actor.ID(), now); err != nil {
				return err
			}
		}
		var todoID, backlogID int64
		for i, st := range DefaultStatuses {
			res, err := t.ExecContext(ctx, `INSERT INTO statuses(project_id, name, category, color, position) VALUES (?,?,?,?,?)`, id, st.Name, st.Category, st.Color, i)
			if err != nil {
				return err
			}
			sid, _ := res.LastInsertId()
			switch st.Category {
			case CatTodo:
				todoID = sid
			case CatBacklog:
				backlogID = sid
			}
		}
		settings.DefaultStatusID = todoID
		if settings.Mode == "sprints" {
			settings.DefaultStatusID = backlogID
		}
		b, _ := json.Marshal(settings)
		if _, err := t.ExecContext(ctx, `UPDATE projects SET settings = ? WHERE id = ?`, string(b), id); err != nil {
			return err
		}
		for _, tag := range DefaultTags {
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO labels(project_id, name, color) VALUES (?,?,?)`, id, tag.Name, tag.Color); err != nil {
				return err
			}
		}
		if s.st.hooks.CreateDefaultAutomations != nil {
			if err := s.st.hooks.CreateDefaultAutomations(ctx, t, id); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{Kind: EvCreated, ProjectID: id, New: name, Data: map[string]any{"project": id, "key": key, "name": name}})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetProject(ctx, actor, kernel.Itoa64(id))
}

// UpdateProject edits a project's name, style, settings or archived state.
func (s *Service) UpdateProject(ctx context.Context, actor *kernel.Actor, ref string, in Input) (*Project, error) {
	p, err := s.st.ByRef(ctx, s.st.k.DB.R, ref)
	if err != nil {
		return nil, err
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, p.ID, kernel.RoleOwner); err != nil {
		return nil, err
	}
	sets, args := []string{}, []any{}
	targetName, targetKey := p.Name, p.Key
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			return nil, kernel.Invalid("project name is required")
		}
		targetName = strings.TrimSpace(*in.Name)
		sets, args = append(sets, "name = ?"), append(args, targetName)
	}
	var newKey string
	if in.Key != nil {
		k := strings.ToUpper(strings.TrimSpace(*in.Key))
		if !strings.EqualFold(k, p.Key) {
			if !keyRE.MatchString(k) {
				return nil, kernel.Invalid("project key must be 2-10 capital letters or digits, starting with a letter")
			}
			newKey = k
			targetKey = k
		}
	}
	if in.Description != nil {
		sets, args = append(sets, "description = ?"), append(args, *in.Description)
	}
	lookChanged := false
	if in.Color != nil {
		if !colorRE.MatchString(*in.Color) {
			return nil, kernel.Invalid("color must be #rrggbb")
		}
		sets, args = append(sets, "color = ?"), append(args, *in.Color)
		lookChanged = lookChanged || !strings.EqualFold(*in.Color, p.Color)
	}
	if in.Icon != nil {
		sets, args = append(sets, "icon = ?"), append(args, *in.Icon)
		lookChanged = lookChanged || *in.Icon != p.Icon
	}
	if in.Background != nil {
		if len(*in.Background) > 2000 {
			return nil, kernel.Invalid("background is too long")
		}
		sets, args = append(sets, "background = ?"), append(args, *in.Background)
		lookChanged = lookChanged || *in.Background != p.Background
	}
	if lookChanged {
		sets, args = append(sets, "look = ?"), append(args, LookCustom)
	}
	if in.Archived != nil {
		sets, args = append(sets, "archived = ?"), append(args, kernel.BoolInt(*in.Archived))
	}
	if in.Parent.Set {
		parent, err := s.st.parentProject(ctx, s.st.k.DB.R, actor, p.ID, in.Parent)
		if err != nil {
			return nil, err
		}
		sets, args = append(sets, "parent_id = ?"), append(args, kernel.NullInt(parent))
	}
	if len(sets) > 0 || newKey != "" || in.Settings != nil {
		err := s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
			sets2 := append([]string(nil), sets...)
			args2 := append([]any(nil), args...)
			var agentsPaused *bool
			var settingsDiff []string
			autoEstimateOn := false
			curName, curKey := targetName, targetKey

			if in.Settings != nil || newKey != "" {
				// Re-read current row inside the serialized write tx so
				// concurrent partial PATCHes merge without losing updates
				// and key renames alias the live DB key rather than stale p.Key.
				var dbName, dbKey, rawSettings string
				if err := t.QueryRowContext(ctx, `SELECT name, key, settings FROM projects WHERE id = ?`, p.ID).Scan(&dbName, &dbKey, &rawSettings); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return kernel.ErrNotFound
					}
					return err
				}
				if in.Name == nil {
					curName = dbName
				}
				if newKey == "" {
					curKey = dbKey
				}
				if newKey != "" {
					if !strings.EqualFold(newKey, dbKey) {
						if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO issue_aliases(project_key, number, issue_id)
							SELECT ?, number, id FROM issues WHERE project_id = ?`, dbKey, p.ID); err != nil {
							return err
						}
						sets2, args2 = append(sets2, "key = ?"), append(args2, newKey)
						curKey = newKey
					} else {
						curKey = dbKey
					}
				}
				if in.Settings != nil {
					var curSettings Settings
					_ = json.Unmarshal([]byte(rawSettings), &curSettings)
					curSettings.fill()

					st := *in.Settings
					if in.settingsJSON != nil {
						st = curSettings
						if curSettings.StalledJobs != nil {
							cp := *curSettings.StalledJobs
							st.StalledJobs = &cp
						}
						if err := strictUnmarshal(in.settingsJSON, &st); err != nil {
							return kernel.Invalid("settings: %v", err)
						}
					}
					if st.Mode == "" {
						st.Mode = curSettings.Mode
					}
					if st.SprintDays == 0 {
						st.SprintDays = curSettings.SprintDays
					}
					if st.VelocityWeeks == 0 {
						st.VelocityWeeks = curSettings.VelocityWeeks
					}
					if st.DoneVisibleDays == 0 {
						st.DoneVisibleDays = curSettings.DoneVisibleDays
					}
					if err := st.validate(); err != nil {
						return err
					}
					st.fill()
					if st.DefaultStatusID != 0 {
						var n int
						if err := t.QueryRowContext(ctx, `SELECT count(*) FROM statuses WHERE id = ? AND project_id = ?`, st.DefaultStatusID, p.ID).Scan(&n); err != nil {
							return err
						}
						if n == 0 {
							return kernel.Invalid("default status is not in this project")
						}
					} else {
						st.DefaultStatusID = curSettings.DefaultStatusID
					}
					b, _ := json.Marshal(st)
					sets2, args2 = append(sets2, "settings = ?"), append(args2, string(b))
					if st.AgentsPaused != curSettings.AgentsPaused {
						agentsPaused = &st.AgentsPaused
					}
					settingsDiff = diffProjectSettings(curSettings, st)
					autoEstimateOn = st.AutoEstimate && !curSettings.AutoEstimate
				}
			}

			if len(sets2) == 0 {
				return nil
			}
			sets2, args2 = append(sets2, "updated_at = ?"), append(args2, s.st.k.NowMS(), p.ID)
			_, err := t.ExecContext(ctx, `UPDATE projects SET `+strings.Join(sets2, ", ")+` WHERE id = ?`, args2...)
			if err != nil && strings.Contains(err.Error(), "UNIQUE") {
				return kernel.Invalid("that project key is already used")
			}
			if err == nil {
				ev := &kernel.Event{Kind: EvUpdated, ProjectID: p.ID}
				if autoEstimateOn {
					ev.Field, ev.New = "auto_estimate", "on"
				}
				t.Emit(ev)
				if agentsPaused != nil {
					action, detail := "project.agents_resumed", "agents take new work here again"
					if *agentsPaused {
						action, detail = "project.agents_paused", "agents take no new work here"
					}
					t.Audit(kernel.AuditEntry{Action: action, Category: kernel.AuditControl, ProjectID: p.ID, TargetType: "project",
						TargetID: p.ID, Target: curName, URL: "/p/" + curKey + "/settings", Detail: detail})
				}
				if len(settingsDiff) > 0 {
					for _, chunk := range chunkAuditDetails(settingsDiff, 280) {
						t.Audit(kernel.AuditEntry{
							Action:     "project.settings",
							Category:   kernel.AuditSettings,
							ProjectID:  p.ID,
							TargetType: "project",
							TargetID:   p.ID,
							Target:     curName,
							URL:        "/p/" + curKey + "/settings",
							Detail:     chunk,
						})
					}
				}
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return s.GetProject(ctx, actor, kernel.Itoa64(p.ID))
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func stallPolicyEqual(a, b *StallPolicy) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// diffProjectSettings returns human-readable transitions for each Settings
// field that changed, excluding AgentsPaused (audited separately under
// AuditControl as project.agents_paused / project.agents_resumed).
func diffProjectSettings(old, next Settings) []string {
	var out []string
	if old.Mode != next.Mode {
		out = append(out, "mode: "+old.Mode+" -> "+next.Mode)
	}
	if old.SprintDays != next.SprintDays {
		out = append(out, "sprint_days: "+strconv.Itoa(old.SprintDays)+" -> "+strconv.Itoa(next.SprintDays))
	}
	if old.VelocityWeeks != next.VelocityWeeks {
		out = append(out, "velocity_weeks: "+strconv.Itoa(old.VelocityWeeks)+" -> "+strconv.Itoa(next.VelocityWeeks))
	}
	if old.DefaultPoints != next.DefaultPoints {
		out = append(out, "default_points: "+strconv.FormatFloat(old.DefaultPoints, 'f', -1, 64)+" -> "+strconv.FormatFloat(next.DefaultPoints, 'f', -1, 64))
	}
	if old.DoneVisibleDays != next.DoneVisibleDays {
		out = append(out, "done_visible_days: "+strconv.Itoa(old.DoneVisibleDays)+" -> "+strconv.Itoa(next.DoneVisibleDays))
	}
	if old.DefaultStatusID != next.DefaultStatusID {
		out = append(out, "default_status_id: "+strconv.FormatInt(old.DefaultStatusID, 10)+" -> "+strconv.FormatInt(next.DefaultStatusID, 10))
	}
	addBool := func(name string, prev, cur bool) {
		if prev != cur {
			out = append(out, name+": "+onOff(prev)+" -> "+onOff(cur))
		}
	}
	addBool("auto_estimate", old.AutoEstimate, next.AutoEstimate)
	addBool("auto_title", old.AutoTitle, next.AutoTitle)
	addBool("auto_prep", old.AutoPrep, next.AutoPrep)
	addBool("auto_relate", old.AutoRelate, next.AutoRelate)
	addBool("audit_prs", old.AuditPRs, next.AuditPRs)
	addBool("ci_runners", old.CIRunners, next.CIRunners)
	addBool("shared_setup", !old.NoSharedSetup, !next.NoSharedSetup)
	addBool("agent_instructions", !old.NoAgentInstructions, !next.NoAgentInstructions)
	addBool("recurring_checks", !old.NoRecurringChecks, !next.NoRecurringChecks)
	addBool("pr_overlap_reconcile", !old.NoPROverlapReconcile, !next.NoPROverlapReconcile)
	if old.DevEnvURL != next.DevEnvURL {
		if next.DevEnvURL == "" {
			out = append(out, "dev_env_url: cleared")
		} else {
			out = append(out, "dev_env_url: "+clipRunes(next.DevEnvURL, 80))
		}
	}
	if old.AutopilotPrompt != next.AutopilotPrompt {
		if next.AutopilotPrompt == "" {
			out = append(out, "autopilot_prompt: cleared")
		} else {
			out = append(out, "autopilot_prompt: updated")
		}
	}
	if old.AutopilotDone != next.AutopilotDone {
		if next.AutopilotDone == "" {
			out = append(out, "autopilot_done: cleared")
		} else {
			out = append(out, "autopilot_done: updated")
		}
	}
	if !stallPolicyEqual(old.StalledJobs, next.StalledJobs) {
		if next.StalledJobs == nil {
			out = append(out, "stalled_jobs: cleared")
		} else {
			out = append(out, "stalled_jobs: updated")
		}
	}
	return out
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// chunkAuditDetails packs diff items into comma-separated strings each at most
// maxRunes long so kernel.Tx.Audit's 300-rune excerpt limit never silently
// drops later changed settings.
func chunkAuditDetails(items []string, maxRunes int) []string {
	var chunks []string
	var cur strings.Builder
	curRunes := 0
	for _, it := range items {
		itRunes := len([]rune(it))
		if curRunes > 0 && curRunes+2+itRunes > maxRunes {
			chunks = append(chunks, cur.String())
			cur.Reset()
			curRunes = 0
		}
		if curRunes > 0 {
			cur.WriteString(", ")
			curRunes += 2
		}
		cur.WriteString(it)
		curRunes += itRunes
	}
	if curRunes > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

// DeleteProject permanently removes a project and its issues (owner only).
// Its repos aren't attached again by automatic projects.
func (s *Service) DeleteProject(ctx context.Context, actor *kernel.Actor, ref string) error {
	p, err := s.st.ByRef(ctx, s.st.k.DB.R, ref)
	if err != nil {
		return err
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, p.ID, kernel.RoleOwner); err != nil {
		return err
	}
	return s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		if s.st.hooks.BeforeDeleteProject != nil {
			if err := s.st.hooks.BeforeDeleteProject(ctx, t, p.ID); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO forge_repo_ignores(forge_id, repo, created_at)
			SELECT pr.forge_id, pr.repo, ? FROM project_repos pr WHERE pr.project_id = ? AND NOT EXISTS (
				SELECT 1 FROM project_repos o WHERE o.forge_id = pr.forge_id AND lower(o.repo) = lower(pr.repo) AND o.project_id != pr.project_id)`,
			s.st.k.NowMS(), p.ID); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM issue_search WHERE rowid IN (SELECT id FROM issues WHERE project_id = ?)`, p.ID); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM issues WHERE project_id = ?`, p.ID); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, p.ID)
		return err
	})
}

// SetMember adds a user to a project or changes their role.
func (s *Service) SetMember(ctx context.Context, actor *kernel.Actor, projectRef, userRef, role string) error {
	p, err := s.st.ByRef(ctx, s.st.k.DB.R, projectRef)
	if err != nil {
		return err
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, p.ID, kernel.RoleOwner); err != nil {
		return err
	}
	if _, ok := RoleFromName(role); !ok {
		return kernel.Invalid("role must be owner, editor or viewer")
	}
	u, err := s.st.users.Resolve(ctx, s.st.k.DB.R, actor, userRef)
	if err != nil {
		return err
	}
	return s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		if role != "owner" {
			if err := s.st.ensureAnotherOwner(ctx, t, p.ID, u.ID); err != nil {
				return err
			}
		}
		var was string
		_ = t.QueryRowContext(ctx, `SELECT role FROM project_members WHERE project_id = ? AND user_id = ?`, p.ID, u.ID).Scan(&was)
		if _, err := t.ExecContext(ctx, `INSERT INTO project_members(project_id, user_id, role, created_at) VALUES (?,?,?,?)
			ON CONFLICT(project_id, user_id) DO UPDATE SET role = excluded.role`, p.ID, u.ID, role, s.st.k.NowMS()); err != nil {
			return err
		}
		if was != role {
			detail := "added " + u.Name() + " as " + role
			if was != "" {
				detail = u.Name() + " is now " + role + " (was " + was + ")"
			}
			t.Audit(kernel.AuditEntry{Action: "member.set", Category: kernel.AuditAccess, ProjectID: p.ID, TargetType: "user", TargetID: u.ID,
				Target: u.Name(), Detail: detail})
		}
		t.Emit(&kernel.Event{Kind: EvMember, ProjectID: p.ID, Field: "member", Old: u.Username, New: role, Data: map[string]any{"user_id": u.ID}})
		t.Emit(&kernel.Event{Kind: EvUpdated, ProjectID: p.ID})
		return nil
	})
}

// RemoveMember removes a user from a project.
func (s *Service) RemoveMember(ctx context.Context, actor *kernel.Actor, projectRef, userRef string) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	p, err := s.st.ByRef(ctx, s.st.k.DB.R, projectRef)
	if err != nil {
		return err
	}
	u, err := s.st.users.Resolve(ctx, s.st.k.DB.R, actor, userRef)
	if err != nil {
		return err
	}
	if u.ID != actor.ID() {
		if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, p.ID, kernel.RoleOwner); err != nil {
			return err
		}
	}
	return s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		if err := s.st.ensureAnotherOwner(ctx, t, p.ID, u.ID); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM project_members WHERE project_id = ? AND user_id = ?`, p.ID, u.ID); err != nil {
			return err
		}
		detail := "removed " + u.Name()
		if u.ID == actor.ID() {
			detail = "left the project"
		}
		t.Audit(kernel.AuditEntry{Action: "member.remove", Category: kernel.AuditAccess, ProjectID: p.ID, TargetType: "user", TargetID: u.ID,
			Target: u.Name(), Detail: detail})
		t.Emit(&kernel.Event{Kind: EvMember, ProjectID: p.ID, Field: "member", Old: u.Username, Data: map[string]any{"user_id": u.ID}})
		t.Emit(&kernel.Event{Kind: EvUpdated, ProjectID: p.ID})
		return nil
	})
}

// CreateStatus adds a status to a project.
func (s *Service) CreateStatus(ctx context.Context, actor *kernel.Actor, projectRef string, in StatusInput) (*Status, error) {
	p, err := s.st.ByRef(ctx, s.st.k.DB.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, p.ID, kernel.RoleOwner); err != nil {
		return nil, err
	}
	name := kernel.TrimDeref(in.Name)
	if name == "" {
		return nil, kernel.Invalid("status name is required")
	}
	cat := CatTodo
	if in.Category != nil {
		cat = *in.Category
	}
	if !ValidCategory(cat) {
		return nil, kernel.Invalid("category must be one of %s", strings.Join(Categories, ", "))
	}
	color := kernel.TrimDeref(in.Color)
	var st Status
	err = s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		pos := 0
		if in.Position != nil {
			pos = *in.Position
			if _, err := t.ExecContext(ctx, `UPDATE statuses SET position = position + 1 WHERE project_id = ? AND position >= ?`, p.ID, pos); err != nil {
				return err
			}
		} else {
			if err := t.QueryRowContext(ctx, `SELECT coalesce(max(position), -1) + 1 FROM statuses WHERE project_id = ?`, p.ID).Scan(&pos); err != nil {
				return err
			}
		}
		res, err := t.ExecContext(ctx, `INSERT INTO statuses(project_id, name, category, color, position) VALUES (?,?,?,?,?)`, p.ID, name, cat, color, pos)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return kernel.Invalid("a status named %q already exists", name)
			}
			return err
		}
		id, _ := res.LastInsertId()
		st = Status{ID: id, Name: name, Category: cat, Color: color, Position: pos}
		t.Emit(&kernel.Event{Kind: EvUpdated, ProjectID: p.ID})
		return nil
	})
	return &st, err
}

// UpdateStatus renames, recolors, recategorizes or moves a status.
func (s *Service) UpdateStatus(ctx context.Context, actor *kernel.Actor, statusID int64, in StatusInput) error {
	var projectID int64
	var oldPos int
	if err := s.st.k.DB.R.QueryRowContext(ctx, `SELECT project_id, position FROM statuses WHERE id = ?`, statusID).Scan(&projectID, &oldPos); err != nil {
		return kernel.NotFound("status")
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, projectID, kernel.RoleOwner); err != nil {
		return err
	}
	return s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		if in.Name != nil {
			if strings.TrimSpace(*in.Name) == "" {
				return kernel.Invalid("status name is required")
			}
			if _, err := t.ExecContext(ctx, `UPDATE statuses SET name = ? WHERE id = ?`, strings.TrimSpace(*in.Name), statusID); err != nil {
				if strings.Contains(err.Error(), "UNIQUE") {
					return kernel.Invalid("a status with that name already exists")
				}
				return err
			}
		}
		if in.Category != nil {
			if !ValidCategory(*in.Category) {
				return kernel.Invalid("category must be one of %s", strings.Join(Categories, ", "))
			}
			if _, err := t.ExecContext(ctx, `UPDATE statuses SET category = ? WHERE id = ?`, *in.Category, statusID); err != nil {
				return err
			}
			now := s.st.k.NowMS()
			q, args := `UPDATE issues SET resolved_at = NULL WHERE status_id = ?`, []any{statusID}
			if IsClosed(*in.Category) {
				q, args = `UPDATE issues SET resolved_at = coalesce(resolved_at, ?) WHERE status_id = ?`, []any{now, statusID}
			}
			if _, err := t.ExecContext(ctx, q, args...); err != nil {
				return err
			}
		}
		if in.Color != nil {
			if _, err := t.ExecContext(ctx, `UPDATE statuses SET color = ? WHERE id = ?`, *in.Color, statusID); err != nil {
				return err
			}
		}
		if in.Position != nil && *in.Position != oldPos {
			if err := s.st.reorderStatus(ctx, t, projectID, statusID, *in.Position); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{Kind: EvUpdated, ProjectID: projectID})
		return nil
	})
}

// DeleteStatus removes a status, moving its issues to another status.
func (s *Service) DeleteStatus(ctx context.Context, actor *kernel.Actor, statusID, moveTo int64) error {
	var projectID int64
	if err := s.st.k.DB.R.QueryRowContext(ctx, `SELECT project_id FROM statuses WHERE id = ?`, statusID).Scan(&projectID); err != nil {
		return kernel.NotFound("status")
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, projectID, kernel.RoleOwner); err != nil {
		return err
	}
	return s.st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var n int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM statuses WHERE project_id = ?`, projectID).Scan(&n); err != nil {
			return err
		}
		if n <= 1 {
			return kernel.Invalid("a project needs at least one status")
		}
		ids, err := kernel.QueryIDs(ctx, t, `SELECT id FROM issues WHERE status_id = ?`, statusID)
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			var target string
			err := t.QueryRowContext(ctx, `SELECT name FROM statuses WHERE id = ? AND project_id = ? AND id != ?`, moveTo, projectID, statusID).Scan(&target)
			if errors.Is(err, sql.ErrNoRows) {
				return kernel.Invalid("choose another status in this project to move its %d issues to", len(ids))
			} else if err != nil {
				return err
			}
			if s.st.hooks.MoveStatusIssues != nil {
				if err := s.st.hooks.MoveStatusIssues(ctx, t, actor, statusID, target); err != nil {
					return err
				}
			} else if _, err := t.ExecContext(ctx, `UPDATE issues SET status_id = ? WHERE status_id = ?`, moveTo, statusID); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM statuses WHERE id = ?`, statusID); err != nil {
			return err
		}
		p, err := s.st.ByID(ctx, t, projectID)
		if err != nil {
			return err
		}
		if p.Settings.DefaultStatusID == statusID {
			var first int64
			if err := t.QueryRowContext(ctx, `SELECT id FROM statuses WHERE project_id = ? ORDER BY position LIMIT 1`, projectID).Scan(&first); err != nil {
				return err
			}
			p.Settings.DefaultStatusID = first
			b, err := json.Marshal(p.Settings)
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE projects SET settings = ? WHERE id = ?`, string(b), projectID); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{Kind: EvUpdated, ProjectID: projectID})
		return nil
	})
}

// CreateLabel adds a label to a project.
func (s *Service) CreateLabel(ctx context.Context, actor *kernel.Actor, projectRef string, in LabelInput) (*Label, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	p, err := s.st.ByRef(ctx, s.st.k.DB.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, p.ID, kernel.RoleEditor); err != nil {
		return nil, err
	}
	name := kernel.TrimDeref(in.Name)
	if name == "" {
		return nil, kernel.Invalid("label name is required")
	}
	color := "#64748b"
	if in.Color != nil && colorRE.MatchString(*in.Color) {
		color = *in.Color
	}
	res, err := s.st.k.DB.W.ExecContext(ctx, `INSERT INTO labels(project_id, name, color) VALUES (?,?,?)`, p.ID, name, color)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, kernel.Invalid("label %q already exists", name)
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	if s.st.hooks.PublishEvent != nil {
		s.st.hooks.PublishEvent(&kernel.Event{Kind: EvUpdated, ProjectID: p.ID})
	}
	return &Label{ID: id, Name: name, Color: color}, nil
}

// UpdateLabel renames or recolors a label.
func (s *Service) UpdateLabel(ctx context.Context, actor *kernel.Actor, labelID int64, in LabelInput) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	var projectID int64
	if err := s.st.k.DB.R.QueryRowContext(ctx, `SELECT project_id FROM labels WHERE id = ?`, labelID).Scan(&projectID); err != nil {
		return kernel.NotFound("label")
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, projectID, kernel.RoleEditor); err != nil {
		return err
	}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return kernel.Invalid("label name is required")
		}
		if _, err := s.st.k.DB.W.ExecContext(ctx, `UPDATE labels SET name = ? WHERE id = ?`, name, labelID); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return kernel.Invalid("a label with that name already exists")
			}
			return err
		}
	}
	if in.Color != nil && colorRE.MatchString(*in.Color) {
		if _, err := s.st.k.DB.W.ExecContext(ctx, `UPDATE labels SET color = ? WHERE id = ?`, *in.Color, labelID); err != nil {
			return err
		}
	}
	if s.st.hooks.PublishEvent != nil {
		s.st.hooks.PublishEvent(&kernel.Event{Kind: EvUpdated, ProjectID: projectID})
	}
	return nil
}

// DeleteLabel removes a label from a project and its issues.
func (s *Service) DeleteLabel(ctx context.Context, actor *kernel.Actor, labelID int64) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	var projectID int64
	if err := s.st.k.DB.R.QueryRowContext(ctx, `SELECT project_id FROM labels WHERE id = ?`, labelID).Scan(&projectID); err != nil {
		return kernel.NotFound("label")
	}
	if err := s.st.RequireRole(ctx, s.st.k.DB.R, actor, projectID, kernel.RoleEditor); err != nil {
		return err
	}
	_, err := s.st.k.DB.W.ExecContext(ctx, `DELETE FROM labels WHERE id = ?`, labelID)
	if s.st.hooks.PublishEvent != nil {
		s.st.hooks.PublishEvent(&kernel.Event{Kind: EvUpdated, ProjectID: projectID})
	}
	return err
}

// hasJSONKey reports whether a JSON object names key at its top level.
func hasJSONKey(obj json.RawMessage, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(obj, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}
