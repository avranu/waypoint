package core

import (
	"context"
	"fmt"
	"strings"
)

// Model watch alerts (WP-2694).

// NotifyModelWatch is the notification kind of a model watch alert.
const NotifyModelWatch = "model_watch"

// notifyModelWatchAlert sends a model watch alert to the session's owner.
func (s *Service) notifyModelWatchAlert(ctx context.Context, e *Event) {
	if e == nil || e.UserID <= 0 {
		return
	}
	url := "/agents?tab=model-watch"
	if sid := dataInt(e, "session"); sid > 0 {
		url = fmt.Sprintf("/agents/sessions/%d", sid)
	}
	title := "Model Watch alert"
	switch k, _ := e.Data["kind"].(string); k {
	case "downgrade":
		title = "Model downgraded"
	case "takeover_failed":
		title = "Trusted-model takeover failed"
	case "takeover_manual_required":
		title = "Manual takeover required"
	case "safety_block_disagreement":
		title = "Provider safety block (Waypoint disagrees)"
	}
	s.notifyURL(ctx, e.UserID, e, NotifyModelWatch, title, strings.TrimSpace(e.New), url)
}
