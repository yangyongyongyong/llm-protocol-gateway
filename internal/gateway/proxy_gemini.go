package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// proxyConvertedThroughGemini 是「客户端协议 → Gemini 上游」的统一发送器。
// 调用方提供已转好的 Gemini generateContent JSON，本函数负责 URL、鉴权、重试和响应转换。
func (s *Server) proxyConvertedThroughGemini(
	w http.ResponseWriter,
	r *http.Request,
	provider domain.Provider,
	model string,
	scope geminiShadowScope,
	geminiReq map[string]any,
	stream bool,
	skipIncomingAuth bool,
	convert responseConverter,
	streamConvert streamConverter,
) (int, TokenUsage, []byte, error) {
	model = applyProviderModelMapping(provider, model)
	// 已经确认属于旧签名后端的调用，在每次新请求上先转成稳定的文本底线；
	// 后续新产生的 functionCall 不在 rebase 集合里，仍按结构化+签名回放。
	geminiShadows.applyRebase(scope, geminiReq)
	upstreamBody, err := json.Marshal(geminiReq)
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	// Gemini carries the model in the URL; rewriteRequestBodyModel must not
	// inject a top-level model field into generateContent (some Gemini-compatible
	// relays reject it, and native passthrough must remain byte-faithful apart
	// from JSON key order).
	_ = skipIncomingAuth
	signatureRebased := false
	send := func() (*http.Response, error) {
		response, sendErr := s.doGeminiProviderRequest(r.Context(), provider, model, upstreamBody, stream, scope.SessionID)
		if sendErr != nil || response == nil || response.StatusCode < http.StatusBadRequest || signatureRebased || !validGeminiShadowScope(scope) {
			return response, sendErr
		}
		errBody, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		restore := func() *http.Response {
			response.Body = io.NopCloser(bytes.NewReader(errBody))
			return response
		}
		if readErr != nil || !isGeminiThoughtSignatureReplayError(errBody) {
			return restore(), nil
		}
		callIDs := geminiRequestFunctionCallIDs(geminiReq)
		if len(callIDs) == 0 {
			return restore(), nil
		}
		added := geminiShadows.recordRebase(scope, callIDs)
		changed := geminiShadows.applyRebase(scope, geminiReq)
		if changed == 0 {
			return restore(), nil
		}
		retryBody, marshalErr := json.Marshal(geminiReq)
		if marshalErr != nil {
			return restore(), nil
		}
		upstreamBody = retryBody
		signatureRebased = true
		if s.logs != nil {
			s.logs.AddApp("warn", "gemini signature rebase retry", fmt.Sprintf(
				"provider=%s session=%s turns=%d added=%d changed=%d",
				provider.ID, scope.SessionID, len(callIDs), added, changed,
			))
		}
		retry, retryErr := s.doGeminiProviderRequest(r.Context(), provider, model, upstreamBody, stream, scope.SessionID)
		if retryErr != nil {
			// 保留原始 400 响应，客户端能看到确切签名错误；下一次请求会从已持久化的
			// rebase 集合开始，不会再次把旧签名送给新后端。
			return restore(), nil
		}
		return retry, nil
	}
	return s.finishConvertedProxyWithEmptyStreamRetry(w, r, model, stream, send, convert, streamConvert)
}

// proxyOpenAIChatToGemini 让 Chat 客户端经原生 Gemini Provider 完成对话。
func (s *Server) proxyOpenAIChatToGemini(w http.ResponseWriter, r *http.Request, provider domain.Provider, model string, chatReq map[string]any, skipIncomingAuth bool) (int, TokenUsage, []byte, error) {
	scope := geminiShadowScopeForRequest(r, chatReq, provider.ID)
	geminiReq, err := openAIChatToGeminiRequestWithScope(chatReq, model, scope)
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	stream, _ := chatReq["stream"].(bool)
	convert := func(body []byte, mappedModel string) ([]byte, TokenUsage, error) {
		return geminiToOpenAIChatResponseWithScope(body, mappedModel, scope)
	}
	streamConvert := func(w http.ResponseWriter, reader io.Reader, mappedModel string) (TokenUsage, error) {
		return geminiToOpenAIChatStreamWithScope(w, reader, mappedModel, scope)
	}
	return s.proxyConvertedThroughGemini(w, r, provider, model, scope, geminiReq, stream, skipIncomingAuth,
		convert,
		streamConvert,
	)
}

