package gateway

import (
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

func TestProviderProtocolEndpointRuntimeURLs(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID: "opencode-go", AuthType: domain.AuthTypeAPIKey, Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://opencode.ai/zen/go/v1",
		ProtocolEndpoints: map[string]string{
			"openai_chat":      "https://opencode.ai/zen/go/v1",
			"openai_responses": "https://opencode.ai/inference/go/openai/v1",
			"claude":           "https://opencode.ai/inference/go/anthropic",
		},
	}
	if got, want := resolveProviderChatURL(provider, "deepseek-v4.1-flash"), "https://opencode.ai/zen/go/v1/chat/completions"; got != want {
		t.Fatalf("chat URL = %q, want %q", got, want)
	}
	if got, want := resolveProviderResponsesURL(provider, "deepseek-v4.1-flash"), "https://opencode.ai/inference/go/openai/v1/responses"; got != want {
		t.Fatalf("responses URL = %q, want %q", got, want)
	}
	if got, want := resolveProviderClaudeMessagesURL(provider), "https://opencode.ai/inference/go/anthropic/v1/messages"; got != want {
		t.Fatalf("claude URL = %q, want %q", got, want)
	}
	if got, want := resolveProviderClaudeCountTokensURL(provider), "https://opencode.ai/inference/go/anthropic/v1/messages/count_tokens"; got != want {
		t.Fatalf("count_tokens URL = %q, want %q", got, want)
	}
}

func TestOpenCodeGoClaudeUsesOfficialRootWithoutExplicitMapping(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID: "opencode-go", AuthType: domain.AuthTypeAPIKey, Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://opencode.ai/zen/go/v1",
	}
	if got, want := resolveProviderClaudeMessagesURL(provider), openCodeGoClaudeRoot+"/messages"; got != want {
		t.Fatalf("claude fallback = %q, want %q", got, want)
	}
	if got, want := resolveProviderClaudeCountTokensURL(provider), openCodeGoClaudeRoot+"/messages/count_tokens"; got != want {
		t.Fatalf("count_tokens fallback = %q, want %q", got, want)
	}
}

func TestProtocolProbeCandidatesUseExplicitAndOpenCodeRoots(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID: "opencode-go", AuthType: domain.AuthTypeAPIKey, Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://opencode.ai/zen/go/v1",
		ProtocolEndpoints: map[string]string{
			"claude": "https://opencode.ai/inference/go/anthropic",
		},
	}
	var claudeURLs, responsesURLs []string
	for _, candidate := range protocolProbeCandidatesForProvider(provider) {
		switch candidate.Protocol {
		case domain.ProtocolClaude:
			claudeURLs = append(claudeURLs, candidate.URL)
		case domain.ProtocolOpenAIResponses:
			responsesURLs = append(responsesURLs, candidate.URL)
		}
	}
	assertContains(t, claudeURLs, "https://opencode.ai/inference/go/anthropic/v1/messages")
	assertContains(t, responsesURLs, "https://opencode.ai/inference/go/openai/v1/responses")
}

// TestResponsesChatURLDoesNotStackChatPath 验证同时存在 openai_chat 与
// openai_responses 同根端点时，Responses Provider 的对话测试仍然只拼
// /responses。旧逻辑先按 chat 根拼 /chat/completions，再补 /responses，
// 得到 /chat/completions/responses 换回 404（Command Code 这类单根多协议
// 上游在探测回填后必现）。
func TestResponsesChatURLDoesNotStackChatPath(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID:       "command-code",
		AuthType: domain.AuthTypeAPIKey,
		Protocol: domain.ProtocolOpenAIResponses,
		BaseURL:  "https://api.commandcode.ai/provider/v1",
		ProtocolEndpoints: map[string]string{
			"openai_chat":      "https://api.commandcode.ai/provider/v1",
			"openai_responses": "https://api.commandcode.ai/provider/v1",
			"claude":           "https://api.commandcode.ai/provider/v1",
		},
	}
	if got, want := resolveProviderChatURL(provider, "deepseek/deepseek-v4.1-flash"), "https://api.commandcode.ai/provider/v1/responses"; got != want {
		t.Fatalf("responses chat URL = %q, want %q", got, want)
	}
}

// TestProtocolEndpointsRestatingBaseAreDropped 验证与 BaseURL 相同的端点覆盖
// 会被去掉：留空本身就会沿用 BaseURL，保留这些值只会让编辑弹窗凭空出现
// 用户没有填写过的 URL。
func TestProtocolEndpointsRestatingBaseAreDropped(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		Protocol: domain.ProtocolOpenAIResponses,
		BaseURL:  "https://api.commandcode.ai/provider/v1",
		ProtocolEndpoints: map[string]string{
			"openai_chat":      "https://api.commandcode.ai/provider/v1/chat/completions",
			"openai_responses": "https://api.commandcode.ai/provider/v1/responses",
			"claude":           "https://api.commandcode.ai/provider/v1/messages",
			"gemini":           "https://api.commandcode.ai/provider/v1",
		},
	}
	normalizeProvider(&provider)
	if provider.ProtocolEndpoints != nil {
		t.Fatalf("ProtocolEndpoints = %#v, want nil (all entries restate BaseURL)", provider.ProtocolEndpoints)
	}
}

