package gateway

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// Direct point-to-point conversion between OpenAI Responses and Anthropic
// (Claude) Messages, avoiding the lossy OpenAI-Chat intermediate representation.
//
// Ported (and adapted to this gateway's helpers) from cc-switch
// (github.com/farion1231/cc-switch, MIT License). See THIRD_PARTY_NOTICES.md.
// The key win over the Chat IR is preserving Anthropic signed thinking blocks
// round-trip via the opaque Responses `reasoning.encrypted_content` field, so a
// follow-up tool-result turn can replay the exact signed block upstream.

const anthropicThinkingEncryptedPrefix = "luca-anthropic-thinking-v1:"

// encodeAnthropicThinkingBlock stores a signed Anthropic thinking /
// redacted_thinking block inside an opaque, prefixed base64 string so it can be
// carried through Responses `reasoning.encrypted_content` and later replayed.
func encodeAnthropicThinkingBlock(block map[string]any) (string, bool) {
	switch stringValue(block["type"]) {
	case "thinking", "redacted_thinking":
	default:
		return "", false
	}
	raw, err := json.Marshal(block)
	if err != nil {
		return "", false
	}
	return anthropicThinkingEncryptedPrefix + base64.RawURLEncoding.EncodeToString(raw), true
}

// decodeAnthropicThinkingBlock reverses encodeAnthropicThinkingBlock. Non-matching
// (e.g. another provider's ciphertext) input yields ok=false.
func decodeAnthropicThinkingBlock(encrypted string) (map[string]any, bool) {
	encoded, ok := strings.CutPrefix(encrypted, anthropicThinkingEncryptedPrefix)
	if !ok {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false
	}
	var block map[string]any
	if err := json.Unmarshal(raw, &block); err != nil {
		return nil, false
	}
	switch stringValue(block["type"]) {
	case "thinking", "redacted_thinking":
		return block, true
	default:
		return nil, false
	}
}

// responsesReasoningItemFromAnthropicBlock builds a Responses `reasoning` output
// item that both surfaces a human-readable summary and preserves the signed
// block for replay.
func responsesReasoningItemFromAnthropicBlock(itemID string, block map[string]any) (map[string]any, bool) {
	encrypted, ok := encodeAnthropicThinkingBlock(block)
	if !ok {
		return nil, false
	}
	summary := []any{}
	if text := stringValue(block["thinking"]); text != "" {
		summary = append(summary, map[string]any{"type": "summary_text", "text": text})
	}
	return map[string]any{
		"id":                itemID,
		"type":              "reasoning",
		"summary":           summary,
		"encrypted_content": encrypted,
	}, true
}

// mapAnthropicStopReasonToStatus maps Anthropic stop_reason to the Responses
// (status, incomplete_details.reason) pair.
func mapAnthropicStopReasonToStatus(stopReason string) (string, string) {
	switch strings.TrimSpace(stopReason) {
	case "max_tokens", "model_context_window_exceeded":
		return "incomplete", "max_output_tokens"
	case "refusal":
		return "incomplete", "content_filter"
	default:
		return "completed", ""
	}
}

func _directResponsesClaudeMarker() { _ = fmt.Sprint }

// isThinkingOnlyEmptyOutput reports the "silent thinking-only" upstream bug:
// the turn is reported as fully completed (not truncated by max_tokens or a
// refusal) yet produced no visible output at all — every output item is a
// reasoning (thinking/redacted_thinking) block, or there are none. A completed
// turn with zero visible text/tool_use is never a legitimate answer, so this
// is treated as retry-worthy rather than delivered to the client as a silent
// non-response. See errThinkingOnlyEmptyResponse for the retry wiring.
func isThinkingOnlyEmptyOutput(status string, output []map[string]any) bool {
	if status != "completed" {
		return false
	}
	for _, item := range output {
		if stringValue(item["type"]) != "reasoning" {
			return false
		}
	}
	return true
}

