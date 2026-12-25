package toolaccess

import (
	"context"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// Service is the actor-checked facade embedded in core.Service (WP-ADR151).
type Service struct{ st *Store }

// NewService constructs the Service over store.
func NewService(store *Store) *Service { return &Service{st: store} }

// Row is one model's level for a tool, for the settings page.
type Row struct {
	Model   string `json:"model"` // the key
	Label   string `json:"label"`
	Level   Level  `json:"level"`
	Default Level  `json:"default,omitempty"` // what Waypoint says; "" when it has no setting of its own
	Changed bool   `json:"changed"`
	// Inherited: nothing is set for this model, so Level is what its less
	// specific match gives it.
	Inherited bool `json:"inherited,omitempty"`
	// InheritedFrom is the label of the key this row falls back to when unset
	// (e.g. "Every other model", "Claude", "Gemini (others)").
	InheritedFrom string `json:"inherited_from,omitempty"`
	// Custom is true for extra model keys added beyond the built-in Models list.
	Custom bool `json:"custom,omitempty"`
}

// ToolView is one tool for the settings page.
type ToolView struct {
	Tool
	Custom    bool  `json:"custom"`
	Autopilot bool  `json:"autopilot"`
	Changed   bool  `json:"changed"`
	Rows      []Row `json:"rows"` // Other last
}

// View is a person's tool access.
type View struct {
	Tools  []ToolView `json:"tools"`
	Levels []Level    `json:"levels"`
}

func view(s Settings) *View {
	v := &View{Levels: Levels}
	mine, base := Resolve(s), Resolve(Settings{Custom: s.Custom})
	for i := range mine.Tools {
		t, def := &mine.Tools[i], &base.Tools[i]
		tv := ToolView{Tool: t.Tool, Autopilot: t.Autopilot, Custom: isCustom(s, t.ID)}
		tv.Changed = t.Autopilot != def.Autopilot
		keys := slices.Clone(Models)
		var extra []string
		for k := range t.Levels {
			if k != Other && !slices.Contains(keys, k) {
				extra = append(extra, k)
			}
		}
		slices.Sort(extra)
		for _, k := range append(append(keys, extra...), Other) {
			r := Row{Model: k, Label: ModelLabel(k), Default: def.Levels[k], Custom: k != Other && !slices.Contains(keys, k)}
			_, r.Changed = s.Levels[t.ID][k]
			if l, ok := t.Levels[k]; ok {
				r.Level = l
				if k != Other && !r.Custom {
					from, _ := t.levelForExcept(k, k)
					r.InheritedFrom = ModelLabel(from)
				}
			} else {
				from, l := t.levelFor(k)
				r.Level = l
				r.Inherited = true
				r.InheritedFrom = ModelLabel(from)
			}
			tv.Changed = tv.Changed || r.Changed
			tv.Rows = append(tv.Rows, r)
		}
		v.Tools = append(v.Tools, tv)
	}
	return v
}

// Policy reconstructs the hook enforcement Policy represented by v.
func (v View) Policy() Policy {
	p := Policy{Tools: make([]ToolPolicy, 0, len(v.Tools))}
	for _, tv := range v.Tools {
		levels := make(map[string]Level, len(tv.Rows))
		for _, r := range tv.Rows {
			if !r.Inherited {
				levels[r.Model] = r.Level
			}
		}
		if _, ok := levels[Other]; !ok {
			levels[Other] = Any
		}
		p.Tools = append(p.Tools, ToolPolicy{Tool: tv.Tool, Levels: levels, Autopilot: tv.Autopilot})
	}
	return p
}

// ToolAccess is the actor's own tool access.
func (s *Service) ToolAccess(ctx context.Context, actor *kernel.Actor) (*View, error) {
	if actor.ID() == 0 {
		return nil, kernel.ErrUnauthorized
	}
	set, err := s.st.settings(ctx, s.st.k.DB.R, actor.ID())
	if err != nil {
		return nil, err
	}
	return view(set), nil
}

// Check is what a model may use, tool by tool.
type Check struct {
	Tool  string `json:"tool"`
	Label string `json:"label"`
	Decision
	KeyLabel string `json:"key_label"`
}

// CheckToolAccess says what model may use at effort (the effort in the
// model's name when "").
func (s *Service) CheckToolAccess(ctx context.Context, actor *kernel.Actor, model, effort string) ([]Check, error) {
	if actor.ID() == 0 {
		return nil, kernel.ErrUnauthorized
	}
	if strings.TrimSpace(model) == "" {
		return nil, kernel.Invalid("name a model")
	}
	p, err := s.st.Policy(ctx, actor.ID())
	if err != nil {
		return nil, err
	}
	out := make([]Check, 0, len(p.Tools))
	for i := range p.Tools {
		d := p.Tools[i].Decide(model, effort)
		out = append(out, Check{Tool: p.Tools[i].ID, Label: p.Tools[i].Label, Decision: d, KeyLabel: ModelLabel(d.Key)})
	}
	return out, nil
}

// Change is one edit of a person's tool access.
type Change struct {
	Tool string `json:"tool"`
	// Model and Level set one model's level; a null Level puts it back to
	// Waypoint's default.
	Model string `json:"model,omitempty"`
	Level *Level `json:"level,omitempty"`
	// Autopilot: the policy decides in unattended sessions too.
	Autopilot *bool `json:"autopilot,omitempty"`
	// Reset puts the whole tool back to its defaults.
	Reset bool `json:"reset,omitempty"`
	// Add makes a tool called Tool from these commands and tool names; one
	// the person already has by that name gets them instead of its own.
	Add []string `json:"add,omitempty"`
	// Remove deletes a tool the person added.
	Remove bool `json:"remove,omitempty"`
}

// ChangeToolAccess edits the actor's own tool access. Only a person acting
// directly may: an agent that could would have no limits.
func (s *Service) ChangeToolAccess(ctx context.Context, actor *kernel.Actor, in Change) (*View, error) {
	if actor.ID() == 0 {
		return nil, kernel.ErrUnauthorized
	}
	if err := actor.RequirePersonDirect("changing which models may use a tool"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	set, err := s.st.change(ctx, actor, func(cur *Settings) error { return apply(cur, in) })
	if err != nil {
		return nil, err
	}
	return view(set), nil
}