// proxyClaudeToGeminiMessages 让 Claude 客户端经原生 Gemini Provider 完成对话。
// 请求先 Chat 再 Gemini，响应沿两跳原路返回 Claude。
func (s *Server) proxyClaudeToGeminiMessages(w http.ResponseWriter, r *http.Request, provider domain.Provider, model string, claudeReq map[string]any, skipIncomingAuth bool) (int, TokenUsage, []byte, error) {
	chatReq, err := claudeRequestToOpenAIChat(claudeReq, model)
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	stream, _ := claudeReq["stream"].(bool)
	if stream {
		chatReq["stream"] = true
	}
	scope := geminiShadowScopeForRequest(r, claudeReq, provider.ID)
	geminiReq, err := openAIChatToGeminiRequestWithScope(chatReq, model, scope)
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	declaredTools := claudeDeclaredToolNames(claudeReq["tools"])
	r, clientStopSequences := rememberConvertedStopSequences(r, chatReq["stop"])
	convert := func(body []byte, mappedModel string) ([]byte, TokenUsage, error) {
		if message, code, ok := geminiErrorFromBody(body); ok {
			return geminiErrorAsClaude(message, code), TokenUsage{}, nil
		}
		chatBody, usage, err := geminiToOpenAIChatResponseWithScope(body, mappedModel, scope)
		if err != nil {
			return nil, usage, err
		}
		claudeBody, claudeUsage, err := openAIChatResponseToClaude(chatBody, mappedModel, declaredTools, clientStopSequences...)
		if err != nil {
			return nil, usage, err
		}
		return claudeBody, mergeGeminiUsage(usage, claudeUsage), nil
	}
	streamConvert := func(w http.ResponseWriter, reader io.Reader, mappedModel string) (TokenUsage, error) {
		return streamTwoHop(w, reader, mappedModel,
			func(w http.ResponseWriter, reader io.Reader, mappedModel string) (TokenUsage, error) {
				return geminiToOpenAIChatStreamWithScope(w, reader, mappedModel, scope)
			},
			func(w http.ResponseWriter, reader io.Reader, mappedModel string) (TokenUsage, error) {
				return streamOpenAIChatToClaudeEvents(w, reader, mappedModel, declaredTools, clientStopSequences...)
			},
		)
	}
	return s.proxyConvertedThroughGemini(w, r, provider, model, scope, geminiReq, stream, skipIncomingAuth, convert, streamConvert)
}

