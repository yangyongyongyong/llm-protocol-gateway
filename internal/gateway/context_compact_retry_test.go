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
