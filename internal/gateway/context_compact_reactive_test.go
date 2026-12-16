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

// These cover the reaction-only compaction path: the client history is sent
// untouched until an upstream actually rejects it for being too large.

func TestContextCompactionSummaryRequestsJSON(t *testing.T) {
	t.Parallel()
	var compactCalls, mainCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		input, _ := json.Marshal(req["input"])
		if strings.Contains(string(input), "Conversation transcript to compact") {
			compactCalls.Add(1)
			if got := r.Header.Get("Accept"); got != "application/json" {
				t.Errorf("compaction summary Accept = %q, want application/json", got)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"SSE instead of JSON\"}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "resp_compact", "object": "response", "status": "completed",
				"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Earlier work summarized."}}}},
				"usage":  map[string]any{"input_tokens": 10, "output_tokens": 5},
			})
			return
		}
		mainCalls.Add(1)
		if mainCalls.Load() == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"maximum context length exceeded","type":"invalid_request_error"}}`)
			return
		}
		if !strings.Contains(string(input), "Compacted conversation history") {
			t.Errorf("replay did not carry compacted history: %s", input)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp_ok", "object": "response", "status": "completed",
			"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "done"}}}},
			"usage":  map[string]any{"input_tokens": 11, "output_tokens": 2},
		})
	}))
	defer upstream.Close()

	provider := domain.Provider{ID: "p1", Name: "p1", Protocol: domain.ProtocolOpenAIResponses, AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL + "/v1", APIKeySource: "sk-upstream"}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k1", Name: "k1", Key: "sk-gw-compact-accept", RouteID: "r1", Enabled: true, StreamEnabled: true}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key}}), monitor.NewStore())
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"m","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-gw-compact-accept")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if mainCalls.Load() != 2 || compactCalls.Load() != 1 {
		t.Fatalf("main=%d compact=%d, want one compact + replayed main", mainCalls.Load(), compactCalls.Load())
	}
}

// In provider_index mode the automatic compaction sub-call must stay on the
// row bound by pN instead of re-resolving the chain by model name and landing
// on p1.

func TestProviderIndexCompactionStaysOnBoundRow(t *testing.T) {
	t.Parallel()
	var p1Hits, p3Compact, p3Main atomic.Int32
	p1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p1Hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer p1.Close()
	p3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		input, _ := json.Marshal(req["input"])
		if strings.Contains(string(input), "Conversation transcript to compact") {
			p3Compact.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "resp_compact", "object": "response", "status": "completed",
				"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "summary"}}}},
				"usage":  map[string]any{"input_tokens": 10, "output_tokens": 5},
			})
			return
		}
		if p3Main.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"maximum context length exceeded","type":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp_ok", "object": "response", "status": "completed",
			"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "done"}}}},
			"usage":  map[string]any{"input_tokens": 11, "output_tokens": 2},
		})
	}))
	defer p3.Close()

	makeProvider := func(id, url string) domain.Provider {
		return domain.Provider{ID: id, Name: id, Protocol: domain.ProtocolOpenAIResponses, AuthType: domain.AuthTypeAPIKey, BaseURL: url + "/v1", APIKeySource: "sk-upstream", Models: []domain.Model{{ID: "m", ProviderID: id, Protocol: domain.ProtocolOpenAIResponses, ContextLength: 1_000_000}}}
	}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k1", Name: "k1", Key: "sk-gw-p3-compact", RouteID: "r1", Enabled: true, StreamEnabled: true,
		ScheduleMode: scheduleModeProviderIndex, ModelOverride: "m",
		FallbackProviderIDs: []string{"p1", "p3"}, FallbackModels: []string{"m", "m"}}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{makeProvider("p1", p1.URL), makeProvider("p3", p3.URL)}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key}}), monitor.NewStore())
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"p3[1m]","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-gw-p3-compact")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if p1Hits.Load() != 0 {
		t.Fatalf("p1 was called %d times; p3 binding must keep both summary and replay on row 3", p1Hits.Load())
	}
	if p3Compact.Load() != 1 || p3Main.Load() != 2 {
		t.Fatalf("p3 compact=%d main=%d, want compact=1 main=2", p3Compact.Load(), p3Main.Load())
	}
}
