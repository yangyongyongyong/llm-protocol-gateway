package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// A Responses turn whose history is too large is compacted once and replayed
// against the same model, instead of failing the client with a 400.
func TestContextOverflowAutoCompactsAndRetries(t *testing.T) {
	t.Parallel()
	var mainCalls, compactCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		input, _ := json.Marshal(req["input"])
		if strings.Contains(string(input), "Conversation transcript to compact") {
			compactCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "resp_compact", "object": "response", "status": "completed",
				"output": []any{map[string]any{
					"type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "Earlier work: fixed the parser. Current task: finish the test."}},
				}},
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
			})
			return
		}
		if mainCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Your request resulted in more tokens than this model's maximum context length allows. Please reduce the length of the messages or run compaction.","type":"invalid_request_error"}}`)
			return
		}
		if !strings.Contains(string(input), "Compacted conversation history") {
			t.Errorf("replay did not carry the compacted history: %s", input)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp_ok", "object": "response", "status": "completed",
			"output": []any{map[string]any{
				"type": "message", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "done"}},
			}},
			"usage": map[string]any{"input_tokens": 11, "output_tokens": 2},
		})
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "p1", Name: "p1", Protocol: domain.ProtocolOpenAIResponses,
		AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL + "/v1", APIKeySource: "sk-upstream",
		Models: []domain.Model{{ID: "m", Protocol: domain.ProtocolOpenAIResponses, ContextLength: 1_000_000}},
	}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k1", Name: "k1", Key: "sk-gw-context-retry", RouteID: "r1", Enabled: true, StreamEnabled: true}
	server := NewServer(NewRouter(domain.GatewayState{
		Providers: []domain.Provider{provider}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key},
	}), monitor.NewStore())

	reqBody := `{"model":"m","stream":false,"input":[{"type":"message","role":"user","content":"please finish the task"}]}`
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer sk-gw-context-retry")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if mainCalls.Load() != 2 || compactCalls.Load() != 1 {
		t.Fatalf("main=%d compact=%d, want two main attempts and one compact", mainCalls.Load(), compactCalls.Load())
	}
	if !strings.Contains(rec.Body.String(), `"text":"done"`) {
		t.Fatalf("expected the replayed answer, got %s", rec.Body.String())
	}
}

