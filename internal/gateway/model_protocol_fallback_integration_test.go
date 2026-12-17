package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

const modelProtocolFallbackResponsesBody = `{"id":"resp_ok","object":"response","created_at":1,"status":"completed","model":"gemini-4-hydrogen","output":[{"id":"msg_ok","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

// TestModelProtocolFallbackLearnsStableInterface 验证 Gemini 原生接口失败时
// 同一 Provider 会尝试 Responses，并把成功的 Responses 作为后续稳定接口。
func TestModelProtocolFallbackLearnsStableInterface(t *testing.T) {
	t.Parallel()
	var geminiHits, responsesHits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models/gemini-4-hydrogen:generateContent"):
			atomic.AddInt32(&geminiHits, 1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Gemini endpoint missing"}}`))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			atomic.AddInt32(&responsesHits, 1)
			_, _ = w.Write([]byte(modelProtocolFallbackResponsesBody))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"unexpected path"}}`))
		}
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "multi", Name: "multi", Protocol: domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses", "gemini", "openai_chat"},
		BaseURL:         upstream.URL, AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:test",
		Models:       []domain.Model{{ID: "gemini-4-hydrogen", Protocol: domain.ProtocolGemini, ProviderID: "multi"}},
		DefaultModel: "gemini-4-hydrogen",
	}
	route := domain.Route{ID: "route", Name: "route", ProviderID: provider.ID, OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}}), monitor.NewStore())
	key := domain.APIKey{ID: "key", RouteID: route.ID}
	body := map[string]any{"model": "gemini-4-hydrogen", "input": "hi", "stream": false}

	run := func() (int, []byte, domain.RouteDecision, error) {
		request := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil)
		recorder := httptest.NewRecorder()
		status, _, responseBody, decision, _, err := server.executeProtocolFlowWithFailover(
			recorder, request, route, domain.RouteDecision{RouteID: route.ID, ProviderID: provider.ID},
			"gemini-4-hydrogen", body, domain.ProtocolOpenAIResponses, true, key, true,
		)
		return status, responseBody, decision, err
	}

	status, responseBody, decision, err := run()
	if err != nil || status != http.StatusOK {
		t.Fatalf("first request status=%d err=%v body=%s", status, err, responseBody)
	}
	if decision.InputProtocol != domain.ProtocolOpenAIResponses {
		t.Fatalf("first final protocol = %q, want Responses fallback", decision.InputProtocol)
	}
	if atomic.LoadInt32(&geminiHits) != 1 || atomic.LoadInt32(&responsesHits) != 1 {
		t.Fatalf("first hits gemini=%d responses=%d, want native failure then Responses success", geminiHits, responsesHits)
	}

	status, responseBody, decision, err = run()
	if err != nil || status != http.StatusOK {
		t.Fatalf("second request status=%d err=%v body=%s", status, err, responseBody)
	}
	if decision.InputProtocol != domain.ProtocolOpenAIResponses || decision.Action != "pass_through" {
		t.Fatalf("second decision = %#v, want stable Responses pass-through", decision)
	}
	if atomic.LoadInt32(&geminiHits) != 1 || atomic.LoadInt32(&responsesHits) != 2 {
		t.Fatalf("second hits gemini=%d responses=%d, want learned Responses only", geminiHits, responsesHits)
	}
}

// TestModelProtocolHealthRemembersOrdinaryModelFallback 验证普通模型（非
// Gemini/GPT）同样会记住直通失败：第一次 Responses 因 tools 参数契约返 400，
// 回退 Chat 成功后，第二次请求不再先撞 Responses。
func TestModelProtocolHealthRemembersOrdinaryModelFallback(t *testing.T) {
	t.Parallel()
	var responsesHits, chatHits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/responses"):
			atomic.AddInt32(&responsesHits, 1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"The provider rejected this request (type: invalid_request_error, param: tools).","type":"invalid_request_error"}}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			atomic.AddInt32(&chatHits, 1)
			_, _ = w.Write([]byte(`{"id":"chatcmpl-ok","object":"chat.completion","created":1,"model":"deepseek/deepseek-v4.1-flash","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"unexpected path"}}`))
		}
	}))
	defer upstream.Close()

	const model = "deepseek/deepseek-v4.1-flash"
	provider := domain.Provider{
		ID: "command-code-test", Name: "command-code-test",
		Protocol:        domain.ProtocolOpenAIChat,
		ProtocolSupport: []string{"openai_chat", "openai_responses", "claude"},
		BaseURL:         upstream.URL, AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:test",
		Models:       []domain.Model{{ID: model, ProviderID: "command-code-test", Protocol: domain.ProtocolOpenAIChat}},
		DefaultModel: model,
	}
	route := domain.Route{ID: "route-ordinary", Name: "route-ordinary", ProviderID: provider.ID, OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}}), monitor.NewStore())
	key := domain.APIKey{ID: "key-ordinary", RouteID: route.ID}
	body := map[string]any{"model": model, "input": "hi", "stream": false}

	run := func() (int, []byte, domain.RouteDecision, error) {
		request := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil)
		recorder := httptest.NewRecorder()
		status, _, responseBody, decision, _, err := server.executeProtocolFlowWithFailover(
			recorder, request, route, domain.RouteDecision{RouteID: route.ID, ProviderID: provider.ID},
			model, cloneRequestMap(body), domain.ProtocolOpenAIResponses, true, key, true,
		)
		return status, responseBody, decision, err
	}

	status, responseBody, decision, err := run()
	if err != nil || status != http.StatusOK {
		t.Fatalf("first request status=%d err=%v body=%s", status, err, responseBody)
	}
	if decision.InputProtocol != domain.ProtocolOpenAIChat || decision.Action != "convert" {
		t.Fatalf("first decision = %#v, want Responses -> Chat conversion fallback", decision)
	}
	if atomic.LoadInt32(&responsesHits) != 1 || atomic.LoadInt32(&chatHits) != 1 {
		t.Fatalf("first hits responses=%d chat=%d, want one failure then Chat success", responsesHits, chatHits)
	}

	status, responseBody, decision, err = run()
	if err != nil || status != http.StatusOK {
		t.Fatalf("second request status=%d err=%v body=%s", status, err, responseBody)
	}
	if decision.InputProtocol != domain.ProtocolOpenAIChat || decision.Action != "convert" {
		t.Fatalf("second decision = %#v, want learned Chat conversion", decision)
	}
	if atomic.LoadInt32(&responsesHits) != 1 || atomic.LoadInt32(&chatHits) != 2 {
		t.Fatalf("second hits responses=%d chat=%d, want no Responses retry after learned failure", responsesHits, chatHits)
	}
}

