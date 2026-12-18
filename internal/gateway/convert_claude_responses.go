package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Direction 2: Claude client ↔ Responses upstream direct converters.
// Complements convert_responses_claude.go (Responses client ↔ Claude upstream).

// claudeSystemToInstructions flattens Claude's system field into a Responses
// instructions string. The Claude Code billing-attribution block
// ("x-anthropic-billing-header: …") carries per-request fields and is dropped:
// keeping it would change the instructions prefix every turn and defeat the
// upstream prompt cache.
func claudeSystemToInstructions(system any) string {
	switch typed := system.(type) {
	case string:
		return strings.TrimSpace(typed)
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			var text string
			switch v := item.(type) {
			case string:
				text = strings.TrimSpace(v)
			case map[string]any:
				text = stringValue(v["text"])
			}
			if text == "" || strings.HasPrefix(text, "x-anthropic-billing-header:") {
				continue
			}
			parts = append(parts, text)
		}
		return strings.Join(parts, "\n\n")
	default:
		return ""
	}
}

func claudeDocumentBlockToResponsesInputFile(block map[string]any) map[string]any {
	if block == nil {
		return nil
	}
	source, _ := block["source"].(map[string]any)
	if source == nil {
		return nil
	}
	filename := firstNonEmpty(
		stringValue(block["filename"]),
		stringValue(block["title"]),
		stringValue(source["filename"]),
		"document.pdf",
	)
	switch strings.ToLower(strings.TrimSpace(stringValue(source["type"]))) {
	case "base64":
		data := strings.TrimSpace(stringValue(source["data"]))
		if data == "" {
			return nil
		}
		mediaType := firstNonEmpty(stringValue(source["media_type"]), mediaTypeFromFilename(filename), "application/pdf")
		return map[string]any{
			"type":      "input_file",
			"filename":  filename,
			"file_data": fmt.Sprintf("data:%s;base64,%s", mediaType, data),
		}
	case "url":
		url := strings.TrimSpace(stringValue(source["url"]))
		if url == "" {
			return nil
		}
		return map[string]any{
			"type":     "input_file",
			"filename": filename,
			"file_url": url,
		}
	default:
		return nil
	}
}

