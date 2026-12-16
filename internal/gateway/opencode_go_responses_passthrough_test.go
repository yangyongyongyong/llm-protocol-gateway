package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// OpenCode Go 的 /responses 对 deepseek 模型同样可用：客户端走 Responses 时
// 网关应直接透传到 /responses，而不是按声明协议转换成 /chat/completions。
func TestOpenCodeGoDeepSeekResponsesPassthrough(t *testing.T) {
	t.Parallel()
	var hits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("upstream path = %s, want /v1/responses passthrough", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"input"`) || strings.Contains(string(body), `"messages"`) {
			t.Errorf("passthrough body is not Responses-shaped: %s", body)
		}
		hits++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":6438,\"input_tokens_details\":{\"cached_tokens\":6400},\"output_tokens\":14,\"opencode\":{\"tokens\":{\"cache_read\":6400,\"cache_write_5m\":7,\"cache_write_1h\":2}}}}}\n\n")
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "opencode-go", Name: "OpenCode Go",
		Protocol: domain.ProtocolOpenAIChat, AuthType: domain.AuthTypeAPIKey,
		BaseURL: upstream.URL + "/v1", APIKeySource: "literal:oc_sk_test",
		ProtocolSupport: []string{"openai_chat", "openai_responses", "claude"},
		Models:          []domain.Model{{ID: "deepseek-v4.1-flash", ProviderID: "opencode-go", Protocol: domain.ProtocolOpenAIChat}},
	}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "opencode-go", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k1", Name: "k1", Key: "sk-gw-oc-passthrough", RouteID: "r1", Enabled: true, StreamEnabled: true}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key}}), monitor.NewStore())
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"deepseek-v4.1-flash","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-gw-oc-passthrough")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if hits != 1 {
		t.Fatalf("upstream hits=%d, want 1", hits)
	}
	if !strings.Contains(rec.Body.String(), `"delta":"ok"`) {
		t.Fatalf("response was not passed through: %s", rec.Body.String())
	}
}