func isMeaningfulText(text string) bool {
	return strings.TrimSpace(text) != ""
}

// pushClaudeBlock appends a content block to the last message when it already
// belongs to role, otherwise starts a new message. Anthropic requires content to
// be a block array here (we always build arrays and normalize later).
func pushClaudeBlock(messages *[]map[string]any, role string, block map[string]any) {
	if n := len(*messages); n > 0 {
		last := (*messages)[n-1]
		if stringValue(last["role"]) == role {
			blocks, _ := last["content"].([]any)
			last["content"] = append(blocks, block)
			return
		}
	}
	*messages = append(*messages, map[string]any{
		"role":    role,
		"content": []any{block},
	})
}

// pushClaudeToolResult always attaches tool_result blocks to a user message,
// merging consecutive results into the same user turn.
func pushClaudeToolResult(messages *[]map[string]any, block map[string]any) {
	if n := len(*messages); n > 0 {
		last := (*messages)[n-1]
		if stringValue(last["role"]) == "user" {
			blocks, _ := last["content"].([]any)
			last["content"] = append(blocks, block)
			return
		}
	}
	*messages = append(*messages, map[string]any{
		"role":    "user",
		"content": []any{block},
	})
}

// responsesContentPartToClaudeBlock converts one Responses content part
// (input_text/output_text/input_image/input_file/text) into a Claude content block.
func responsesContentPartToClaudeBlock(part map[string]any) map[string]any {
	switch stringValue(part["type"]) {
	case "input_text", "output_text", "text":
		if text := stringValue(part["text"]); isMeaningfulText(text) {
			return map[string]any{"type": "text", "text": text}
		}
	case "input_image":
		if chatBlock := responsesInputBlockToChat(part); chatBlock != nil {
			if claude := openAIImageURLBlockToClaude(chatBlock); claude != nil {
				return claude
			}
		}
	case "input_file":
		return responsesInputFileToClaudeBlock(part)
	}
	return nil
}

// responsesInputToClaudeMessages re-nests the flat Responses input[] back into
// Anthropic messages, restoring signed thinking blocks from encrypted_content.
// When ctx is non-nil, namespace-qualified / custom / tool_search calls are
// flattened to Claude tool_use names that match the request-side tool list.
func responsesInputToClaudeMessages(input any, ctx *codexToolContext) []map[string]any {
	messages := make([]map[string]any, 0, 8)
	switch typed := input.(type) {
	case string:
		if isMeaningfulText(typed) {
			messages = append(messages, map[string]any{
				"role":    "user",
				"content": []any{map[string]any{"type": "text", "text": typed}},
			})
		}
	case []any:
		for _, raw := range typed {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch stringValue(item["type"]) {
			case "function_call", "custom_tool_call", "tool_search_call":
				itemType := stringValue(item["type"])
				callID := sanitizeAnthropicToolUseID(firstNonEmpty(stringValue(item["call_id"]), stringValue(item["id"])))
				name := stringValue(item["name"])
				namespace := stringValue(item["namespace"])
				if itemType == "tool_search_call" && name == "" {
					name = codexToolSearchProxyName
				}
				flat := name
				if ctx != nil {
					flat = ctx.flatNameForCall(name, namespace)
				} else if namespace != "" {
					flat = flattenNamespaceToolName(namespace, name)
				}
				if flat == "" {
					continue
				}
				pushClaudeBlock(&messages, "assistant", map[string]any{
					"type":  "tool_use",
					"id":    callID,
					"name":  flat,
					"input": toolCallInputForClaude(item, itemType),
				})
			case "function_call_output", "custom_tool_call_output", "tool_search_output":
				callID := sanitizeAnthropicToolUseID(stringValue(item["call_id"]))
				if callID == "" {
					continue
				}
				result := map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     toolResultContentToString(item["output"]),
				}
				// Responses 的 function_call_output 可能带 is_error；Claude 有
				// 自己的失败标记，别让失败的结果看起来是成功。
				if failed, ok := item["is_error"].(bool); ok && failed {
					result["is_error"] = true
				}
				pushClaudeToolResult(&messages, result)
			case "additional_tools":
				// Tools already merged via collectAdditionalToolsFromInput; not a message.
				continue
			case "agent_message":
				if text := responsesAgentMessagePlainText(item); isMeaningfulText(text) {
					pushClaudeBlock(&messages, "user", map[string]any{"type": "text", "text": text})
				}
			case "reasoning":
				if block, ok := decodeAnthropicThinkingBlock(stringValue(item["encrypted_content"])); ok {
					pushClaudeBlock(&messages, "assistant", block)
				}
			case "input_text", "output_text", "text", "input_image", "input_file":
				role := firstNonEmpty(stringValue(item["role"]), "user")
				if role != "assistant" {
					role = "user"
				}
				if block := responsesContentPartToClaudeBlock(item); block != nil {
					pushClaudeBlock(&messages, role, block)
				}
			default:
				// message item or an item carrying a role + content
				role := firstNonEmpty(stringValue(item["role"]), "user")
				if role != "assistant" {
					role = "user"
				}
				switch content := item["content"].(type) {
				case string:
					if isMeaningfulText(content) {
						pushClaudeBlock(&messages, role, map[string]any{"type": "text", "text": content})
					}
				case []any:
					for _, rawPart := range content {
						part, ok := rawPart.(map[string]any)
						if !ok {
							continue
						}
						if block := responsesContentPartToClaudeBlock(part); block != nil {
							pushClaudeBlock(&messages, role, block)
						}
					}
				}
			}
		}
	}
	return messages
}

