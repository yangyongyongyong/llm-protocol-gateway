package gateway

import (
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// Gemini 兼容上游不接受 Chat tools 上的 OpenAI strict 字段，但客户端仍要求
// 严格 schema。网关必须把 strict 翻译成"关闭 schema"，再删除字段本身。
func TestGeminiStrictToolBecomesClosedSchema(t *testing.T) {
	tool := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":   "lookup",
			"strict": true,
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"q": map[string]any{"type": "string"},
				},
			},
		},
	}
	converted := responsesToolToOpenAIChat(tool)
	if converted == nil {
		t.Fatal("tool dropped")
	}
	fn, _ := converted["function"].(map[string]any)
	schema, _ := fn["parameters"].(map[string]any)
	if schema["additionalProperties"] != false {
		t.Fatalf("strict schema not closed: %#v", schema)
	}
	if required, _ := schema["required"].([]any); len(required) != 1 || required[0] != "q" {
		t.Fatalf("required not filled: %#v", schema["required"])
	}

	provider := domain.Provider{BaseURL: "https://generativelanguage.googleapis.com/v1beta"}
	if providerSupportsOpenAIStrict(provider, "gemini-4-argon") {
		t.Fatal("Gemini upstream must not be treated as strict-capable")
	}
	stripChatToolStrict([]any{converted})
	if _, has := converted["strict"]; has {
		t.Fatalf("top-level strict survived: %#v", converted)
	}
	if _, has := fn["strict"]; has {
		t.Fatalf("function-level strict survived: %#v", fn)
	}
}

// 非 Gemini 上游必须保留 strict，不能因为修复 Google 而悄悄削弱其它上游的保证。
func TestOpenAIStrictSurvivesOnStrictCapableProvider(t *testing.T) {
	provider := domain.Provider{BaseURL: "https://api.deepseek.com/v1"}
	if !providerSupportsOpenAIStrict(provider, "deepseek-v4.1-flash") {
		t.Fatal("DeepSeek should keep strict support")
	}
	tool := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":   "lookup",
			"strict": true,
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"q": map[string]any{"type": "string"}},
			},
		},
	}
	converted := responsesToolToOpenAIChat(tool)
	if converted["strict"] != true {
		t.Fatalf("strict should be preserved for strict-capable upstream: %#v", converted)
	}
}

// Gemini 的 "invalid thought signature for this project; start a new conversation"
// 必须被识别为可整流的签名错误，否则每个新会话都会被上游 400。
func TestGeminiThoughtSignatureNewConversationMatched(t *testing.T) {
	bodies := []string{
		`{"error":{"message":"upstream_error: invalid thought signature for this project; start a new conversation"}}`,
		`invalid thought signature for this project; start a new conversation`,
		`{"error":{"message":"Thought signature is not valid"}}`,
	}
	for _, body := range bodies {
		if !shouldRectifyThinkingSignature([]byte(body)) {
			t.Fatalf("thought signature error not matched: %s", body)
		}
	}
	// 不能把普通签名校验或无关错误误判成可整流。
	if shouldRectifyThinkingSignature([]byte(`{"error":{"message":"rate limit exceeded"}}`)) {
		t.Fatal("rate limit must not be treated as signature error")
	}
}

// 真实故障复现：provider 是聚合上游（base_url 不是 googleapis），但模型是
// gemini-*，Google 仍会拒绝 strict。必须按模型识别，不能只看域名。
func TestAggregatorProviderGeminiModelStripsStrict(t *testing.T) {
	provider := domain.Provider{BaseURL: "https://opencode.ai/zen/go/v1"}
	if providerSupportsOpenAIStrict(provider, "gemini-4-argon") {
		t.Fatal("aggregator forwarding gemini must strip strict")
	}
	// 同一个 provider 上的非 Gemini 模型必须保留 strict。
	if !providerSupportsOpenAIStrict(provider, "deepseek-v4.1-flash") {
		t.Fatal("non-gemini model must keep strict")
	}
}
