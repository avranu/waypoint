package core

import (
	"context"

	"git.jmann.me/claude/waypoint/internal/core/toolaccess"
)

// ToolPolicy is which models may use which tools (WP-2808).
type ToolPolicy = toolaccess.Policy

// ToolAccessChange is one edit of a person's tool access.
type ToolAccessChange = toolaccess.Change

// toolPolicy is what userID's hooks judge tool calls by, nil when it can't be
// read: the hooks then keep the copy they have.
func (s *Service) toolPolicy(ctx context.Context, userID int64) *ToolPolicy {
	p, err := s.toolAccess.Policy(ctx, userID)
	if err != nil {
		s.log.WarnContext(ctx, "tool access policy", "user", userID, "err", err)
		return nil
	}
	return p
}