// TestModelProtocolAuthFailureDoesNotSwitchProtocol 验证 401 不会被误判为
// 协议问题，也不会把请求从 Gemini 端点改发到 Responses 端点。
func TestModelProtocolAuthFailureDoesNotSwitchProtocol(t *testing.T) {
	t.Parallel()
	var geminiHits, responsesHits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models/gemini-4-hydrogen:generateContent"):
			atomic.AddInt32(&geminiHits, 1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad api key"}}`))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			atomic.AddInt32(&responsesHits, 1)
			_, _ = w.Write([]byte(modelProtocolFallbackResponsesBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "multi-auth", Name: "multi-auth", Protocol: domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses", "gemini", "openai_chat"},
		BaseURL:         upstream.URL, AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:test",
		Models: []domain.Model{{ID: "gemini-4-hydrogen", Protocol: domain.ProtocolGemini, ProviderID: "multi-auth"}},
	}
	route := domain.Route{ID: "route-auth", Name: "route-auth", ProviderID: provider.ID, OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}}), monitor.NewStore())
	key := domain.APIKey{ID: "key-auth", RouteID: route.ID}
	request := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil)
	recorder := httptest.NewRecorder()
	body := map[string]any{"model": "gemini-4-hydrogen", "input": "hi", "stream": false}
	status, _, responseBody, _, _, err := server.executeProtocolFlowWithFailover(
		recorder, request, route, domain.RouteDecision{RouteID: route.ID, ProviderID: provider.ID},
		"gemini-4-hydrogen", body, domain.ProtocolOpenAIResponses, true, key, true,
	)
	if err == nil || status != http.StatusUnauthorized {
		t.Fatalf("auth request status=%d err=%v body=%s", status, err, responseBody)
	}
	if atomic.LoadInt32(&geminiHits) != 1 || atomic.LoadInt32(&responsesHits) != 0 {
		t.Fatalf("auth hits gemini=%d responses=%d, want no protocol switch", geminiHits, responsesHits)
	}
}

