package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// nativeBindingTestProvider 构造一个同时声明 Responses/Gemini、但默认协议是
// Responses 的自定义 Provider；非 Gemini 名称的模型只能靠显式注册固定入口。
func nativeBindingTestProvider() domain.Provider {
	return domain.Provider{
		ID:              "custom",
		Name:            "custom",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses", "gemini"},
		BaseURL:         "https://relay.example/v1",
		APIKeySource:    "test",
		Models: []domain.Model{{
			ID:             "vendor-alias",
			Protocol:       domain.ProtocolOpenAIResponses,
			NativeProtocol: domain.ProtocolGemini,
			InMenu:         true,
		}},
	}
}

// TestExplicitModelNativeProtocolOverridesNameHeuristic 验证显式绑定优先于
// 模型名规则：vendor-alias 不是 gemini-*，仍必须走 Gemini。
func TestExplicitModelNativeProtocolOverridesNameHeuristic(t *testing.T) {
	t.Parallel()
	provider := nativeBindingTestProvider()
	if got := modelRequiredProtocol(provider, "vendor-alias"); got != domain.ProtocolGemini {
		t.Fatalf("modelRequiredProtocol(vendor-alias) = %q, want gemini", got)
	}
	if !providerSupportsProtocolForModel(provider, domain.ProtocolGemini, "vendor-alias") {
		t.Fatal("explicit Gemini binding must support Gemini")
	}
	if providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIResponses, "vendor-alias") {
		t.Fatal("explicit Gemini binding must not claim Responses support")
	}
	base := domain.RouteDecision{ProviderID: provider.ID, InputProtocol: domain.ProtocolOpenAIResponses, OutputProtocol: domain.ProtocolOpenAIResponses}
	decision := routeDecisionForModel(base, provider, domain.ProtocolOpenAIResponses, "vendor-alias")
	if decision.InputProtocol != domain.ProtocolGemini || decision.Action != "convert" {
		t.Fatalf("decision = %#v, want Responses -> Gemini conversion", decision)
	}
}

// TestProtocolPlanPinnedModelHasNoProtocolFallback 验证显式模型绑定后协议
// 候选只有一条，Gemini 失败不会在同一 Provider 内改走 Responses。
func TestProtocolPlanPinnedModelHasNoProtocolFallback(t *testing.T) {
	t.Parallel()
	provider := nativeBindingTestProvider()
	registry := newModelProtocolRegistry()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": false})
	plan, cooling := registry.protocolPlanForAttempt(provider, "vendor-alias", domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) != 1 {
		t.Fatalf("pinned plan = %#v cooling=%v, want exactly one protocol", plan, cooling)
	}
	if plan[0].protocol != domain.ProtocolGemini || plan[0].source != "model_registration" {
		t.Fatalf("pinned candidate = %#v, want model_registration Gemini", plan[0])
	}
}

// TestAddProviderRejectsUndeclaredModelProtocol 验证模型绑定不能指向 Provider
// 没声明的协议，避免保存一个运行时必 404 的组合。
func TestAddProviderRejectsUndeclaredModelProtocol(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID: "bad", Name: "bad", Protocol: domain.ProtocolOpenAIResponses,
		BaseURL: "https://relay.example/v1", APIKeySource: "test",
		Models: []domain.Model{{ID: "vendor-alias", NativeProtocol: domain.ProtocolGemini}},
	}
	router := NewRouter(domain.GatewayState{})
	if _, err := router.AddProvider(provider); err == nil || !strings.Contains(err.Error(), "does not declare") {
		t.Fatalf("AddProvider error = %v, want undeclared protocol rejection", err)
	}
}

// TestSetProviderModelProtocolHardBindingAndClear 验证模型协议专用 API 可以
// 设置硬绑定、清理回自动，并拒绝未声明的协议。
func TestSetProviderModelProtocolHardBindingAndClear(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID: "custom", Name: "custom", Protocol: domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses", "gemini"},
		BaseURL:         "https://relay.example/v1", APIKeySource: "test",
		Models: []domain.Model{{ID: "vendor-alias", Protocol: domain.ProtocolOpenAIResponses, InMenu: true}},
	}
	router := NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}})
	updated, err := router.SetProviderModelProtocol("custom", "vendor-alias", "gemini")
	if err != nil {
		t.Fatalf("set protocol: %v", err)
	}
	if got := updated.Models[0].NativeProtocol; got != domain.ProtocolGemini {
		t.Fatalf("NativeProtocol = %q, want gemini", got)
	}
	if _, err := router.SetProviderModelProtocol("custom", "vendor-alias", "claude"); err == nil {
		t.Fatal("undeclared Claude protocol was accepted")
	}
	updated, err = router.SetProviderModelProtocol("custom", "vendor-alias", "auto")
	if err != nil {
		t.Fatalf("clear protocol: %v", err)
	}
	if updated.Models[0].NativeProtocol != "" {
		t.Fatalf("NativeProtocol after clear = %q, want empty", updated.Models[0].NativeProtocol)
	}
}

// TestHandleSetProviderModelProtocol 验证模型设置 API 能把硬绑定保存到当前
// Provider 状态并返回脱敏后的 Provider。
func TestHandleSetProviderModelProtocol(t *testing.T) {
	provider := nativeBindingTestProvider()
	provider.Models[0].NativeProtocol = ""
	router := NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}})
	server := NewServer(router, monitor.NewStore())
	req := httptest.NewRequest(http.MethodPost, "/__providers/custom/model-protocol", strings.NewReader(
		`{"model":"vendor-alias","nativeProtocol":"gemini"}`,
	))
	req.SetPathValue("id", "custom")
	rec := httptest.NewRecorder()
	server.handleSetProviderModelProtocol(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	state, _ := router.ProviderByID("custom")
	if state.Models[0].NativeProtocol != domain.ProtocolGemini {
		t.Fatalf("saved NativeProtocol = %q, want gemini", state.Models[0].NativeProtocol)
	}
}

