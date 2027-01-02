package qwenclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxTelemetryResponseBytes = 4 * 1024 * 1024

// HealthStatus summarizes the live response from GET <rootURL>/health.
type HealthStatus struct {
	OK           bool
	Loaded       bool
	Loading      bool
	Model        string
	Service      string
	MaxContext   int
	SlotsIdle    int
	HasSlotsIdle bool
	RawStatus    string
	Latency      time.Duration
}

// MetricsSnapshot captures slot occupancy, queueing, and KV-cache pressure
// reported by GET <rootURL>/metrics (either Basalt JSON or Prometheus text).
type MetricsSnapshot struct {
	ActiveSlots      int
	TotalSlots       int
	FreeSlots        int
	QueueDepth       int
	KVUsedTokens     int64
	KVCapacityTokens int64
	KVFraction       float64
	Preempted        int
	LiveState        string
	LiveTokPerSec    float64
	Model            string
	Latency          time.Duration
}

// HeadroomStatus reports whether the local Qwen4 host is healthy and has
// sufficient free slots and KV-cache headroom for another request.
type HeadroomStatus struct {
	OK      bool
	Reason  string
	Health  HealthStatus
	Metrics MetricsSnapshot
}

type rawHealthPayload struct {
	Status      string `json:"status"`
	Model       string `json:"model"`
	Service     string `json:"service"`
	MaxContext  int    `json:"max_context"`
	Loaded      *bool  `json:"loaded"`
	ModelLoaded *bool  `json:"model_loaded"`
	Loading     *bool  `json:"loading"`
	SlotsIdle   *int   `json:"slots_idle"`
}

type rawBasaltMetrics struct {
	Engine *struct {
		Model            string `json:"model"`
		BatchSlots       int    `json:"batch_slots"`
		Running          int    `json:"running"`
		Preempted        int    `json:"preempted"`
		ElasticKVCeiling int64  `json:"elastic_kv_ceiling"`
	} `json:"engine"`
	Live *struct {
		State     string  `json:"state"`
		TokPerSec float64 `json:"tok_s"`
		Queued    int     `json:"queued"`
		Preempted int     `json:"preempted"`
		Slots     *struct {
			Total      int  `json:"total"`
			Active     int  `json:"active"`
			QueueDepth *int `json:"queue_depth"`
		} `json:"slots"`
		KV *struct {
			UsedTokens     int64 `json:"used_tokens"`
			CapacityTokens int64 `json:"capacity_tokens"`
		} `json:"kv"`
	} `json:"live"`

	// Flat fallback fields for alternate JSON exporters.
	ActiveSlots      *int     `json:"active_slots"`
	TotalSlots       *int     `json:"total_slots"`
	SlotsIdle        *int     `json:"slots_idle"`
	SlotsProcessing  *int     `json:"slots_processing"`
	QueueDepth       *int     `json:"queue_depth"`
	KVUsedTokens     *int64   `json:"kv_used_tokens"`
	KVCapacityTokens *int64   `json:"kv_capacity_tokens"`
	KVFraction       *float64 `json:"kv_fraction"`
}

// Health probes GET <rootURL>/health with the client's fast health timeout.
func (c *Client) Health(ctx context.Context) (status HealthStatus, err error) {
	probeCtx, cancel := withDefaultTimeout(ctx, c.cfg.HealthTimeout)
	defer cancel()

	start := time.Now()
	req, err := c.newRequest(probeCtx, http.MethodGet, c.cfg.RootURL+"/health", nil)
	if err != nil {
		return HealthStatus{}, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return HealthStatus{Latency: time.Since(start)}, fmt.Errorf("qwenclient: health request: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("qwenclient: close health body: %w", closeErr)
		}
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTelemetryResponseBytes))
	latency := time.Since(start)
	if readErr != nil {
		return HealthStatus{Latency: latency}, fmt.Errorf("qwenclient: read health body: %w", readErr)
	}

	parsed, parseErr := parseHealthJSON(body)
	parsed.Latency = latency

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		parsed.OK = false
		return parsed, &APIError{
			StatusCode: resp.StatusCode,
			Endpoint:   "/health",
			Body:       truncateForError(string(body)),
		}
	}
	if parseErr != nil {
		return parsed, fmt.Errorf("qwenclient: decode health JSON: %w", parseErr)
	}
	return parsed, nil
}

