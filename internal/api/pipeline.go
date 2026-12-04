package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

// pipelineRoutes registers the sparse 3-tier quality pipeline configuration
// endpoints (user opt-in defaults -> project overrides -> per-repo overrides)
// and server-derived efficacy read endpoints (WP-2077).
func (s *Server) pipelineRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/me/pipeline-defaults", a(s.getUserPipelineDefaults))
	mux.HandleFunc("PATCH /api/v1/me/pipeline-defaults", a(s.saveUserPipelineDefaults))
	mux.HandleFunc("GET /api/v1/pipeline/catalog", a(s.pipelineCatalog))
	mux.HandleFunc("GET /api/v1/projects/{key}/pipeline", a(s.getPipeline))
	mux.HandleFunc("PUT /api/v1/projects/{key}/pipeline", a(s.savePipeline))
	mux.HandleFunc("DELETE /api/v1/projects/{key}/pipeline", a(s.resetPipeline))
	mux.HandleFunc("GET /api/v1/projects/{key}/pipeline/runs", a(s.listPipelineRuns))
	mux.HandleFunc("GET /api/v1/projects/{key}/pipeline/efficacy", a(s.pipelineEfficacy))
	mux.HandleFunc("POST /api/v1/projects/{key}/pipeline/simulate", a(s.simulatePipeline))
	mux.HandleFunc("GET /api/v1/projects/{key}/pipeline/pre-task/{issueKey}", a(s.getPreTaskPlan))
	mux.HandleFunc("POST /api/v1/projects/{key}/pipeline/pre-task/{issueKey}/record", a(s.recordPreTaskRun))
}

func (s *Server) getUserPipelineDefaults(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.GetUserPipelineDefaults(r.Context(), actorFrom(r))
}

func (s *Server) saveUserPipelineDefaults(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in core.SaveUserPipelineDefaultsInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SaveUserPipelineDefaults(r.Context(), actorFrom(r), in)
}

func (s *Server) pipelineCatalog(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.PipelineCatalog(r.Context(), actorFrom(r))
}

func (s *Server) getPipeline(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.GetPipeline(r.Context(), actorFrom(r), r.PathValue("key"), r.URL.Query().Get("repo"))
}

func (s *Server) savePipeline(_ http.ResponseWriter, r *http.Request) (any, error) {
	var wire struct {
		ExpectedVersion *int                         `json:"expected_version,omitempty"`
		Overrides       *core.PipelineConfigOverride `json:"overrides"`
	}
	if err := decode(r, &wire); err != nil {
		return nil, err
	}
	if wire.Overrides == nil {
		return nil, fmt.Errorf("%w: overrides object is required", errBadRequest)
	}
	in := core.SavePipelineOverrideInput{
		ExpectedVersion: wire.ExpectedVersion,
		Overrides:       *wire.Overrides,
	}
	return s.svc.SavePipeline(r.Context(), actorFrom(r), r.PathValue("key"), r.URL.Query().Get("repo"), in)
}

func (s *Server) resetPipeline(_ http.ResponseWriter, r *http.Request) (any, error) {
	// version, when sent, is the scope's version the caller read: a reset of
	// an override saved since is a conflict (2463.5).
	var expected *int
	if v := strings.TrimSpace(r.URL.Query().Get("version")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%w: version must be a whole number", errBadRequest)
		}
		expected = &n
	}
	return s.svc.ResetPipeline(r.Context(), actorFrom(r), r.PathValue("key"), r.URL.Query().Get("repo"), expected)
}

func (s *Server) listPipelineRuns(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	projKey := r.PathValue("key")
	actor := actorFrom(r)
	var issueID int64
	if key := strings.TrimSpace(q.Get("issue")); key != "" {
		iss, err := s.svc.GetIssue(r.Context(), actor, key)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(iss.ProjectKey, projKey) {
			return nil, core.ErrNotFound
		}
		issueID = iss.ID
	}
	maxLimit := 200
	if issueID > 0 {
		maxLimit = 500
	}
	f := core.PipelineListCheckRunsFilter{
		IssueID:   issueID,
		Repo:      q.Get("repo"),
		Phase:     q.Get("phase"),
		Category:  q.Get("category"),
		CheckName: q.Get("check"),
		Verdict:   q.Get("verdict"),
		Query:     q.Get("q"),
		Limit:     queryIntIn(r, "limit", 50, 1, maxLimit),
	}
	if q.Has("model") {
		v := q.Get("model")
		f.Model = &v
	}
	if q.Has("judge_model") {
		v := q.Get("judge_model")
		f.JudgeModel = &v
	}
	if q.Has("diff_type") {
		v := q.Get("diff_type")
		f.DiffType = &v
	}
	if strings.TrimSpace(q.Get("days")) != "" {
		f.Days = queryIntIn(r, "days", 0, 1, 365)
	}
	return s.svc.ListCheckRunsFiltered(r.Context(), actor, projKey, f)
}

func (s *Server) pipelineEfficacy(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	return s.svc.PipelineEfficacy(r.Context(), actorFrom(r), r.PathValue("key"), q.Get("repo"), queryIntIn(r, "days", 30, 1, 365))
}

func (s *Server) simulatePipeline(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in core.PipelineSimulateInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SimulatePipeline(r.Context(), actorFrom(r), r.PathValue("key"), in)
}

func (s *Server) getPreTaskPlan(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	return s.svc.GetPreTaskPlanWithHost(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issueKey"), q.Get("repo"), q.Get("host"))
}

func (s *Server) recordPreTaskRun(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in core.RecordPreTaskRunInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if err := s.svc.RecordPreTaskRun(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issueKey"), in); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}
