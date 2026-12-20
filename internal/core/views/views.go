// Package views is user-owned saved queries, optionally scoped to a project.
// It imports kernel, project, and wql (WP-ADR151, WP-2497).
package views

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/project"
	"git.jmann.me/claude/waypoint/internal/wql"
)

// View is a saved query, shown in the sidebar when pinned.
type View struct {
	ID         int64     `json:"id"`
	ProjectID  *int64    `json:"project_id"`
	ProjectKey string    `json:"project_key,omitempty"`
	Name       string    `json:"name"`
	Query      string    `json:"query"`
	Layout     string    `json:"layout"` // list, board
	Pinned     bool      `json:"pinned"`
	Position   int       `json:"position"`
	CreatedAt  time.Time `json:"created_at"`
}

// Input creates or edits a view.
type Input struct {
	Project *string `json:"project"`
	Name    *string `json:"name"`
	Query   *string `json:"query"`
	Layout  *string `json:"layout"`
	Pinned  *bool   `json:"pinned"`
}

// Service is the checked saved-views operations; core.Service embeds it.
type Service struct {
	k        *kernel.Kernel
	projects *project.Store
}

// New returns the saved-views operations backed by k and projects.
func New(k *kernel.Kernel, projects *project.Store) *Service {
	return &Service{k: k, projects: projects}
}

const viewSelect = `SELECT v.id, v.project_id, coalesce(p.key, ''), v.name, v.query, v.layout, v.pinned, v.position, v.created_at
	FROM saved_views v LEFT JOIN projects p ON p.id = v.project_id`

func scanView(r interface{ Scan(...any) error }) (View, error) {
	var v View
	var pid sql.NullInt64
	var c int64
	if err := r.Scan(&v.ID, &pid, &v.ProjectKey, &v.Name, &v.Query, &v.Layout, &v.Pinned, &v.Position, &c); err != nil {
		return View{}, err
	}
	v.ProjectID = kernel.PtrInt(pid)
	v.CreatedAt = kernel.MillisToTime(c)
	return v, nil
}

func validate(in Input) error {
	if in.Query != nil {
		if _, err := wql.Parse(*in.Query); err != nil {
			return kernel.Invalid("%s", err.Error())
		}
	}
	if in.Layout != nil && *in.Layout != "list" && *in.Layout != "board" {
		return kernel.Invalid("layout must be list or board")
	}
	return nil
}

// ListViews returns the actor's saved views.
func (s *Service) ListViews(ctx context.Context, actor *kernel.Actor) ([]View, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	rows, err := s.k.DB.R.QueryContext(ctx, viewSelect+` WHERE v.user_id = ? ORDER BY v.position, v.id`, actor.ID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []View{}
	for rows.Next() {
		v, err := scanView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// CreateView saves a query.
func (s *Service) CreateView(ctx context.Context, actor *kernel.Actor, in Input) (*View, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := validate(in); err != nil {
		return nil, err
	}
	name := kernel.TrimDeref(in.Name)
	if name == "" {
		return nil, kernel.Invalid("view name is required")
	}
	var pid any
	if in.Project != nil && *in.Project != "" {
		p, err := s.projects.ByRef(ctx, s.k.DB.R, *in.Project)
		if err != nil {
			return nil, err
		}
		if err := s.projects.RequireRole(ctx, s.k.DB.R, actor, p.ID, kernel.RoleViewer); err != nil {
			return nil, err
		}
		pid = p.ID
	}
	layout := "list"
	if in.Layout != nil {
		layout = *in.Layout
	}
	pinned := in.Pinned == nil || *in.Pinned
	var out View
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		res, err := t.ExecContext(ctx, `INSERT INTO saved_views(user_id, project_id, name, query, layout, pinned, position, created_at)
			VALUES (?,?,?,?,?,?,(SELECT coalesce(max(position), 0) + 1 FROM saved_views WHERE user_id = ?),?)`,
			actor.ID(), pid, name, kernel.TrimDeref(in.Query), layout, kernel.BoolInt(pinned), actor.ID(), s.k.NowMS())
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		v, err := scanView(t.QueryRowContext(ctx, viewSelect+` WHERE v.id = ? AND v.user_id = ?`, id, actor.ID()))
		if errors.Is(err, sql.ErrNoRows) {
			return kernel.NotFound("view")
		}
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateView edits a saved view.
func (s *Service) UpdateView(ctx context.Context, actor *kernel.Actor, id int64, in Input) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	if err := validate(in); err != nil {
		return err
	}
	return s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var owner int64
		err := t.QueryRowContext(ctx, `SELECT user_id FROM saved_views WHERE id = ?`, id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != actor.ID()) {
			return kernel.NotFound("view")
		}
		if err != nil {
			return err
		}
		if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
			if _, err := t.ExecContext(ctx, `UPDATE saved_views SET name = ? WHERE id = ?`, strings.TrimSpace(*in.Name), id); err != nil {
				return err
			}
		}
		if in.Query != nil {
			if _, err := t.ExecContext(ctx, `UPDATE saved_views SET query = ? WHERE id = ?`, strings.TrimSpace(*in.Query), id); err != nil {
				return err
			}
		}
		if in.Layout != nil {
			if _, err := t.ExecContext(ctx, `UPDATE saved_views SET layout = ? WHERE id = ?`, *in.Layout, id); err != nil {
				return err
			}
		}
		if in.Pinned != nil {
			if _, err := t.ExecContext(ctx, `UPDATE saved_views SET pinned = ? WHERE id = ?`, kernel.BoolInt(*in.Pinned), id); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteView removes a saved view.
func (s *Service) DeleteView(ctx context.Context, actor *kernel.Actor, id int64) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	return s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		res, err := t.ExecContext(ctx, `DELETE FROM saved_views WHERE id = ? AND user_id = ?`, id, actor.ID())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return kernel.NotFound("view")
		}
		return nil
	})
}
