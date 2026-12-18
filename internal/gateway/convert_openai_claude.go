package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func claudeContentToString(content any) string {
	switch typed := content.(type) {
	case string:
		return typed
	case []any:
		parts := make([]string, 0, len(typed))
		for _, block := range typed {
			item, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := item["text"].(string); ok {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func cloneContentBlocks(blocks []any) []any {
	cloned := make([]any, 0, len(blocks))
	for _, block := range blocks {
		item, ok := block.(map[string]any)
		if !ok {
			continue
		}
		copyBlock := make(map[string]any, len(item))
		for key, value := range item {
			copyBlock[key] = value
		}
		cloned = append(cloned, copyBlock)
	}
	return cloned
}

func contentBlockArrayHasCacheControl(blocks []any) bool {
	for _, block := range blocks {
		item, ok := block.(map[string]any)
		if !ok {
			continue
		}
		if _, exists := item["cache_control"]; exists {
			return true
		}
	}
	return false
}

// stripClaudeThinkingBlocks removes Anthropic thinking / redacted_thinking
// blocks. OpenAI-compatible Chat upstreams (GLM, DeepSeek, …) reject
// content[].type=thinking with 400 "type type error".
func stripClaudeThinkingBlocks(blocks []any) []any {
	if len(blocks) == 0 {
		return blocks
	}
	out := make([]any, 0, len(blocks))
	for _, block := range blocks {
		item, ok := block.(map[string]any)
		if !ok {
			continue
		}
		switch stringValue(item["type"]) {
		case "thinking", "redacted_thinking":
			continue
		default:
			out = append(out, item)
		}
	}
	return out
}

// claudeImageBlockToOpenAIChat converts Anthropic image source blocks into
// OpenAI Chat Completions image_url parts. Passing Claude's type=image through
// unchanged makes GLM/Z.AI return 400 "content[N].type type error".
func claudeImageBlockToOpenAIChat(item map[string]any) map[string]any {
	if item == nil {
		return nil
	}
	source, _ := item["source"].(map[string]any)
	if source == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(stringValue(source["type"]))) {
	case "base64":
		data := strings.TrimSpace(stringValue(source["data"]))
		if data == "" {
			return nil
		}
		mediaType := strings.TrimSpace(stringValue(source["media_type"]))
		if mediaType == "" {
			mediaType = "image/png"
		}
		return map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url": "data:" + mediaType + ";base64," + data,
			},
		}
	case "url":
		url := strings.TrimSpace(stringValue(source["url"]))
		if url == "" {
			return nil
		}
		return map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url": url,
			},
		}
	default:
		return nil
	}
}

// normalizeClaudeContentBlocksForOpenAI maps Claude content blocks to shapes
// OpenAI-compatible Chat upstreams accept. Drops thinking and other Claude-only
// types; rewrites image → image_url; keeps plain text (without cache_control).
func normalizeClaudeContentBlocksForOpenAI(blocks []any) []any {
	if len(blocks) == 0 {
		return blocks
	}
	out := make([]any, 0, len(blocks))
	for _, block := range blocks {
		item, ok := block.(map[string]any)
		if !ok {
			continue
		}
		switch stringValue(item["type"]) {
		case "thinking", "redacted_thinking":
			continue
		case "image":
			if converted := claudeImageBlockToOpenAIChat(item); converted != nil {
				out = append(out, converted)
			}
		case "image_url":
			out = append(out, item)
		case "text":
			textBlock := map[string]any{"type": "text", "text": stringValue(item["text"])}
			if cacheControl, ok := item["cache_control"]; ok {
				textBlock["cache_control"] = cacheControl
			}
			out = append(out, textBlock)
		default:
			// tool_use / tool_result / document / unknown — not valid Chat
			// content parts; callers that need tools handle them separately.
			continue
		}
	}
	return out
}

// normalizeClaudeContentForOpenAI preserves structured content blocks when
// converting Claude requests to OpenAI Chat format. Thinking blocks are
// dropped; Claude image blocks are rewritten to image_url.
func normalizeClaudeContentForOpenAI(content any) any {
	switch typed := content.(type) {
	case string:
		return typed
	case []any:
		blocks := normalizeClaudeContentBlocksForOpenAI(cloneContentBlocks(typed))
		if len(blocks) == 0 {
			return ""
		}
		if len(blocks) == 1 {
			block, _ := blocks[0].(map[string]any)
			if stringValue(block["type"]) == "text" && !contentBlockArrayHasCacheControl(blocks) && len(block) <= 2 {
				if text, ok := block["text"].(string); ok {
					return text
				}
			}
		}
		return blocks
	default:
		return claudeContentToString(content)
	}
}

