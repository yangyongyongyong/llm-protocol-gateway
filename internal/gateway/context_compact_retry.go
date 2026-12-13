package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// contextCompactRetryContextKey prevents an automatic compact-and-replay from
// nesting: the compact sub-call itself can also hit a context refusal, and
// compacting that would recurse forever.
type contextCompactRetryContextKey struct{}

// compactResponsesRequestForRetry turns a Responses request whose history no
// longer fits the selected model into one that does: an internal summarization
// call produces a plain-text summary, which replaces the original input. The
// caller retries the same user turn with that compacted input once.
//
// This is deliberately Responses-only. Chat/Claude histories have different
// tool schemas and role rules; changing their shape silently is more dangerous
// than asking the client to compact. Codex, the client that hits this most,
// uses Responses.
func (s *Server) compactResponsesRequestForRetry(
	r *http.Request,
	req map[string]any,
	clientProtocol domain.Protocol,
	route domain.Route,
	decision domain.RouteDecision,
	matchedKey domain.APIKey,
	gatewayKeyMatched bool,
	model string,
) (map[string]any, bool) {
	if r == nil || req == nil || clientProtocol != domain.ProtocolOpenAIResponses {
		return nil, false
	}
	if already, _ := r.Context().Value(contextCompactRetryContextKey{}).(bool); already {
		return nil, false
	}
	items, _ := req["input"].([]any)
	if len(items) == 0 {
		return nil, false
	}

	summaryReq := map[string]any{
		"model": model,
		"input": []any{map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{map[string]any{
				"type": "input_text",
				"text": "Conversation transcript to compact:\n\n" + flattenInputToTranscript(items),
			}},
		}},
		"instructions": compactionSystemInstructions,
		"stream":       false,
	}
	// The compact call runs the same provider chain through the normal
	// conversion/failover path, but it must never trigger another compaction.
	compactR := r.WithContext(withContextCompactRetry(r.Context()))
	bufWriter := newBufferedResponseWriter()
	status, usage, upstreamBody, compactDecision, compactModel, err := s.executeProtocolFlowWithFailover(
		bufWriter, compactR, route, decision, model, summaryReq, domain.ProtocolOpenAIResponses, gatewayKeyMatched, matchedKey, gatewayKeyMatched,
	)
	if err != nil || status >= http.StatusBadRequest {
		if s.logs != nil {
			message := "automatic context compaction failed"
			if err != nil {
				message += ": " + truncateReason(err.Error())
			} else {
				message += ": " + summarizeUpstreamHTTPError(status, upstreamBody)
			}
			s.logs.AddApp("warn", "context compact retry skipped", message)
		}
		return nil, false
	}
	var payload map[string]any
	if json.Unmarshal(upstreamBody, &payload) != nil {
		return nil, false
	}
	summary := strings.TrimSpace(responsesOutputText(payload["output"]))
	if summary == "" {
		summary = strings.TrimSpace(stringValue(payload["output_text"]))
	}
	if summary == "" {
		summary = responsesOutputTextFromChat(payload)
	}
	if summary == "" {
		return nil, false
	}
	// Preserve the original request's generation controls and tools; only the
	// conversation history is replaced. The current user turn is part of the
	// summary, so keeping the original final message would duplicate it.
	compacted := cloneRequestMap(req)
	compactedInput := []any{map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{map[string]any{
			"type": "input_text",
			"text": "[Compacted conversation history from earlier turns]\n\n" + summary,
		}},
	}}
	if latest := latestResponsesUserText(items); latest != "" {
		compactedInput = append(compactedInput, map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": latest}},
		})
	}
	compacted["input"] = compactedInput
	compacted["model"] = model
	if compactDecision.ProviderID != "" {
		s.noteProviderUsage(compactDecision.ProviderID, usage)
	}
	s.logs.AddApp("info", "context window exceeded; compacted history for retry", "model="+compactModel)
	return compacted, true
}

// canAutoCompactResponses is true only when the request has a Responses input
// history and has not already been compacted once for this turn.
func canAutoCompactResponses(r *http.Request, req map[string]any, clientProtocol domain.Protocol) bool {
	if r == nil || req == nil || clientProtocol != domain.ProtocolOpenAIResponses {
		return false
	}
	if already, _ := r.Context().Value(contextCompactRetryContextKey{}).(bool); already {
		return false
	}
	items, _ := req["input"].([]any)
	return len(items) > 0
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func withContextCompactRetry(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, contextCompactRetryContextKey{}, true)
}

// latestResponsesUserText keeps the current user instruction exact even though
// it is also represented in the summary. Tool-only turns return ""; their
// current state is already in the summary's newest tool result.
func latestResponsesUserText(items []any) string {
	for i := len(items) - 1; i >= 0; i-- {
		item, ok := items[i].(map[string]any)
		if !ok || stringValue(item["type"]) != "message" || stringValue(item["role"]) != "user" {
			continue
		}
		if text := strings.TrimSpace(responsesContentToString(item["content"])); text != "" {
			return text
		}
	}
	return ""
}

// responsesOutputTextFromChat is a small fallback for a summarizer upstream that
// answers in Chat shape despite the Responses request. The normal conversion
// should already return Responses, but a refusal/fallback path can hand back
// the raw body, and losing a usable summary is worse than accepting it.
func responsesOutputTextFromChat(payload map[string]any) string {
	choices, _ := payload["choices"].([]any)
	if len(choices) == 0 {
		return ""
	}
	choice, _ := choices[0].(map[string]any)
	message, _ := choice["message"].(map[string]any)
	if message == nil {
		return ""
	}
	return strings.TrimSpace(responsesContentToString(message["content"]))
}
