package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func (s *Server) alignmentRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/usage/alignment", a(s.usageAlignment))
	mux.HandleFunc("POST /api/v1/usage/alignment/{id}/feedback", a(s.alignmentFeedback))
	mux.HandleFunc("GET /api/v1/ai/alignment/settings", a(s.alignmentSettings))
	mux.HandleFunc("PUT /api/v1/ai/alignment/settings", a(s.setAlignmentSettings))
	mux.HandleFunc("POST /api/v1/ai/alignment-drill", a(s.runAlignmentDrill))
}

func (s *Server) usageAlignment(w http.ResponseWriter, r *http.Request) (any, error) {
	actor := actorFrom(r)
	v := r.URL.Query()
	now := time.Now()
	q := core.AlignmentQuery{
		Kind:   strings.TrimSpace(v.Get("kind")),
		Mode:   strings.TrimSpace(v.Get("mode")),
		Recent: min(max(queryInt(r, "recent", 0), 0), 100),
	}
	if sinceRaw := strings.TrimSpace(v.Get("since")); sinceRaw != "" {
		since, err := core.ParseWhen(sinceRaw, now)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		if !since.IsZero() {
			q.SinceMS = since.UnixMilli()
		}
	} else if daysRaw := strings.TrimSpace(v.Get("days")); daysRaw != "" {
		days, err := strconv.Atoi(daysRaw)
		if err != nil || days < 1 || days > 3650 {
			return nil, fmt.Errorf("%w: days must be a positive integer", errBadRequest)
		}
		q.SinceMS = now.Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	}
	if untilRaw := strings.TrimSpace(v.Get("until")); untilRaw != "" {
		until, err := core.ParseWhen(untilRaw, now)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		if !until.IsZero() {
			q.UntilMS = until.UnixMilli()
		}
	}
	if projKey := strings.TrimSpace(v.Get("project")); projKey != "" {
		p, err := s.svc.GetProject(r.Context(), actor, projKey)
		if err != nil {
			return nil, err
		}
		id := p.ID
		q.ProjectID = &id
	}
	return s.svc.AlignmentReport(r.Context(), actor, q)
}

func (s *Server) alignmentFeedback(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var body struct {
		Feedback string `json:"feedback"`
		Note     string `json:"note"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	err = s.svc.RecordAlignmentFeedback(r.Context(), actorFrom(r), core.AlignmentFeedbackInput{
		RunID:    id,
		Feedback: body.Feedback,
		Note:     body.Note,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) alignmentSettings(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.AlignmentSettings(r.Context(), actorFrom(r))
}

func (s *Server) setAlignmentSettings(w http.ResponseWriter, r *http.Request) (any, error) {
	var body core.AlignmentSettingsPatch
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	return s.svc.PatchAlignmentSettings(r.Context(), actorFrom(r), body)
}

func (s *Server) runAlignmentDrill(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.RunAlignmentDrill(r.Context(), actorFrom(r))
}