func parseHealthJSON(body []byte) (HealthStatus, error) {
	var raw rawHealthPayload
	if err := json.Unmarshal(body, &raw); err != nil {
		return HealthStatus{}, err
	}

	status := HealthStatus{
		Model:      strings.TrimSpace(raw.Model),
		Service:    strings.TrimSpace(raw.Service),
		MaxContext: raw.MaxContext,
		RawStatus:  strings.TrimSpace(raw.Status),
	}
	if raw.Loading != nil {
		status.Loading = *raw.Loading
	}
	switch {
	case raw.Loaded != nil:
		status.Loaded = *raw.Loaded
	case raw.ModelLoaded != nil:
		status.Loaded = *raw.ModelLoaded
	default:
		status.Loaded = isHealthyStatusWord(status.RawStatus) && !status.Loading
	}
	if raw.SlotsIdle != nil {
		status.SlotsIdle = *raw.SlotsIdle
		status.HasSlotsIdle = true
	}
	status.OK = isHealthyStatusWord(status.RawStatus) && status.Loaded && !status.Loading
	return status, nil
}

func isHealthyStatusWord(s string) bool {
	return strings.EqualFold(s, "ok") || strings.EqualFold(s, "healthy") || strings.EqualFold(s, "ready")
}

// Metrics fetches and parses GET <rootURL>/metrics from Basalt's JSON payload
// or a Prometheus text exposition fallback.
func (c *Client) Metrics(ctx context.Context) (snap MetricsSnapshot, err error) {
	probeCtx, cancel := withDefaultTimeout(ctx, c.cfg.HealthTimeout)
	defer cancel()

	start := time.Now()
	req, err := c.newRequest(probeCtx, http.MethodGet, c.cfg.RootURL+"/metrics", nil)
	if err != nil {
		return MetricsSnapshot{}, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return MetricsSnapshot{Latency: time.Since(start)}, fmt.Errorf("qwenclient: metrics request: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("qwenclient: close metrics body: %w", closeErr)
		}
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTelemetryResponseBytes))
	latency := time.Since(start)
	if readErr != nil {
		return MetricsSnapshot{Latency: latency}, fmt.Errorf("qwenclient: read metrics body: %w", readErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MetricsSnapshot{Latency: latency}, &APIError{
			StatusCode: resp.StatusCode,
			Endpoint:   "/metrics",
			Body:       truncateForError(string(body)),
		}
	}

	snap, parseErr := ParseMetrics(body)
	snap.Latency = latency
	if parseErr != nil {
		return snap, parseErr
	}
	return snap, nil
}

// ParseMetrics parses either Basalt v0.12.0 JSON metrics or Prometheus text
// exposition metrics into a unified MetricsSnapshot.
func ParseMetrics(body []byte) (MetricsSnapshot, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return MetricsSnapshot{}, fmt.Errorf("qwenclient: empty metrics response")
	}
	if trimmed[0] == '{' {
		return parseBasaltJSONMetrics(trimmed)
	}
	return parsePrometheusMetrics(trimmed)
}

func parseBasaltJSONMetrics(body []byte) (MetricsSnapshot, error) {
	var raw rawBasaltMetrics
	if err := json.Unmarshal(body, &raw); err != nil {
		return MetricsSnapshot{}, fmt.Errorf("qwenclient: decode metrics JSON: %w", err)
	}

	var snap MetricsSnapshot
	var hasSlots, hasKV bool
	if raw.Engine != nil {
		snap.Model = strings.TrimSpace(raw.Engine.Model)
		snap.TotalSlots = raw.Engine.BatchSlots
		snap.ActiveSlots = raw.Engine.Running
		snap.Preempted = raw.Engine.Preempted
		snap.KVCapacityTokens = raw.Engine.ElasticKVCeiling
		if raw.Engine.BatchSlots > 0 || raw.Engine.Running > 0 {
			hasSlots = true
		}
		if raw.Engine.ElasticKVCeiling > 0 {
			hasKV = true
		}
	}
	if raw.Live != nil {
		snap.LiveState = strings.TrimSpace(raw.Live.State)
		snap.LiveTokPerSec = raw.Live.TokPerSec
		snap.QueueDepth = raw.Live.Queued
		if raw.Live.Preempted > snap.Preempted {
			snap.Preempted = raw.Live.Preempted
		}
		if raw.Live.Slots != nil {
			if raw.Live.Slots.Total > 0 {
				snap.TotalSlots = raw.Live.Slots.Total
			}
			snap.ActiveSlots = raw.Live.Slots.Active
			if raw.Live.Slots.QueueDepth != nil {
				snap.QueueDepth = *raw.Live.Slots.QueueDepth
			}
			if raw.Live.Slots.Total > 0 || raw.Live.Slots.Active > 0 || (raw.Live.Slots.QueueDepth != nil && *raw.Live.Slots.QueueDepth > 0) {
				hasSlots = true
			}
		}
		if raw.Live.KV != nil {
			snap.KVUsedTokens = raw.Live.KV.UsedTokens
			if raw.Live.KV.CapacityTokens > 0 {
				snap.KVCapacityTokens = raw.Live.KV.CapacityTokens
			}
			if raw.Live.KV.CapacityTokens > 0 || raw.Live.KV.UsedTokens > 0 {
				hasKV = true
			}
		}
	}

	// Apply flat fallback fields when nested Basalt blocks were absent.
	if raw.TotalSlots != nil {
		hasSlots = true
		if snap.TotalSlots == 0 {
			snap.TotalSlots = *raw.TotalSlots
		}
	}
	if raw.ActiveSlots != nil {
		hasSlots = true
		if snap.ActiveSlots == 0 {
			snap.ActiveSlots = *raw.ActiveSlots
		}
	} else if raw.SlotsProcessing != nil {
		hasSlots = true
		if snap.ActiveSlots == 0 {
			snap.ActiveSlots = *raw.SlotsProcessing
		}
	}
	if raw.SlotsIdle != nil {
		hasSlots = true
		if snap.TotalSlots == 0 && (*raw.SlotsIdle > 0 || snap.ActiveSlots > 0) {
			snap.TotalSlots = snap.ActiveSlots + *raw.SlotsIdle
		}
	}
	if raw.QueueDepth != nil {
		hasSlots = true
		if snap.QueueDepth == 0 {
			snap.QueueDepth = *raw.QueueDepth
		}
	}
	if raw.KVUsedTokens != nil {
		hasKV = true
		if snap.KVUsedTokens == 0 {
			snap.KVUsedTokens = *raw.KVUsedTokens
		}
	}
	if raw.KVCapacityTokens != nil {
		hasKV = true
		if snap.KVCapacityTokens == 0 {
			snap.KVCapacityTokens = *raw.KVCapacityTokens
		}
	}
	if raw.KVFraction != nil {
		hasKV = true
		if *raw.KVFraction >= 0 {
			snap.KVFraction = *raw.KVFraction
		}
	}

	if !hasSlots && !hasKV {
		return MetricsSnapshot{}, fmt.Errorf("qwenclient: no recognizable slot or KV metrics in JSON payload")
	}

	finalizeMetricsSnapshot(&snap)
	return snap, nil
}

