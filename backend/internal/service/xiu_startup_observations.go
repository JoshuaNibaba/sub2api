package service

import (
	"context"
	"fmt"
	"sync"
)

// Startup-local observations never contain response bodies, tokens, URLs or IDs.
type xiuStartupStepObservation struct {
	Success          bool
	DurationMs       int64
	Status           int
	Attempts         int
	RetriedAfter401  bool
	RequestIDPresent bool
	BodyBytes        int
	URLCount         int
}
type xiuStartupObservations struct {
	mu    sync.Mutex
	steps map[string]xiuStartupStepObservation
}
type xiuStartupObservationKey struct{}

func xiuStartupObserver(ctx context.Context) *xiuStartupObservations {
	o, _ := ctx.Value(xiuStartupObservationKey{}).(*xiuStartupObservations)
	return o
}
func (o *xiuStartupObservations) retried(label string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	e := o.steps[label]
	e.RetriedAfter401 = true
	o.steps[label] = e
}
func (o *xiuStartupObservations) record(label string, next xiuStartupStepObservation) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	prev, exists := o.steps[label]
	next.RetriedAfter401 = next.RetriedAfter401 || prev.RetriedAfter401
	if next.RetriedAfter401 {
		next.Attempts = 2
	} else {
		next.Attempts = 1
	}
	if exists && prev.Attempts > 0 {
		// Paginated registry calls describe a single startup fetch event.
		next.Success = next.Success && prev.Success
		next.DurationMs += prev.DurationMs
		next.BodyBytes += prev.BodyBytes
		next.URLCount += prev.URLCount
	}
	o.steps[label] = next
}
func (o *xiuStartupObservations) snapshot() map[string]xiuStartupStepObservation {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	copy := make(map[string]xiuStartupStepObservation, len(o.steps))
	for k, v := range o.steps {
		copy[k] = v
	}
	return copy
}
func xiuApplyStartupFacts(name string, props map[string]any, steps map[string]xiuStartupStepObservation) {
	label := ""
	switch name {
	case "tengu_remote_settings_fetch":
		label = "/api/claude_code/settings"
	case "tengu_policy_limits_fetch":
		label = "/api/claude_code/policy_limits"
	case "tengu_mcp_registry_fetch":
		label = "/mcp-registry"
	case "tengu_managed_config_ready":
		for _, entry := range []struct{ prefix, path string }{{"policy", "/api/claude_code/policy_limits"}, {"settings", "/api/claude_code/settings"}} {
			if fact, ok := steps[entry.path]; ok && !fact.Success {
				for _, suffix := range []string{"live_verdict", "would_fail_closed"} {
					key := entry.prefix + "_" + suffix
					if _, exists := props[key]; exists {
						props[key] = false
					}
				}
				if _, exists := props[entry.prefix+"_load_state"]; exists {
					props[entry.prefix+"_load_state"] = "failed"
				}
			}
		}
		return
	default:
		return
	}
	fact, ok := steps[label]
	if !ok {
		return
	}
	reason := "ok"
	kind := "body"
	if !fact.Success {
		reason = "network_error"
		kind = "error"
		if fact.Status > 0 {
			reason = fmt.Sprintf("http_%d", fact.Status)
		}
	} else if fact.BodyBytes == 0 {
		kind = "empty"
	}
	values := map[string]any{"success": fact.Success, "duration_ms": fact.DurationMs, "durationMs": fact.DurationMs,
		"attempts": fact.Attempts, "retried_after_401": fact.RetriedAfter401, "request_id_present": fact.RequestIDPresent,
		"outcome_reason": reason, "response_kind": kind, "url_count": fact.URLCount}
	for key, v := range values {
		if _, exists := props[key]; exists {
			props[key] = v
		}
	}
}
