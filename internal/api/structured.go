package api

import (
	"net/http"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

func (s *Server) activeStageWorktrees(w http.ResponseWriter, r *http.Request) (any, error) {
	list, err := s.svc.ActiveStageWorktrees(r.Context(), actorFrom(r), r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"worktrees": list}, nil
}

func (s *Server) getStructuredConfig(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.GetStructuredConfig(r.Context(), actorFrom(r), r.PathValue("key"), r.URL.Query().Get("repo"))
}

func (s *Server) saveStructuredConfig(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.SaveStructuredConfigIn
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SaveStructuredConfig(r.Context(), actorFrom(r), r.PathValue("key"), r.URL.Query().Get("repo"), in)
}

func (s *Server) resetStructuredConfig(w http.ResponseWriter, r *http.Request) (any, error) {
	var expected *int
	if v := strings.TrimSpace(r.URL.Query().Get("expected_version")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, &core.InvalidError{Msg: "expected_version must be an integer"}
		}
		expected = &n
	}
	return s.svc.ResetStructuredConfig(r.Context(), actorFrom(r), r.PathValue("key"), r.URL.Query().Get("repo"), expected)
}

func (s *Server) getStrategyOutcomes(w http.ResponseWriter, r *http.Request) (any, error) {
	days := 30
	if v := strings.TrimSpace(r.URL.Query().Get("days")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, &core.InvalidError{Msg: "days must be a positive integer"}
		}
		days = n
	}
	return s.svc.GetStrategyOutcomes(r.Context(), actorFrom(r), r.PathValue("key"), r.URL.Query().Get("repo"), days)
}

func (s *Server) evaluateTaskStrategy(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Repo     string `json:"repo"`
		Override string `json:"override"`
		Record   bool   `json:"record"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	return s.svc.EvaluateTaskStrategy(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issue"), in.Repo, in.Override, in.Record)
}

func (s *Server) listIssueStages(w http.ResponseWriter, r *http.Request) (any, error) {
	runs, err := s.svc.GetIssueStageRuns(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issue"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"stages": runs}, nil
}

func (s *Server) startStructuredWorkflow(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Repo     string `json:"repo"`
		Branch   string `json:"branch"`
		Worktree string `json:"worktree"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	runs, err := s.svc.StartStructuredWorkflow(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issue"), in.Repo, in.Branch, in.Worktree)
	if err != nil {
		return nil, err
	}
	return map[string]any{"stages": runs}, nil
}

func (s *Server) finishStructuredStage(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.StageFinishInput
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	return s.svc.FinishStructuredStage(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issue"), in)
}

func (s *Server) settleStructuredStage(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Findings []string `json:"findings"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SettleStructuredStage(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issue"), in.Findings)
}

func (s *Server) abortStructuredWorkflow(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Reason string `json:"reason"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	return s.svc.AbortStructuredWorkflow(r.Context(), actorFrom(r), r.PathValue("key"), r.PathValue("issue"), in.Reason)
}