// pairClaudeToolUsesWithResults gives every tool_use a matching tool_result,
// in the user message that follows it. Anthropic rejects a request where an
// assistant tool_use has no result ("tool_use ids were found without
// tool_result blocks immediately after"), which happens whenever the turn was
// interrupted or cancelled after the call but before the result came back, or
// when a client sends only the call. The stand-in text says plainly that no
// output exists, so the model does not read a fake success as a real one.
func pairClaudeToolUsesWithResults(messages []map[string]any) []map[string]any {
	synthetic := "[The result of this tool call is unavailable: the turn was interrupted before it returned output.]"
	answered := make(map[string]struct{}, len(messages))
	for _, msg := range messages {
		if stringValue(msg["role"]) != "user" {
			continue
		}
		blocks, _ := msg["content"].([]any)
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok || stringValue(block["type"]) != "tool_result" {
				continue
			}
			if id := stringValue(block["tool_use_id"]); id != "" {
				answered[id] = struct{}{}
			}
		}
	}

	for i := 0; i < len(messages); i++ {
		if stringValue(messages[i]["role"]) != "assistant" {
			continue
		}
		blocks, _ := messages[i]["content"].([]any)
		var missing []any
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok || stringValue(block["type"]) != "tool_use" {
				continue
			}
			id := stringValue(block["id"])
			if id == "" {
				continue
			}
			if _, ok := answered[id]; ok {
				continue
			}
			missing = append(missing, map[string]any{
				"type":        "tool_result",
				"tool_use_id": id,
				"content":     synthetic,
			})
			answered[id] = struct{}{}
		}
		if len(missing) == 0 {
			continue
		}
		// Results belong in the next user message for exactly this assistant
		// call. Anything else there (next turn's text) goes after them.
		if i+1 < len(messages) && stringValue(messages[i+1]["role"]) == "user" {
			next, _ := messages[i+1]["content"].([]any)
			messages[i+1]["content"] = append(missing, next...)
			continue
		}
		insert := map[string]any{"role": "user", "content": missing}
		messages = append(messages, nil)
		copy(messages[i+2:], messages[i+1:])
		messages[i+1] = insert
		i++
	}
	return messages
}

