package gateway

import (
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// modelNativeProtocolTestProvider 构造一个同时支持 Responses 与 Gemini 自定义
// Provider 的测试实例，用于固定按型号选择原生上游协议的规则。
func modelNativeProtocolTestProvider() domain.Provider {
	return domain.Provider{
		ID:              "pod",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses", "gemini"},
		DefaultModel:    "gemini-4-hydrogen",
	}
}

// TestModelRequiredProtocolChoosesNativeFamily 验证 Gemini 与 GPT/o 系列型号
// 在 Provider 明确支持对应协议后，会锁定各自的原生协议。
func TestModelRequiredProtocolChoosesNativeFamily(t *testing.T) {
	t.Parallel()
	provider := modelNativeProtocolTestProvider()
	cases := []struct {
		model string
		want  domain.Protocol
	}{
		{"gemini-4-hydrogen", domain.ProtocolGemini},
		{"models/gemini-3-flash", domain.ProtocolGemini},
		{"google/gemini-3.5-flash", domain.ProtocolGemini},
		{"gpt-6-astra", domain.ProtocolOpenAIResponses},
		{"starsg.gpt-6.1-sol", domain.ProtocolOpenAIResponses},
		{"o3-mini", domain.ProtocolOpenAIResponses},
		{"deepseek-v4.1-flash", ""},
		{"", domain.ProtocolGemini},
	}
	for _, tc := range cases {
		if got := modelRequiredProtocol(provider, tc.model); got != tc.want {
			t.Fatalf("modelRequiredProtocol(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
}

// TestModelRequiredProtocolRespectsProviderCapabilities 验证 Provider 没有声明
// 某条原生协议时，不会仅凭模型名强行改写协议。
func TestModelRequiredProtocolRespectsProviderCapabilities(t *testing.T) {
	t.Parallel()
	chatOnly := domain.Provider{
		ID:              "chat-only",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolOpenAIChat,
		ProtocolSupport: []string{"openai_chat"},
	}
	if got := modelRequiredProtocol(chatOnly, "gemini-4-hydrogen"); got != "" {
		t.Fatalf("Gemini model on chat-only provider = %q, want empty", got)
	}
	if got := modelRequiredProtocol(chatOnly, "gpt-6-astra"); got != "" {
		t.Fatalf("GPT model on chat-only provider = %q, want empty", got)
	}
	geminiOnly := domain.Provider{
		ID:              "gemini-only",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolGemini,
		ProtocolSupport: []string{"gemini"},
	}
	if got := modelRequiredProtocol(geminiOnly, "gpt-6-astra"); got != "" {
		t.Fatalf("GPT model on Gemini-only provider = %q, want empty", got)
	}
}

// TestRouteDecisionForNativeModelFamilies 验证客户端协议与模型原生协议不同时
// 网关选择转换；相同时走原生透传。
func TestRouteDecisionForNativeModelFamilies(t *testing.T) {
	t.Parallel()
	provider := modelNativeProtocolTestProvider()
	base := domain.RouteDecision{
		ProviderID:     provider.ID,
		InputProtocol:  domain.ProtocolOpenAIResponses,
		OutputProtocol: domain.ProtocolOpenAIResponses,
		Action:         "pass_through",
	}

	geminiFromResponses := routeDecisionForModel(base, provider, domain.ProtocolOpenAIResponses, "gemini-4-hydrogen")
	if geminiFromResponses.InputProtocol != domain.ProtocolGemini || geminiFromResponses.Action != "convert" {
		t.Fatalf("Gemini from Responses decision = %#v, want Gemini conversion", geminiFromResponses)
	}
	geminiFromGemini := routeDecisionForModel(base, provider, domain.ProtocolGemini, "gemini-4-hydrogen")
	if geminiFromGemini.InputProtocol != domain.ProtocolGemini || geminiFromGemini.Action != "pass_through" {
		t.Fatalf("Gemini from Gemini decision = %#v, want Gemini pass-through", geminiFromGemini)
	}
	gptFromChat := routeDecisionForModel(base, provider, domain.ProtocolOpenAIChat, "gpt-6-astra")
	if gptFromChat.InputProtocol != domain.ProtocolOpenAIResponses || gptFromChat.Action != "convert" {
		t.Fatalf("GPT from Chat decision = %#v, want Responses conversion", gptFromChat)
	}
	gptFromResponses := routeDecisionForModel(base, provider, domain.ProtocolOpenAIResponses, "starsg.gpt-6.1-sol")
	if gptFromResponses.InputProtocol != domain.ProtocolOpenAIResponses || gptFromResponses.Action != "pass_through" {
		t.Fatalf("GPT from Responses decision = %#v, want Responses pass-through", gptFromResponses)
	}
}

// TestNativeProtocolBypassRespectsModelFamily 验证型号锁定的原生协议优先于
// “客户端支持就直接透传”的旧优化，避免 Gemini 型号被发到 Responses 端点。
func TestNativeProtocolBypassRespectsModelFamily(t *testing.T) {
	t.Parallel()
	provider := modelNativeProtocolTestProvider()

	if protocol, ok := nativeProtocolForProviderForModel(provider, domain.ProtocolOpenAIResponses, "gemini-4-hydrogen"); ok || protocol != "" {
		t.Fatalf("Gemini model native bypass = %q/%v, want disabled", protocol, ok)
	}
	if protocol, ok := nativeProtocolForProviderForModel(provider, domain.ProtocolGemini, "gemini-4-hydrogen"); !ok || protocol != domain.ProtocolGemini {
		t.Fatalf("Gemini native bypass = %q/%v, want gemini/true", protocol, ok)
	}
	if protocol, ok := nativeProtocolForProviderForModel(provider, domain.ProtocolOpenAIChat, "gpt-6-astra"); ok || protocol != "" {
		t.Fatalf("GPT Chat native bypass = %q/%v, want disabled", protocol, ok)
	}
	if protocol, ok := nativeProtocolForProviderForModel(provider, domain.ProtocolOpenAIResponses, "gpt-6-astra"); ok || protocol != "" {
		t.Fatalf("GPT Responses native bypass = %q/%v, want no extra override", protocol, ok)
	}
}

// TestProviderSupportsProtocolForNativeModelFamilies 验证能力判断也遵循型号原生协议。
func TestProviderSupportsProtocolForNativeModelFamilies(t *testing.T) {
	t.Parallel()
	provider := modelNativeProtocolTestProvider()
	if !providerSupportsProtocolForModel(provider, domain.ProtocolGemini, "gemini-4-hydrogen") {
		t.Fatal("gemini model should support gemini")
	}
	if providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIResponses, "gemini-4-hydrogen") {
		t.Fatal("gemini model should not support responses")
	}
	if !providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIResponses, "gpt-6-astra") {
		t.Fatal("gpt model should support responses")
	}
	if providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIChat, "gpt-6-astra") {
		t.Fatal("gpt model should not support chat")
	}
	if !providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIResponses, "deepseek-v4.1-flash") {
		t.Fatal("non-family model should keep provider default protocol support")
	}
	if providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIChat, "deepseek-v4.1-flash") {
		t.Fatal("non-family model should not gain an undeclared protocol")
	}
}
