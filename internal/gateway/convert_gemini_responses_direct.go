package gateway

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 本文件实现 OpenAI Responses ↔ Gemini 原生协议的 1-hop 直接转换（无 OpenAI Chat 中间跳）：
// - 方向 1（Responses 客户端 → Gemini 上游）：responsesToGeminiRequestDirect、geminiToResponsesResponseDirect
// - 方向 2（Gemini 客户端 → Responses 上游）：geminiToResponsesRequestDirect、responsesToGeminiResponseDirect

const geminiThinkingEncryptedPrefix = "luca-gemini-thinking-v1:"

// encodeGeminiThinkingPart 将 Gemini 的 thought 文本与 thoughtSignature 编码为
// Responses reasoning.encrypted_content 载荷，以便跨轮回放签名而不透出给非 Gemini 上游。
func encodeGeminiThinkingPart(text, signature string) (string, bool) {
	if strings.TrimSpace(signature) == "" {
		return "", false
	}
	raw, err := json.Marshal(map[string]any{
		"text":              text,
		"thought":           true,
		"thought_signature": signature,
	})
	if err != nil {
		return "", false
	}
	return geminiThinkingEncryptedPrefix + base64.RawURLEncoding.EncodeToString(raw), true
}

// decodeGeminiThinkingPart 解析 Responses reasoning.encrypted_content 中由本网关封装的
// Gemini 思考签名块；非本前缀（例如 OpenAI / Anthropic 密文）返回 false，避免跨后端签名 400。
func decodeGeminiThinkingPart(encrypted string) (text string, signature string, ok bool) {
	encoded, matched := strings.CutPrefix(strings.TrimSpace(encrypted), geminiThinkingEncryptedPrefix)
	if !matched || encoded == "" {
		return "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", "", false
	}
	sig := strings.TrimSpace(firstNonEmpty(stringValue(payload["thought_signature"]), stringValue(payload["thoughtSignature"])))
	if sig == "" {
		return "", "", false
	}
	return stringValue(payload["text"]), sig, true
}

// geminiThoughtsTokenCount 读取 Gemini usageMetadata 中的 thoughtsTokenCount。
func geminiThoughtsTokenCount(meta map[string]any) int64 {
	if meta == nil {
		return 0
	}
	thoughts, _ := intFromAny(meta["thoughtsTokenCount"])
	return int64(thoughts)
}

// responsesReasoningTokenCount 读取 Responses usage.output_tokens_details.reasoning_tokens。
func responsesReasoningTokenCount(usageValue map[string]any) int64 {
	if usageValue == nil {
		return 0
	}
	if details, ok := usageValue["output_tokens_details"].(map[string]any); ok {
		return int64FromAny(details["reasoning_tokens"])
	}
	return 0
}

// responsesToGeminiRequestDirect 直接把 OpenAI Responses 请求转为 Gemini generateContent 请求，
// 通过 codexToolContext 保留 Codex custom / namespace / tool_search 工具身份与命名空间上下文，
// 并借助 geminiShadows 完成工具调用补全与 thoughtSignature 跨轮回放。
func responsesToGeminiRequestDirect(responsesReq map[string]any, model string, scope geminiShadowScope) (map[string]any, *codexToolContext, error) {
	if responsesReq == nil {
		return nil, nil, fmt.Errorf("responses request is empty")
	}
	// 先按会话恢复缺失的 function_call，避免客户端只传 function_call_output 导致孤儿结果。
	geminiShadows.enrichResponsesInput(scope, responsesReq)
	toolCtx := buildCodexToolContextFromRequest(responsesReq)

	systemTexts := make([]string, 0, 4)
	if instructions := strings.TrimSpace(stringValue(responsesReq["instructions"])); instructions != "" {
		systemTexts = append(systemTexts, instructions)
	}

	contents, currentTurnStart, err := responsesInputToGeminiContentsDirect(responsesReq["input"], model, scope, toolCtx, &systemTexts)
	if err != nil {
		return nil, toolCtx, err
	}
	contents, currentTurnStart = mergeGeminiContentsDirect(contents, currentTurnStart)
	contents = ensureGeminiEndsWithUser(contents)
	if claudeGeminiRequiresThoughtSignature(model) && currentTurnStart < len(contents) {
		claudeGeminiFillSkipThoughtSignatures(contents[currentTurnStart:])
	}

	geminiReq := map[string]any{
		"contents": contents,
	}
	if len(systemTexts) > 0 {
		parts := make([]any, 0, len(systemTexts))
		for _, text := range systemTexts {
			if strings.TrimSpace(text) != "" {
				parts = append(parts, map[string]any{"text": text})
			}
		}
		if len(parts) > 0 {
			geminiReq["systemInstruction"] = map[string]any{"parts": parts}
		}
	}

	if genConfig := responsesGeminiBuildGenerationConfig(responsesReq, model); len(genConfig) > 0 {
		geminiReq["generationConfig"] = genConfig
	}

	if decls := responsesGeminiBuildToolDeclarations(responsesReq, toolCtx); len(decls) > 0 {
		geminiReq["tools"] = []any{map[string]any{"functionDeclarations": decls}}
	}

	if rawChoice, exists := responsesReq["tool_choice"]; exists && rawChoice != nil {
		normalizedChoice := rawChoice
		if toolCtx != nil {
			normalizedChoice = toolCtx.normalizeToolChoice(rawChoice)
		}
		if toolConfig, choiceErr := responsesGeminiMapToolChoice(normalizedChoice); choiceErr != nil {
			return nil, toolCtx, choiceErr
		} else if len(toolConfig) > 0 {
			geminiReq["toolConfig"] = toolConfig
		}
	}

	return geminiReq, toolCtx, nil
}

// mergeGeminiContentsDirect 合并连续同角色内容，但遵循 cc-switch #9450 规则：
// 不把普通用户文本合并进承载 functionResponse 的 user turn，保证工具结果轮边界清晰。
func mergeGeminiContentsDirect(contents []any, currentTurnStart int) ([]any, int) {
	merged := make([]any, 0, len(contents))
	adjustedStart := 0
	for idx, raw := range contents {
		if idx == currentTurnStart {
			adjustedStart = len(merged)
		}
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := stringValue(item["role"])
		parts, _ := item["parts"].([]any)
		if len(parts) == 0 {
			continue
		}
		if len(merged) > 0 {
			prev, _ := merged[len(merged)-1].(map[string]any)
			if stringValue(prev["role"]) == role {
				prevHasFR := claudeGeminiHasFunctionResponse(prev)
				currHasFR := claudeGeminiHasFunctionResponse(item)
				if role != "user" || prevHasFR == currHasFR {
					prevParts, _ := prev["parts"].([]any)
					prev["parts"] = append(prevParts, parts...)
					continue
				}
			}
		}
		merged = append(merged, map[string]any{"role": role, "parts": parts})
	}
	if currentTurnStart >= len(contents) {
		adjustedStart = len(merged)
	}
	return merged, adjustedStart
}

// responsesGeminiBatchCall 记录当前未闭合工具调用批中的一次调用配对键。
type responsesGeminiBatchCall struct {
	matchKey string
}

// responsesGeminiBatchResp 记录当前未闭合工具调用批中的一次工具返回 part 及其配对键。
type responsesGeminiBatchResp struct {
	matchKey string
	frPart   map[string]any
}