func parsePrometheusMetrics(body []byte) (MetricsSnapshot, error) {
	var snap MetricsSnapshot
	var idleSlots int
	var hasIdleSlots bool
	var directKVFraction float64
	var hasDirectKVFraction bool
	var parsedAny bool

	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, val, ok := parsePrometheusSample(line)
		if !ok {
			continue
		}
		// Strip common namespace prefixes like "llamacpp:", "basalt_", "vllm:".
		norm := normalizeMetricName(name)
		switch norm {
		case "slots_active", "active_slots", "requests_processing", "num_requests_running":
			parsedAny = true
			snap.ActiveSlots = int(math.Round(val))
		case "slots_total", "total_slots", "batch_slots":
			parsedAny = true
			snap.TotalSlots = int(math.Round(val))
		case "slots_idle", "idle_slots":
			parsedAny = true
			idleSlots = int(math.Round(val))
			hasIdleSlots = true
		case "queue_depth", "requests_deferred", "requests_queued", "num_requests_waiting":
			parsedAny = true
			snap.QueueDepth = int(math.Round(val))
		case "kv_used_tokens", "kv_cache_used_tokens":
			parsedAny = true
			snap.KVUsedTokens = int64(math.Round(val))
		case "kv_capacity_tokens", "kv_cache_capacity_tokens", "kv_total_tokens":
			parsedAny = true
			snap.KVCapacityTokens = int64(math.Round(val))
		case "kv_cache_usage_ratio", "kv_fraction", "gpu_cache_usage_perc":
			parsedAny = true
			directKVFraction = val
			hasDirectKVFraction = true
		case "preempted", "requests_preempted":
			parsedAny = true
			snap.Preempted = int(math.Round(val))
		}
	}
	if err := sc.Err(); err != nil {
		return MetricsSnapshot{}, fmt.Errorf("qwenclient: scan prometheus metrics: %w", err)
	}
	if !parsedAny {
		return MetricsSnapshot{}, fmt.Errorf("qwenclient: no recognizable metrics in payload")
	}

	if snap.TotalSlots == 0 && hasIdleSlots {
		snap.TotalSlots = snap.ActiveSlots + idleSlots
	}
	if hasDirectKVFraction {
		snap.KVFraction = directKVFraction
	}
	finalizeMetricsSnapshot(&snap)
	return snap, nil
}

