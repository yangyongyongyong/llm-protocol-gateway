package gateway

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// contextPreflightReserve caps the output side of a model window when the
// request does not specify max_output_tokens. A 1M model with a 128K output
// budget leaves 872K for history; reserving the whole window would make every
// normal request look too large.
const contextPreflightMinBudgetDivisor = 4

// preflightContextCompactIfNeeded runs before the first upstream attempt and
// catches a history that is already larger than the selected model's window.
// The post-400 compact path remains as a fallback for tokenizers/estimators
// that undercount, but it cannot help the next turn: the client keeps sending
// its original history unless the gateway compacts before sending it.
func (s *Server) preflightContextCompactIfNeeded(
	r *http.Request,
	req map[string]any,
	clientProtocol domain.Protocol,
	route domain.Route,
	decision domain.RouteDecision,
	matchedKey domain.APIKey,
	gatewayKeyMatched bool,
	model string,
	provider domain.Provider,
) (map[string]any, bool) {
	if !canAutoCompactResponses(r, req, clientProtocol) || !s.requestLikelyExceedsModelContext(req, model, provider.ID) {
		return nil, false
	}
	compacted, ok := s.compactResponsesRequestForRetry(r, req, clientProtocol, route, decision, matchedKey, gatewayKeyMatched, model)
	if !ok {
		return nil, false
	}
	if s.logs != nil {
		s.logs.AddApp("info", "context preflight compacted history", "provider="+provider.ID+" model="+model)
	}
	return compacted, true
}

// requestLikelyExceedsModelContext estimates prompt tokens from the complete
// Responses body and compares them with the model's input budget. It is
// deliberately conservative and scoped to Responses: Chat/Claude histories
// have different shapes and compaction semantics.
func (s *Server) requestLikelyExceedsModelContext(req map[string]any, model string, providerID string) bool {
	window, reserve, ok := s.modelContextBudget(providerID, model, req)
	if !ok {
		return false
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return false
	}
	estimate := quotaPromptEstimate(raw)
	if estimate <= 0 {
		return false
	}
	budget := int64(window - reserve)
	if budget <= 0 {
		return true
	}
	return estimate > budget
}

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
		reserve = resolveModelMaxOutputTokens(model, window)
	}
	// A client-requested output larger than the window must not turn the input
	// budget negative; the upstream will report that shape itself. Keep a small
	// minimum input budget so the preflight does not compress an empty request.
	if reserve <= 0 || reserve >= window {
		reserve = window / contextPreflightMinBudgetDivisor
	}
	if reserve < 0 {
		reserve = 0
	}
	return window, reserve, true
}