// dropTrailingAssistantThinking removes thinking / redacted_thinking blocks
// that would otherwise terminate an assistant message. Anthropic rejects such
// requests ("The final block in an assistant message cannot be `thinking`"),
// which happens when a turn was interrupted after reasoning but before any
// text/tool_use output (the client then replays reasoning followed directly by
// a user message). Trailing thinking is never re-read by the model, so
// dropping it is lossless; assistant messages left empty are removed and any
// resulting same-role adjacency is merged back into one message.
//
// A redacted_thinking block is the exception: it carries the upstream ciphertext
// that a later turn has to replay, so when it would be dropped the assistant
// message is kept with an empty thinking block in its place — valid to send,
// and the original stays in the history instead of being silently lost.
func dropTrailingAssistantThinking(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		if stringValue(msg["role"]) == "assistant" {
			if blocks, ok := msg["content"].([]any); ok {
				trimmed := len(blocks)
				for trimmed > 0 {
					block, ok := blocks[trimmed-1].(map[string]any)
					if !ok {
						break
					}
					blockType := stringValue(block["type"])
					if blockType != "thinking" && blockType != "redacted_thinking" {
						break
					}
					trimmed--
				}
				if trimmed == 0 {
					// Thinking-only assistant turn (interrupted). If any of it was
					// redacted, keep one empty thinking placeholder so the turn keeps
					// its place; otherwise there is nothing worth sending.
					hadRedacted := false
					for _, raw := range blocks {
						if block, ok := raw.(map[string]any); ok && stringValue(block["type"]) == "redacted_thinking" {
							hadRedacted = true
							break
						}
					}
					if !hadRedacted {
						continue
					}
					msg["content"] = []any{map[string]any{"type": "thinking", "thinking": ""}}
				} else {
					msg["content"] = blocks[:trimmed]
				}
			}
		}
		if n := len(out); n > 0 && stringValue(out[n-1]["role"]) == stringValue(msg["role"]) {
			prevBlocks, prevOK := out[n-1]["content"].([]any)
			curBlocks, curOK := msg["content"].([]any)
			if prevOK && curOK {
				out[n-1]["content"] = append(prevBlocks, curBlocks...)
				continue
			}
		}
		out = append(out, msg)
	}
	return mergeAdjacentClaudeMessages(out)
}

// mergeAdjacentClaudeMessages joins consecutive same-role messages, which
// Anthropic rejects when sent separately.
func mergeAdjacentClaudeMessages(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		if n := len(out); n > 0 && stringValue(out[n-1]["role"]) == stringValue(msg["role"]) {
			prevBlocks, prevOK := out[n-1]["content"].([]any)
			curBlocks, curOK := msg["content"].([]any)
			if prevOK && curOK {
				out[n-1]["content"] = append(prevBlocks, curBlocks...)
				continue
			}
		}
		out = append(out, msg)
	}
	return out
}

// ensureLeadingClaudeUser guarantees the first message is from the user, as
// required by Anthropic /v1/messages. Compacted/resumed sessions may start with
// an assistant/tool_use turn.
func ensureLeadingClaudeUser(messages []map[string]any) []map[string]any {
	if len(messages) == 0 {
		return messages
	}
	if stringValue(messages[0]["role"]) == "user" {
		return messages
	}
	lead := map[string]any{
		"role":    "user",
		"content": []any{map[string]any{"type": "text", "text": "."}},
	}
	return append([]map[string]any{lead}, messages...)
}

