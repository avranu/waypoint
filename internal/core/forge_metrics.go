package core

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	forgeRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "waypoint_forge_requests_total",
		Help: "Requests Waypoint sent to forges, by forge kind, method, route template, status class (404 and 429 apart; error when no response came back) and source (the job, webhook or API route that led to it).",
	}, []string{"kind", "method", "route", "code", "source"})
	forgeRequestSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "waypoint_forge_request_duration_seconds",
		Help:    "Time to the forge's response headers (or the failure), by forge kind and route template.",
		Buckets: []float64{.025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"kind", "route"})
)

type forgeSourceKey struct{}

// withForgeSource names the unit of work whose forge requests ctx carries:
// a scheduled job, the webhook handler, a background step, an API route.
// The innermost name wins, so a job that runs a named step is counted under
// the step. Names are code-defined, never an id, repo or user input, so the
// source label stays bounded.
func withForgeSource(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, forgeSourceKey{}, name)
}

// forgeSource is the name withForgeSource set, "other" when none was.
func forgeSource(ctx context.Context) string {
	if n, _ := ctx.Value(forgeSourceKey{}).(string); n != "" {
		return n
	}
	return "other"
}

// WithAPIForgeSource names an API request by its route pattern
// ("GET /api/v1/pulls/{id}/wait"); a request with none is just "api".
func WithAPIForgeSource(ctx context.Context, pattern string) context.Context {
	if pattern == "" {
		return withForgeSource(ctx, "api")
	}
	return withForgeSource(ctx, "api "+pattern)
}

// send is the one place a forge request leaves Waypoint: it sends req on the
// client for its context and counts it, whatever the call (JSON, raw, log
// tail, GraphQL).
func (c *httpForgeClient) send(f *Forge, req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := c.client(req.Context()).Do(req)
	route := forgeRoute(req.URL.EscapedPath())
	forgeRequestSeconds.WithLabelValues(f.Kind, route).Observe(time.Since(start).Seconds())
	code := "error"
	if err == nil {
		code = forgeCodeLabel(resp.StatusCode)
	}
	forgeRequests.WithLabelValues(f.Kind, req.Method, route, code, forgeSource(req.Context())).Inc()
	return resp, err
}

// forgeCodeLabel is the status class, with 404 and 429 kept as themselves.
func forgeCodeLabel(status int) string {
	switch {
	case status == 404 || status == 429:
		return strconv.Itoa(status)
	case status >= 100 && status < 600:
		return strconv.Itoa(status/100) + "xx"
	}
	return "error"
}

var (
	hexRe = lazyre.New(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)
	numRe = lazyre.New(`^[0-9]+(\.[A-Za-z]+)?$`)
)

// forgeRestPlaceholder names what the rest of a path after a segment is.
var forgeRestPlaceholder = map[string]string{
	"branches": "{branch}", "compare": "{range}", "contents": "{path}",
	"raw": "{path}", "files": "{path}", "refs": "{ref}", "ref": "{ref}",
}

// forgeOneSegPlaceholder names the single segment after a segment.
var forgeOneSegPlaceholder = map[string]string{
	"trees": "{ref}", "commits": "{sha}", "statuses": "{sha}", "labels": "{label}",
	"users": "{user}", "orgs": "{org}", "groups": "{group}",
}

// forgeRouteWords are the fixed segments of the API paths Waypoint asks for.
// Any other segment no rule above names reads as {x}, so a name in a position
// the placeholders don't cover can't reach the label; add a new route's words
// here.
var forgeRouteWords = map[string]bool{
	"actions": true, "admin": true, "award_emoji": true, "blobs": true, "branch_protections": true,
	"branches": true, "bridges": true, "cancel": true, "check-runs": true, "comments": true,
	"commits": true, "compare": true, "contents": true, "diffs": true, "discussions": true,
	"files": true, "git": true, "groups": true, "hooks": true, "issues": true, "jobs": true,
	"labels": true, "logs": true, "merge": true, "merge_requests": true, "notes": true, "orgs": true,
	"pings": true, "pipelines": true, "projects": true, "pulls": true, "push_events": true,
	"raw": true, "reactions": true, "ref": true, "refs": true, "replies": true, "repos": true,
	"repositories": true, "repository": true, "requested_reviewers": true, "rerun": true, "resolve": true, "unresolve": true,
	"rerun-failed-jobs": true, "retry": true, "reviews": true, "runners": true, "runs": true,
	"status": true, "statuses": true, "tasks": true, "test": true, "tests": true, "trace": true,
	"tree": true, "trees": true, "update": true, "update-branch": true, "user": true, "users": true,
	"version": true,
}

// forgeRoute is a low-cardinality template of an API path (escaped, query
// already dropped): no repository, user, branch, file path, sha or number
// survives.
func forgeRoute(path string) string {
	if i := strings.Index(path, "?"); i >= 0 {
		path = path[:i]
	}
	if i := strings.Index(path, "/api/v"); i >= 0 {
		path = path[i+len("/api/v"):]
		if j := strings.Index(path, "/"); j >= 0 {
			path = path[j:]
		} else {
			path = ""
		}
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if segs[len(segs)-1] == "graphql" {
		return "graphql"
	}
	var out []string
	for i := 0; i < len(segs); i++ {
		s := segs[i]
		prev := ""
		if i > 0 {
			prev = segs[i-1]
		}
		switch {
		case s == "":
		case prev == "repos":
			out = append(out, "{repo}")
			i++ // owner/name is two segments
		case prev == "projects":
			out = append(out, "{id}")
		case forgeRestPlaceholder[prev] != "":
			out = append(out, forgeRestPlaceholder[prev])
			i = len(segs)
		case forgeOneSegPlaceholder[prev] != "":
			out = append(out, forgeOneSegPlaceholder[prev])
		case hexRe.MatchString(s):
			out = append(out, "{sha}")
		case numRe.MatchString(s):
			ext := ""
			if j := strings.Index(s, "."); j >= 0 {
				ext = s[j:]
			}
			out = append(out, "{n}"+ext)
		case forgeRouteWords[s]:
			out = append(out, s)
		default:
			out = append(out, "{x}")
		}
	}
	return "/" + strings.Join(out, "/")
}
