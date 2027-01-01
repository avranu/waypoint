package verifyloop

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

// DashboardOptions configures StartDashboardServer.
type DashboardOptions struct {
	StateDir          string
	AdapterName       string
	KnownBuckets      []string
	InProgressBuckets []string
	StageIDs          []string
	SummarizeStage0   func(*ItemRecord) any
	BucketTones       map[string]string
	Host              string
	Port              int
}

// DashboardServer wraps the live read-only HTTP status server.
type DashboardServer struct {
	Server   *http.Server
	Listener net.Listener
	Addr     string
}

// Close gracefully stops the dashboard server.
func (d *DashboardServer) Close() error {
	if d == nil || d.Server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return d.Server.Shutdown(ctx)
}

func summarizeStageCell(res *StageResult) string {
	if res == nil {
		return "—"
	}
	if res.OK && res.Value != nil {
		v := AnyString(res.Value["verdict"])
		if v == "" {
			v = "ok"
		}
		if c := AnyString(res.Value["confidence"]); c != "" {
			return fmt.Sprintf("%s (%s)", v, c)
		}
		return v
	}
	if res.RateLimited {
		return "rate-limited"
	}
	return "err"
}

func bucketToneClass(bucket string, tones map[string]string) string {
	if tones != nil {
		if t := tones[bucket]; t != "" {
			return "t-" + t
		}
	}
	if bucket == BucketPending {
		return "t-muted"
	}
	if strings.Contains(bucket, "dismiss") || strings.Contains(bucket, "pass") || strings.Contains(bucket, "applied") {
		return "t-good"
	}
	if strings.Contains(bucket, "rewrite") || strings.Contains(bucket, "warn") {
		return "t-warn"
	}
	if strings.Contains(bucket, "agent") || strings.Contains(bucket, "action") {
		return "t-info"
	}
	if strings.Contains(bucket, "escalat") || strings.Contains(bucket, "fail") || strings.Contains(bucket, "defer") || strings.Contains(bucket, "pending_") {
		return "t-alert"
	}
	return "t-neutral"
}