// responsesGeminiDeferredItem 记录批未闭合期间暂存的后续消息，待工具批闭合后按原顺序输出。
type responsesGeminiDeferredItem struct {
	item        map[string]any
	isTurnStart bool
}

// responsesInputToGeminiContentsDirect 把 Responses input（字符串或 item 数组）直接映射为 Gemini contents，
// 收集前导 system/developer 消息到 systemTexts，并处理中段 system、并行 function_call_output 与多模态附件。
// 当多工具调用间夹杂部分已返回结果（如子 Agent fork 插入的 aborted function_call_output）时，
// 通过未闭合工具调用批对齐输出为单一 model(calls) -> user(responses)，避免轮次失衡触发 400。
func responsesInputToGeminiContentsDirect(input any, model string, scope geminiShadowScope, toolCtx *codexToolContext, systemTexts *[]string) ([]any, int, error) {
	switch typed := input.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil, 0, fmt.Errorf("responses request has empty input")
		}
		return []any{map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"text": typed}},
		}}, 0, nil
	case []any:
		supportsMultimodal := claudeGeminiSupportsMultimodalFunctionResponse(model)
		contents := make([]any, 0, len(typed))
		toolNameByID := make(map[string]string)
		thoughtSigByID := make(map[string]string)
		futureOutputs := make(map[string]int)

		// 预扫描所有调用项与返回项：建立 call_id → 扁平工具名/签名 索引，并统计各配对键剩余的 output 数量。
		for _, raw := range typed {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			itemType := strings.TrimSpace(stringValue(entry["type"]))
			switch itemType {
			case "function_call", "custom_tool_call", "tool_search_call":
				callID := sanitizeResponsesCallID(firstNonEmpty(stringValue(entry["call_id"]), stringValue(entry["id"])))
				if callID == "" {
					continue
				}
				name := stringValue(entry["name"])
				namespace := stringValue(entry["namespace"])
				if itemType == "tool_search_call" && name == "" {
					name = codexToolSearchProxyName
				}
				flat := name
				if toolCtx != nil {
					flat = toolCtx.flatNameForCall(name, namespace)
				} else if namespace != "" {
					flat = flattenNamespaceToolName(namespace, name)
				}
				if flat != "" {
					toolNameByID[callID] = flat
				}
				if sig := firstNonEmpty(stringValue(entry["thought_signature"]), stringValue(entry["thoughtSignature"])); sig != "" {
					thoughtSigByID[callID] = sig
				}
			case "function_call_output", "custom_tool_call_output", "tool_search_output":
				callID := sanitizeResponsesCallID(stringValue(entry["call_id"]))
				if callID == "" {
					continue
				}
				strippedID, _ := splitGeminiToolSignature(callID)
				matchKey := firstNonEmpty(strippedID, callID)
				futureOutputs[matchKey]++
			}
		}

		sawNonSystem := false
		currentTurnStart := 0
		expectedOutputs := make(map[string]int)
		pendingExpected := 0
		var batchModelParts []any
		var batchCalls []responsesGeminiBatchCall
		var batchResps []responsesGeminiBatchResp
		var batchTrailingMedia []map[string]any
		var deferredAfterBatch []responsesGeminiDeferredItem

		// flushPendingToolBatch 把当前活跃的工具调用批一次性输出为成对的 model(calls) 与 user(responses)，
		// 再按原顺序追加批内附带的多模态媒体和被延后的文本/系统消息。
		flushPendingToolBatch := func() {
			if len(batchModelParts) > 0 {
				contents = append(contents, map[string]any{
					"role":  "model",
					"parts": batchModelParts,
				})
			}
			if len(batchResps) > 0 {
				used := make([]bool, len(batchResps))
				orderedRespParts := make([]any, 0, len(batchResps))
				// 按 batchCalls 的原始调用顺序稳定对齐 functionResponse，保留同名/同键一一配对。
				for _, bc := range batchCalls {
					for idx, br := range batchResps {
						if used[idx] || br.matchKey != bc.matchKey {
							continue
						}
						used[idx] = true
						orderedRespParts = append(orderedRespParts, br.frPart)
						break
					}
				}
				for idx, br := range batchResps {
					if !used[idx] {
						orderedRespParts = append(orderedRespParts, br.frPart)
					}
				}
				contents = append(contents, map[string]any{
					"role":  "user",
					"parts": orderedRespParts,
				})
			}
			for _, mediaMsg := range batchTrailingMedia {
				contents = append(contents, mediaMsg)
			}
			for _, deferred := range deferredAfterBatch {
				contents = append(contents, deferred.item)
				if deferred.isTurnStart {
					currentTurnStart = len(contents)
				}
			}
			batchModelParts = nil
			batchCalls = nil
			batchResps = nil
			batchTrailingMedia = nil
			deferredAfterBatch = nil
			clear(expectedOutputs)
			pendingExpected = 0
		}

		for _, raw := range typed {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			itemType := strings.TrimSpace(stringValue(entry["type"]))
			switch itemType {
			case "additional_tools":
				// 工具定义已由 buildCodexToolContextFromRequest 提取。
				continue

			case "reasoning":
				// 仅当推理项携带明确属于当前 Gemini 域的 thoughtSignature 或本网关封装密文时才保留，
				// 避免跨后端密文/签名透传到 Gemini 触发 400。
				decodedText, sig, ok := decodeGeminiThinkingPart(stringValue(entry["encrypted_content"]))
				if !ok {
					sig = firstNonEmpty(stringValue(entry["thought_signature"]), stringValue(entry["thoughtSignature"]))
				}
				if sig == "" {
					continue
				}
				summaryText := firstNonEmpty(responsesGeminiExtractReasoningSummary(entry), decodedText)
				if summaryText == "" {
					continue
				}
				sawNonSystem = true
				thoughtPart := map[string]any{
					"text":             summaryText,
					"thought":          true,
					"thoughtSignature": sig,
				}
				if pendingExpected > 0 {
					batchModelParts = append(batchModelParts, thoughtPart)
				} else {
					contents = append(contents, map[string]any{
						"role":  "model",
						"parts": []any{thoughtPart},
					})
				}
				continue

			case "agent_message":
				if text := strings.TrimSpace(responsesAgentMessagePlainText(entry)); text != "" {
					sawNonSystem = true
					msg := map[string]any{
						"role":  "user",
						"parts": []any{map[string]any{"text": text}},
					}
					if pendingExpected > 0 {
						deferredAfterBatch = append(deferredAfterBatch, responsesGeminiDeferredItem{
							item:        msg,
							isTurnStart: true,
						})
					} else {
						contents = append(contents, msg)
						currentTurnStart = len(contents)
					}
				}
				continue

			case "function_call", "custom_tool_call", "tool_search_call":
				sawNonSystem = true
				callID := sanitizeResponsesCallID(firstNonEmpty(stringValue(entry["call_id"]), stringValue(entry["id"])))
				name := stringValue(entry["name"])
				namespace := stringValue(entry["namespace"])
				if itemType == "tool_search_call" && name == "" {
					name = codexToolSearchProxyName
				}
				flat := name
				if toolCtx != nil {
					flat = toolCtx.flatNameForCall(name, namespace)
				} else if namespace != "" {
					flat = flattenNamespaceToolName(namespace, name)
				}
				if callID == "" || flat == "" {
					continue
				}
				rawArgs := chatToolCallArgumentsFromResponsesItem(entry, itemType)
				argsObj, argErr := chatToolArgumentsObject(rawArgs)
				if argErr != nil {
					return nil, 0, fmt.Errorf("tool call %q has invalid arguments: %w", flat, argErr)
				}

				strippedID, embeddedSig := splitGeminiToolSignature(callID)
				matchKey := firstNonEmpty(strippedID, callID)
				sig := firstNonEmpty(
					thoughtSigByID[callID],
					embeddedSig,
					geminiShadows.lookupSignature(scope, callID, flat),
					lookupGeminiToolSignature(callID, flat),
				)
				if strippedID != "" && strippedID != callID && sig == "" {
					sig = firstNonEmpty(
						geminiShadows.lookupSignature(scope, strippedID, flat),
						lookupGeminiToolSignature(strippedID, flat),
					)
				}

				fc := map[string]any{
					"name": flat,
					"args": argsObj,
				}
				if !claudeGeminiIsSynthesizedCallID(callID) && strippedID != "" {
					fc["id"] = strippedID
				}
				part := map[string]any{"functionCall": fc}
				if sig != "" {
					part["thoughtSignature"] = sig
				}

				if futureOutputs[matchKey] > 0 {
					futureOutputs[matchKey]--
					expectedOutputs[matchKey]++
					pendingExpected++
					batchModelParts = append(batchModelParts, part)
					batchCalls = append(batchCalls, responsesGeminiBatchCall{matchKey: matchKey})
				} else if pendingExpected > 0 {
					// 当前批仍有未收回的结果，但该调用后续无对应 output（真孤儿调用）：
					// 顺延到批闭合后再输出，防止污染当前批的 N:N 严格配对。
					deferredAfterBatch = append(deferredAfterBatch, responsesGeminiDeferredItem{
						item: map[string]any{
							"role":  "model",
							"parts": []any{part},
						},
					})
				} else {
					contents = append(contents, map[string]any{
						"role":  "model",
						"parts": []any{part},
					})
				}
				continue

			case "function_call_output", "custom_tool_call_output", "tool_search_output":
				sawNonSystem = true
				callID := sanitizeResponsesCallID(stringValue(entry["call_id"]))
				if callID == "" {
					continue
				}
				strippedID, _ := splitGeminiToolSignature(callID)
				matchKey := firstNonEmpty(strippedID, callID)
				name := toolNameByID[callID]
				if name == "" {
					if shadowCall, ok := geminiShadows.lookupCall(scope, callID); ok {
						name = shadowCall.Name
					} else if strippedID != "" {
						if shadowCall, ok := geminiShadows.lookupCall(scope, strippedID); ok {
							name = shadowCall.Name
						}
					}
				}
				if name == "" {
					name = "tool"
				}

				respPayload, mediaParts := responsesGeminiPlanToolOutput(entry["output"])
				fr := map[string]any{
					"name":     name,
					"response": respPayload,
				}
				if !claudeGeminiIsSynthesizedCallID(callID) && strippedID != "" {
					fr["id"] = strippedID
				}

				var mediaMsg map[string]any
				if len(mediaParts) > 0 {
					if supportsMultimodal {
						fr["parts"] = mediaParts
					} else {
						userParts := make([]any, 0, len(mediaParts)+1)
						userParts = append(userParts, map[string]any{"text": "[From the result of tool call " + callID + ":]"})
						userParts = append(userParts, mediaParts...)
						mediaMsg = map[string]any{
							"role":  "user",
							"parts": userParts,
						}
					}
				}

				frPart := map[string]any{"functionResponse": fr}
				if expectedOutputs[matchKey] > 0 {
					expectedOutputs[matchKey]--
					pendingExpected--
					batchResps = append(batchResps, responsesGeminiBatchResp{
						matchKey: matchKey,
						frPart:   frPart,
					})
					if mediaMsg != nil {
						batchTrailingMedia = append(batchTrailingMedia, mediaMsg)
					}
					if pendingExpected == 0 {
						flushPendingToolBatch()
					}
				} else {
					// 先扣减未认领的 futureOutputs，保持预扫描余量与实际遍历一致。
					if futureOutputs[matchKey] > 0 {
						futureOutputs[matchKey]--
					}
					frMsg := map[string]any{
						"role":  "user",
						"parts": []any{frPart},
					}
					if pendingExpected > 0 {
						deferredAfterBatch = append(deferredAfterBatch, responsesGeminiDeferredItem{
							item: frMsg,
						})
						if mediaMsg != nil {
							deferredAfterBatch = append(deferredAfterBatch, responsesGeminiDeferredItem{
								item: mediaMsg,
							})
						}
					} else {
						contents = append(contents, frMsg)
						if mediaMsg != nil {
							contents = append(contents, mediaMsg)
						}
					}
				}
				continue
			}

			// 处理 message 项或直接带 role 的对象。
			role := strings.TrimSpace(strings.ToLower(stringValue(entry["role"])))
			if role == "" {
				continue
			}
			if role == "system" || role == "developer" {
				text := responsesGeminiFlattenContentText(entry["content"])
				if strings.TrimSpace(text) == "" {
					continue
				}
				if !sawNonSystem {
					*systemTexts = append(*systemTexts, text)
				} else {
					msg := map[string]any{
						"role":  "user",
						"parts": []any{map[string]any{"text": text}},
					}
					if pendingExpected > 0 {
						deferredAfterBatch = append(deferredAfterBatch, responsesGeminiDeferredItem{
							item:        msg,
							isTurnStart: true,
						})
					} else {
						contents = append(contents, msg)
						currentTurnStart = len(contents)
					}
				}
				continue
			}
			if role != "user" && role != "assistant" {
				continue
			}
			sawNonSystem = true
			parts := responsesGeminiMessageContentToParts(entry["content"], role)
			if len(parts) == 0 {
				continue
			}
			geminiRole := "user"
			if role == "assistant" {
				geminiRole = "model"
			}
			msg := map[string]any{
				"role":  geminiRole,
				"parts": parts,
			}
			if pendingExpected > 0 {
				deferredAfterBatch = append(deferredAfterBatch, responsesGeminiDeferredItem{
					item:        msg,
					isTurnStart: geminiRole == "user",
				})
			} else {
				contents = append(contents, msg)
				if geminiRole == "user" {
					currentTurnStart = len(contents)
				}
			}
		}

		flushPendingToolBatch()
		if len(contents) == 0 {
			return nil, 0, fmt.Errorf("responses request has no usable input items")
		}
		return contents, currentTurnStart, nil

	default:
		text := strings.TrimSpace(fmt.Sprint(input))
		if text == "" {
			return nil, 0, fmt.Errorf("responses request has empty input")
		}
		return []any{map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"text": text}},
		}}, 0, nil
	}
}