// proxyResponsesToGemini 让 Responses 客户端经原生 Gemini Provider 完成对话。
// 请求先转 Chat，以保留 Codex 工具身份与命名空间上下文。
func (s *Server) proxyResponsesToGemini(w http.ResponseWriter, r *http.Request, provider domain.Provider, model string, responsesReq map[string]any, skipIncomingAuth bool) (int, TokenUsage, []byte, error) {
	scope := geminiShadowScopeForRequest(r, responsesReq, provider.ID)
	// CC Switch 风格的 shadow 补全：Codex 只带 function_call_output 时，
	// 从本会话缓存恢复对应的 function_call，避免 tool result 变成孤儿。
	geminiShadows.enrichResponsesInput(scope, responsesReq)
	chatReq, toolCtx, err := responsesToOpenAIChatRequest(responsesReq, model)
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	stream, _ := responsesReq["stream"].(bool)
	if stream {
		chatReq["stream"] = true
	}
	geminiReq, err := openAIChatToGeminiRequestWithScope(chatReq, model, scope)
	if err != nil {
		return 0, TokenUsage{}, nil, err
	}
	r, clientStopSequences := rememberConvertedStopSequences(r, chatReq["stop"])
	opts := StandardChatToResponsesStreamOptions()
	opts.ToolContext = toolCtx
	convert := func(body []byte, mappedModel string) ([]byte, TokenUsage, error) {
		if message, code, ok := geminiErrorFromBody(body); ok {
			return geminiErrorAsOpenAI(message, code), TokenUsage{}, nil
		}
		chatBody, usage, err := geminiToOpenAIChatResponseWithScope(body, mappedModel, scope)
		if err != nil {
			return nil, usage, err
		}
		responsesBody, responsesUsage, err := openAIChatToResponsesResponseWithTools(chatBody, mappedModel, toolCtx)
		if err != nil {
			return nil, usage, err
		}
		return fillNonStreamStopSequence(responsesBody, clientStopSequences), mergeGeminiUsage(usage, responsesUsage), nil
	}
	streamConvert := func(w http.ResponseWriter, reader io.Reader, mappedModel string) (TokenUsage, error) {
		return streamTwoHop(w, reader, mappedModel,
			func(w http.ResponseWriter, reader io.Reader, mappedModel string) (TokenUsage, error) {
				return geminiToOpenAIChatStreamWithScope(w, reader, mappedModel, scope)
			},
			func(w http.ResponseWriter, reader io.Reader, mappedModel string) (TokenUsage, error) {
				return streamOpenAIChatToResponsesEventsWithOptions(w, reader, mappedModel, opts)
			},
		)
	}
	return s.proxyConvertedThroughGemini(w, r, provider, model, scope, geminiReq, stream, skipIncomingAuth, convert, streamConvert)
}

// proxyGeminiPassthrough 把 Gemini 客户端请求透传给原生 Gemini Provider，
// 不改请求体和响应形状。
func (s *Server) proxyGeminiPassthrough(w http.ResponseWriter, r *http.Request, provider domain.Provider, model string, geminiReq map[string]any, skipIncomingAuth bool) (int, TokenUsage, []byte, error) {
	stream, _ := geminiReq["stream"].(bool)
	convert := func(body []byte, _ string) ([]byte, TokenUsage, error) {
		var response map[string]any
		if json.Unmarshal(body, &response) != nil {
			return body, TokenUsage{}, nil
		}
		return body, geminiUsageFromMap(asMapValue(response["usageMetadata"])), nil
	}
	scope := geminiShadowScope{ProviderID: provider.ID, SessionID: requestSessionID(r, geminiReq)}
	return s.proxyConvertedThroughGemini(w, r, provider, model, scope, geminiReq, stream, skipIncomingAuth,
		convert,
		copyGeminiSSEStream,
	)
}

