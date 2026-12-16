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
// call produces a plain-text summary for the older turns, and the newest input
// items are replayed verbatim after it (see compactHistoryTail). The caller
// retries the same user turn with that compacted input once.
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
	// The compact call runs against the provider chosen for this attempt, but
	// it must never trigger another compaction and must not appear as a second
	// scheduling attempt in the caller's log/trace. It also asks for JSON
	// explicitly: reusing the streaming client's Accept: text/event-stream made
	// some upstreams (pod/gemini) answer the stream:false summary with SSE,
	// which could not be parsed as a JSON response and silently fell back to
	// replaying the unbounded history on every turn.
	compactR := r.WithContext(withScheduleTraceSuppressed(withContextCompactRetry(r.Context())))
	compactR.Header = r.Header.Clone()
	compactR.Header.Set("Accept", "application/json")
	bufWriter := newBufferedResponseWriter()
	status, usage, upstreamBody, compactDecision, compactModel, err := s.executeProtocolFlowWithFailover(
		bufWriter, compactR, route, decision, model, summaryReq, domain.ProtocolOpenAIResponses, gatewayKeyMatched, matchedKey, false,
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
	// conversation history is replaced. The summary is followed by the newest
	// input items verbatim: in an agent loop those are tool calls and their
	// results, and keeping only a prose summary loses exactly the state the
	// model needs to continue. Deliberately do NOT re-append the "latest user
	// message" here — during an agent loop that message is the instruction that
	// started the task, often many turns ago, and appending it at the end makes
	// the model restart the task (apologize, re-read files, repeat tool calls)
	// on every compaction. The current turn is already in the summary and, when
	// it is genuinely the last item, in the verbatim tail.
	compacted := cloneRequestMap(req)
	compactedInput := []any{map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{map[string]any{
			"type": "input_text",
			"text": "[Compacted conversation history from earlier turns]\n\n" + summary +
				"\n\n[The most recent turns follow verbatim. Continue the in-progress task from that state; do not restart the task, re-ask the user, or repeat completed steps.]",
		}},
	}}
	compactedInput = append(compactedInput, compactHistoryTail(items, s.compactTailByteBudget(req, model, decision.ProviderID))...)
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

// Bounds for the verbatim history tail kept after the summary. The tail is
// what lets an agent continue instead of restarting, so it must be large
// enough for a few tool calls and their results, but it also has to leave the
// summary and the tool schema room inside the model's input budget. The byte
// cap is a hard ceiling; the token-scaled budget below is what normally
// applies.
const (
	compactTailMaxBytes      = 400_000
	compactTailMinBytes      = 32_000
	compactTailFallbackBytes = 64_000
)

// compactTailByteBudget scales the tail to the input budget of the selected
// model. For a 1M-token window this reaches compactTailMaxBytes; for a 128K
// window it stays around a quarter of the usable input, which is what keeps
// the compacted request itself from overflowing a small model.
func (s *Server) compactTailByteBudget(req map[string]any, model string, providerID string) int {
	window, reserve, ok := s.modelContextBudget(providerID, model, req)
	if !ok || window <= 0 {
		return compactTailFallbackBytes
	}
	inputBudget := window - reserve
	if inputBudget <= 0 {
		return compactTailMinBytes
	}
	// A quarter of the input budget, converted at the estimator's ASCII ratio
	// of roughly four bytes per token.
	byteBudget := (inputBudget / 4) * 4
	if byteBudget > compactTailMaxBytes {
		byteBudget = compactTailMaxBytes
	}
	if byteBudget < compactTailMinBytes {
		byteBudget = compactTailMinBytes
	}
	return byteBudget
}

// compactHistoryTail returns the newest input items that fit within byteBudget,
// in their original order. It always keeps at least one item. A kept tool
// result keeps its matching tool call even when that call fell outside the
// budget: after Responses→Chat conversion an orphan tool message is rejected
// by most upstreams. reasoning items are dropped — they carry provider-
// internal state that cannot be replayed after the history was replaced.
func compactHistoryTail(items []any, byteBudget int) []any {
	if len(items) == 0 {
		return nil
	}
	keep := make([]bool, len(items))
	kept, used := 0, 0
	for i := len(items) - 1; i >= 0; i-- {
		if !compactTailItemUseful(items[i]) {
			continue
		}
		size := compactTailItemBytes(items[i])
		if byteBudget > 0 && kept > 0 && used+size > byteBudget {
			break
		}
		keep[i] = true
		kept++
		used += size
	}
	if kept == 0 {
		return nil
	}
	needed := make(map[string]bool, kept)
	for i, item := range items {
		if !keep[i] {
			continue
		}
		entry, ok := item.(map[string]any)
		if !ok || !compactTailOutputType(stringValue(entry["type"])) {
			continue
		}
		if callID := stringValue(entry["call_id"]); callID != "" {
			needed[callID] = true
		}
	}
	for i, item := range items {
		if keep[i] || len(needed) == 0 {
			continue
		}
		entry, ok := item.(map[string]any)
		if !ok || !compactTailCallType(stringValue(entry["type"])) {
			continue
		}
		callID := stringValue(entry["call_id"])
		if needed[callID] {
			keep[i] = true
			delete(needed, callID)
		}
	}
	tail := make([]any, 0, kept)
	for i, item := range items {
		if keep[i] {
			tail = append(tail, item)
		}
	}
	// An interrupted agent turn can end with a call whose result never came.
	// Responses→Chat turns that into an assistant tool_calls message with no
	// following tool message, which several upstreams reject; give it the same
	// synthetic result pairFunctionCallsWithOutputs uses.
	if n := len(tail); n > 0 {
		if entry, ok := tail[n-1].(map[string]any); ok && compactTailCallType(stringValue(entry["type"])) {
			if callID := stringValue(entry["call_id"]); callID != "" {
				tail = append(tail, map[string]any{
					"type":    "function_call_output",
					"call_id": callID,
					"output":  "The turn was interrupted before this call returned. No output is available.",
				})
			}
		}
	}
	return tail
}

func compactTailItemUseful(item any) bool {
	entry, ok := item.(map[string]any)
	if !ok {
		return false
	}
	return stringValue(entry["type"]) != "reasoning"
}

func compactTailItemBytes(item any) int {
	raw, err := json.Marshal(item)
	if err != nil {
		return 0
	}
	return len(raw)
}

func compactTailCallType(kind string) bool {
	switch kind {
	case "function_call", "custom_tool_call", "tool_search_call":
		return true
	}
	return false
}

func compactTailOutputType(kind string) bool {
	switch kind {
	case "function_call_output", "custom_tool_call_output", "tool_search_output":
		return true
	}
	return false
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