// responsesGeminiExtractReasoningSummary 提取 Responses reasoning item 中的文本摘要。
func responsesGeminiExtractReasoningSummary(entry map[string]any) string {
	var out []string
	for _, raw := range asMapSlice(entry["summary"]) {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if t := strings.TrimSpace(stringValue(part["text"])); t != "" {
			out = append(out, t)
		}
	}
	if len(out) > 0 {
		return strings.Join(out, "\n")
	}
	for _, raw := range asMapSlice(entry["content"]) {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if t := strings.TrimSpace(stringValue(part["text"])); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

// responsesGeminiFlattenContentText 将 message 的 content（字符串或片段数组）拼接为纯文本。
func responsesGeminiFlattenContentText(content any) string {
	switch typed := content.(type) {
	case string:
		return typed
	case []any:
		var parts []string
		for _, raw := range typed {
			switch item := raw.(type) {
			case string:
				if item != "" {
					parts = append(parts, item)
				}
			case map[string]any:
				if t := stringValue(item["text"]); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// responsesGeminiMessageContentToParts 将 Responses message 内容转为 Gemini parts（支持文本、图片、文件）。
func responsesGeminiMessageContentToParts(content any, role string) []any {
	switch typed := content.(type) {
	case string:
		if typed == "" {
			return nil
		}
		return []any{map[string]any{"text": typed}}
	case []any:
		parts := make([]any, 0, len(typed))
		for _, raw := range typed {
			switch item := raw.(type) {
			case string:
				if item != "" {
					parts = append(parts, map[string]any{"text": item})
				}
			case map[string]any:
				partType := strings.TrimSpace(strings.ToLower(stringValue(item["type"])))
				switch partType {
				case "", "input_text", "output_text", "text":
					if text := stringValue(item["text"]); text != "" {
						parts = append(parts, map[string]any{"text": text})
					}
				case "refusal":
					if text := stringValue(item["refusal"]); text != "" {
						parts = append(parts, map[string]any{"text": text})
					}
				case "thinking", "reasoning":
					if role == "assistant" {
						sig := firstNonEmpty(stringValue(item["thought_signature"]), stringValue(item["thoughtSignature"]), stringValue(item["signature"]))
						text := firstNonEmpty(stringValue(item["thinking"]), stringValue(item["text"]))
						if sig != "" && text != "" {
							parts = append(parts, map[string]any{
								"text":             text,
								"thought":          true,
								"thoughtSignature": sig,
							})
						}
					}
				case "input_image", "image_url":
					if p := responsesGeminiImageToPart(item); p != nil {
						parts = append(parts, p)
					}
				case "input_file", "file":
					if p := responsesGeminiFileToPart(item); p != nil {
						parts = append(parts, p)
					}
				default:
					if text := stringValue(item["text"]); text != "" {
						parts = append(parts, map[string]any{"text": text})
					}
				}
			}
		}
		return parts
	default:
		return nil
	}
}

// responsesGeminiImageToPart 将 Responses input_image / image_url 转换为 Gemini inlineData / fileData part。
func responsesGeminiImageToPart(item map[string]any) map[string]any {
	urlStr := ""
	switch raw := item["image_url"].(type) {
	case string:
		urlStr = strings.TrimSpace(raw)
	case map[string]any:
		urlStr = strings.TrimSpace(stringValue(raw["url"]))
	}
	if urlStr == "" {
		urlStr = strings.TrimSpace(stringValue(item["url"]))
	}
	if urlStr == "" {
		return nil
	}
	return chatImageURLToGeminiPart(map[string]any{
		"image_url": map[string]any{"url": urlStr},
	})
}

// responsesGeminiFileToPart 将 Responses input_file / file 转换为 Gemini inlineData / fileData part。
func responsesGeminiFileToPart(item map[string]any) map[string]any {
	fileData := strings.TrimSpace(stringValue(item["file_data"]))
	fileURL := strings.TrimSpace(stringValue(item["file_url"]))
	filename := strings.TrimSpace(stringValue(item["filename"]))
	if fileObj, ok := item["file"].(map[string]any); ok {
		if fileData == "" {
			fileData = strings.TrimSpace(stringValue(fileObj["file_data"]))
		}
		if fileURL == "" {
			fileURL = strings.TrimSpace(stringValue(fileObj["file_url"]))
		}
		if filename == "" {
			filename = strings.TrimSpace(stringValue(fileObj["filename"]))
		}
	}
	if strings.HasPrefix(fileData, "data:") {
		if part := chatImageURLToGeminiPart(map[string]any{"image_url": map[string]any{"url": fileData}}); part != nil {
			return part
		}
	}
	if fileData != "" {
		mimeType := mediaTypeFromFilename(filename)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		return map[string]any{
			"inlineData": map[string]any{
				"mimeType": mimeType,
				"data":     fileData,
			},
		}
	}
	if fileURL != "" {
		return map[string]any{
			"fileData": map[string]any{
				"mimeType": guessGeminiMimeType(firstNonEmpty(filename, fileURL)),
				"fileUri":  fileURL,
			},
		}
	}
	return nil
}

// responsesGeminiPlanToolOutput 将 Responses function_call_output 的 output（字符串、对象或图文数组）
// 规划为 Gemini functionResponse.response 载荷与多模态附件列表。
func responsesGeminiPlanToolOutput(rawOutput any) (map[string]any, []any) {
	switch typed := rawOutput.(type) {
	case string:
		return map[string]any{"result": typed}, nil
	case map[string]any:
		return typed, nil
	case []any:
		var texts []string
		var mediaParts []any
		for _, raw := range typed {
			switch item := raw.(type) {
			case string:
				if item != "" {
					texts = append(texts, item)
				}
			case map[string]any:
				kind := strings.TrimSpace(strings.ToLower(stringValue(item["type"])))
				switch kind {
				case "input_image", "image_url":
					if p := responsesGeminiImageToPart(item); p != nil {
						mediaParts = append(mediaParts, p)
					}
				case "input_file", "file":
					if p := responsesGeminiFileToPart(item); p != nil {
						mediaParts = append(mediaParts, p)
					}
				default:
					if t := stringValue(item["text"]); t != "" {
						texts = append(texts, t)
					}
				}
			}
		}
		joined := strings.Join(texts, "\n")
		if len(mediaParts) > 0 && strings.TrimSpace(joined) == "" {
			joined = "Media attached."
		}
		return map[string]any{"result": joined}, mediaParts
	default:
		if rawOutput == nil {
			return map[string]any{"result": ""}, nil
		}
		return map[string]any{"result": fmt.Sprint(rawOutput)}, nil
	}
}

// responsesGeminiBuildGenerationConfig 映射 Responses 采样、停止词、结构化输出与推理配置为 Gemini generationConfig。
func responsesGeminiBuildGenerationConfig(responsesReq map[string]any, model string) map[string]any {
	config := map[string]any{}
	if maxTokens := firstNonNil(responsesReq["max_output_tokens"], responsesReq["max_tokens"]); maxTokens != nil {
		config["maxOutputTokens"] = maxTokens
	}
	if temp, exists := responsesReq["temperature"]; exists && temp != nil {
		config["temperature"] = temp
	}
	if topP, exists := responsesReq["top_p"]; exists && topP != nil {
		config["topP"] = topP
	}
	if stops := responsesStopToClaudeSequences(responsesReq); len(stops) > 0 {
		config["stopSequences"] = toAnySliceOfStrings(stops)
	}
	// 结构化输出：Responses text.format ↔ Gemini responseMimeType / responseSchema。
	if textCfg, ok := responsesReq["text"].(map[string]any); ok {
		if format, ok := textCfg["format"].(map[string]any); ok {
			switch strings.ToLower(strings.TrimSpace(stringValue(format["type"]))) {
			case "json_object":
				config["responseMimeType"] = "application/json"
			case "json_schema":
				config["responseMimeType"] = "application/json"
				if schema, ok := format["schema"].(map[string]any); ok {
					normalized := claudeGeminiNormalizeJSONSchema(schema)
					config["responseSchema"] = toGeminiSchema(normalized)
				}
			}
		}
	}
	if thinking := responsesGeminiBuildThinkingConfig(responsesReq, model); len(thinking) > 0 {
		config["thinkingConfig"] = thinking
	}
	return config
}

// responsesGeminiBuildThinkingConfig 将 Responses reasoning.effort 映射为对应 Gemini 代际的 thinkingConfig。
func responsesGeminiBuildThinkingConfig(responsesReq map[string]any, model string) map[string]any {
	mode, ok := claudeGeminiThinkingControl(model)
	if !ok {
		return nil
	}
	effort := ""
	if reasoning, ok := responsesReq["reasoning"].(map[string]any); ok {
		effort = normalizeReasoningEffort(stringValue(reasoning["effort"]))
	}
	if effort == "" {
		effort = normalizeReasoningEffort(stringValue(responsesReq["reasoning_effort"]))
	}
	if effort == "" {
		return nil
	}
	if effort == "none" {
		if mode.isBudget {
			return map[string]any{"thinkingBudget": mode.off}
		}
		if mode.minimal {
			return map[string]any{"thinkingLevel": "minimal"}
		}
		return map[string]any{"thinkingLevel": "low"}
	}
	if mode.isBudget {
		var budget int
		switch effort {
		case "minimal", "low":
			budget = 1024
		case "medium":
			budget = 8192
		case "high", "xhigh", "max":
			budget = 24576
		}
		if budget > 0 {
			return map[string]any{
				"includeThoughts": true,
				"thinkingBudget":  budget,
			}
		}
		return nil
	}
	// Gemini 3 / 4 系使用 thinkingLevel。
	level := effort
	switch effort {
	case "xhigh", "max":
		level = "high"
	case "minimal":
		if !mode.minimal {
			level = "low"
		}
	}
	if level == "medium" && !mode.medium {
		level = "high"
	}
	return map[string]any{
		"includeThoughts": true,
		"thinkingLevel":   level,
	}
}

// responsesGeminiBuildToolDeclarations 构造 Gemini functionDeclarations，
// 复用 codexToolContext 的扁平名称与 strict 闭环，再按 cc-switch 双通道策略做 Schema 适配。
func responsesGeminiBuildToolDeclarations(responsesReq map[string]any, toolCtx *codexToolContext) []any {
	if toolCtx != nil && len(toolCtx.ClaudeTools()) > 0 {
		return claudeGeminiConvertTools(toolCtx.ClaudeTools())
	}
	rawTools := asMapSlice(responsesReq["tools"])
	if len(rawTools) == 0 {
		return nil
	}
	decls := make([]any, 0, len(rawTools))
	for _, raw := range rawTools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		kind := strings.TrimSpace(strings.ToLower(stringValue(tool["type"])))
		if kind != "" && kind != "function" {
			continue
		}
		name := responsesToolDefinitionName(tool)
		if name == "" {
			continue
		}
		schema := normalizeFunctionInputSchema(tool)
		if strict, ok := tool["strict"].(bool); ok && strict {
			closeObjectSchema(schema)
		}
		decls = append(decls, claudeGeminiBuildFunctionDeclaration(name, responsesToolDefinitionDescription(tool), schema))
	}
	return decls
}

// responsesGeminiMapToolChoice 将规范化后的 tool_choice 映射为 Gemini toolConfig.functionCallingConfig。
func responsesGeminiMapToolChoice(raw any) (map[string]any, error) {
	if raw == nil {
		return nil, nil
	}
	switch typed := raw.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "auto":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}, nil
		case "none":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}, nil
		case "required", "any":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}, nil
		default:
			return nil, fmt.Errorf("unsupported tool_choice string %q", typed)
		}
	case map[string]any:
		kind := strings.ToLower(strings.TrimSpace(stringValue(typed["type"])))
		switch kind {
		case "", "auto":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}, nil
		case "none":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}, nil
		case "any", "required":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}, nil
		case "tool", "function":
			name := strings.TrimSpace(stringValue(typed["name"]))
			if name == "" {
				if fn, ok := typed["function"].(map[string]any); ok {
					name = strings.TrimSpace(stringValue(fn["name"]))
				}
			}
			if name == "" {
				return nil, fmt.Errorf("tool_choice %q missing tool name", kind)
			}
			return map[string]any{
				"functionCallingConfig": map[string]any{
					"mode":                 "ANY",
					"allowedFunctionNames": []any{name},
				},
			}, nil
		case "allowed_tools":
			allowed := make([]any, 0)
			for _, item := range asMapSlice(typed["tools"]) {
				if m, ok := item.(map[string]any); ok {
					if n := strings.TrimSpace(stringValue(m["name"])); n != "" {
						allowed = append(allowed, n)
					}
				}
			}
			cfg := map[string]any{"mode": "ANY"}
			if strings.EqualFold(stringValue(typed["mode"]), "auto") {
				cfg["mode"] = "AUTO"
			}
			if len(allowed) > 0 {
				cfg["allowedFunctionNames"] = allowed
			}
			return map[string]any{"functionCallingConfig": cfg}, nil
		default:
			return nil, fmt.Errorf("unsupported tool_choice type %q", kind)
		}
	default:
		return nil, fmt.Errorf("unsupported tool_choice value")
	}
}

