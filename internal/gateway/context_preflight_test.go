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

// A history that is already too large must be compacted before the first
// upstream call. Waiting for the upstream 400 only fixes this turn; the client
// sends the same oversized history again on the next turn.
func TestContextPreflightCompactsBeforeUpstream(t *testing.T) {
	t.Parallel()
	var mainCalls, compactCalls atomic.Int32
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
				"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Earlier work summary. Current task preserved."}}}},
				"usage":  map[string]any{"input_tokens": 10, "output_tokens": 5},
			})
			return
		}
		mainCalls.Add(1)
		if !strings.Contains(string(input), "Compacted conversation history") {
			t.Errorf("main call did not carry compacted history")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp_ok", "object": "response", "status": "completed",
			"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "done"}}}},
			"usage":  map[string]any{"input_tokens": 11, "output_tokens": 2},
		})
	}))
	defer upstream.Close()

	provider := domain.Provider{ID: "p1", Name: "p1", Protocol: domain.ProtocolOpenAIResponses, AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL + "/v1", APIKeySource: "sk-upstream", Models: []domain.Model{{ID: "m", ProviderID: "p1", Protocol: domain.ProtocolOpenAIResponses, ContextLength: 100}}}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k1", Name: "k1", Key: "sk-gw-preflight", RouteID: "r1", Enabled: true, StreamEnabled: true}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key}}), monitor.NewStore())
	// Put a long but structurally valid message in the history.
	body := `{"model":"m","stream":false,"input":[{"type":"message","role":"user","content":"` + strings.Repeat("long context ", 200) + `"}]}`
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-gw-preflight")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if mainCalls.Load() != 1 || compactCalls.Load() != 1 {
		t.Fatalf("main=%d compact=%d, want preflight compact before one main call", mainCalls.Load(), compactCalls.Load())
	}
}