// claudeMessagesToResponsesInput flattens Anthropic messages into Responses
// input items, promoting tool_use / tool_result to top-level items and
// preserving signed thinking blocks via encrypted_content.
func claudeMessagesToResponsesInput(messages []any) []any {
	input := make([]any, 0, len(messages))
	// function_call_output 只能装字符串，工具结果里的截图要另起一条 user 消息
	// 跟在它后面；带上工具名，并行调用时才分得清哪张图是谁的。
	toolNames := make(map[string]string, 4)
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := firstNonEmpty(stringValue(msg["role"]), "user")
		if role != "assistant" {
			role = "user"
		}
		switch content := msg["content"].(type) {
		case string:
			if !isMeaningfulText(content) {
				continue
			}
			contentType := "input_text"
			if role == "assistant" {
				contentType = "output_text"
			}
			input = append(input, map[string]any{
				"type":    "message",
				"role":    role,
				"content": []any{map[string]any{"type": contentType, "text": content}},
			})
		case []any:
			messageContent := make([]any, 0, len(content))
			flushMessage := func() {
				if len(messageContent) == 0 {
					return
				}
				input = append(input, map[string]any{"type": "message", "role": role, "content": messageContent})
				messageContent = make([]any, 0, 4)
			}
			for _, rawBlock := range content {
				block, ok := rawBlock.(map[string]any)
				if !ok {
					continue
				}
				switch stringValue(block["type"]) {
				case "text":
					if text := stringValue(block["text"]); isMeaningfulText(text) {
						contentType := "input_text"
						if role == "assistant" {
							contentType = "output_text"
						}
						messageContent = append(messageContent, map[string]any{"type": contentType, "text": text})
					}
				case "image":
					if source, ok := block["source"].(map[string]any); ok {
						mediaType := firstNonEmpty(stringValue(source["media_type"]), "image/png")
						data := stringValue(source["data"])
						if data != "" {
							messageContent = append(messageContent, map[string]any{
								"type":      "input_image",
								"image_url": fmt.Sprintf("data:%s;base64,%s", mediaType, data),
							})
						}
					}
				case "document":
					if file := claudeDocumentBlockToResponsesInputFile(block); file != nil {
						messageContent = append(messageContent, file)
					}
				case "tool_use":
					flushMessage()
					callID := sanitizeResponsesCallID(stringValue(block["id"]))
					name := stringValue(block["name"])
					if name == "" {
						continue
					}
					args := "{}"
					if block["input"] != nil {
						if raw, err := json.Marshal(block["input"]); err == nil {
							args = string(raw)
						}
					}
					input = append(input, map[string]any{
						"type":      "function_call",
						"call_id":   callID,
						"name":      name,
						"arguments": args,
					})
					toolNames[callID] = name
				case "tool_result":
					flushMessage()
					callID := sanitizeResponsesCallID(stringValue(block["tool_use_id"]))
					if callID == "" {
						continue
					}
					text, imageURLs := splitToolResultImages(block["content"])
					output := text
					if len(imageURLs) > 0 {
						output = appendImageNote(text, len(imageURLs))
					}
					input = append(input, map[string]any{
						"type":    "function_call_output",
						"call_id": callID,
						"output":  output,
					})
					if len(imageURLs) > 0 {
						source := callID
						if name := toolNames[callID]; name != "" {
							source = name + " (tool call " + callID + ")"
						}
						parts := make([]any, 0, len(imageURLs)+1)
						parts = append(parts, map[string]any{"type": "input_text", "text": "[From the result of " + source + ":]"})
						parts = append(parts, responsesInputImageParts(imageURLs)...)
						input = append(input, map[string]any{"type": "message", "role": "user", "content": parts})
					}
				case "thinking", "redacted_thinking":
					flushMessage()
					// The synthetic rs_* id is only used for item construction;
					// responsesReasoningItemFromAnthropicBlock must not leak it
					// into the request (store=false upstreams 404 on replayed
					// rs ids), same rule sub2api applies on the codex path.
					if item, ok := responsesReasoningItemFromAnthropicBlock(fmt.Sprintf("rs_%d", len(input)), block); ok {
						delete(item, "id")
						input = append(input, item)
					}
				}
			}
			flushMessage()
		}
	}
	return input
}

// claudeThinkingToResponsesEffort extracts a Responses reasoning.effort from a
// Claude thinking / output_config block.
func claudeThinkingToResponsesEffort(claudeReq map[string]any) string {
	if thinking, ok := claudeReq["thinking"].(map[string]any); ok {
		switch stringValue(thinking["type"]) {
		case "disabled":
			return ""
		case "adaptive":
			if cfg, ok := claudeReq["output_config"].(map[string]any); ok {
				if effort := normalizeReasoningEffort(stringValue(cfg["effort"])); effort != "" {
					return effort
				}
			}
			if effort := normalizeReasoningEffort(stringValue(thinking["effort"])); effort != "" {
				return effort
			}
			return "high"
		case "enabled", "":
			budget := int64FromAny(thinking["budget_tokens"])
			switch {
			case budget <= 0:
				return "medium"
			case budget <= 4096:
				return "low"
			case budget <= 10000:
				return "medium"
			case budget <= 16000:
				return "high"
			default:
				return "xhigh"
			}
		}
	}
	if cfg, ok := claudeReq["output_config"].(map[string]any); ok {
		return normalizeReasoningEffort(stringValue(cfg["effort"]))
	}
	return ""
}

// responsesMinOutputTokens 是 Claude→Responses 转换允许的最小输出预算。
//
// 客户端（Claude Code 的权限分类器等）会发 max_tokens: 1～8 的小请求；
// OpenCode Go 的 SubQ 上游明确要求 max_output_tokens >= 16，原样转发会让
// 这类请求全部 400，表现为分类器不可用、工具调用被拦。16 个 token 对任何
// 上游都无害，因此在这里统一兜底。
const responsesMinOutputTokens = 16

// clampResponsesOutputTokens 把小于下限的正整数抬到下限，其余原样返回。
func clampResponsesOutputTokens(value any) any {
	if n, ok := intFromAny(value); ok && n > 0 && n < responsesMinOutputTokens {
		return responsesMinOutputTokens
	}
	return value
}

