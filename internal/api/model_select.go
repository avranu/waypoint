package api

import (
	"net/http"
	"strconv"

	"git.jmann.me/claude/waypoint/internal/core"
)

// The model selector (WP-2722): which models may take a role's work now, best
// first, by the caller's quota; and the admin's policy for it.
func (s *Server) modelSelectRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/model-select/resolve", a(s.resolveModelSelect))
	mux.HandleFunc("GET /api/v1/admin/model-select/policy", a(s.getModelSelectPolicy))
	mux.HandleFunc("PUT /api/v1/admin/model-select/policy", a(s.setModelSelectPolicy))
}

// modelSelectResolveResponse is the wire shape returned to callers/agents:
// internal reason_code stays in server logs/telemetry and is never sent on the
// wire (WP-PL38, WP-2722).
type modelSelectResolveResponse struct {
	Role       string                      `json:"role"`
	Surface    string                      `json:"surface"`
	Candidates []core.ModelSelectCandidate `json:"candidates"`
}

// resolveModelSelect answers with candidates only: no quota figures or internal
// hold reasons leave the server, as agents read the answer.
func (s *Server) resolveModelSelect(w http.ResponseWriter, r *http.Request) (any, error) {
	v := r.URL.Query()
	req := core.ModelSelectRequest{
		Role: v.Get("role"), Surface: v.Get("surface"), Project: v.Get("project"), Repo: v.Get("repo"),
		ParentModel: v.Get("parent_model"), ExcludeFamily: v.Get("exclude_family"),
	}
	if req.Role == "" {
		return nil, &core.InvalidError{Msg: "role is required (e.g. scout, worker, reasoning, background, or a configured custom role)"}
	}
	if c := v.Get("confined"); c != "" {
		b, err := strconv.ParseBool(c)
		if err != nil {
			return nil, &core.InvalidError{Msg: "confined is true or false"}
		}
		req.Confined = b
	}
	if n := v.Get("count"); n != "" {
		parsed, err := strconv.Atoi(n)
		if err != nil {
			return nil, &core.InvalidError{Msg: "count must be a whole number"}
		}
		req.Count = parsed
	}
	if d := v.Get("distinct_families"); d != "" {
		b, err := strconv.ParseBool(d)
		if err != nil {
			return nil, &core.InvalidError{Msg: "distinct_families is true or false"}
		}
		req.DistinctFamilies = b
	}
	res, err := s.svc.ResolveModelSelect(r.Context(), actorFrom(r), req)
	if err != nil {
		return nil, err
	}
	return modelSelectResolveResponse{
		Role:       res.Role,
		Surface:    res.Surface,
		Candidates: res.Candidates,
	}, nil
}

func (s *Server) getModelSelectPolicy(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.GetModelSelectPolicy(r.Context(), actorFrom(r))
}

func (s *Server) setModelSelectPolicy(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.ModelSelectPolicyUpdate
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SetModelSelectPolicy(r.Context(), actorFrom(r), in)
}