func parsePrometheusSample(line string) (name string, val float64, ok bool) {
	// Format: metric_name{label="val"} 123.45 [timestamp]
	// or:     metric_name 123.45 [timestamp]
	var rest string
	if brace := strings.IndexByte(line, '{'); brace != -1 {
		closeBrace := strings.IndexByte(line[brace:], '}')
		if closeBrace == -1 {
			return "", 0, false
		}
		name = strings.TrimSpace(line[:brace])
		rest = strings.TrimSpace(line[brace+closeBrace+1:])
	} else {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return "", 0, false
		}
		name = fields[0]
		rest = fields[1]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 || name == "" {
		return "", 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return "", 0, false
	}
	return name, v, true
}

func normalizeMetricName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if idx := strings.LastIndexByte(s, ':'); idx != -1 {
		s = s[idx+1:]
	}
	for _, prefix := range []string{"basalt_", "llamacpp_", "vllm_"} {
		s = strings.TrimPrefix(s, prefix)
	}
	return s
}

func finalizeMetricsSnapshot(snap *MetricsSnapshot) {
	if snap.TotalSlots > 0 {
		free := snap.TotalSlots - snap.ActiveSlots
		if free < 0 {
			free = 0
		}
		snap.FreeSlots = free
	}
	if snap.KVCapacityTokens > 0 && snap.KVUsedTokens >= 0 {
		snap.KVFraction = float64(snap.KVUsedTokens) / float64(snap.KVCapacityTokens)
	}
	if snap.KVFraction < 0 {
		snap.KVFraction = 0
	}
	if snap.KVFraction > 1 {
		snap.KVFraction = 1
	}
}

// HasHeadroom checks both /health liveness and /metrics slot/KV capacity,
// returning a structured HeadroomStatus. It fails closed whenever liveness
// fails, metrics cannot be fetched, free slots (net of queued requests) fall
// below minFreeSlots, or KV utilization meets or exceeds maxKVFraction.
func (c *Client) HasHeadroom(ctx context.Context, minFreeSlots int, maxKVFraction float64) (HeadroomStatus, error) {
	health, err := c.Health(ctx)
	if err != nil {
		return HeadroomStatus{
			OK:     false,
			Reason: fmt.Sprintf("health probe failed: %v", err),
			Health: health,
		}, err
	}
	if !health.OK {
		return HeadroomStatus{
			OK:     false,
			Reason: fmt.Sprintf("endpoint unhealthy (status=%q loaded=%v loading=%v)", health.RawStatus, health.Loaded, health.Loading),
			Health: health,
		}, nil
	}

	metrics, err := c.Metrics(ctx)
	if err != nil {
		return HeadroomStatus{
			OK:     false,
			Reason: fmt.Sprintf("metrics probe failed: %v", err),
			Health: health,
		}, err
	}

	ok, reason := evaluateMetricsHeadroom(metrics, minFreeSlots, maxKVFraction)
	return HeadroomStatus{
		OK:      ok,
		Reason:  reason,
		Health:  health,
		Metrics: metrics,
	}, nil
}

func evaluateMetricsHeadroom(metrics MetricsSnapshot, minFreeSlots int, maxKVFraction float64) (bool, string) {
	if math.IsNaN(maxKVFraction) || math.IsInf(maxKVFraction, 0) {
		return false, fmt.Sprintf("invalid max KV fraction threshold: %v", maxKVFraction)
	}
	if math.IsNaN(metrics.KVFraction) || math.IsInf(metrics.KVFraction, 0) {
		return false, fmt.Sprintf("invalid KV cache utilization metric: %v", metrics.KVFraction)
	}
	if minFreeSlots > 0 {
		if metrics.TotalSlots <= 0 {
			return false, fmt.Sprintf(
				"slot capacity unavailable: total_slots=%d need_free=%d",
				metrics.TotalSlots, minFreeSlots,
			)
		}
		effectiveFree := metrics.FreeSlots - metrics.QueueDepth
		if effectiveFree < 0 {
			effectiveFree = 0
		}
		if effectiveFree < minFreeSlots {
			return false, fmt.Sprintf(
				"insufficient slot headroom: free=%d queued=%d active=%d/%d need_free=%d",
				metrics.FreeSlots, metrics.QueueDepth, metrics.ActiveSlots, metrics.TotalSlots, minFreeSlots,
			)
		}
	}
	if maxKVFraction > 0 {
		if metrics.KVCapacityTokens <= 0 && metrics.KVFraction <= 0 {
			return false, fmt.Sprintf(
				"KV cache capacity unavailable: capacity=%d kv_fraction=%.3f",
				metrics.KVCapacityTokens, metrics.KVFraction,
			)
		}
		if metrics.KVFraction >= maxKVFraction {
			return false, fmt.Sprintf(
				"KV cache pressure too high: used=%d/%d (%.1f%% >= %.1f%%)",
				metrics.KVUsedTokens, metrics.KVCapacityTokens, metrics.KVFraction*100, maxKVFraction*100,
			)
		}
	}
	return true, ""
}