// claudeToResponsesRequestDirect converts an Anthropic Messages request directly
// into an OpenAI Responses request (no Chat intermediate).
func claudeToResponsesRequestDirect(claudeReq map[string]any, model string) (map[string]any, error) {
	responsesReq := map[string]any{"model": model}

	if instructions := claudeSystemToInstructions(claudeReq["system"]); instructions != "" {
		responsesReq["instructions"] = instructions
	}

	rawMessages, ok := claudeReq["messages"].([]any)
	if !ok {
		return nil, fmt.Errorf("claude request missing messages array")
	}
	input := claudeMessagesToResponsesInput(rawMessages)
	if len(input) == 0 {
		return nil, fmt.Errorf("claude request has no usable messages")
	}
	responsesReq["input"] = input

	if maxTokens, exists := claudeReq["max_tokens"]; exists {
		responsesReq["max_output_tokens"] = clampResponsesOutputTokens(maxTokens)
	}
	if stream, ok := claudeReq["stream"].(bool); ok && stream {
		responsesReq["stream"] = true
	} else {
		responsesReq["stream"] = false
	}
	copyClaudeSamplingTo(claudeReq, responsesReq, "temperature", "top_p")
	// stop_sequences 不转发：Responses API 没有 stop 参数，带上去只会换来
	// 400 Unknown parameter。序列由网关记住，回包时本地匹配回填
	// （见 rememberConvertedStopSequences / fillNonStreamStopSequence）。
	if metadata, ok := claudeReq["metadata"].(map[string]any); ok {
		if userID := strings.TrimSpace(stringValue(metadata["user_id"])); userID != "" {
			responsesReq["user"] = userID
			// Claude 只有 user_id，Responses 里的安全审计字段一并还原。
			responsesReq["safety_identifier"] = userID
		}
	}
	if effort := claudeThinkingToResponsesEffort(claudeReq); effort != "" {
		responsesReq["reasoning"] = map[string]any{"effort": effort}
	}

	// Tools: Claude → Chat shape → Responses flat function tools.
	chatCarrier := map[string]any{}
	copyToolsField(claudeReq, chatCarrier, false)
	copyToolChoiceField(claudeReq, chatCarrier, false)
	copyChatToolsToResponses(chatCarrier, responsesReq)

	return responsesReq, nil
}

// mapResponsesStatusToClaudeStopReason maps Responses status / incomplete reason
// back to an Anthropic stop_reason.
func mapResponsesStatusToClaudeStopReason(status, incompleteReason string, hasToolUse bool) string {
	if hasToolUse {
		return "tool_use"
	}
	switch strings.TrimSpace(status) {
	case "incomplete":
		switch incompleteReason {
		case "max_output_tokens":
			return "max_tokens"
		case "content_filter":
			return "refusal"
		default:
			return "max_tokens"
		}
	default:
		return "end_turn"
	}
}

// responsesToClaudeResponseDirect converts a non-streamed Responses response
// directly into an Anthropic Messages response.
// responsesStatusFailure 描述一个没有 error 对象、但 status 表明失败的
// Responses 体；返回空串表示不是失败（或只是 max_output_tokens 这类正常截断）。
func responsesStatusFailure(payload map[string]any) string {
	status := strings.ToLower(strings.TrimSpace(stringValue(payload["status"])))
	if status == "" {
		return ""
	}
	reason := ""
	if details, ok := payload["incomplete_details"].(map[string]any); ok {
		reason = strings.ToLower(strings.TrimSpace(stringValue(details["reason"])))
	}
	if reason == "" {
		if errObj, ok := payload["error"].(map[string]any); ok {
			reason = strings.ToLower(strings.TrimSpace(firstNonEmpty(stringValue(errObj["code"]), stringValue(errObj["message"]))))
		}
	}
	switch status {
	case "failed", "cancelled", "canceled":
		if reason != "" {
			return "response " + status + ": " + reason
		}
		return "response " + status
	case "incomplete":
		// max_output_tokens 等正常截断不是错误，交给常规解析保留内容。
		if reason == "content_filter" {
			return "response incomplete: content_filter"
		}
	}
	return ""
}

