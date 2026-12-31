package opencode

import (
	"encoding/json"
	"strings"
)

// RoutingPolicy describes the OpenLLMs routing and exclusion policy for a job,
// shared between the runner's loopback proxy and Waypoint server's OpenLLMs
// proxy so both enforce identical small-model, routing, and exclude semantics
// (WP-2538, WP-3057, audit #7511.3).
type RoutingPolicy struct {
	PrimaryModel    string
	Weakest         string
	Paid            string
	Priority        string
	Exclude         []string
	Families        []string
	ExcludeFamilies []string
}

// Active reports whether any routing or exclusion constraint is configured.
func (p RoutingPolicy) Active() bool {
	return strings.TrimSpace(p.Weakest) != "" ||
		strings.TrimSpace(p.Paid) != "" ||
		strings.TrimSpace(p.Priority) != "" ||
		len(p.Exclude) > 0 ||
		len(p.Families) > 0 ||
		len(p.ExcludeFamilies) > 0
}

// RoutingApplyOptions controls how ApplyRouting mutates an outgoing OpenAI
// request JSON object.
type RoutingApplyOptions struct {
	// StripClientPolicy removes any client-supplied routing, exclude, and
	// fallbacks keys (case-insensitively) instead of merging into an existing
	// routing object. Used by Waypoint server's authoritative proxy.
	StripClientPolicy bool
	// AllowRouting controls whether the "routing" object may be attached.
	AllowRouting bool
	// AllowExclude controls whether the "exclude" list may be attached.
	AllowExclude bool
}

// IsOpenLLMsFreeModel reports whether model names OpenLLMs's free route
// ("free" or "openllms/free", case-insensitive).
func IsOpenLLMsFreeModel(model string) bool {
	m := strings.TrimSpace(model)
	freeID := strings.TrimPrefix(OpenLLMsFree, OpenLLMsPrefix)
	return strings.EqualFold(m, freeID) || strings.EqualFold(m, OpenLLMsFree)
}

// ApplyRouting applies policy to a decoded OpenAI request object doc for
// reqModel. It returns smallModel=true when reqModel targets OpenLLMs's free
// route while PrimaryModel is a non-free route (opencode's auxiliary
// small_model title/summary calls, which stay paid="never" without inheriting
// primary weakest, families, or exclude constraints).
func ApplyRouting(doc map[string]json.RawMessage, reqModel string, p RoutingPolicy, opts RoutingApplyOptions) (smallModel bool, err error) {
	if opts.StripClientPolicy {
		for k := range doc {
			switch strings.ToLower(k) {
			case "routing", "exclude", "fallbacks":
				delete(doc, k)
			}
		}
	}

	freeReq := IsOpenLLMsFreeModel(reqModel)
	freeID := strings.TrimPrefix(OpenLLMsFree, OpenLLMsPrefix)
	smallModel = freeReq && !strings.EqualFold(strings.TrimSpace(p.PrimaryModel), freeID)

	if opts.AllowRouting {
		routingMap := map[string]any{}
		if !opts.StripClientPolicy {
			if existing, ok := doc["routing"]; ok && len(existing) > 0 {
				_ = json.Unmarshal(existing, &routingMap)
				if routingMap == nil {
					routingMap = map[string]any{}
				}
			}
		}
		if freeReq {
			delete(routingMap, "weakest")
			routingMap["paid"] = "never"
			if pr := strings.TrimSpace(p.Priority); pr != "" {
				routingMap["priority"] = pr
			}
			if smallModel {
				delete(routingMap, "families")
				delete(routingMap, "exclude_families")
			} else {
				if len(p.Families) > 0 {
					routingMap["families"] = p.Families
				}
				if len(p.ExcludeFamilies) > 0 {
					routingMap["exclude_families"] = p.ExcludeFamilies
				}
			}
		} else {
			w, werr := WeakestJSONValue(p.Weakest)
			if werr != nil {
				return false, werr
			}
			if w != nil {
				routingMap["weakest"] = w
			}
			if paid := strings.TrimSpace(p.Paid); paid != "" {
				routingMap["paid"] = paid
			}
			if pr := strings.TrimSpace(p.Priority); pr != "" {
				routingMap["priority"] = pr
			}
			if len(p.Families) > 0 {
				routingMap["families"] = p.Families
			}
			if len(p.ExcludeFamilies) > 0 {
				routingMap["exclude_families"] = p.ExcludeFamilies
			}
		}
		if len(routingMap) > 0 {
			raw, merr := json.Marshal(routingMap)
			if merr != nil {
				return false, merr
			}
			doc["routing"] = raw
		}
	}

	if opts.AllowExclude && !smallModel && len(p.Exclude) > 0 {
		raw, merr := json.Marshal(p.Exclude)
		if merr != nil {
			return false, merr
		}
		doc["exclude"] = raw
	}
	return smallModel, nil
}
