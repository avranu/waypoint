package core

import (
	"context"
	"strings"
)

// safetyFloorBar is the minimum model capability bar for task_safety requests
// routed through OpenLLMs (WP-2716). Holding routing.weakest at reviewFloorBar
// keeps out weak or mismatched free models while models that prove themselves
// on extract/safety feedback automatically clear the bar (OpenLLMs ADR 0096).
const safetyFloorBar = reviewFloorBar

// safetyRouting returns the gateway routing for a task_safety call of kind
// (e.g. "issue", "req", "drill", "drift", "drift-weekly", "xcheck"): an
// X-Request-ID prefix for feedback attribution, routing.paid="never" so
// gateway calls never hit paid pacing upgrades (admin-configured non-gateway
// providers remain respected), and held to safetyFloorBar (failing closed on
// no_model_at_bar so weak models below the floor never clear untrusted input).
func safetyRouting(kind string) *gatewayRouting {
	return &gatewayRouting{
		prefix:      safetyRequestPrefix(kind),
		paid:        "never",
		weakest:     safetyFloorBar,
		safetyFloor: true,
	}
}

// safetySurplusRouting returns surplus-priority gateway routing for
// zero-capacity-impact task_safety work (calibration, daily drill probes).
func safetySurplusRouting(kind string) *gatewayRouting {
	return &gatewayRouting{
		prefix:      safetyRequestPrefix(kind),
		paid:        "never",
		priority:    prioritySurplus,
		weakest:     safetyFloorBar,
		safetyFloor: true,
	}
}

// safetyCrossCheckRouting returns surplus-priority gateway routing for
// cross-family shadow checks whose per-row exclude list may empty the bar
// pool: a no_model_at_bar parks nothing, so the next row is asked (c11795).
func safetyCrossCheckRouting() *gatewayRouting {
	r := safetySurplusRouting("xcheck")
	r.perRequestExclude = true
	return r
}

func safetyRequestPrefix(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return "wp-safety"
	}
	return "wp-safety-" + kind
}

// runSafetyAI runs a task_safety structured-output request through the
// configured task_safety chain with safety gateway routing (free-only,
// safetyFloorBar, wp-safety-<kind> X-Request-ID) and WP_SAFETY_EXCLUDE merged
// with any caller-supplied excludes. A caller that already attached a
// *gatewayRouting (such as safetySurplusRouting) keeps its routing.
func (s *Service) runSafetyAI(ctx context.Context, kind, system, prompt string, schema map[string]any, out any) (model, requestID string, err error) {
	chain, err := s.taskChain(ctx, "task_safety")
	if err != nil {
		return "", "", err
	}
	if len(chain) == 0 {
		return "", "", errNoModel
	}
	if gatewayRoutingOf(ctx) == nil {
		ctx = withGatewayRouting(ctx, safetyRouting(kind))
	}
	ctx = mergeGatewayExclude(ctx, gatewaySafetyExclude())
	return s.runAIAnswer(ctx, "task_safety", chain, system, prompt, schema, out)
}