// TestMergeProbedProtocolEndpointsKeepsDistinctRoots 验证探测只回填与 BaseURL
// 不同的协议根，并保留操作者显式配置的其它协议根。
func TestMergeProbedProtocolEndpointsKeepsDistinctRoots(t *testing.T) {
	t.Parallel()
	results := []protocolDetection{
		{Protocol: domain.ProtocolOpenAIChat, Supported: true, Root: "https://api.commandcode.ai/provider/v1"},
		{Protocol: domain.ProtocolOpenAIResponses, Supported: true, Root: "https://api.commandcode.ai/provider/v1"},
		{Protocol: domain.ProtocolClaude, Supported: true, Root: "https://api.commandcode.ai/provider/v1"},
		{Protocol: domain.ProtocolGemini, Supported: true, Root: "https://api.commandcode.ai/provider/v1"},
	}
	existing := map[string]string{
		"claude": "https://api.commandcode.ai/provider/v1/anthropic",
	}
	got := mergeProbedProtocolEndpoints("https://api.commandcode.ai/provider/v1", existing, results)
	want := map[string]string{"claude": "https://api.commandcode.ai/provider/v1/anthropic/v1"}
	if len(got) != len(want) || got["claude"] != want["claude"] {
		t.Fatalf("mergeProbedProtocolEndpoints = %#v, want %#v", got, want)
	}
}

// TestProtocolEndpointRootIsBaseURL 验证各协议的完整端点写法会先收回协议根
// 再与 BaseURL 比较。
func TestProtocolEndpointRootIsBaseURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		protocol domain.Protocol
		root     string
		baseURL  string
		want     bool
	}{
		{domain.ProtocolOpenAIChat, "https://host/v1/chat/completions", "https://host/v1", true},
		{domain.ProtocolOpenAIResponses, "https://host/v1/responses", "https://host/v1/", true},
		{domain.ProtocolClaude, "https://host/anthropic/v1/messages", "https://host/anthropic", true},
		{domain.ProtocolGemini, "https://host/v1beta/models/gemini-x:generateContent", "https://host/v1beta", true},
		{domain.ProtocolClaude, "https://host/anthropic", "https://host/v1", false},
		{domain.ProtocolOpenAIChat, "https://other/v1", "https://host/v1", false},
	}
	for _, tc := range cases {
		if got := protocolEndpointRootIsBaseURL(tc.protocol, tc.root, tc.baseURL); got != tc.want {
			t.Fatalf("protocolEndpointRootIsBaseURL(%s, %q, %q) = %v, want %v", tc.protocol, tc.root, tc.baseURL, got, tc.want)
		}
	}
}

// TestNewRouterDropsLegacyEndpointsRestatingBase 验证旧版本落库的同值端点
// 在加载时就被清掉：即使用户还没重新保存 Provider，控制台读到的也是空值。
func TestNewRouterDropsLegacyEndpointsRestatingBase(t *testing.T) {
	t.Parallel()
	router := NewRouter(domain.GatewayState{Providers: []domain.Provider{{
		ID:       "command-code",
		AuthType: domain.AuthTypeAPIKey,
		Protocol: domain.ProtocolOpenAIResponses,
		BaseURL:  "https://api.commandcode.ai/provider/v1",
		ProtocolEndpoints: map[string]string{
			"openai_chat":      "https://api.commandcode.ai/provider/v1",
			"openai_responses": "https://api.commandcode.ai/provider/v1",
			"claude":           "https://api.commandcode.ai/provider/v1",
		},
	}}})
	provider, err := router.ProviderByID("command-code")
	if err != nil {
		t.Fatalf("ProviderByID: %v", err)
	}
	if provider.ProtocolEndpoints != nil {
		t.Fatalf("ProtocolEndpoints = %#v, want nil after load cleanup", provider.ProtocolEndpoints)
	}
}

func assertContains(t *testing.T, values []string, want string) {
	t.Helper()
	for _, value := range values {
		if value == want {
			return
		}
	}
	t.Fatalf("missing %q in %v", want, values)
}

// TestProviderGeminiProtocolEndpointRoot 验证 Gemini 多协议端点覆盖会先收回
// 完整方法 URL 的协议根，再拼本次模型与流式方法，而不是把旧模型名带过去。
func TestProviderGeminiProtocolEndpointRoot(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID:       "gemini-relay",
		Protocol: domain.ProtocolGemini,
		BaseURL:  "https://fallback.example",
		ProtocolEndpoints: map[string]string{
			"gemini": "https://relay.example/v1beta/models/gemini-old:generateContent",
		},
	}
	if got, want := providerProtocolEndpointRoot(provider, domain.ProtocolGemini), "https://relay.example/v1beta"; got != want {
		t.Fatalf("gemini endpoint root = %q, want %q", got, want)
	}
	got := resolveProviderGeminiURL(provider, "gemini-new", true)
	want := "https://relay.example/v1beta/models/gemini-new:streamGenerateContent?alt=sse"
	if got != want {
		t.Fatalf("resolveProviderGeminiURL = %q, want %q", got, want)
	}
}

