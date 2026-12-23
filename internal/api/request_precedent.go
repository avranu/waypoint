package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

func (s *Server) registerRequestPrecedentRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/requests/precedent", a(s.lookupRequestPrecedent))
	mux.HandleFunc("POST /api/v1/requests/precedent", a(s.lookupRequestPrecedent))
	mux.HandleFunc("POST /api/v1/requests/{ref}/promote", a(s.promoteRequest))
	mux.HandleFunc("GET /api/v1/reports/requests", a(s.requestReport))
}

func (s *Server) lookupRequestPrecedent(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.PrecedentLookupInput
	if r.Method == http.MethodPost {
		if err := decode(r, &in); err != nil {
			return nil, err
		}
	} else {
		v := r.URL.Query()
		in = core.PrecedentLookupInput{
			Title:        v.Get("title"),
			Question:     cmpStr(v.Get("question"), v.Get("q")),
			Body:         v.Get("body"),
			Project:      v.Get("project"),
			Issue:        v.Get("issue"),
			Limit:        queryInt(r, "limit", 3),
			AnsweredOnly: queryBool(r, "answered_only"),
			RecordCheck:  false,
		}
	}
	return s.svc.LookupPrecedent(r.Context(), actorFrom(r), in)
}

func (s *Server) promoteRequest(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.PromoteRequestInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.PromoteRequest(requestCtx(r), actorFrom(r), r.PathValue("ref"), in)
}

func (s *Server) requestReport(w http.ResponseWriter, r *http.Request) (any, error) {
	v := r.URL.Query()
	return s.svc.RequestReport(r.Context(), actorFrom(r), core.RequestsReportQuery{
		Project: v.Get("project"),
		Days:    queryInt(r, "days", 30),
	})
}

// answeredRequestsNote builds the compact answered-request lines appended to
// wp next / agentTake and agentTakeKey responses, keeping strict token bounds
// while preserving the existing "<N> answered request(s)" header line (WP-2515).
func (s *Server) answeredRequestsNote(ctx context.Context, actor *core.Actor, t *core.AgentTask, answeredCount int, sameCheckoutProject bool) (note string, undelivered []core.AnsweredSummary, relevant []core.AnsweredSummary) {
	var b strings.Builder
	seen := map[string]bool{}
	projKey := ""
	if sameCheckoutProject && t != nil && t.Issue != nil {
		projKey = t.Issue.ProjectKey
	}
	if answeredCount > 0 {
		fmt.Fprintf(&b, "\n%d answered request%s: wp request ls --answered\n",
			answeredCount, map[bool]string{true: "", false: "s"}[answeredCount == 1])
		list, err := s.svc.RelevantAnsweredRequests(ctx, actor, core.RelevantAnsweredQuery{
			UndeliveredOnly: true,
			Limit:           3,
		})
		if err != nil {
			s.log.WarnContext(ctx, "undelivered answered requests lookup failed", "err", err)
		} else if len(list) > 0 {
			undelivered = list
			for _, it := range list {
				seen[it.Ref] = true
			}
			b.WriteString(core.FormatAnsweredBlockForProject("", projKey, list, 3, 420))
		}
	}
	if t != nil && t.Issue != nil {
		rel, err := s.svc.RelevantAnsweredRequests(ctx, actor, core.RelevantAnsweredQuery{
			Issue:   t.Issue.Key,
			Project: t.Issue.ProjectKey,
			Title:   t.Issue.Title,
			Query:   t.Issue.Description,
			Limit:   3,
		})
		if err != nil {
			s.log.WarnContext(ctx, "relevant answered requests lookup failed", "issue", t.Issue.Key, "err", err)
		} else if len(rel) > 0 {
			filtered := make([]core.AnsweredSummary, 0, len(rel))
			for _, it := range rel {
				if !seen[it.Ref] {
					filtered = append(filtered, it)
				}
			}
			if len(filtered) > 0 {
				relevant = filtered
				if block := core.FormatAnsweredBlockForProject("Related requests:", projKey, filtered, 3, 500); block != "" {
					b.WriteByte('\n')
					b.WriteString(block)
				}
			}
		}
	}
	return b.String(), undelivered, relevant
}

// attachAnsweredJSON attaches compact answered-request summaries to JSON task
// responses when non-empty.
func attachAnsweredJSON(out map[string]any, undelivered, relevant []core.AnsweredSummary) map[string]any {
	if len(undelivered) > 0 {
		out["undelivered_answered_requests"] = undelivered
	}
	if len(relevant) > 0 {
		out["relevant_answered_requests"] = relevant
	}
	return out
}
