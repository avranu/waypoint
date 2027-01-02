package qwenclient

import (
	"testing"
)

// TestAudit7703_7_PrometheusParserAndKVHeadroomFailClosed verifies:
// (1) Unrelated Prometheus metrics (e.g. "up 1") return an error instead of empty snapshot.
// (2) evaluateMetricsHeadroom fails closed when maxKVFraction > 0 and KV telemetry is absent.
func TestAudit7703_7_PrometheusParserAndKVHeadroomFailClosed(t *testing.T) {
	if _, err := ParseMetrics([]byte("up 1\ngo_goroutines 12\n")); err == nil {
		t.Fatal("expected error parsing unrelated Prometheus metrics payload")
	}

	ok, reason := evaluateMetricsHeadroom(MetricsSnapshot{
		TotalSlots: 8,
		FreeSlots:  8,
	}, 1, 0.85)
	if ok {
		t.Fatalf("expected headroom check to fail closed when KV capacity telemetry is missing, got ok=true reason=%q", reason)
	}
}

// TestAudit7703_8_BasaltJSONPreservesLiveQueuedWhenSlotsOmitsQueueDepth verifies
// live.queued is not overwritten with zero when live.slots omits queue_depth.
func TestAudit7703_8_BasaltJSONPreservesLiveQueuedWhenSlotsOmitsQueueDepth(t *testing.T) {
	payload := []byte(`{"live":{"queued":4,"slots":{"total":8,"active":6},"kv":{"used_tokens":1000,"capacity_tokens":800000}}}`)
	snap, err := ParseMetrics(payload)
	if err != nil {
		t.Fatalf("ParseMetrics: %v", err)
	}
	if snap.QueueDepth != 4 {
		t.Fatalf("QueueDepth = %d, want 4", snap.QueueDepth)
	}
	ok, reason := evaluateMetricsHeadroom(snap, 1, 0.85)
	if ok {
		t.Fatalf("expected headroom rejection when queued (4) exceeds free slots (2), got ok=true reason=%q", reason)
	}
}
