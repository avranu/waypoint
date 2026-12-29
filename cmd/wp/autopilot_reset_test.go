package main

import (
	"strings"
	"testing"
	"time"
)

func TestAutopilotTextShowsEarlyQuotaReset(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 42, 0, 0, time.UTC)
	resetAt := time.Date(2026, 12, 28, 22, 8, 46, 0, time.UTC)
	pct, even, was, capVal := 5.1, 12.1, 38.0, 90.0
	var o apOverview
	o.Meter.MeasuredAt = now
	o.Meter.ActivePool = "antigravity:gemini"
	o.Meter.Pools = []apQuotaPool{{
		Pool:         "antigravity:gemini",
		Label:        "Antigravity · Gemini",
		Active:       true,
		WeekPercent:  &pct,
		WeekEven:     &even,
		WeekReset:    &resetAt,
		WeekResetWas: &was,
		WeekCap:      &capVal,
	}}
	text := autopilotText(&o)
	if !strings.Contains(text, "reset early from 38%") {
		t.Fatalf("autopilotText missing early reset note:\n%s", text)
	}
}