// geminiResponseMapStatus 映射 Gemini finishReason 与 blockReason 到 Responses 的 status 和 incompleteReason。
func geminiResponseMapStatus(finishReason, blockReason string) (string, string) {
	if strings.TrimSpace(blockReason) != "" {
		return "incomplete", "content_filter"
	}
	switch strings.ToUpper(strings.TrimSpace(finishReason)) {
	case "MAX_TOKENS":
		return "incomplete", "max_output_tokens"
	case "SAFETY", "RECITATION", "SPII", "BLOCKLIST", "PROHIBITED_CONTENT":
		return "incomplete", "content_filter"
	default:
		return "completed", ""
	}
}

// geminiToResponsesResponseDirect 1-hop 直接将 Gemini 非流式（或缓冲 SSE）响应转为 OpenAI Responses JSON，
// 保留 thought 推理块、Codex 工具身份、thoughtSignature shadow 记录与完整的 cached_tokens 计费明细。
func geminiToResponsesResponseDirect(body []byte, model string, scope geminiShadowScope, toolCtx *codexToolContext, clientStopSequences ...string) ([]byte, TokenUsage, error) {
	if message, code, ok := geminiErrorFromBody(body); ok {
		return geminiErrorAsOpenAI(message, code), TokenUsage{}, nil
	}
	parsed, err := geminiResponseBodyToMap(body)
	if err != nil {
		return nil, TokenUsage{}, err
	}
	if message, code, ok := geminiErrorFromMap(parsed); ok {
		return geminiErrorAsOpenAI(message, code), TokenUsage{}, nil
	}

	usageMeta := asMapValue(parsed["usageMetadata"])
	usage := geminiUsageFromMap(usageMeta)
	reasoningTokens := geminiThoughtsTokenCount(usageMeta)
	resolvedModel := firstNonEmpty(model, stringValue(parsed["modelVersion"]))
	responseID := firstNonEmpty(stringValue(parsed["responseId"]), fmt.Sprintf("resp_%d", time.Now().UnixNano()))
	if !strings.HasPrefix(responseID, "resp_") {
		responseID = "resp_" + responseID
	}

	var reasoningBuf strings.Builder
	var reasoningSig string
	var textBuf strings.Builder
	type parsedToolCall struct {
		callID string
		name   string
		args   string
	}
	toolCalls := make([]parsedToolCall, 0)

	var finishReason string
	var blockReason string
	if promptFeedback, ok := parsed["promptFeedback"].(map[string]any); ok {
		blockReason = stringValue(promptFeedback["blockReason"])
	}

	candidates := asMapSlice(parsed["candidates"])
	usedIDs := map[string]int{}
	if len(candidates) > 0 {
		if candidate, ok := candidates[0].(map[string]any); ok {
			finishReason = stringValue(candidate["finishReason"])
			content, _ := candidate["content"].(map[string]any)
			parts := asMapSlice(content["parts"])
			for _, raw := range parts {
				part, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				sig := strings.TrimSpace(firstNonEmpty(stringValue(part["thoughtSignature"]), stringValue(part["thought_signature"])))
				if isThought, _ := part["thought"].(bool); isThought {
					if t := stringValue(part["text"]); t != "" {
						reasoningBuf.WriteString(t)
					}
					if sig != "" {
						reasoningSig = sig
					}
					continue
				}
				if t := stringValue(part["text"]); t != "" {
					textBuf.WriteString(t)
				}
				if call, ok := part["functionCall"].(map[string]any); ok {
					name := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(stringValue(call["name"])), "default_api:"), "default_api.")
					if name == "" {
						continue
					}
					rawID := strings.TrimSpace(stringValue(call["id"]))
					callID := rawID
					if callID == "" {
						callID = claudeGeminiSynthesizeCallID()
					} else if count := usedIDs[callID]; count > 0 {
						callID = fmt.Sprintf("%s_%d", callID, count+1)
					}
					usedIDs[callID]++
					callID = sanitizeResponsesCallID(callID)
					argsMap := asMapValue(call["args"])
					if argsMap == nil {
						argsMap = map[string]any{}
					}
					argsBytes, _ := json.Marshal(argsMap)
					argsJSON := emptyArgsFallback(string(argsBytes))

					if sig != "" {
						rememberGeminiToolSignature(callID, name, sig)
					}
					geminiShadows.recordCall(scope, geminiShadowCall{
						CallID:    callID,
						Name:      name,
						Arguments: argsJSON,
						Signature: sig,
					})
					toolCalls = append(toolCalls, parsedToolCall{
						callID: callID,
						name:   name,
						args:   argsJSON,
					})
				}
			}
		}
	}

	status, incompleteReason := geminiResponseMapStatus(finishReason, blockReason)
	clientNames := map[string]struct{}(nil)
	if toolCtx != nil {
		clientNames = toolCtx.ClientToolNames()
	}

	output := make([]map[string]any, 0, 2+len(toolCalls))
	if reasoningText := reasoningBuf.String(); reasoningText != "" || reasoningSig != "" {
		summary := []map[string]any{}
		if reasoningText != "" {
			summary = append(summary, map[string]any{"type": "summary_text", "text": reasoningText})
		}
		var encrypted any
		if enc, ok := encodeGeminiThinkingPart(reasoningText, reasoningSig); ok {
			encrypted = enc
		}
		output = append(output, map[string]any{
			"id":                fmt.Sprintf("rs_%s_0", responseID),
			"type":              "reasoning",
			"summary":           summary,
			"encrypted_content": encrypted,
		})
	}

	visibleText := textBuf.String()
	if visibleText != "" {
		output = append(output, map[string]any{
			"id":     fmt.Sprintf("%s_msg_%d", responseID, len(output)),
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{{
				"type":        "output_text",
				"text":        visibleText,
				"annotations": []any{},
			}},
		})
	}

	for _, call := range toolCalls {
		itemID := fmt.Sprintf("fc_%s_%d", responseID, len(output))
		if toolCtx != nil {
			output = append(output, toolCtx.buildResponsesToolCallItem(itemID, call.callID, call.name, call.args, "completed"))
		} else {
			output = append(output, map[string]any{
				"id":        itemID,
				"type":      "function_call",
				"call_id":   call.callID,
				"name":      sanitizeResponsesToolName(call.name, clientNames),
				"arguments": call.args,
				"status":    "completed",
			})
		}
	}

	if isThinkingOnlyEmptyOutput(status, output) && len(output) > 0 {
		return nil, usage, fmt.Errorf("gemini response completed with thinking-only output (finishReason=%q): %w",
			finishReason, errThinkingOnlyEmptyResponse)
	}
	if len(output) == 0 {
		if blockReason != "" {
			visibleText = fmt.Sprintf("Request blocked by Gemini safety filters: %s", blockReason)
		}
		output = append(output, map[string]any{
			"id":      fmt.Sprintf("%s_msg_0", responseID),
			"type":    "message",
			"role":    "assistant",
			"status":  "completed",
			"content": []map[string]any{{"type": "output_text", "text": visibleText, "annotations": []any{}}},
		})
	}

	usageMap := responsesUsagePayload(usage)
	usageMap["output_tokens_details"] = map[string]any{"reasoning_tokens": reasoningTokens}

	response := map[string]any{
		"id":          responseID,
		"object":      "response",
		"created_at":  time.Now().Unix(),
		"status":      status,
		"model":       resolvedModel,
		"output_text": visibleText,
		"output":      output,
		"usage":       usageMap,
	}
	if incompleteReason != "" {
		response["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	phaseOutput(toAnySlice(output), status == "completed")
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, usage, err
	}
	return fillNonStreamStopSequence(encoded, clientStopSequences), usage, nil
}