func claudeSystemToOpenAIMessages(system any) []map[string]any {
	if system == nil {
		return nil
	}
	switch typed := system.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return []map[string]any{{"role": "system", "content": typed}}
	case []any:
		blocks := cloneContentBlocks(typed)
		if len(blocks) == 0 {
			return nil
		}
		if len(blocks) == 1 && !contentBlockArrayHasCacheControl(blocks) {
			if text, ok := blocks[0].(map[string]any)["text"].(string); ok && len(blocks[0].(map[string]any)) <= 2 {
				return []map[string]any{{"role": "system", "content": text}}
			}
		}
		return []map[string]any{{"role": "system", "content": blocks}}
	default:
		text := claudeContentToString(system)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []map[string]any{{"role": "system", "content": text}}
	}
}

// claudeRequestToOpenAIChat converts an Anthropic Messages API request body to
// an OpenAI Chat Completions request.
func claudeRequestToOpenAIChat(claudeReq map[string]any, model string) (map[string]any, error) {
	openAIReq := map[string]any{"model": model}
	messages := make([]map[string]any, 0, 8)
	messages = append(messages, claudeSystemToOpenAIMessages(claudeReq["system"])...)

	rawMessages, ok := claudeReq["messages"].([]any)
	if !ok {
		return nil, fmt.Errorf("claude request missing messages array")
	}
	// The request's own tools[] is the authority on how this client spells its
	// tool names; the history's tool_use blocks must keep that spelling.
	clientToolNames := claudeDeclaredToolNames(claudeReq["tools"])
	convertedMessages, err := claudeMessagesToOpenAI(rawMessages, clientToolNames)
	if err != nil {
		return nil, err
	}
	messages = append(messages, convertedMessages...)
	messageItems := make([]any, 0, len(messages))
	for _, message := range messages {
		messageItems = append(messageItems, message)
	}
	openAIReq["messages"] = messageItems

	if stream, ok := claudeReq["stream"].(bool); ok && stream {
		openAIReq["stream"] = true
		openAIReq["stream_options"] = map[string]any{"include_usage": true}
	} else {
		openAIReq["stream"] = false
	}
	copyClaudeSamplingTo(claudeReq, openAIReq, "max_tokens", "temperature", "top_p")
	// Claude 的 stop_sequences 在 Chat 里叫 stop；丢掉它会让上游一直生成到
	// max_tokens。解码后的请求一律发数组，见 claudeSequencesToChatStop。
	if stop := claudeSequencesToChatStop(claudeReq); len(stop) > 0 {
		openAIReq["stop"] = stop
	}
	if metadata, ok := claudeReq["metadata"].(map[string]any); ok {
		// Claude metadata.user_id ↔ OpenAI 的 user（限流/审计用的终端用户标识）。
		if userID := strings.TrimSpace(stringValue(metadata["user_id"])); userID != "" {
			openAIReq["user"] = userID
		}
	}
	if format := outputConfigFormatToChatResponseFormat(claudeReq["output_config"]); format != nil {
		openAIReq["response_format"] = format
	}
	// Claude Code 的「思考深度」只写在 thinking / output_config 里；丢掉它，上游
	// 就按自己的默认档跑（实测选 max 时与 medium 的思考量相当）。按目标模型的
	// 已知档位对齐，档位未知的模型原样透传。
	if effort := fitModelEffort(claudePayloadEffort(claudeReq), model); effort != "" {
		openAIReq["reasoning_effort"] = effort
	}
	normalizeOpenAIChatMaxTokensField(openAIReq, model)
	copyToolsField(claudeReq, openAIReq, false)
	copyToolChoiceField(claudeReq, openAIReq, false)
	return openAIReq, nil
}

// openAIModelPrefersMaxCompletionTokens reports models (notably GPT-5 / o-series)
// that reject the legacy Chat Completions field max_tokens in favor of
// max_completion_tokens.
func openAIModelPrefersMaxCompletionTokens(model string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	if normalized == "" {
		return false
	}
	switch {
	case strings.HasPrefix(normalized, "gpt-5"),
		strings.HasPrefix(normalized, "o1"),
		strings.HasPrefix(normalized, "o3"),
		strings.HasPrefix(normalized, "o4"):
		return true
	default:
		return false
	}
}

// normalizeOpenAIChatMaxTokensField rewrites max_tokens → max_completion_tokens
// for models that require the newer field name (e.g. gpt-5.5 via Azure/Tuya).
func normalizeOpenAIChatMaxTokensField(openAIReq map[string]any, model string) {
	if openAIReq == nil || !openAIModelPrefersMaxCompletionTokens(model) {
		return
	}
	if _, exists := openAIReq["max_completion_tokens"]; exists {
		delete(openAIReq, "max_tokens")
		return
	}
	if value, exists := openAIReq["max_tokens"]; exists {
		openAIReq["max_completion_tokens"] = value
		delete(openAIReq, "max_tokens")
	}
}

