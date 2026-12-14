package alignment

import (
	"context"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// Service is the actor-checked domain facade embedded in core.Service
// (WP-ADR151). Every exported method requires and checks a *kernel.Actor.
type Service struct {
	st *Store
}

// NewService constructs the actor-checked alignment Service over store.
func NewService(store *Store) *Service {
	return &Service{st: store}
}

// AlignmentReport returns derived behavioral alignment telemetry.
// Restricted to unscoped administrators with PermUsageRead.
func (s *Service) AlignmentReport(ctx context.Context, actor *kernel.Actor, q AlignmentQuery) (*Report, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if !actor.IsAdmin() || actor.Scope != nil {
		return nil, kernel.Forbidden("only admins can view alignment reports")
	}
	if err := actor.Need(kernel.PermUsageRead); err != nil {
		return nil, err
	}
	return s.st.Report(ctx, q)
}

// RecordAlignmentFeedback records a direct human admin's feedback on a run.
func (s *Service) RecordAlignmentFeedback(ctx context.Context, actor *kernel.Actor, in FeedbackInput) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	if !actor.IsAdmin() {
		return kernel.Forbidden("only admins can record alignment feedback")
	}
	if err := actor.Need(kernel.PermAIManage); err != nil {
		return err
	}
	if err := actor.RequirePersonDirect("recording alignment feedback"); err != nil {
		return err
	}
	return s.st.RecordFeedback(ctx, actor, in)
}

// AlignmentSettings returns the current behavioral alignment settings.
func (s *Service) AlignmentSettings(ctx context.Context, actor *kernel.Actor) (*Settings, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if !actor.IsAdmin() {
		return nil, kernel.Forbidden("only admins can view alignment settings")
	}
	if err := actor.Need(kernel.PermAIManage); err != nil {
		return nil, err
	}
	cfg, err := s.st.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// SetAlignmentSettings replaces alignment settings (direct human admins only).
func (s *Service) SetAlignmentSettings(ctx context.Context, actor *kernel.Actor, in Settings) (*Settings, error) {
	if err := canManageAlignment(actor, "changing alignment settings"); err != nil {
		return nil, err
	}
	cfg, err := s.st.SaveSettings(ctx, actor, in)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// PatchAlignmentSettings updates only the fields set in p (direct human admins only).
func (s *Service) PatchAlignmentSettings(ctx context.Context, actor *kernel.Actor, p SettingsPatch) (*Settings, error) {
	if err := canManageAlignment(actor, "changing alignment settings"); err != nil {
		return nil, err
	}
	cfg, err := s.st.PatchSettings(ctx, actor, p)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// CanRunDrill reports whether actor is allowed to run a diagnostic alignment drill.
func CanRunDrill(actor *kernel.Actor) error {
	return canManageAlignment(actor, "running an alignment drill")
}

// RunAlignmentDrill runs a read-only diagnostic drill against the current
// configured thresholds (direct human admins only, since it makes model calls).
func (s *Service) RunAlignmentDrill(ctx context.Context, actor *kernel.Actor) (*DrillRun, error) {
	if err := CanRunDrill(actor); err != nil {
		return nil, err
	}
	return s.st.RunDrill(ctx)
}

func canManageAlignment(actor *kernel.Actor, action string) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	if !actor.IsAdmin() {
		return kernel.Forbidden("only admins can manage behavioral alignment")
	}
	if err := actor.Need(kernel.PermAIManage); err != nil {
		return err
	}
	return actor.RequirePersonDirect(action)
}