// TestGeminiProtocolProbeCandidates 验证显式 Gemini 端点和声明为 Gemini 的
// Provider 都会进入协议探测候选，并且探测 URL 使用实际默认模型。
func TestGeminiProtocolProbeCandidates(t *testing.T) {
	t.Parallel()
	explicit := domain.Provider{
		ID:           "aggregate",
		Protocol:     domain.ProtocolOpenAIChat,
		BaseURL:      "https://aggregate.example/v1",
		DefaultModel: "gemini-2.5-pro",
		ProtocolEndpoints: map[string]string{
			"gemini": "https://relay.example/v1beta/models/gemini-old:generateContent",
		},
	}
	foundExplicit := false
	for _, candidate := range protocolProbeCandidatesForProvider(explicit) {
		if candidate.Protocol != domain.ProtocolGemini {
			continue
		}
		foundExplicit = true
		if candidate.Root != "https://relay.example/v1beta" {
			t.Fatalf("explicit Gemini root = %q", candidate.Root)
		}
		if want := "https://relay.example/v1beta/models/gemini-2.5-pro:generateContent"; candidate.URL != want {
			t.Fatalf("explicit Gemini probe URL = %q, want %q", candidate.URL, want)
		}
	}
	if !foundExplicit {
		t.Fatal("explicit Gemini endpoint did not produce a probe candidate")
	}

	// 自定义脚本 Provider 的 /v1 根也应按网关约定自动探一次 Gemini 原生路径，
	// 不能依赖一个与 BaseURL 相同的 ProtocolEndpoints 覆盖值。
	scripted := domain.Provider{
		ID:             "scripted",
		Protocol:       domain.ProtocolOpenAIResponses,
		BaseURL:        "http://127.0.0.1:19173/v1",
		DefaultModel:   "gemini-4-hydrogen",
		ProviderScript: &domain.ProviderScript{Language: "python", Entrypoint: "adapter.py"},
	}
	foundScripted := false
	for _, candidate := range protocolProbeCandidatesForProvider(scripted) {
		if candidate.Protocol != domain.ProtocolGemini {
			continue
		}
		foundScripted = true
		if want := "http://127.0.0.1:19173/v1/models/gemini-4-hydrogen:generateContent"; candidate.URL != want {
			t.Fatalf("scripted Gemini probe URL = %q, want %q", candidate.URL, want)
		}
	}
	if !foundScripted {
		t.Fatal("loopback scripted Provider did not produce Gemini probe candidate")
	}

	native := domain.Provider{
		ID:           "native",
		Protocol:     domain.ProtocolGemini,
		BaseURL:      "https://generativelanguage.googleapis.com/v1beta",
		DefaultModel: "gemini-2.5-pro",
	}
	foundNative := false
	for _, candidate := range protocolProbeCandidatesForProvider(native) {
		if candidate.Protocol != domain.ProtocolGemini {
			continue
		}
		foundNative = true
		if want := "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent"; candidate.URL != want {
			t.Fatalf("native Gemini probe URL = %q, want %q", candidate.URL, want)
		}
	}
	if !foundNative {
		t.Fatal("Gemini Provider did not produce a current-protocol probe candidate")
	}
}

// TestInferProviderProtocol 验证没有手选默认协议时，网关能从标准 URL 形状
// 和唯一显式端点推出兜底协议；多端点但无强信号时默认回到 OpenAI Chat。
func TestInferProviderProtocol(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		provider domain.Provider
		want     domain.Protocol
	}{
		{"openai", domain.Provider{BaseURL: "https://api.openai.com/v1"}, domain.ProtocolOpenAIChat},
		{"anthropic host", domain.Provider{BaseURL: "https://api.anthropic.com"}, domain.ProtocolClaude},
		{"anthropic path", domain.Provider{BaseURL: "https://relay.example/anthropic"}, domain.ProtocolClaude},
		{"responses", domain.Provider{BaseURL: "https://relay.example/v1/responses"}, domain.ProtocolOpenAIResponses},
		{"gemini host", domain.Provider{BaseURL: "https://generativelanguage.googleapis.com/v1beta"}, domain.ProtocolGemini},
		{"gemini path", domain.Provider{BaseURL: "https://relay.example/v1beta/models"}, domain.ProtocolGemini},
		{"google openai compat", domain.Provider{BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai"}, domain.ProtocolOpenAIChat},
		{"single endpoint", domain.Provider{BaseURL: "https://relay.example/root", ProtocolEndpoints: map[string]string{"claude": "https://relay.example/root"}}, domain.ProtocolClaude},
		{"multi endpoint fallback", domain.Provider{BaseURL: "https://relay.example/root", ProtocolEndpoints: map[string]string{"openai_responses": "https://relay.example/a", "claude": "https://relay.example/b"}}, domain.ProtocolOpenAIChat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inferProviderProtocol(tc.provider); got != tc.want {
				t.Fatalf("inferProviderProtocol = %q, want %q", got, tc.want)
			}
		})
	}
}
