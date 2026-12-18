package gateway

import (
	"net/http"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// Gemini 客户端接到 Claude / Responses 上游（1-hop 直接转换）：
//   - proxyGeminiToClaudeMessages:    convert_gemini_claude_direct.go
//   - proxyGeminiToOpenAIResponses:   convert_gemini_responses_direct.go

// proxyGeminiToClaudeMessages 让 Gemini 客户端经原生 Claude Provider 完成对话（1-hop 直接转换）。
func (s *Server) proxyGeminiToClaudeMessages(w http.ResponseWriter, r *http.Request, provider domain.Provider, model string, geminiReq map[string]any, skipIncomingAuth bool) (int, TokenUsage, []byte, error) {
	mappedModel := applyProviderModelMapping(provider, model)
	claudeReq, err := geminiToClaudeRequestDirect(geminiReq, mappedModel, effectiveClaudeMaxTokensForProviderModel(provider, mappedModel, maxOutputTokensOverrideFrom(r.Context())))
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	return s.proxyConvertedThroughClaude(w, r, provider, model, claudeReq, skipIncomingAuth,
		claudeToGeminiResponseDirect,
		streamClaudeToGeminiDirect,
	)
}

// proxyGeminiToOpenAIResponses 让 Gemini 客户端经原生 Responses Provider 完成对话（1-hop 直接转换）。
func (s *Server) proxyGeminiToOpenAIResponses(w http.ResponseWriter, r *http.Request, provider domain.Provider, model string, geminiReq map[string]any, skipIncomingAuth bool) (int, TokenUsage, []byte, error) {
	mappedModel := applyProviderModelMapping(provider, model)
	responsesReq, err := geminiToResponsesRequestDirect(geminiReq, mappedModel)
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	return s.proxyConvertedThroughResponses(w, r, provider, model, responsesReq, skipIncomingAuth,
		responsesToGeminiResponseDirect,
		streamResponsesToGeminiDirect,
	)
}