func isEmptyOpenAIContent(content any) bool {
	switch typed := content.(type) {
	case string:
		return strings.TrimSpace(typed) == ""
	case []any:
		return len(typed) == 0
	default:
		return strings.TrimSpace(fmt.Sprint(content)) == ""
	}
}

func usageMapToClaudeUsage(usage TokenUsage, usageMap map[string]any) map[string]any {
	cacheRead := usage.CacheTokens
	cacheCreation := int64(0)
	claudeUsage := map[string]any{
		"output_tokens": usage.OutputTokens,
	}
	if usageMap != nil {
		if value, exists := usageMap["cache_read_input_tokens"]; exists {
			cacheRead = int64FromAny(value)
			claudeUsage["cache_read_input_tokens"] = value
		} else if value, exists := usageMap["prompt_cache_hit_tokens"]; exists {
			cacheRead = int64FromAny(value)
			claudeUsage["cache_read_input_tokens"] = value
		}
		if value, exists := usageMap["cache_creation_input_tokens"]; exists {
			cacheCreation = int64FromAny(value)
			claudeUsage["cache_creation_input_tokens"] = value
		}
		if value, exists := usageMap["prompt_cache_miss_tokens"]; exists {
			claudeUsage["prompt_cache_miss_tokens"] = value
		}
	}
	if _, exists := claudeUsage["cache_read_input_tokens"]; !exists && usage.CacheTokens > 0 {
		cacheRead = usage.CacheTokens
		claudeUsage["cache_read_input_tokens"] = usage.CacheTokens
	}
	if _, exists := claudeUsage["cache_creation_input_tokens"]; !exists && usage.CacheWriteTokens > 0 {
		cacheCreation = usage.CacheWriteTokens
		claudeUsage["cache_creation_input_tokens"] = usage.CacheWriteTokens
	}
	// Anthropic clients expect input_tokens to exclude cache read/creation.
	claudeUsage["input_tokens"] = claudeExclusiveInputTokens(TokenUsage{
		InputTokens: usage.InputTokens,
		CacheTokens: cacheRead,
	}, cacheCreation)
	return claudeUsage
}

// openAIChatResponseToClaude converts an OpenAI Chat Completions JSON response
// into an Anthropic Messages API response. declared is the request's own tool
// list, used to put back a spelling the model changed the case of.
func openAIChatResponseToClaude(openAIResp []byte, model string, declared map[string]struct{}, clientStopSequences ...string) ([]byte, TokenUsage, error) {
	var payload map[string]any
	if err := json.Unmarshal(openAIResp, &payload); err != nil {
		return nil, TokenUsage{}, err
	}
	if errorValue, ok := payload["error"]; ok {
		return openAIErrorValueToClaude(errorValue, model)
	}

	choices, ok := payload["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil, TokenUsage{}, fmt.Errorf("openai response missing choices")
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil, TokenUsage{}, fmt.Errorf("openai response has invalid choice")
	}
	message, _ := choice["message"].(map[string]any)
	contentBlocks := []any{map[string]any{"type": "text", "text": ""}}
	if message != nil {
		contentBlocks = openAIAssistantMessageToClaudeResponseContent(message)
		restoreClaudeToolUseNames(contentBlocks, declared)
	}

	stopReason := "end_turn"
	if reason, ok := choice["finish_reason"].(string); ok && reason != "" {
		stopReason = mapOpenAIFinishReasonToClaude(reason)
	}
	// refusal 必须有一句能显示的话：一个空的 text 块在所有 Anthropic 客户端里
	// 渲染成「什么都没发生」，和 stop_reason=refusal 自相矛盾。
	if stopReason == "refusal" && strings.TrimSpace(claudeBlocksVisibleText(contentBlocks)) == "" {
		contentBlocks = []any{map[string]any{
			"type": "text",
			"text": "The model refused to answer this request.",
		}}
	}
	// Chat 只会说 stop；若正文正好以客户端要的停止序列结尾，按 Anthropic 的
	// 规则如实报告 stop_reason=stop_sequence 与命中的序列。
	var stopSequence any
	stopReason, stopSequence = claudeStopReasonWithSequence(stopReason, claudeBlocksVisibleText(contentBlocks), clientStopSequences)

	usage := ParseOpenAIUsage(openAIResp)
	claudeUsage := usageMapToClaudeUsage(usage, extractCacheUsage(openAIResp))

	response := map[string]any{
		"id":            fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		"type":          "message",
		"role":          "assistant",
		"model":         firstNonEmpty(model, stringValue(payload["model"])),
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": stopSequence,
		"usage":         claudeUsage,
	}
	body, err := json.Marshal(response)
	return body, usage, err
}

func openAIErrorValueToClaude(errorValue any, model string) ([]byte, TokenUsage, error) {
	message, errorType := errorMessageFromValue(errorValue, "upstream request failed")
	body, err := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errorType,
			"message": message,
		},
	})
	_ = model
	return body, TokenUsage{}, err
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