// During an agent loop the newest input item is usually a tool result, not a
// user message. The compacted replay must keep that state and must not append
// an old user instruction at the end: doing so makes the model restart the
// original task every turn ("sorry, I'll change the code now…" forever).
func TestContextOverflowCompactionKeepsAgentTail(t *testing.T) {
	t.Parallel()
	var mainCalls, compactCalls atomic.Int32
	var replayInput atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		input, _ := json.Marshal(req["input"])
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(input), "Conversation transcript to compact") {
			compactCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "resp_compact", "object": "response", "status": "completed",
				"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Earlier: user asked to finish the task; two commands already ran."}}}},
				"usage":  map[string]any{"input_tokens": 10, "output_tokens": 5},
			})
			return
		}
		if mainCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"maximum context length exceeded","type":"invalid_request_error"}}`)
			return
		}
		replayInput.Store(string(input))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp_ok", "object": "response", "status": "completed",
			"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "continuing"}}}},
			"usage":  map[string]any{"input_tokens": 11, "output_tokens": 2},
		})
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "p1", Name: "p1", Protocol: domain.ProtocolOpenAIResponses,
		AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL + "/v1", APIKeySource: "sk-upstream",
		Models: []domain.Model{{ID: "m", Protocol: domain.ProtocolOpenAIResponses, ContextLength: 1_000_000}},
	}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k1", Name: "k1", Key: "sk-gw-context-tail", RouteID: "r1", Enabled: true, StreamEnabled: true}
	server := NewServer(NewRouter(domain.GatewayState{
		Providers: []domain.Provider{provider}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key},
	}), monitor.NewStore())

	reqBody := `{"model":"m","stream":false,"input":[
		{"type":"message","role":"user","content":"old instruction: please finish the task"},
		{"type":"message","role":"assistant","content":"working on it"},
		{"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"file listing"},
		{"type":"function_call","call_id":"c2","name":"exec_command","arguments":"{}"},
		{"type":"function_call_output","call_id":"c2","output":"tests passed"}
	]}`
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer sk-gw-context-tail")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if mainCalls.Load() != 2 || compactCalls.Load() != 1 {
		t.Fatalf("main=%d compact=%d, want two main attempts and one compact", mainCalls.Load(), compactCalls.Load())
	}
	replayed, _ := replayInput.Load().(string)
	var items []any
	if err := json.Unmarshal([]byte(replayed), &items); err != nil || len(items) == 0 {
		t.Fatalf("replay input unreadable: %v %s", err, replayed)
	}
	last, _ := items[len(items)-1].(map[string]any)
	if got := stringValue(last["type"]); got != "function_call_output" {
		t.Fatalf("last replayed item type=%q, want the newest tool result", got)
	}
	if got := stringValue(last["output"]); got != "tests passed" {
		t.Fatalf("last replayed output=%q, want the newest tool result", got)
	}
	// The old user instruction may stay in the verbatim tail, but only once,
	// and never as a duplicate turn after the tool activity.
	if n := strings.Count(replayed, "old instruction"); n != 1 {
		t.Fatalf("old instruction appears %d times, want exactly once in the tail: %s", n, replayed)
	}
	if !strings.Contains(replayed, "do not restart the task") {
		t.Fatalf("replayed summary lacks the continue-instead-of-restart instruction: %s", replayed)
	}
}

// compactHistoryTail keeps the newest items, drops provider-internal reasoning,
// and pulls back a tool call whose output is kept.
func TestCompactHistoryTailPairsNewestToolCall(t *testing.T) {
	t.Parallel()
	items := []any{
		map[string]any{"type": "message", "role": "user", "content": "old instruction"},
		map[string]any{"type": "reasoning", "id": "rs_1"},
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "exec_command", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "result one"},
		map[string]any{"type": "function_call", "call_id": "call_2", "name": "exec_command", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "call_2", "output": "result two"},
	}
	tail := compactHistoryTail(items, 1) // force the budget to keep only the newest output
	if len(tail) != 2 {
		t.Fatalf("tail length=%d, want the newest output plus its call", len(tail))
	}
	first, _ := tail[0].(map[string]any)
	last, _ := tail[1].(map[string]any)
	if stringValue(first["type"]) != "function_call" || stringValue(first["call_id"]) != "call_2" {
		t.Fatalf("tail did not pull back the matching call: %#v", first)
	}
	if stringValue(last["type"]) != "function_call_output" || stringValue(last["call_id"]) != "call_2" {
		t.Fatalf("tail does not end with the newest tool result: %#v", last)
	}
	for _, item := range tail {
		if entry, _ := item.(map[string]any); stringValue(entry["type"]) == "reasoning" {
			t.Fatalf("reasoning item survived compaction: %#v", entry)
		}
	}
}

// A history cut off by an interrupted tool call must not replay a dangling
// assistant tool_calls message after compaction.
func TestCompactHistoryTailClosesInterruptedCall(t *testing.T) {
	t.Parallel()
	items := []any{
		map[string]any{"type": "message", "role": "user", "content": "old instruction"},
		map[string]any{"type": "function_call", "call_id": "call_open", "name": "exec_command", "arguments": "{}"},
	}
	tail := compactHistoryTail(items, 0)
	last, _ := tail[len(tail)-1].(map[string]any)
	if stringValue(last["type"]) != "function_call_output" || stringValue(last["call_id"]) != "call_open" {
		t.Fatalf("interrupted call was left unanswered: %#v", tail)
	}
}

// A compact sub-call that itself overflows must not recurse into another
// compact; it falls back to the normal failover/error path.
func TestContextOverflowCompactionDoesNotRecurse(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"maximum context length exceeded","type":"invalid_request_error"}}`)
	}))
	defer upstream.Close()

	provider := domain.Provider{ID: "p1", Name: "p1", Protocol: domain.ProtocolOpenAIResponses, AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL + "/v1", APIKeySource: "sk-upstream"}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k1", Name: "k1", Key: "sk-gw-context-no-recursion", RouteID: "r1", Enabled: true, StreamEnabled: true}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key}}), monitor.NewStore())
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"m","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-gw-context-no-recursion")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if calls.Load() > 3 {
		t.Fatalf("compaction recursed: %d upstream calls", calls.Load())
	}
}
