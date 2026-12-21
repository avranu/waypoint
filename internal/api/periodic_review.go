package api

import (
	"net/http"

	"git.jmann.me/claude/waypoint/internal/core"
)

// Periodic project health reviews (WP-2355).
func (s *Server) periodicReviewRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/projects/{key}/periodic-reviews/config", a(s.getPeriodicReviewConfig))
	mux.HandleFunc("PUT /api/v1/projects/{key}/periodic-reviews/config", a(s.updatePeriodicReviewConfig))
	mux.HandleFunc("GET /api/v1/projects/{key}/periodic-reviews/snapshot", a(s.periodicReviewSnapshot))
	mux.HandleFunc("GET /api/v1/projects/{key}/periodic-reviews/runs", a(s.listPeriodicReviewRuns))
	mux.HandleFunc("POST /api/v1/projects/{key}/periodic-reviews/runs", a(s.triggerPeriodicReview))
	mux.HandleFunc("GET /api/v1/periodic-reviews/runs/{id}", a(s.getPeriodicReviewRun))
	mux.HandleFunc("POST /api/v1/periodic-reviews/runs/{id}/cancel", a(s.cancelPeriodicReviewRun))
}

func (s *Server) getPeriodicReviewConfig(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.GetPeriodicReviewConfig(r.Context(), actorFrom(r), r.PathValue("key"))
}

func (s *Server) updatePeriodicReviewConfig(w http.ResponseWriter, r *http.Request) (any, error) {
	cfg := core.PeriodicReviewConfig{
		IncidentTrigger: core.DefaultPeriodicReviewIncidentTriggerConfig(),
	}
	if err := decode(r, &cfg); err != nil {
		return nil, err
	}
	return s.svc.UpdatePeriodicReviewConfig(r.Context(), actorFrom(r), r.PathValue("key"), cfg)
}

func (s *Server) periodicReviewSnapshot(w http.ResponseWriter, r *http.Request) (any, error) {
	days := queryIntIn(r, "days", 7, 1, 90)
	snap, err := s.svc.HealthSnapshot(r.Context(), actorFrom(r), r.PathValue("key"), days)
	if err != nil {
		return nil, err
	}
	if wantsText(r) {
		return textResponse(snap.Markdown), nil
	}
	return snap, nil
}

func (s *Server) listPeriodicReviewRuns(w http.ResponseWriter, r *http.Request) (any, error) {
	cadence := r.URL.Query().Get("cadence")
	limit := queryIntIn(r, "limit", 30, 1, 200)
	return s.svc.ListPeriodicReviewRuns(r.Context(), actorFrom(r), r.PathValue("key"), cadence, limit)
}

func (s *Server) triggerPeriodicReview(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Cadence string `json:"cadence"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.TriggerPeriodicReview(r.Context(), actorFrom(r), r.PathValue("key"), in.Cadence)
}

func (s *Server) getPeriodicReviewRun(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return s.svc.GetPeriodicReviewRun(r.Context(), actorFrom(r), id)
}

func (s *Server) cancelPeriodicReviewRun(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return s.svc.CancelPeriodicReviewRun(r.Context(), actorFrom(r), id)
}