// responsesToClaudeRequestDirect converts a Responses request directly into an
// Anthropic Messages request (no OpenAI-Chat intermediate). Thinking/effort
// mapping reuses the existing Chat↔Claude helpers so behavior stays consistent.
// The returned codexToolContext must be reused on the response hop so namespace /
// custom / tool_search identity can be restored for Codex.
func responsesToClaudeRequestDirect(responsesReq map[string]any, model string, maxTokensOverride int) (map[string]any, *codexToolContext, error) {
	claudeReq := map[string]any{"model": model}
	toolCtx := buildCodexToolContextFromRequest(responsesReq)

	if instructions := strings.TrimSpace(stringValue(responsesReq["instructions"])); instructions != "" {
		claudeReq["system"] = instructions
	}

	messages := responsesInputToClaudeMessages(responsesReq["input"], toolCtx)
	// Re-nest same-role messages first: a result inserted at the end of history
	// must not be merged into the assistant message it answers.
	messages = mergeAdjacentClaudeMessages(messages)
	messages = pairClaudeToolUsesWithResults(messages)
	messages = dropTrailingAssistantThinking(messages)
	messages = ensureLeadingClaudeUser(messages)
	if len(messages) == 0 {
		return nil, toolCtx, fmt.Errorf("responses request has no usable input items")
	}
	claudeMessages := make([]any, 0, len(messages))
	for _, m := range messages {
		claudeMessages = append(claudeMessages, m)
	}
	claudeReq["messages"] = claudeMessages

	// 预算：密钥覆盖 / 模型默认为硬顶；客户端 max_output_tokens 只能下调。
	claudeReq["max_tokens"] = resolveClaudeMaxTokensFromResponses(responsesReq, model, maxTokensOverride)
	if stream, ok := responsesReq["stream"].(bool); ok && stream {
		claudeReq["stream"] = true
	} else {
		claudeReq["stream"] = false
	}
	copyClaudeSamplingTo(responsesReq, claudeReq, "temperature", "top_p", "top_k")
	if stop := responsesStopToClaudeSequences(responsesReq); len(stop) > 0 {
		claudeReq["stop_sequences"] = toAnySliceOfStrings(stop)
	}
	if user := strings.TrimSpace(stringValue(responsesReq["user"])); user != "" {
		claudeReq["metadata"] = map[string]any{"user_id": user}
	}
	// Responses 的 safety_identifier 与 metadata.user_id 同义（终端用户标识），
	// 一起来时不覆盖已有的 user_id；Claude 回 Responses 时再还原（D32-6）。
	if id := strings.TrimSpace(stringValue(responsesReq["safety_identifier"])); id != "" {
		metadata, _ := claudeReq["metadata"].(map[string]any)
		if metadata == nil {
			metadata = map[string]any{}
		}
		if strings.TrimSpace(stringValue(metadata["user_id"])) == "" {
			metadata["user_id"] = id
		}
		claudeReq["metadata"] = metadata
	}

	// Tools: flatten Codex namespace / tool_search / custom into Claude tools.
	if tools := toolCtx.ClaudeTools(); len(tools) > 0 {
		claudeReq["tools"] = tools
	}
	if allowed, mode, ok := responsesAllowedToolsChoice(responsesReq["tool_choice"]); ok {
		// tool_choice={"type":"allowed_tools","mode":…,"tools":[…]}：只有列出的
		// 工具能调。Anthropic 的 tool_choice 只有 type/name/disable_parallel_tool_use，
		// 没有 allowed_tools 字段——把白名单塞进 tool_choice 会被上游 400。白名单
		// 的效果完全由收窄 tools 数组达成，tool_choice 只保留 Claude 认识的形状。
		narrowed := claudeReq["tools"]
		if tools, isList := narrowed.([]any); isList {
			narrowed = narrowClaudeTools(tools, allowed)
		} else if tools, isList := narrowed.([]map[string]any); isList {
			list := make([]any, 0, len(tools))
			for _, tool := range tools {
				list = append(list, tool)
			}
			narrowed = narrowClaudeTools(list, allowed)
		}
		if narrowed != nil {
			claudeReq["tools"] = narrowed
		}
		narrowedTools, _ := narrowed.([]any)
		// 只剩一个工具都没有时不强制调用：mode=required 在 Claude 里是 any，
		// 白名单把工具全收掉之后再 any 会要求调一个不存在的工具。
		claudeMode := "auto"
		if mode == "required" && len(narrowedTools) > 0 {
			claudeMode = "any"
		}
		if claudeMode != "auto" || responsesReq["parallel_tool_calls"] != nil {
			claudeReq["tool_choice"] = map[string]any{"type": claudeMode}
		}
	} else if rawChoice, exists := responsesReq["tool_choice"]; exists || responsesReq["parallel_tool_calls"] != nil {
		normalized := toolCtx.normalizeToolChoice(rawChoice)
		chatCarrier := map[string]any{}
		if normalized != nil {
			chatCarrier["tool_choice"] = normalized
		}
		if value, exists := responsesReq["parallel_tool_calls"]; exists {
			chatCarrier["parallel_tool_calls"] = value
		}
		copyToolChoiceField(chatCarrier, claudeReq, true)
	}

	// reasoning.effort → Claude thinking (reuse the shared mapping).
	if reasoning, ok := responsesReq["reasoning"].(map[string]any); ok {
		if effort := normalizeReasoningEffort(stringValue(reasoning["effort"])); effort != "" {
			carrier := map[string]any{"reasoning_effort": effort}
			applyOpenAIThinkingToClaudeRequest(carrier, claudeReq, model)
		}
	} else if claudeModelRequiresAdaptiveThinking(model) {
		// Model requires adaptive thinking even without an explicit effort.
		applyAdaptiveThinking(claudeReq, "high")
		normalizeClaudeTemperatureForThinking(claudeReq)
	}

	// text.format → output_config.format (merge after thinking so effort is kept).
	applyResponsesTextFormatToClaude(responsesReq, claudeReq)
	applyResponsesParallelToolCallsToClaude(responsesReq, claudeReq)
	// Responses 客户端不写 Claude 的缓存断点，转换后补上对话末端的断点。
	applyClaudeCacheMarks(claudeReq, responsesReq["cache_control"])

	return claudeReq, toolCtx, nil
}