// TestUpdateProviderModelsKeepsAndMergesModelProtocols 验证目录同步同时做到：
// 保留手工设置，以及把脚本模型目录中的 protocol 声明合并到 Provider 支持矩阵。
func TestUpdateProviderModelsKeepsAndMergesModelProtocols(t *testing.T) {
	t.Parallel()
	router := NewRouter(domain.GatewayState{Providers: []domain.Provider{{
		ID: "custom", Name: "custom", Protocol: domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses"}, BaseURL: "https://relay.example/v1", APIKeySource: "test",
		Models: []domain.Model{{ID: "vendor-alias", Protocol: domain.ProtocolOpenAIResponses, NativeProtocol: domain.ProtocolGemini, InMenu: true}},
	}}})
	updated, err := router.UpdateProviderModels("custom", []domain.Model{
		{ID: "vendor-alias"},
		{ID: "second-alias", NativeProtocol: domain.ProtocolGemini},
	}, "healthy")
	if err != nil {
		t.Fatalf("UpdateProviderModels: %v", err)
	}
	if updated.Models[0].NativeProtocol != domain.ProtocolGemini || updated.Models[1].NativeProtocol != domain.ProtocolGemini {
		t.Fatalf("model protocols = %#v", updated.Models)
	}
	if !providerDeclaresProtocol(updated, domain.ProtocolGemini) {
		t.Fatalf("ProtocolSupport = %#v, want gemini merged from model catalog", updated.ProtocolSupport)
	}
}

// TestParseModelsResponseReadsPerModelProtocol 验证 /v1/models 的 protocol 字段
// 会变成模型级 NativeProtocol，而不是被 provider 默认值覆盖。
func TestParseModelsResponseReadsPerModelProtocol(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID: "custom", Protocol: domain.ProtocolOpenAIResponses,
		ProviderScript: &domain.ProviderScript{Entrypoint: "adapter.py", Source: "print('ok')"},
	}
	body := []byte(`{"data":[
		{"id":"vendor-alias","protocol":"gemini","context_length":1000000},
		{"id":"gpt-alias","nativeProtocol":"openai_responses","context_length":400000},
		{"id":"chat-alias","native_protocol":"chat","context_length":128000}
	]}`)
	models, err := parseModelsResponse(body, provider)
	if err != nil {
		t.Fatalf("parseModelsResponse: %v", err)
	}
	if models[0].NativeProtocol != domain.ProtocolGemini || models[1].NativeProtocol != domain.ProtocolOpenAIResponses || models[2].NativeProtocol != domain.ProtocolOpenAIChat {
		t.Fatalf("parsed native protocols = %#v", models)
	}
}

// TestResponsesToExplicitGeminiModelUsesNativeEndpoint 跑完整 HTTP 路由：
// Responses 客户端请求非 gemini-* 名称，但模型显式绑定 Gemini，Provider 必须
// 收到 Gemini 原生路径。
func TestResponsesToExplicitGeminiModelUsesNativeEndpoint(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if !strings.Contains(r.URL.Path, ":generateContent") {
			http.Error(w, "wrong protocol endpoint", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"alias-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1}}`))
	}))
	t.Cleanup(upstream.Close)

	provider := nativeBindingTestProvider()
	provider.BaseURL = upstream.URL
	route := domain.Route{ID: "r-alias", Name: "r-alias", ProviderID: provider.ID, OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	router := NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}})
	key, err := router.AddAPIKey(domain.APIKey{ID: "k1", Name: "k1", Key: "sk-alias", RouteID: route.ID, Enabled: true, StreamEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(router, monitor.NewStore())
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(
		`{"model":"vendor-alias","stream":false,"input":"hi"}`,
	))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key.Key)
	rec := httptest.NewRecorder()
	server.handleOpenAIResponses(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.HasSuffix(gotPath, "/models/vendor-alias:generateContent") {
		t.Fatalf("upstream path = %q, want Gemini generateContent for alias", gotPath)
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response["output_text"] != "alias-ok" {
		t.Fatalf("responses body = %s err=%v", rec.Body.String(), err)
	}
}

// TestExplicitGeminiModelDoesNotFallbackToResponses 验证 Gemini 返回协议错误时
// 同 Provider 的 Responses 入口即使存在也不会被偷偷尝试。
func TestExplicitGeminiModelDoesNotFallbackToResponses(t *testing.T) {
	geminiCalls, responsesCalls := 0, 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, ":generateContent") {
			geminiCalls++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid functionDeclarations schema","status":400}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/responses") {
			responsesCalls++
			_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","output":[],"output_text":"fallback"}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)

	provider := nativeBindingTestProvider()
	provider.BaseURL = upstream.URL + "/v1"
	route := domain.Route{ID: "r-strict", Name: "r-strict", ProviderID: provider.ID, OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	router := NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}})
	key, err := router.AddAPIKey(domain.APIKey{ID: "k1", Name: "k1", Key: "sk-strict", RouteID: route.ID, Enabled: true, StreamEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(router, monitor.NewStore())
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(
		`{"model":"vendor-alias","stream":false,"input":"hi"}`,
	))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key.Key)
	rec := httptest.NewRecorder()
	server.handleOpenAIResponses(rec, req)
	if rec.Code < http.StatusBadRequest {
		t.Fatalf("status = %d, want Gemini protocol error", rec.Code)
	}
	if geminiCalls != 1 || responsesCalls != 0 {
		t.Fatalf("calls gemini=%d responses=%d, want 1/0", geminiCalls, responsesCalls)
	}
}