// doGeminiProviderRequest 发出一次原生 Gemini 请求：模型在 URL 路径中，
// API Key 用 x-goog-api-key，OAuth 令牌用 Authorization: Bearer。
func (s *Server) doGeminiProviderRequest(ctx context.Context, provider domain.Provider, model string, body []byte, stream bool, sessionID string) (*http.Response, error) {
	upstreamURL := resolveProviderGeminiURL(provider, model, stream)
	if upstreamURL == "" {
		return nil, fmt.Errorf("provider %s has no baseUrl for Gemini", provider.ID)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(sessionID) != "" && (provider.ProviderScript != nil || isLoopbackGeminiHost(request.URL.Hostname())) {
		// 自定义/本机 Provider 需要显式会话身份把 Gemini 签名固定在同一后端；
		// 直接发往公网 Gemini 时不传播内部会话标识。
		request.Header.Set("X-Gateway-Session-Id", strings.TrimSpace(sessionID))
	}
	if stream {
		request.Header.Set("Accept", "text/event-stream")
	} else {
		request.Header.Set("Accept", "application/json")
	}
	if header, value := geminiProviderAuth(provider); header != "" && value != "" {
		request.Header.Set(header, value)
	}
	return doHTTPWithTiming(ctx, &http.Client{Timeout: 0}, request)
}

// isGeminiThoughtSignatureReplayError 只识别明确的签名不可回放错误。
// 普通 schema/参数 400 不走 rebase，避免把用户请求吞掉后换一种语义重试。
func isGeminiThoughtSignatureReplayError(body []byte) bool {
	text := strings.ToLower(string(body))
	if !strings.Contains(text, "thought signature") &&
		!strings.Contains(text, "thought_signature") &&
		!strings.Contains(text, "thoughtsignature") {
		return false
	}
	for _, marker := range []string{
		"invalid", "missing", "not valid", "expired", "required",
		"must contain", "must have", "start a new conversation",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// geminiProviderAuth 返回 Gemini Provider 应使用的鉴权头与值。
// Provider.AuthHeader 优先，未配置时回退 x-goog-api-key；ya29.* 或 JSON access_token 改用 Bearer。
func geminiProviderAuth(provider domain.Provider) (string, string) {
	key := strings.TrimSpace(resolveProviderAuth(provider))
	if key == "" {
		return "", ""
	}
	header := strings.TrimSpace(provider.AuthHeader)
	if strings.HasPrefix(key, "ya29.") {
		return "Authorization", "Bearer " + key
	}
	if strings.HasPrefix(key, "{") {
		var credential map[string]any
		if json.Unmarshal([]byte(key), &credential) == nil {
			if token := strings.TrimSpace(stringValue(credential["access_token"])); token != "" {
				return "Authorization", "Bearer " + token
			}
		}
	}
	if header == "" {
		header = "x-goog-api-key"
	}
	if strings.EqualFold(header, "Authorization") && !strings.HasPrefix(strings.ToLower(key), "bearer ") {
		key = "Bearer " + key
	}
	return header, key
}

// resolveProviderGeminiURL 把 Provider 基地址和模型拼成 Gemini generateContent 方法地址，
// 兼容 Google 根地址、/v1beta、/v1beta/models、Vertex publisher 与自定义脚本回环根。
func resolveProviderGeminiURL(provider domain.Provider, model string, stream bool) string {
	base := providerProtocolEndpointRoot(provider, domain.ProtocolGemini)
	if base == "" {
		base = strings.TrimSpace(provider.BaseURL)
	}
	if base == "" {
		return ""
	}
	model = normalizeGeminiModelID(model)
	action := "generateContent"
	if stream {
		action = "streamGenerateContent"
	}
	hadModelPlaceholder := strings.Contains(base, "{model}")
	if hadModelPlaceholder {
		base = strings.ReplaceAll(base, "{model}", url.PathEscape(model))
	}
	if strings.Contains(base, ":generateContent") || strings.Contains(base, ":streamGenerateContent") {
		if stream {
			base = strings.Replace(base, ":generateContent", ":streamGenerateContent", 1)
		} else {
			base = strings.Replace(base, ":streamGenerateContent", ":generateContent", 1)
		}
		return withGeminiStreamQuery(base, stream)
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return withGeminiStreamQuery(strings.TrimRight(base, "/")+"/models/"+url.PathEscape(model)+":"+action, stream)
	}
	path := strings.TrimRight(parsed.Path, "/")
	if hadModelPlaceholder {
		// A base copied from an SDK template like .../models/{model} already
		// names the method resource; append only the action suffix.
		parsed.Path = path + ":" + action
		return withGeminiStreamQuery(parsed.String(), stream)
	}
	for _, suffix := range []string{"/v1beta/models", "/v1/models", "/models"} {
		if strings.HasSuffix(path, suffix) {
			parsed.Path = path + "/" + url.PathEscape(model) + ":" + action
			return withGeminiStreamQuery(parsed.String(), stream)
		}
	}
	if strings.Contains(path, "/publishers/google/models") {
		parsed.Path = path + "/" + url.PathEscape(model) + ":" + action
		return withGeminiStreamQuery(parsed.String(), stream)
	}
	// Gemini's OpenAI-compatible roots are not native generateContent URLs;
	// normalize them back to the native model method path.
	for _, suffix := range []string{
		"/v1beta/openai/chat/completions", "/v1/openai/chat/completions", "/openai/chat/completions",
		"/v1beta/openai/responses", "/v1/openai/responses", "/openai/responses",
		"/v1beta/openai", "/v1/openai", "/openai",
	} {
		if strings.HasSuffix(path, suffix) {
			path = strings.TrimSuffix(path, suffix)
			break
		}
	}
	// Custom provider scripts listen on loopback and expose the gateway's
	// standard /v1/models/{model}:generateContent shape.
	if isLoopbackGeminiHost(parsed.Hostname()) {
		if path == "" || path == "/" {
			parsed.Path = "/v1beta/models/" + url.PathEscape(model) + ":" + action
		} else {
			parsed.Path = path + "/models/" + url.PathEscape(model) + ":" + action
		}
		return withGeminiStreamQuery(parsed.String(), stream)
	}
	for _, suffix := range []string{"/v1beta", "/v1"} {
		if strings.HasSuffix(path, suffix) {
			path = strings.TrimSuffix(path, suffix)
			break
		}
	}
	if path == "" || path == "/" {
		parsed.Path = "/v1beta/models/" + url.PathEscape(model) + ":" + action
	} else {
		parsed.Path = strings.TrimRight(path, "/") + "/models/" + url.PathEscape(model) + ":" + action
	}
	return withGeminiStreamQuery(parsed.String(), stream)
}

// normalizeGeminiModelID 去掉模型名开头多余的 / 或 models/ 前缀。
func normalizeGeminiModelID(model string) string {
	model = strings.TrimSpace(model)
	model = strings.TrimPrefix(model, "/")
	model = strings.TrimPrefix(model, "models/")
	return model
}

// isLoopbackGeminiHost 判断主机是否为本机回环地址。
func isLoopbackGeminiHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}

// withGeminiStreamQuery 为流式 Gemini URL 补上 alt=sse 查询参数。
func withGeminiStreamQuery(raw string, stream bool) string {
	if !stream {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(raw, "?") {
			return raw + "&alt=sse"
		}
		return raw + "?alt=sse"
	}
	query := parsed.Query()
	if query.Get("alt") == "" {
		query.Set("alt", "sse")
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// copyGeminiSSEStream 原样转发 Gemini SSE，同时从 usageMetadata 统计用量；
// 对忽略 stream 的响应也接受一次性完整 JSON。
func copyGeminiSSEStream(w http.ResponseWriter, reader io.Reader, model string) (TokenUsage, error) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)
	buffered := bufio.NewReader(reader)
	if first, _ := buffered.Peek(1); len(first) > 0 && first[0] == '{' {
		body, err := io.ReadAll(buffered)
		if err != nil {
			return TokenUsage{}, err
		}
		var response map[string]any
		if json.Unmarshal(body, &response) == nil {
			usage := geminiUsageFromMap(asMapValue(response["usageMetadata"]))
			_, _ = fmt.Fprintf(w, "data: %s\n\n", strings.TrimSpace(string(body)))
			if flusher != nil {
				flusher.Flush()
			}
			return usage, nil
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", strings.TrimSpace(string(body)))
		if flusher != nil {
			flusher.Flush()
		}
		return TokenUsage{}, nil
	}
	usage := TokenUsage{}
	scanner := bufio.NewScanner(buffered)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = fmt.Fprintln(w, line)
		if strings.HasPrefix(strings.TrimSpace(line), "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
			if payload != "" && payload != "[DONE]" {
				var chunk map[string]any
				if json.Unmarshal([]byte(payload), &chunk) == nil {
					if meta := asMapValue(chunk["usageMetadata"]); meta != nil {
						usage = mergeGeminiUsage(usage, geminiUsageFromMap(meta))
					}
				}
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if err := scanner.Err(); err != nil {
		return usage, err
	}
	return usage, nil
}

// geminiErrorAsClaude 把 Gemini 错误转成 Claude Messages 错误信封。
func geminiErrorAsClaude(message, code string) []byte {
	body := map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "api_error",
			"message": message,
		},
	}
	if code != "" {
		body["error"].(map[string]any)["code"] = code
	}
	encoded, _ := json.Marshal(body)
	return encoded
}