// RenderDashboardHTML renders the read-only HTML status page from state and summary.
func RenderDashboardHTML(state *State, summary StateSummary, opts DashboardOptions) string {
	cols := slices.Clone(opts.StageIDs)
	if len(cols) == 0 {
		seen := map[string]bool{}
		for _, k := range state.Order {
			rec := state.Items[k]
			if rec == nil {
				continue
			}
			for sid := range rec.Stages {
				if !seen[sid] {
					seen[sid] = true
					cols = append(cols, sid)
				}
			}
		}
		slices.Sort(cols)
	}
	if len(cols) == 0 {
		cols = []string{"stage1"}
	}

	var rows strings.Builder
	for _, k := range state.Order {
		it := state.Items[k]
		if it == nil {
			continue
		}
		var stageCells strings.Builder
		stagesDetail := map[string]any{}
		for _, sid := range cols {
			st := it.Stages[sid]
			fmt.Fprintf(&stageCells, "<td>%s</td>", html.EscapeString(summarizeStageCell(st)))
			if st == nil {
				stagesDetail[sid] = nil
			} else if st.Value != nil {
				stagesDetail[sid] = st.Value
			} else {
				stagesDetail[sid] = st.Error
			}
		}
		var stage0View any
		if opts.SummarizeStage0 != nil {
			stage0View = opts.SummarizeStage0(it)
		} else if it.Stage0 != nil {
			sc, _ := it.Stage0["shortCircuit"].(bool)
			stage0View = map[string]any{
				"shortCircuit": sc,
				"collectedAt":  it.Stage0["collectedAt"],
			}
		}
		detailObj := map[string]any{
			"round":       maxInt(it.Round, 1),
			"finalReason": it.FinalReason,
			"meta":        it.Meta,
			"stage0":      stage0View,
			"stages":      stagesDetail,
		}
		if it.ApplyError != "" {
			detailObj["applyError"] = it.ApplyError
		}
		detailBytes, _ := json.MarshalIndent(detailObj, "", "  ")
		tone := bucketToneClass(it.Bucket, opts.BucketTones)
		fmt.Fprintf(&rows,
			"<tr data-bucket=\"%s\"><td><strong>%s</strong><br><small>%s</small></td><td><span class=\"badge %s\">%s</span></td><td>%s<br><small>%s</small><details><summary>evidence &amp; stages</summary><pre>%s</pre></details></td>%s</tr>\n",
			html.EscapeString(it.Bucket),
			html.EscapeString(it.Key),
			html.EscapeString(it.Kind),
			tone,
			html.EscapeString(it.Bucket),
			html.EscapeString(it.Title),
			html.EscapeString(it.FinalReason),
			html.EscapeString(string(detailBytes)),
			stageCells.String(),
		)
	}

	bucketKeys := make([]string, 0, len(summary.Counts))
	for b := range summary.Counts {
		bucketKeys = append(bucketKeys, b)
	}
	slices.Sort(bucketKeys)
	var pills strings.Builder
	for _, b := range bucketKeys {
		n := summary.Counts[b]
		fmt.Fprintf(&pills,
			`<button class="pill %s" onclick="filterBucket('%s')">%s: <b>%d</b></button> `,
			bucketToneClass(b, opts.BucketTones),
			html.EscapeString(b),
			html.EscapeString(b),
			n,
		)
	}

	var stageHeaders strings.Builder
	for _, sid := range cols {
		fmt.Fprintf(&stageHeaders, "<th>%s</th>", html.EscapeString(sid))
	}

	activeMeta := ""
	if summary.Heartbeat != nil {
		activeMeta = fmt.Sprintf(" | Active: %s (%s)", html.EscapeString(summary.Heartbeat.ItemKey), html.EscapeString(summary.Heartbeat.Model))
	}

	return fmt.Sprintf(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Verify Loop — %s</title>
<style>
  body { font-family: system-ui, sans-serif; background:#0f1117; color:#e6e8ef; margin:20px; }
  h1 { margin:0 0 8px; font-size:20px; }
  .meta { color:#9aa3b2; font-size:13px; margin-bottom:14px; }
  .pills { display:flex; flex-wrap:wrap; gap:6px; margin-bottom:14px; }
  .pill { border:1px solid #2b3240; border-radius:6px; padding:5px 10px; background:#181c26; color:#e6e8ef; cursor:pointer; font-size:12px; }
  table { width:100%%; border-collapse:collapse; font-size:13px; }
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
</style></head><body>
  <h1>Verify Loop: %s (%d/%d done — %s)</h1>
  <div class="meta">Updated: %s%s</div>
  <div class="pills"><button class="pill" onclick="filterBucket('')">ALL: <b>%d</b></button> %s</div>
  <table><thead><tr><th>Key</th><th>Bucket</th><th>Title / Reason</th>%s</tr></thead>
  <tbody id="rows">%s</tbody></table>
  <script>
    function filterBucket(b) {
      for (const tr of document.querySelectorAll('#rows tr')) {
        tr.style.display = (!b || tr.dataset.bucket === b) ? '' : 'none';
      }
    }
  </script>
</body></html>`,
		html.EscapeString(summary.Adapter),
		html.EscapeString(summary.Adapter),
		summary.Done,
		summary.Total,
		html.EscapeString(summary.Status),
		html.EscapeString(summary.UpdatedAt),
		activeMeta,
		summary.Total,
		pills.String(),
		stageHeaders.String(),
		rows.String(),
	)
}

// StartDashboardServer binds synchronously (so EADDRINUSE returns an error immediately)
// and serves /, /api/summary, and /api/state read-only.
func StartDashboardServer(opts DashboardOptions) (*DashboardServer, error) {
	host := opts.Host
	if host == "" {
		host = DefaultDashboardHost
	}
	port := opts.Port
	if port < 0 {
		port = DefaultDashboardPort
	}
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dashboard server failed to listen on %s: %w", addr, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		state, err := LoadState(opts.StateDir, opts.AdapterName)
		if err != nil {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			} else {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprintf(w, "<!doctype html><html><head><meta charset=\"utf-8\"><title>Verify Loop error</title></head><body><h1>Verify Loop state error</h1><pre>%s</pre></body></html>",
					html.EscapeString(err.Error()))
			}
			return
		}
		if liveBeat := LoadHeartbeat(opts.StateDir); liveBeat != nil {
			state.Heartbeat = liveBeat
		}
		summary := SummarizeState(state, opts.KnownBuckets, opts.InProgressBuckets)

		switch r.URL.Path {
		case "/api/state":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{"summary": summary, "state": state})
		case "/api/summary":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(summary)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(RenderDashboardHTML(state, summary, opts)))
		}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	return &DashboardServer{
		Server:   srv,
		Listener: ln,
		Addr:     ln.Addr().String(),
	}, nil
}
