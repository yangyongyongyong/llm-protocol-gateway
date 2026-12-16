package gateway

import (
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

func commandCodeTestProvider() domain.Provider {
	return domain.Provider{
		ID:       "command-code",
		AuthType: domain.AuthTypeAPIKey,
		Protocol: domain.ProtocolOpenAIChat,
		BaseURL:  "https://api.commandcode.ai/provider/v1",
	}
}

func TestIsCommandCodeProvider(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		provider domain.Provider
		want     bool
	}{
		{"provider v1", commandCodeTestProvider(), true},
		{"provider root", domain.Provider{AuthType: domain.AuthTypeAPIKey, BaseURL: "https://api.commandcode.ai/provider"}, true},
		{"providers sibling", domain.Provider{AuthType: domain.AuthTypeAPIKey, BaseURL: "https://api.commandcode.ai/providers/v1"}, false},
		{"other host", domain.Provider{AuthType: domain.AuthTypeAPIKey, BaseURL: "https://api.example.com/provider/v1"}, false},
		{"oauth provider", domain.Provider{AuthType: domain.AuthTypeClaudeOAuth, BaseURL: "https://api.commandcode.ai/provider/v1"}, false},
	}
	for _, tc := range cases {
		if got := isCommandCodeProvider(tc.provider); got != tc.want {
			t.Fatalf("%s: isCommandCodeProvider = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestCommandCodeClaudeModelRequiresMessages 验证 Command Code 的 Claude 型号
// 会被判定为必须走 /messages：上游对 Chat/Responses 直接返回 400
// unsupported_model（"must be called via /provider/v1/messages"）。
func TestCommandCodeClaudeModelRequiresMessages(t *testing.T) {
	t.Parallel()
	provider := commandCodeTestProvider()
	cases := []struct {
		model string
		want  domain.Protocol
	}{
		{"claude-sonnet-5", domain.ProtocolClaude},
		{"claude-haiku-4-5-20251001", domain.ProtocolClaude},
		{"anthropic/claude-sonnet-5", domain.ProtocolClaude},
		{"deepseek/deepseek-v4.1-flash", ""},
		{"google/gemini-4-carbon", ""},
		{"gpt-6-astra", ""},
	}
	for _, tc := range cases {
		if got := commandCodeModelProtocol(provider, tc.model); got != tc.want {
			t.Fatalf("commandCodeModelProtocol(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
	// 非 Command Code 上游不受影响。
	other := domain.Provider{AuthType: domain.AuthTypeAPIKey, Protocol: domain.ProtocolOpenAIChat, BaseURL: "https://api.example.com/v1"}
	if got := commandCodeModelProtocol(other, "claude-sonnet-5"); got != "" {
		t.Fatalf("commandCodeModelProtocol on other provider = %q, want empty", got)
	}
	// 请求没带 model 时按默认模型判断，避免默认模型是 Claude 型号却漏掉改写。
	withDefault := commandCodeTestProvider()
	withDefault.DefaultModel = "claude-opus-5"
	if got := commandCodeModelProtocol(withDefault, ""); got != domain.ProtocolClaude {
		t.Fatalf("commandCodeModelProtocol(default) = %q, want claude", got)
	}
}

// TestCommandCodeClaudeModelConvertsInsteadOfChat 验证 OpenAI Chat 客户端请求
// Command Code 的 Claude 型号时，路由决定会被改写成 Claude 转换，而不是把
// 模型原样发给 /chat/completions 换回 400。
func TestCommandCodeClaudeModelConvertsInsteadOfChat(t *testing.T) {
	t.Parallel()
	provider := commandCodeTestProvider()
	provider.ProtocolSupport = []string{"openai_chat", "openai_responses", "claude"}
	decision := domain.RouteDecision{
		ProviderID:     provider.ID,
		InputProtocol:  domain.ProtocolOpenAIChat,
		OutputProtocol: domain.ProtocolOpenAIChat,
		Action:         "pass_through",
	}
	decision = routeDecisionForModel(decision, provider, domain.ProtocolOpenAIChat, "claude-sonnet-5")
	if decision.InputProtocol != domain.ProtocolClaude {
		t.Fatalf("InputProtocol = %q, want claude", decision.InputProtocol)
	}
	if decision.Action != "convert" {
		t.Fatalf("Action = %q, want convert", decision.Action)
	}
	// 开源模型保持透传。
	plain := domain.RouteDecision{InputProtocol: domain.ProtocolOpenAIChat, Action: "pass_through"}
	plain = routeDecisionForModel(plain, provider, domain.ProtocolOpenAIChat, "deepseek/deepseek-v4.1-flash")
	if plain.InputProtocol != domain.ProtocolOpenAIChat || plain.Action != "pass_through" {
		t.Fatalf("open model decision = %#v, want chat pass_through", plain)
	}
}

// TestCommandCodeClaudeModelProtocolSupport 验证 Claude 型号只认 Claude 直通，
// 不能因为 Provider 实测支持清单包含 chat 就把模型发去 Chat 端点。
func TestCommandCodeClaudeModelProtocolSupport(t *testing.T) {
	t.Parallel()
	provider := commandCodeTestProvider()
	provider.ProtocolSupport = []string{"openai_chat", "openai_responses", "claude"}
	if providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIChat, "claude-sonnet-5") {
		t.Fatal("chat protocol should not support claude-sonnet-5")
	}
	if !providerSupportsProtocolForModel(provider, domain.ProtocolClaude, "claude-sonnet-5") {
		t.Fatal("claude protocol should support claude-sonnet-5")
	}
	if !providerSupportsProtocolForModel(provider, domain.ProtocolOpenAIChat, "deepseek/deepseek-v4.1-flash") {
		t.Fatal("chat protocol should support open models")
	}
}

// TestCommandCodeClaudeMessagesURL 验证从 /provider/v1 根拼出的 Claude 端点
// 与官方文档一致。
func TestCommandCodeClaudeMessagesURL(t *testing.T) {
	t.Parallel()
	provider := commandCodeTestProvider()
	if got, want := resolveProviderClaudeMessagesURL(provider), "https://api.commandcode.ai/provider/v1/messages"; got != want {
		t.Fatalf("claude messages URL = %q, want %q", got, want)
	}
}

// TestCommandCodeNormalizesProviderRootAndSeedsProtocols 固定 Command Code
// 官方根地址的规范化和三协议能力种子：从 /provider 复制来的地址也应收敛成
// /provider/v1，避免拼出 /provider/chat/completions 这类错误路径。
func TestCommandCodeNormalizesProviderRootAndSeedsProtocols(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		Name:     "Command Code",
		AuthType: domain.AuthTypeAPIKey,
		BaseURL:  "https://api.commandcode.ai/provider/",
	}
	normalizeProvider(&provider)
	if got, want := provider.BaseURL, "https://api.commandcode.ai/provider/v1"; got != want {
		t.Fatalf("BaseURL = %q, want %q", got, want)
	}
	if provider.Protocol != domain.ProtocolOpenAIChat {
		t.Fatalf("Protocol = %q, want openai_chat", provider.Protocol)
	}
	wantSupport := []string{
		string(domain.ProtocolOpenAIChat),
		string(domain.ProtocolOpenAIResponses),
		string(domain.ProtocolClaude),
	}
	if len(provider.ProtocolSupport) != len(wantSupport) {
		t.Fatalf("ProtocolSupport = %#v, want %#v", provider.ProtocolSupport, wantSupport)
	}
	for index, want := range wantSupport {
		if provider.ProtocolSupport[index] != want {
			t.Fatalf("ProtocolSupport[%d] = %q, want %q", index, provider.ProtocolSupport[index], want)
		}
	}
}

// TestCommandCodeOfficialProtocolURLs 验证 Chat、Responses、Claude 三条官方
// 入口都从同一个 /provider/v1 根正确拼接，Gemini 不在官方能力清单里。
func TestCommandCodeOfficialProtocolURLs(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID:              "command-code",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolOpenAIChat,
		BaseURL:         "https://api.commandcode.ai/provider",
		DefaultModel:    "deepseek/deepseek-v4.1-flash",
		ProtocolSupport: []string{"openai_chat", "openai_responses", "claude"},
	}
	normalizeProvider(&provider)
	if got, want := resolveProviderChatURL(provider, provider.DefaultModel), "https://api.commandcode.ai/provider/v1/chat/completions"; got != want {
		t.Fatalf("chat URL = %q, want %q", got, want)
	}
	responsesProvider := provider
	responsesProvider.Protocol = domain.ProtocolOpenAIResponses
	if got, want := resolveProviderResponsesURL(responsesProvider, provider.DefaultModel), "https://api.commandcode.ai/provider/v1/responses"; got != want {
		t.Fatalf("responses URL = %q, want %q", got, want)
	}
	if got, want := resolveProviderClaudeMessagesURL(provider), "https://api.commandcode.ai/provider/v1/messages"; got != want {
		t.Fatalf("claude URL = %q, want %q", got, want)
	}
	if providerSupportsProtocol(provider, domain.ProtocolGemini) {
		t.Fatal("Command Code must not advertise Gemini support")
	}
}