// ---------------- 方向 2：Gemini 客户端 → OpenAI Responses 上游 ----------------

// geminiToResponsesRequestDirect 1-hop 直接将 Gemini generateContent 请求转为 OpenAI Responses 请求，
// 原生输出 instructions、input items、扁平 tools 与 max_output_tokens。
func geminiToResponsesRequestDirect(geminiReq map[string]any, model string) (map[string]any, error) {
	if geminiReq == nil {
		return nil, fmt.Errorf("gemini request is empty")
	}
	req := map[string]any{"model": model}
	if instructions := strings.TrimSpace(geminiSystemText(geminiReq["systemInstruction"])); instructions != "" {
		req["instructions"] = instructions
	}

	inputItems := make([]any, 0, 8)
	callCounter := 0
	callIDByName := make(map[string][]string)

	for _, rawContent := range asMapSlice(geminiReq["contents"]) {
		content, ok := rawContent.(map[string]any)
		if !ok {
			continue
		}
		role := strings.TrimSpace(strings.ToLower(stringValue(content["role"])))
		if role == "model" {
			role = "assistant"
		} else if role == "" || role == "user" {
			role = "user"
		}

		parts := asMapSlice(content["parts"])
		if len(parts) == 0 {
			continue
		}

		messageParts := make([]any, 0, len(parts))
		flushMessage := func() {
			if len(messageParts) == 0 {
				return
			}
			inputItems = append(inputItems, map[string]any{
				"type":    "message",
				"role":    role,
				"content": messageParts,
			})
			messageParts = make([]any, 0, len(parts))
		}

		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if isThought, _ := part["thought"].(bool); isThought {
				// 跳过客户端回传的 thought part，避免作为普通正文污染上下文。
				continue
			}
			if text := stringValue(part["text"]); text != "" {
				textType := "input_text"
				if role == "assistant" {
					textType = "output_text"
				}
				messageParts = append(messageParts, map[string]any{
					"type": textType,
					"text": text,
				})
				continue
			}
			if inline, ok := part["inlineData"].(map[string]any); ok {
				mimeType := firstNonEmpty(stringValue(inline["mimeType"]), "image/png")
				data := strings.TrimSpace(stringValue(inline["data"]))
				if data != "" {
					dataURL := fmt.Sprintf("data:%s;base64,%s", mimeType, data)
					if strings.HasPrefix(strings.ToLower(mimeType), "image/") {
						messageParts = append(messageParts, map[string]any{
							"type":      "input_image",
							"image_url": dataURL,
						})
					} else {
						messageParts = append(messageParts, map[string]any{
							"type":      "input_file",
							"filename":  "attachment",
							"file_data": dataURL,
						})
					}
				}
				continue
			}
			if fileData, ok := part["fileData"].(map[string]any); ok {
				uri := strings.TrimSpace(stringValue(fileData["fileUri"]))
				mimeType := strings.ToLower(strings.TrimSpace(stringValue(fileData["mimeType"])))
				if uri != "" {
					if strings.HasPrefix(mimeType, "image/") {
						messageParts = append(messageParts, map[string]any{
							"type":      "input_image",
							"image_url": uri,
						})
					} else {
						messageParts = append(messageParts, map[string]any{
							"type":     "input_file",
							"file_url": uri,
						})
					}
				}
				continue
			}
			if call, ok := part["functionCall"].(map[string]any); ok {
				flushMessage()
				name := strings.TrimSpace(stringValue(call["name"]))
				if name == "" {
					continue
				}
				callCounter++
				callID := strings.TrimSpace(stringValue(call["id"]))
				if callID == "" {
					callID = fmt.Sprintf("call_gem_%d", callCounter)
				}
				callID = sanitizeResponsesCallID(callID)
				callIDByName[name] = append(callIDByName[name], callID)

				argsMap := asMapValue(call["args"])
				if argsMap == nil {
					argsMap = map[string]any{}
				}
				argsBytes, _ := json.Marshal(argsMap)
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      name,
					"arguments": string(argsBytes),
				})
				continue
			}
			if resp, ok := part["functionResponse"].(map[string]any); ok {
				flushMessage()
				name := strings.TrimSpace(stringValue(resp["name"]))
				callID := strings.TrimSpace(stringValue(resp["id"]))
				if callID == "" && name != "" && len(callIDByName[name]) > 0 {
					callID = callIDByName[name][0]
					callIDByName[name] = callIDByName[name][1:]
				}
				if callID == "" {
					callCounter++
					callID = fmt.Sprintf("call_gem_%d", callCounter)
				}
				callID = sanitizeResponsesCallID(callID)
				outputVal := geminiFunctionResponseToResponsesOutput(resp["response"], resp["parts"])
				inputItems = append(inputItems, map[string]any{
					"type":    "function_call_output",
					"call_id": callID,
					"output":  outputVal,
				})
				continue
			}
		}
		flushMessage()
	}

	if len(inputItems) == 0 {
		return nil, fmt.Errorf("gemini request has no usable contents")
	}
	req["input"] = inputItems

	if stream, ok := geminiReq["stream"].(bool); ok && stream {
		req["stream"] = true
	}

	if tools := geminiDeclsToResponsesTools(geminiReq["tools"]); len(tools) > 0 {
		req["tools"] = tools
	}
	if choice := geminiToolConfigToResponsesChoice(geminiReq["toolConfig"]); choice != nil {
		req["tool_choice"] = choice
	}

	if genCfg, ok := geminiReq["generationConfig"].(map[string]any); ok {
		if maxTokens, exists := genCfg["maxOutputTokens"]; exists && maxTokens != nil {
			req["max_output_tokens"] = maxTokens
		}
		if temp, exists := genCfg["temperature"]; exists && temp != nil {
			req["temperature"] = temp
		}
		if topP, exists := genCfg["topP"]; exists && topP != nil {
			req["top_p"] = topP
		}
		if stops := geminiStopSequences(genCfg["stopSequences"]); len(stops) > 0 {
			req["stop"] = stops
		}
		if mime := strings.ToLower(strings.TrimSpace(stringValue(genCfg["responseMimeType"]))); mime == "application/json" {
			if schema, ok := genCfg["responseSchema"].(map[string]any); ok {
				req["text"] = map[string]any{
					"format": map[string]any{
						"type":   "json_schema",
						"name":   "response",
						"schema": schema,
					},
				}
			} else {
				req["text"] = map[string]any{"format": map[string]any{"type": "json_object"}}
			}
		}
		if thinkingCfg, ok := genCfg["thinkingConfig"].(map[string]any); ok {
			if effort := geminiThinkingConfigToEffort(thinkingCfg); effort != "" {
				req["reasoning"] = map[string]any{"effort": effort}
			}
		}
	}

	return req, nil
}