// sanitizeResponsesToolName restores the client's original tool name (pre-cloak)
// so the client (Codex) recognizes its own tool. Reuses resolveOpenAIToolNameFromClaude.
func sanitizeResponsesToolName(claudeName string, clientToolNames map[string]struct{}) string {
	return resolveOpenAIToolNameFromClaude(claudeName, clientToolNames)
}

// claudeToResponsesResponseDirect converts a non-streamed Anthropic Messages
// response directly into a Responses response, preserving signed thinking blocks
// as reasoning items and restoring client tool names / Codex namespace identity.
func claudeToResponsesResponseDirect(claudeBody []byte, model string, toolCtx *codexToolContext, clientStopSequences ...string) ([]byte, TokenUsage, error) {
	var payload map[string]any
	if err := json.Unmarshal(claudeBody, &payload); err != nil {
		return nil, TokenUsage{}, err
	}
	if errorValue, ok := payload["error"]; ok {
		return claudeErrorValueToResponsesDirect(errorValue, model)
	}
	if stringValue(payload["type"]) == "error" {
		return claudeErrorValueToResponsesDirect(payload, model)
	}

	id := stringValue(payload["id"])
	responseID := "resp_luca"
	switch {
	case id == "":
	case strings.HasPrefix(id, "resp_"):
		responseID = id
	default:
		responseID = "resp_" + id
	}

	output := make([]map[string]any, 0, 4)
	textParts := make([]any, 0, 4)
	flushText := func() {
		if len(textParts) == 0 {
			return
		}
		idx := len(output)
		output = append(output, map[string]any{
			"id":      fmt.Sprintf("%s_msg_%d", responseID, idx),
			"type":    "message",
			"status":  "completed",
			"role":    "assistant",
			"content": textParts,
		})
		textParts = make([]any, 0, 4)
	}

	clientNames := map[string]struct{}(nil)
	if toolCtx != nil {
		clientNames = toolCtx.ClientToolNames()
	}

	if blocks, ok := payload["content"].([]any); ok {
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch stringValue(block["type"]) {
			case "text":
				if text := stringValue(block["text"]); text != "" {
					textParts = append(textParts, map[string]any{
						"type":        "output_text",
						"text":        text,
						"annotations": []any{},
					})
				}
			case "tool_use":
				flushText()
				callID := sanitizeResponsesCallID(stringValue(block["id"]))
				claudeName := stringValue(block["name"])
				args := "{}"
				if input := block["input"]; input != nil {
					if raw, err := json.Marshal(input); err == nil {
						args = string(raw)
					}
				}
				itemID := fmt.Sprintf("%s_call_%d", responseID, len(output))
				if toolCtx != nil {
					output = append(output, toolCtx.buildResponsesToolCallItem(itemID, callID, claudeName, args, "completed"))
				} else {
					output = append(output, map[string]any{
						"id":        itemID,
						"type":      "function_call",
						"status":    "completed",
						"call_id":   callID,
						"name":      sanitizeResponsesToolName(claudeName, clientNames),
						"arguments": args,
					})
				}
			case "thinking", "redacted_thinking":
				flushText()
				if item, ok := responsesReasoningItemFromAnthropicBlock(fmt.Sprintf("rs_%s_%d", responseID, len(output)), block); ok {
					output = append(output, item)
				}
			}
		}
	}
	flushText()

	status, incompleteReason := mapAnthropicStopReasonToStatus(stringValue(payload["stop_reason"]))
	usage := ParseClaudeUsage(claudeBody)

	if len(output) <= 1 {
		dumpNearEmptyConvertedResponse("non_stream", model, claudeBody, map[string]any{
			"status":        status,
			"stop_reason":   stringValue(payload["stop_reason"]),
			"output_len":    len(output),
			"output_types":  outputItemTypes(output),
			"output_tokens": usage.OutputTokens,
		})
	}

	if isThinkingOnlyEmptyOutput(status, output) {
		return nil, usage, fmt.Errorf("claude response completed with no visible output (stop_reason=%q): %w",
			stringValue(payload["stop_reason"]), errThinkingOnlyEmptyResponse)
	}

	response := map[string]any{
		"id":         responseID,
		"object":     "response",
		"created_at": 0,
		"status":     status,
		"model":      firstNonEmpty(model, stringValue(payload["model"])),
		"output":     output,
		"usage": func() map[string]any {
			u := responsesUsagePayload(usage)
			u["output_tokens_details"] = map[string]any{"reasoning_tokens": 0}
			return u
		}(),
	}
	if incompleteReason != "" {
		response["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	// Claude 按停止序列停下（stop_sequence）在 Responses 里没有对应状态；正文
	// 以客户端要的序列结尾时报 completed，并带上命中的序列。被截断（incomplete）
	// 的 turn 不在此列：状态归状态，序列照报，但截断不能被说成正常结束。
	if blocks, ok := payload["content"].([]any); ok {
		if matched := matchedStopSequence(claudeBlocksVisibleText(blocks), clientStopSequences); matched != "" {
			if status == "completed" {
				response["stop_sequence"] = matched
			}
		}
	}

	body, err := json.Marshal(response)
	return body, usage, err
}

func claudeErrorValueToResponsesDirect(errorValue any, model string) ([]byte, TokenUsage, error) {
	message, errorType := errorMessageFromValue(errorValue, "upstream request failed")
	body, err := json.Marshal(map[string]any{
		"id":         fmt.Sprintf("resp_%d", 0),
		"object":     "response",
		"created_at": 0,
		"status":     "failed",
		"model":      model,
		"error": map[string]any{
			"type":    errorType,
			"message": message,
		},
	})
	return body, TokenUsage{}, err
}