func responsesToClaudeResponseDirect(responsesBody []byte, model string) ([]byte, TokenUsage, error) {
	var payload map[string]any
	if err := json.Unmarshal(responsesBody, &payload); err != nil {
		return nil, TokenUsage{}, err
	}
	if errorValue, ok := payload["error"]; ok && errorValue != nil {
		return responsesErrorValueToClaudeDirect(errorValue, model)
	}
	if detail := strings.TrimSpace(stringValue(payload["detail"])); detail != "" {
		return responsesErrorValueToClaudeDirect(detail, model)
	}
	// Responses 失败体有时没有 error 对象（"error": null）而是 status:"failed"
	// 加 incomplete_details：SubQ 的内容策略过滤就是这样返回的。不在这里把
	// 原因取出来，转换后会退化成 "upstream request failed" 占位符，日志和
	// 客户端都看不出到底为什么失败。
	if failure := responsesStatusFailure(payload); failure != "" {
		return responsesErrorValueToClaudeDirect(map[string]any{"type": "api_error", "message": failure}, model)
	}

	content := make([]any, 0, 4)
	hasToolUse := false
	if outputItems, ok := payload["output"].([]any); ok {
		for _, raw := range outputItems {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch stringValue(item["type"]) {
			case "message":
				if parts, ok := item["content"].([]any); ok {
					for _, rawPart := range parts {
						part, ok := rawPart.(map[string]any)
						if !ok {
							continue
						}
						switch stringValue(part["type"]) {
						case "output_text":
							if text := stringValue(part["text"]); text != "" {
								content = append(content, map[string]any{"type": "text", "text": text})
							}
						case "refusal":
							if text := stringValue(part["refusal"]); text != "" {
								content = append(content, map[string]any{"type": "text", "text": text})
							}
						}
					}
				}
			case "function_call":
				callID := sanitizeAnthropicToolUseID(stringValue(item["call_id"]))
				name := stringValue(item["name"])
				if name == "" {
					continue
				}
				content = append(content, map[string]any{
					"type":  "tool_use",
					"id":    callID,
					"name":  name,
					"input": parseJSONArguments(stringValue(item["arguments"])),
				})
				hasToolUse = true
			case "reasoning":
				// Prefer restoring a signed Anthropic thinking block when present.
				if block, ok := decodeAnthropicThinkingBlock(stringValue(item["encrypted_content"])); ok {
					content = append(content, block)
					continue
				}
				if summary, ok := item["summary"].([]any); ok {
					parts := make([]string, 0, len(summary))
					for _, s := range summary {
						sm, ok := s.(map[string]any)
						if !ok {
							continue
						}
						if stringValue(sm["type"]) == "summary_text" {
							if text := stringValue(sm["text"]); text != "" {
								parts = append(parts, text)
							}
						}
					}
					if text := strings.Join(parts, ""); text != "" {
						content = append(content, map[string]any{"type": "thinking", "thinking": text})
					}
				}
			}
		}
	}

	incompleteReason := ""
	if details, ok := payload["incomplete_details"].(map[string]any); ok {
		incompleteReason = stringValue(details["reason"])
	}
	stopReason := mapResponsesStatusToClaudeStopReason(stringValue(payload["status"]), incompleteReason, hasToolUse)
	usage := ParseResponsesUsage(responsesBody)

	id := stringValue(payload["id"])
	if id == "" {
		id = fmt.Sprintf("msg_%d", time.Now().UnixNano())
	} else if strings.HasPrefix(id, "resp_") {
		id = "msg_" + strings.TrimPrefix(id, "resp_")
	}

	response := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         firstNonEmpty(model, stringValue(payload["model"])),
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		// usage.InputTokens already includes the cache reads (see
		// normalizeInclusiveInputTokens), and Anthropic wants them separate, so
		// subtract them exactly once. Clamped through the shared helper: the old
		// inline subtraction fell back to the inclusive figure on underflow.
		"usage": map[string]any{
			"input_tokens":                claudeExclusiveInputTokens(usage, usage.CacheWriteTokens),
			"output_tokens":               usage.OutputTokens,
			"cache_read_input_tokens":     usage.CacheTokens,
			"cache_creation_input_tokens": usage.CacheWriteTokens,
		},
	}
	body, err := json.Marshal(response)
	return body, usage, err
}

func responsesErrorValueToClaudeDirect(errorValue any, model string) ([]byte, TokenUsage, error) {
	message, errorType := errorMessageFromValue(errorValue, "upstream request failed")
	body, err := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errorType, "message": message},
		"model": model,
	})
	return body, TokenUsage{}, err
}