// geminiFunctionResponseToResponsesOutput 将 Gemini functionResponse（含可选多模态 parts）
// 转为 Responses function_call_output 的 output 字段。
func geminiFunctionResponseToResponsesOutput(rawResp any, rawParts any) any {
	text := geminiFunctionResponseOutputString(rawResp)
	extraParts := asMapSlice(rawParts)
	if len(extraParts) == 0 {
		return text
	}
	out := make([]any, 0, 1+len(extraParts))
	if text != "" {
		out = append(out, map[string]any{"type": "input_text", "text": text})
	}
	for _, item := range extraParts {
		part, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if inline, ok := part["inlineData"].(map[string]any); ok {
			mimeType := firstNonEmpty(stringValue(inline["mimeType"]), "image/png")
			data := strings.TrimSpace(stringValue(inline["data"]))
			if data != "" {
				dataURL := fmt.Sprintf("data:%s;base64,%s", mimeType, data)
				if strings.HasPrefix(strings.ToLower(mimeType), "image/") {
					out = append(out, map[string]any{"type": "input_image", "image_url": dataURL})
				} else {
					out = append(out, map[string]any{"type": "input_file", "filename": "attachment", "file_data": dataURL})
				}
			}
		} else if fileData, ok := part["fileData"].(map[string]any); ok {
			uri := strings.TrimSpace(stringValue(fileData["fileUri"]))
			mimeType := strings.ToLower(strings.TrimSpace(stringValue(fileData["mimeType"])))
			if uri != "" {
				if strings.HasPrefix(mimeType, "image/") {
					out = append(out, map[string]any{"type": "input_image", "image_url": uri})
				} else {
					out = append(out, map[string]any{"type": "input_file", "file_url": uri})
				}
			}
		}
	}
	if len(out) == 0 {
		return text
	}
	return out
}

