package api

import (
	"net/http"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

func (s *Server) modelWatchRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/model-watch/overview", a(s.modelWatchOverview))
	mux.HandleFunc("GET /api/v1/model-watch/safety-blocks", a(s.modelWatchSafetyBlocks))
	mux.HandleFunc("POST /api/v1/model-watch/safety-blocks/{id}/rescreen", a(s.modelWatchSafetyRescreen))
	mux.HandleFunc("POST /api/v1/model-watch/safety-blocks/{id}/feedback", a(s.modelWatchSafetyFeedback))
	mux.HandleFunc("GET /api/v1/model-watch/downgrades", a(s.modelWatchDowngrades))
	mux.HandleFunc("POST /api/v1/model-watch/downgrades/{id}/takeover", a(s.modelWatchDowngradeTakeover))
	mux.HandleFunc("GET /api/v1/model-watch/audits", a(s.modelWatchAudits))
	mux.HandleFunc("POST /api/v1/model-watch/audits/{id}/feedback", a(s.modelWatchAuditFeedback))
	mux.HandleFunc("GET /api/v1/model-watch/policy", a(s.modelWatchPolicy))
	mux.HandleFunc("PUT /api/v1/model-watch/policy", a(s.setModelWatchPolicy))
	mux.HandleFunc("GET /api/v1/model-watch/settings", a(s.modelWatchSettings))
	mux.HandleFunc("PUT /api/v1/model-watch/settings", a(s.setModelWatchSettings))
	mux.HandleFunc("POST /api/v1/sessions/{id}/model-watch/audit", a(s.modelWatchSessionAudit))
	mux.HandleFunc("POST /api/v1/sessions/{id}/model-watch/takeover", a(s.modelWatchSessionTakeover))
}

func parseModelWatchQuery(r *http.Request) (core.ModelWatchQuery, string) {
	qv := r.URL.Query()
	var q core.ModelWatchQuery
	q.IncludeAll = qv.Get("all") == "1" || strings.EqualFold(qv.Get("all"), "true")
	q.Model = strings.TrimSpace(qv.Get("model"))
	q.Category = strings.TrimSpace(qv.Get("category"))
	q.Verdict = strings.TrimSpace(qv.Get("verdict"))
	q.DisagreesOnly = qv.Get("disagrees") == "1" || strings.EqualFold(qv.Get("disagrees"), "true")
	if v, err := strconv.Atoi(qv.Get("days")); err == nil && v > 0 {
		q.Days = v
	}
	if v, err := strconv.Atoi(qv.Get("limit")); err == nil && v > 0 {
		q.Limit = v
	}
	if v, err := strconv.ParseInt(qv.Get("session"), 10, 64); err == nil && v > 0 {
		q.SessionID = v
	}
	return q, strings.TrimSpace(qv.Get("project"))
}

func (s *Server) modelWatchOverview(w http.ResponseWriter, r *http.Request) (any, error) {
	q, proj := parseModelWatchQuery(r)
	return s.svc.ModelWatchOverview(r.Context(), actorFrom(r), q, proj)
}

func (s *Server) modelWatchSafetyBlocks(w http.ResponseWriter, r *http.Request) (any, error) {
	q, proj := parseModelWatchQuery(r)
	return s.svc.ListModelSafetyEvents(r.Context(), actorFrom(r), q, proj)
}

func (s *Server) modelWatchSafetyRescreen(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return s.svc.RescreenModelSafetyEvent(r.Context(), actorFrom(r), id)
}

func (s *Server) modelWatchSafetyFeedback(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var in struct {
		Feedback string `json:"feedback"`
		Note     string `json:"note"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.RecordModelSafetyFeedback(r.Context(), actorFrom(r), id, in.Feedback, in.Note)
}

func (s *Server) modelWatchDowngrades(w http.ResponseWriter, r *http.Request) (any, error) {
	q, proj := parseModelWatchQuery(r)
	return s.svc.ListModelDowngrades(r.Context(), actorFrom(r), q, proj)
}

func (s *Server) modelWatchDowngradeTakeover(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var in struct {
		Model string `json:"model"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	return s.svc.TriggerSessionTakeover(r.Context(), actorFrom(r), 0, id, in.Model)
}

func (s *Server) modelWatchAudits(w http.ResponseWriter, r *http.Request) (any, error) {
	q, proj := parseModelWatchQuery(r)
	return s.svc.ListModelBehaviorAudits(r.Context(), actorFrom(r), q, proj)
}

func (s *Server) modelWatchAuditFeedback(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var in struct {
		Feedback string `json:"feedback"`
		Note     string `json:"note"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.RecordModelAuditFeedback(r.Context(), actorFrom(r), id, in.Feedback, in.Note)
}

func (s *Server) modelWatchPolicy(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.ModelWatchUserPolicy(r.Context(), actorFrom(r))
}

func (s *Server) setModelWatchPolicy(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.ModelWatchUserPolicyPatch
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.UpdateModelWatchUserPolicy(r.Context(), actorFrom(r), in)
}

func (s *Server) modelWatchSettings(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.ModelWatchSettings(r.Context(), actorFrom(r))
}

func (s *Server) setModelWatchSettings(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.ModelWatchSettingsPatch
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.UpdateModelWatchSettings(r.Context(), actorFrom(r), in)
}

func (s *Server) modelWatchSessionAudit(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return s.svc.RunManualModelWatchAudit(r.Context(), actorFrom(r), id)
}

func (s *Server) modelWatchSessionTakeover(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var in struct {
		Model string `json:"model"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	return s.svc.TriggerSessionTakeover(r.Context(), actorFrom(r), id, 0, in.Model)
}
