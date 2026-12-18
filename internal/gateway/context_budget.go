package gateway

import (
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// contextOutputReserveDivisor caps the output side of a model window when the
// request does not specify max_output_tokens. A 1M model with a 128K output
// budget leaves 872K for history; reserving the whole window would make every
// normal request look too large.
const contextOutputReserveDivisor = 4

// modelContextBudget returns the usable input budget after reserving room for
// the response. The exact model row is preferred; a provider whose model list
// has not been fetched falls back to the same known-family/default resolver
// used by the Models API.
func (s *Server) modelContextBudget(providerID, model string, req map[string]any) (int, int, bool) {
	model = strings.TrimSpace(model)
	providerID = strings.TrimSpace(providerID)
	window := 0
	var selected domain.Model
	if s != nil && s.router != nil {
		for _, candidate := range s.router.State().Models {
			if candidate.ProviderID == providerID && strings.EqualFold(candidate.ID, model) {
				selected = candidate
				break
			}
		}
	}
	if selected.ID != "" {
		window = modelWindow(selected)
	} else if s != nil && s.router != nil {
		window = resolveModelContextLength(model, 0)
	}
	if window <= 0 {
		return 0, 0, false
	}
	reserve := 0
	if raw, ok := req["max_output_tokens"]; ok {
		if n, ok := intFromAny(raw); ok && n > 0 {
			reserve = n
		}
	}
	if reserve <= 0 {
		if selected.ID != "" {
			reserve = modelMaxOutputTokens(selected)
		} else {
			reserve = resolveModelMaxOutputTokens(model, window)
		}
	}
	// A client-requested output larger than the window must not turn the input
	// budget negative; the upstream will report that shape itself. Keep a small
	// minimum input budget so compaction never sees a negative budget.
	if reserve <= 0 || reserve >= window {
		reserve = window / contextOutputReserveDivisor
	}
	if reserve < 0 {
		reserve = 0
	}
	return window, reserve, true
}