// geminiFunctionResponseOutputString 将 Gemini functionResponse.response 转为 Responses function_call_output 字符串。
func geminiFunctionResponseOutputString(raw any) string {
	switch typed := raw.(type) {
	case string:
		return typed
	case map[string]any:
		if len(typed) == 1 {
			if result, ok := typed["result"].(string); ok {
				return result
			}
		}
		encoded, err := json.Marshal(typed)
		if err == nil {
			return string(encoded)
		}
		return fmt.Sprint(typed)
	default:
		if raw == nil {
			return ""
		}
		return fmt.Sprint(raw)
	}
}

// geminiDeclsToResponsesTools 将 Gemini tools[].functionDeclarations 转为 Responses 扁平 tools 列表。
func geminiDeclsToResponsesTools(rawTools any) []any {
	out := make([]any, 0)
	for _, rawEntry := range asMapSlice(rawTools) {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		for _, rawDecl := range asMapSlice(entry["functionDeclarations"]) {
			decl, ok := rawDecl.(map[string]any)
			if !ok {
				continue
			}
			name := strings.TrimSpace(stringValue(decl["name"]))
			if name == "" {
				continue
			}
			params := map[string]any{"type": "object", "properties": map[string]any{}}
			if pjs, ok := decl["parametersJsonSchema"].(map[string]any); ok {
				params = cloneAnyMap(pjs)
			} else if p, ok := decl["parameters"].(map[string]any); ok {
				params = cloneAnyMap(p)
			}
			tool := map[string]any{
				"type":       "function",
				"name":       name,
				"parameters": params,
			}
			if desc := stringValue(decl["description"]); desc != "" {
				tool["description"] = desc
			}
			out = append(out, tool)
		}
	}
	return out
}