// TestModelProtocolStatePersistsInSettings 验证稳定接口通过 settings 持久化，
// 事件载荷不包含 API Key 或客户端正文。
func TestModelProtocolStatePersistsInSettings(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": false})
	store := &memoryProtocolStore{values: map[string]string{}}
	registry := newModelProtocolRegistry()
	registry.attachStore(store)
	registry.recordProtocolSuccess(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIResponses, capability, "session")
	raw := store.values[modelProtocolStateSettingKey]
	if strings.Contains(raw, "test-api-key") || strings.Contains(raw, `"input"`) {
		t.Fatalf("protocol state unexpectedly contains request secrets: %s", raw)
	}
	var payload persistedModelProtocolState
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("persisted protocol state invalid: %v", err)
	}
}

// TestModelProtocolFallbackDoesNotLeakForcedProtocolToNextProvider 验证同 Provider
// 的第二次协议尝试失败后，切到链上下一家 Provider 时不会误带上一次的强制协议。
func TestModelProtocolFallbackDoesNotLeakForcedProtocolToNextProvider(t *testing.T) {
	t.Parallel()
	var primaryGemini, primaryResponses, backupChat, backupWrong int32
	primaryUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models/gemini-4-hydrogen:generateContent"):
			atomic.AddInt32(&primaryGemini, 1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Gemini endpoint missing"}}`))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			atomic.AddInt32(&primaryResponses, 1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"unexpected primary path"}}`))
		}
	}))
	defer primaryUpstream.Close()

	backupUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			atomic.AddInt32(&backupChat, 1)
			_, _ = w.Write([]byte(`{"id":"chatcmpl-ok","object":"chat.completion","created":1,"model":"deepseek-v3","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
			return
		}
		atomic.AddInt32(&backupWrong, 1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"forced protocol leaked into backup provider"}}`))
	}))
	defer backupUpstream.Close()

	primary := domain.Provider{
		ID: "primary", Name: "primary", Protocol: domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses", "gemini"},
		BaseURL:         primaryUpstream.URL, AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:test",
		Models:       []domain.Model{{ID: "gemini-4-hydrogen", Protocol: domain.ProtocolGemini, ProviderID: "primary"}},
		DefaultModel: "gemini-4-hydrogen",
	}
	backup := domain.Provider{
		ID: "backup", Name: "backup", Protocol: domain.ProtocolOpenAIChat,
		ProtocolSupport: []string{"openai_chat"},
		BaseURL:         backupUpstream.URL, AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:test",
		Models:       []domain.Model{{ID: "deepseek-v3", Protocol: domain.ProtocolOpenAIChat, ProviderID: "backup"}},
		DefaultModel: "deepseek-v3",
	}
	route := domain.Route{ID: "route", Name: "route", ProviderID: primary.ID, OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}
	key := domain.APIKey{ID: "key", RouteID: route.ID, FallbackProviderIDs: []string{backup.ID}}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{primary, backup}, Routes: []domain.Route{route}}), monitor.NewStore())
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	recorder := httptest.NewRecorder()
	body := map[string]any{"model": "gemini-4-hydrogen", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "stream": false}
	status, _, responseBody, _, finalModel, err := server.executeProtocolFlowWithFailover(
		recorder, request, route, domain.RouteDecision{RouteID: route.ID, ProviderID: primary.ID},
		"gemini-4-hydrogen", body, domain.ProtocolOpenAIChat, true, key, true,
	)
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", status, err, responseBody)
	}
	if finalModel != "deepseek-v3" {
		t.Fatalf("final model = %q, want backup default deepseek-v3", finalModel)
	}
	if atomic.LoadInt32(&primaryGemini) != 1 || atomic.LoadInt32(&primaryResponses) != 1 {
		t.Fatalf("primary hits gemini=%d responses=%d, want one protocol attempt each", primaryGemini, primaryResponses)
	}
	if atomic.LoadInt32(&backupChat) != 1 || atomic.LoadInt32(&backupWrong) != 0 {
		t.Fatalf("backup hits chat=%d wrong=%d, want chat only without leaked protocol", backupChat, backupWrong)
	}
}
