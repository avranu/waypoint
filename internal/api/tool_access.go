package api

import (
	"net/http"

	"git.jmann.me/claude/waypoint/internal/core"
)

// toolAccessRoutes registers a person's own tool access: which models may use
// which tools (WP-2808).
func (s *Server) toolAccessRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/me/tool-access", a(s.getToolAccess))
	mux.HandleFunc("PATCH /api/v1/me/tool-access", a(s.changeToolAccess))
	mux.HandleFunc("GET /api/v1/me/tool-access/check", a(s.checkToolAccess))
}

func (s *Server) getToolAccess(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.ToolAccess(r.Context(), actorFrom(r))
}

func (s *Server) changeToolAccess(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in core.ToolAccessChange
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.ChangeToolAccess(r.Context(), actorFrom(r), in)
}

func (s *Server) checkToolAccess(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	return s.svc.CheckToolAccess(r.Context(), actorFrom(r), q.Get("model"), q.Get("effort"))
}