// geminiToolConfigToResponsesChoice 将 Gemini toolConfig 映射为 Responses tool_choice。
func geminiToolConfigToResponsesChoice(raw any) any {
	cfg, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	fc, ok := cfg["functionCallingConfig"].(map[string]any)
	if !ok {
		return nil
	}
	mode := strings.ToUpper(strings.TrimSpace(stringValue(fc["mode"])))
	allowed := stringSlice(fc["allowedFunctionNames"])
	switch mode {
	case "NONE":
		return "none"
	case "ANY":
		if len(allowed) == 1 {
			return map[string]any{"type": "function", "name": allowed[0]}
		}
		return "required"
	case "AUTO":
		return "auto"
	default:
		return nil
	}
}

// geminiThinkingConfigToEffort 将 Gemini thinkingConfig 映射为 Responses reasoning.effort。
func geminiThinkingConfigToEffort(cfg map[string]any) string {
	if level := strings.ToLower(strings.TrimSpace(stringValue(cfg["thinkingLevel"]))); level != "" {
		switch level {
		case "minimal":
			return "minimal"
		case "low", "medium", "high":
			return level
		}
	}
	if rawBudget, exists := cfg["thinkingBudget"]; exists {
		budget := int(int64FromAny(rawBudget))
		switch {
		case budget <= 0:
			return "none"
		case budget <= 2048:
			return "low"
		case budget <= 12288:
			return "medium"
		default:
			return "high"
		}
	}
	if inc, _ := cfg["includeThoughts"].(bool); inc {
		return "medium"
	}
	return ""
}

// geminiUsageMetadataWithReasoning 构建包含可选 thoughtsTokenCount 的 Gemini usageMetadata。
func geminiUsageMetadataWithReasoning(usage TokenUsage, reasoningTokens int64) map[string]any {
	meta := geminiUsageMetadata(usage)
	if reasoningTokens > 0 {
		meta["thoughtsTokenCount"] = reasoningTokens
		if usage.OutputTokens >= reasoningTokens {
			meta["candidatesTokenCount"] = usage.OutputTokens - reasoningTokens
		}
	}
	return meta
}

// responsesToGeminiResponseDirect 1-hop 直接将 OpenAI Responses 非流式响应转为 Gemini GenerateContentResponse。
func responsesToGeminiResponseDirect(responsesBody []byte, model string) ([]byte, TokenUsage, error) {
	var payload map[string]any
	if err := json.Unmarshal(responsesBody, &payload); err != nil {
		return nil, TokenUsage{}, err
	}
	if errVal, ok := payload["error"]; ok && errVal != nil {
		msg, typ := errorMessageFromValue(errVal, "upstream request failed")
		return geminiErrorAsOpenAI(msg, typ), TokenUsage{}, nil
	}

	parts := make([]any, 0, 4)
	for _, rawItem := range asMapSlice(payload["output"]) {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		switch strings.TrimSpace(stringValue(item["type"])) {
		case "reasoning":
			if summary := responsesGeminiExtractReasoningSummary(item); summary != "" {
				parts = append(parts, map[string]any{
					"text":    summary,
					"thought": true,
				})
			}
		case "message":
			for _, rawPart := range asMapSlice(item["content"]) {
				p, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				switch stringValue(p["type"]) {
				case "output_text", "text":
					if t := stringValue(p["text"]); t != "" {
						parts = append(parts, map[string]any{"text": t})
					}
				case "refusal":
					if t := stringValue(p["refusal"]); t != "" {
						parts = append(parts, map[string]any{"text": t})
					}
				}
			}
		case "function_call", "custom_tool_call":
			name := strings.TrimSpace(stringValue(item["name"]))
			if name == "" {
				continue
			}
			rawArgs := chatToolCallArgumentsFromResponsesItem(item, stringValue(item["type"]))
			argsObj := map[string]any{}
			if strings.TrimSpace(rawArgs) != "" {
				if err := json.Unmarshal([]byte(rawArgs), &argsObj); err != nil {
					argsObj = map[string]any{"raw": rawArgs}
				}
			}
			fc := map[string]any{"name": name, "args": argsObj}
			if cid := strings.TrimSpace(stringValue(item["call_id"])); cid != "" {
				fc["id"] = cid
			}
			parts = append(parts, map[string]any{"functionCall": fc})
		}
	}
	if len(parts) == 0 {
		if text := stringValue(payload["output_text"]); text != "" {
			parts = append(parts, map[string]any{"text": text})
		}
	}

	finishReason := responsesStatusToGeminiFinishReason(stringValue(payload["status"]), payload["incomplete_details"])
	candidate := map[string]any{
		"content": map[string]any{
			"role":  "model",
			"parts": parts,
		},
		"finishReason": finishReason,
	}

	usage := ParseResponsesUsage(responsesBody)
	reasoningTokens := responsesReasoningTokenCount(asMapValue(payload["usage"]))
	out := map[string]any{
		"candidates":   []any{candidate},
		"modelVersion": firstNonEmpty(model, stringValue(payload["model"])),
	}
	if usage.hasReportedTokens() {
		out["usageMetadata"] = geminiUsageMetadataWithReasoning(usage, reasoningTokens)
	}
	encoded, err := json.Marshal(out)
	return encoded, usage, err
}

// responsesStatusToGeminiFinishReason 将 Responses status 与 incomplete_details 映射为 Gemini FinishReason。
func responsesStatusToGeminiFinishReason(status string, incompleteRaw any) string {
	if strings.EqualFold(strings.TrimSpace(status), "incomplete") {
		if details, ok := incompleteRaw.(map[string]any); ok {
			switch strings.ToLower(strings.TrimSpace(stringValue(details["reason"]))) {
			case "max_output_tokens":
				return "MAX_TOKENS"
			case "content_filter":
				return "SAFETY"
			}
		}
		return "MAX_TOKENS"
	}
	return "STOP"
}

// firstNonNil 返回第一个非 nil 的参数值。
func firstNonNil(values ...any) any {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}
