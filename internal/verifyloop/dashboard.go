package verifyloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

// DashboardOptions configures the read-only loopback verify-loop dashboard.
type DashboardOptions struct {
	StateDir           string
	AdapterName        string
	KnownStatuses      []string
	InProgressStatuses []string
	StageIDs           []string
	Host               string // defaults to 127.0.0.1
	Port               int    // 0 selects an ephemeral port
	AllowNonLoopback   bool   // must be explicitly true to bind non-loopback addresses
}

// DashboardStatusPayload is the strongly-typed JSON payload served at /api/status and /api/state.
type DashboardStatusPayload struct {
	Summary Summary    `json:"summary"`
	State   *LoopState `json:"state"`
}

type dashboardPill struct {
	Status string
	Count  int
	Tone   string
}

type dashboardRow struct {
	ID           string
	Kind         string
	Status       string
	Tone         string
	Title        string
	FinalReason  string
	Rounds       int
	DetailJSON   string
	StageSummary []string
}

type dashboardTemplateData struct {
	Summary      Summary
	StageIDs     []string
	Pills        []dashboardPill
	Rows         []dashboardRow
	UpdatedLabel string
}

var dashboardTmpl = template.Must(template.New("dashboard").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="10">
<title>Verify Loop — {{.Summary.Adapter}}</title>
<style>
  body { font-family: system-ui, sans-serif; background:#0f1117; color:#e6e8ef; margin:20px; }
  h1 { margin:0 0 8px; font-size:20px; }
  .meta { color:#9aa3b2; font-size:13px; margin-bottom:14px; }
  .pills { display:flex; flex-wrap:wrap; gap:6px; margin-bottom:14px; }
  .pill { border:1px solid #2b3240; border-radius:6px; padding:5px 10px; background:#181c26; color:#e6e8ef; font-size:12px; }
  table { width:100%; border-collapse:collapse; font-size:13px; }
  th, td { text-align:left; border-bottom:1px solid #232938; padding:8px; vertical-align:top; }
  th { color:#9aa3b2; position:sticky; top:0; background:#0f1117; }
  .badge { padding:2px 7px; border-radius:4px; font-size:11px; white-space:nowrap; }
  .t-good { background:#1c3d2e; color:#8ef0b8; }
  .t-warn { background:#3f3216; color:#ffd678; }
  .t-info { background:#1c324a; color:#8ec8ff; }
  .t-neutral { background:#2a2e3a; color:#d7dce6; }
  .t-alert { background:#45202a; color:#ffa4b4; }
  .t-muted { background:#1d212b; color:#8c95a6; }
  pre { background:#141821; padding:8px; border-radius:6px; overflow:auto; max-height:280px; font-size:11px; }
  details summary { cursor:pointer; color:#7fb3ff; font-size:12px; margin-top:4px; }
</style>
</head>
<body>
  <h1>Verify Loop: {{.Summary.Adapter}} ({{.Summary.Done}}/{{.Summary.Total}} done — {{.Summary.Status}})</h1>
  <div class="meta">Updated: {{.UpdatedLabel}}{{if .Summary.Heartbeat}} | Active: {{.Summary.Heartbeat.ItemID}} ({{.Summary.Heartbeat.Model}}){{end}}</div>
  <div class="pills">
    <span class="pill">ALL: <b>{{.Summary.Total}}</b></span>
    {{range .Pills}}<span class="pill {{.Tone}}">{{.Status}}: <b>{{.Count}}</b></span>{{end}}
  </div>
  <table>
    <thead>
      <tr>
        <th>Item</th>
        <th>Status</th>
        <th>Title / Reason</th>
        <th>Rounds</th>
        {{range .StageIDs}}<th>{{.}}</th>{{end}}
      </tr>
    </thead>
    <tbody>
      {{range .Rows}}
      <tr>
        <td><strong>{{.ID}}</strong>{{if .Kind}}<br><small>{{.Kind}}</small>{{end}}</td>
        <td><span class="badge {{.Tone}}">{{.Status}}</span></td>
        <td>
          {{.Title}}
          {{if .FinalReason}}<br><small>{{.FinalReason}}</small>{{end}}
          <details><summary>details</summary><pre>{{.DetailJSON}}</pre></details>
        </td>
        <td>{{.Rounds}}</td>
        {{range .StageSummary}}<td>{{.}}</td>{{end}}
      </tr>
      {{end}}
    </tbody>
  </table>
</body>
</html>
`))

// NewDashboardHandler returns a read-only HTTP handler serving the auto-escaped
// HTML dashboard at / and typed JSON at /api/status, /api/summary, and /api/state.
func NewDashboardHandler(opts DashboardOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		state, err := LoadState(opts.StateDir, opts.AdapterName)
		if err != nil {
			writeDashboardError(w, r.URL.Path, err)
			return
		}
		if hb, hbErr := LoadHeartbeat(opts.StateDir); hbErr == nil && hb != nil {
			state.Heartbeat = hb
		}
		summary := SummarizeState(state, opts.KnownStatuses, opts.InProgressStatuses)

		switch r.URL.Path {
		case "/api/status", "/api/state":
			writeJSONResponse(w, http.StatusOK, DashboardStatusPayload{Summary: summary, State: state})
		case "/api/summary":
			writeJSONResponse(w, http.StatusOK, summary)
		default:
			data := buildDashboardData(state, summary, opts.StageIDs)
			var buf bytes.Buffer
			if tmplErr := dashboardTmpl.Execute(&buf, data); tmplErr != nil {
				writeDashboardError(w, r.URL.Path, tmplErr)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				if _, wErr := w.Write(buf.Bytes()); wErr != nil {
					return
				}
			}
		}
	})
}

// DashboardServer wraps a running loopback read-only HTTP dashboard server.
type DashboardServer struct {
	server    *http.Server
	listener  net.Listener
	done      chan struct{}
	watchDone chan struct{}
}

// Addr returns the listening TCP address (e.g. "127.0.0.1:21580").
func (s *DashboardServer) Addr() string {
	return s.listener.Addr().String()
}

// Close gracefully shuts down the dashboard server and waits for all internal
// goroutines to exit.
func (s *DashboardServer) Close(ctx context.Context) error {
	err := s.server.Shutdown(ctx)
	<-s.done
	<-s.watchDone
	return err
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// StartDashboardServer binds a read-only HTTP dashboard server (defaulting to
// 127.0.0.1 loopback) and stops automatically when ctx is canceled or Close is called.
func StartDashboardServer(ctx context.Context, opts DashboardOptions) (*DashboardServer, error) {
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = DefaultDashboardHost
	}
	if !opts.AllowNonLoopback && !isLoopbackHost(host) {
		return nil, fmt.Errorf("dashboard refuses to bind non-loopback host %q without AllowNonLoopback", host)
	}
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", opts.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dashboard listen on %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           NewDashboardHandler(opts),
		ReadHeaderTimeout: 5 * time.Second,
	}
	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(done)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			// Server exited due to listener error.
			return
		}
	}()
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if shutErr := srv.Shutdown(shutCtx); shutErr != nil {
				return
			}
		case <-done:
			return
		}
	}()
	return &DashboardServer{server: srv, listener: ln, done: done, watchDone: watchDone}, nil
}

func buildDashboardData(state *LoopState, summary Summary, explicitStages []string) dashboardTemplateData {
	stageIDs := append([]string(nil), explicitStages...)
	if len(stageIDs) == 0 {
		seen := map[string]bool{}
		for _, id := range state.Order {
			rec := state.Items[id]
			if rec == nil {
				continue
			}
			for sid := range rec.Stages {
				if !seen[sid] {
					seen[sid] = true
					stageIDs = append(stageIDs, sid)
				}
			}
		}
		slices.Sort(stageIDs)
	}
	if len(stageIDs) == 0 {
		stageIDs = []string{"stage1"}
	}

	pillKeys := make([]string, 0, len(summary.Counts))
	for k := range summary.Counts {
		pillKeys = append(pillKeys, k)
	}
	slices.Sort(pillKeys)
	pills := make([]dashboardPill, 0, len(pillKeys))
	for _, k := range pillKeys {
		pills = append(pills, dashboardPill{
			Status: k,
			Count:  summary.Counts[k],
			Tone:   statusToneClass(k),
		})
	}

	rows := make([]dashboardRow, 0, len(state.Order))
	for _, id := range state.Order {
		rec := state.Items[id]
		if rec == nil {
			continue
		}
		stageCells := make([]string, 0, len(stageIDs))
		for _, sid := range stageIDs {
			res, ok := rec.Stages[sid]
			if !ok {
				stageCells = append(stageCells, "—")
				continue
			}
			stageCells = append(stageCells, summarizeStageResult(res))
		}
		detailBytes, err := json.MarshalIndent(rec, "", "  ")
		detailStr := "{}"
		if err == nil {
			detailStr = string(detailBytes)
		}
		rows = append(rows, dashboardRow{
			ID:           rec.ID,
			Kind:         rec.Kind,
			Status:       rec.Status,
			Tone:         statusToneClass(rec.Status),
			Title:        rec.Title,
			FinalReason:  rec.FinalReason,
			Rounds:       rec.Rounds,
			DetailJSON:   detailStr,
			StageSummary: stageCells,
		})
	}

	return dashboardTemplateData{
		Summary:      summary,
		StageIDs:     stageIDs,
		Pills:        pills,
		Rows:         rows,
		UpdatedLabel: summary.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func summarizeStageResult(res StageResult) string {
	if res.OK && res.Envelope != nil {
		if res.Envelope.Confidence != "" {
			return fmt.Sprintf("%s (%s)", res.Envelope.Verdict, res.Envelope.Confidence)
		}
		return res.Envelope.Verdict
	}
	if res.RateLimited {
		return "rate-limited"
	}
	return "err"
}

func statusToneClass(status string) string {
	s := strings.ToLower(status)
	switch {
	case s == StatusPending:
		return "t-muted"
	case strings.Contains(s, "dismiss"), strings.Contains(s, "pass"), strings.Contains(s, "applied"), strings.Contains(s, "done"):
		return "t-good"
	case strings.Contains(s, "rewrite"), strings.Contains(s, "warn"):
		return "t-warn"
	case strings.Contains(s, "agent"), strings.Contains(s, "action"):
		return "t-info"
	case strings.Contains(s, "escalat"), strings.Contains(s, "fail"), strings.Contains(s, "defer"), strings.Contains(s, "error"):
		return "t-alert"
	default:
		return "t-neutral"
	}
}

type dashboardErrorPayload struct {
	Error string `json:"error"`
}

func writeJSONResponse(w http.ResponseWriter, code int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "json encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if _, wErr := w.Write(append(data, '\n')); wErr != nil {
		return
	}
}

func writeDashboardError(w http.ResponseWriter, reqPath string, err error) {
	if strings.HasPrefix(reqPath, "/api/") {
		writeJSONResponse(w, http.StatusInternalServerError, dashboardErrorPayload{Error: err.Error()})
		return
	}
	http.Error(w, "verify-loop state error: "+err.Error(), http.StatusInternalServerError)
}
