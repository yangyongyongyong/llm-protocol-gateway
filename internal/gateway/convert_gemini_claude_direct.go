package gateway

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// claudeGeminiSynthIDPrefix 标记为缺少 ID 的 Gemini functionCall 合成的临时工具 ID，
	// 仅暴露给 Claude 客户端并在回传 Gemini 时剥离，避免把内部合成 ID 泄漏到上游。
	claudeGeminiSynthIDPrefix = "gemini_synth_"
	// claudeGeminiSkipThoughtSignature 是 Gemini 3+ 接受历史无签名工具调用时的官方占位符。
	claudeGeminiSkipThoughtSignature = "skip_thought_signature_validator"
)

// claudeGeminiSynthesizeCallID 生成对 Claude 客户端唯一且可辨识的合成工具调用 ID。
func claudeGeminiSynthesizeCallID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s%d", claudeGeminiSynthIDPrefix, time.Now().UnixNano())
	}
	return claudeGeminiSynthIDPrefix + hex.EncodeToString(raw[:])
}

// claudeGeminiIsSynthesizedCallID 判断工具调用 ID 是否为网关内部合成，回传 Gemini 时需剥离。
func claudeGeminiIsSynthesizedCallID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), claudeGeminiSynthIDPrefix)
}

// claudeToGeminiRequestDirect 直接将 Anthropic Messages 请求转换为原生 Gemini generateContent 请求（1-hop）。
// 参考 cc-switch transform_gemini.rs 与 gemini_schema.rs：支持 systemInstruction 前缀缓存保护、
// 并行 tool_result 合并与尾随文本拆轮、多模态工具响应、双通道工具 Schema 与思考参数分级。
func claudeToGeminiRequestDirect(claudeReq map[string]any, model string, scope geminiShadowScope) (map[string]any, error) {
	if claudeReq == nil {
		return nil, fmt.Errorf("empty Claude request")
	}
	result := map[string]any{}
	supportsMultimodal := claudeGeminiSupportsMultimodalFunctionResponse(model)
	messages := asMapSlice(claudeReq["messages"])

	if systemInstruction, err := claudeGeminiBuildSystemInstruction(claudeReq["system"], messages); err != nil {
		return nil, err
	} else if systemInstruction != nil {
		result["systemInstruction"] = systemInstruction
	}

	if len(messages) > 0 {
		contents, currentTurnStart, err := claudeGeminiConvertMessagesToContents(messages, scope, supportsMultimodal)
		if err != nil {
			return nil, err
		}
		if claudeGeminiRequiresThoughtSignature(model) && currentTurnStart < len(contents) {
			claudeGeminiFillSkipThoughtSignatures(contents[currentTurnStart:])
		}
		contents = claudeGeminiEnsureEndsWithUser(contents)
		result["contents"] = contents
	} else {
		result["contents"] = []any{}
	}

	if genConfig := claudeGeminiBuildGenerationConfig(claudeReq, model); len(genConfig) > 0 {
		result["generationConfig"] = genConfig
	}

	if decls := claudeGeminiConvertTools(claudeReq["tools"]); len(decls) > 0 {
		result["tools"] = []any{map[string]any{"functionDeclarations": decls}}
	}

	if toolConfig, err := claudeGeminiMapToolChoice(claudeReq["tool_choice"]); err != nil {
		return nil, err
	} else if toolConfig != nil {
		result["toolConfig"] = toolConfig
	}

	return result, nil
}

// claudeGeminiSupportsMultimodalFunctionResponse 判断模型是否支持在 functionResponse 内直接挂载多模态 parts。
func claudeGeminiSupportsMultimodalFunctionResponse(model string) bool {
	return geminiSupportsMultimodalFunctionResponse(model)
}

// claudeGeminiIsSystemMessage 判断单条 Claude 消息是否使用 system 角色。
func claudeGeminiIsSystemMessage(message map[string]any) bool {
	return strings.EqualFold(strings.TrimSpace(stringValue(message["role"])), "system")
}

// claudeGeminiCollectSystemTexts 从 Claude 的 system 字段或 system 消息内容中收集非空文本，
// 并过滤每轮变化的 x-anthropic-billing-header 计费前缀，避免破坏上游提示词缓存。
func claudeGeminiCollectSystemTexts(value any, texts *[]string) error {
	if value == nil {
		return nil
	}
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) != "" && !strings.HasPrefix(strings.TrimSpace(typed), "x-anthropic-billing-header:") {
			*texts = append(*texts, typed)
		}
		return nil
	case []any:
		for _, item := range typed {
			switch block := item.(type) {
			case string:
				if strings.TrimSpace(block) != "" && !strings.HasPrefix(strings.TrimSpace(block), "x-anthropic-billing-header:") {
					*texts = append(*texts, block)
				}
			case map[string]any:
				text := stringValue(block["text"])
				if strings.TrimSpace(text) != "" && !strings.HasPrefix(strings.TrimSpace(text), "x-anthropic-billing-header:") {
					*texts = append(*texts, text)
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("Anthropic system must be a string or an array")
	}
}

// claudeGeminiBuildSystemInstruction 构建 Gemini systemInstruction，仅提升对话开头的 system 消息，
// 对话中间插入的 system 消息留在 contents 原位以保持历史前缀稳定。
func claudeGeminiBuildSystemInstruction(system any, messages []any) (map[string]any, error) {
	texts := make([]string, 0, 4)
	if system != nil {
		if err := claudeGeminiCollectSystemTexts(system, &texts); err != nil {
			return nil, err
		}
	}
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok || !claudeGeminiIsSystemMessage(msg) {
			break
		}
		if err := claudeGeminiCollectSystemTexts(msg["content"], &texts); err != nil {
			return nil, err
		}
	}
	if len(texts) == 0 {
		return nil, nil
	}
	return map[string]any{
		"parts": []any{map[string]any{"text": strings.Join(texts, "\n\n")}},
	}, nil
}

// claudeGeminiCoalesceSplitToolResults 合并连续多条均含 tool_result 的 user 消息，
// 确保并行工具调用的所有 functionResponse 集中在同一条 Gemini user turn 中。
func claudeGeminiCoalesceSplitToolResults(rawMessages []any) []map[string]any {
	messages := make([]map[string]any, 0, len(rawMessages))
	for _, raw := range rawMessages {
		if msg, ok := raw.(map[string]any); ok {
			messages = append(messages, msg)
		}
	}
	isUser := func(msg map[string]any) bool {
		role := strings.ToLower(strings.TrimSpace(stringValue(msg["role"])))
		return role == "" || role == "user"
	}
	hasToolResult := func(msg map[string]any) bool {
		blocks, ok := msg["content"].([]any)
		if !ok {
			return false
		}
		for _, raw := range blocks {
			if block, ok := raw.(map[string]any); ok && stringValue(block["type"]) == "tool_result" {
				return true
			}
		}
		return false
	}
	mergeableBlocks := func(msg map[string]any) ([]any, bool) {
		switch typed := msg["content"].(type) {
		case nil:
			return []any{}, true
		case string:
			return []any{map[string]any{"type": "text", "text": typed}}, true
		case []any:
			return typed, true
		default:
			return nil, false
		}
	}

	out := make([]map[string]any, 0, len(messages))
	for i := 0; i < len(messages); {
		if !isUser(messages[i]) {
			out = append(out, messages[i])
			i++
			continue
		}
		end := i
		for end < len(messages) && isUser(messages[end]) {
			end++
		}
		run := messages[i:end]
		toolMsgCount := 0
		for _, m := range run {
			if hasToolResult(m) {
				toolMsgCount++
			}
		}
		if toolMsgCount > 1 {
			combined := make([]any, 0, 8)
			okAll := true
			for _, m := range run {
				blocks, ok := mergeableBlocks(m)
				if !ok {
					okAll = false
					break
				}
				combined = append(combined, blocks...)
			}
			if okAll {
				out = append(out, map[string]any{"role": "user", "content": combined})
				i = end
				continue
			}
		}
		out = append(out, run...)
		i = end
	}
	return out
}

// claudeGeminiHasFunctionCall 判断单条 Gemini content 是否包含 functionCall part。
func claudeGeminiHasFunctionCall(content any) bool {
	item, ok := content.(map[string]any)
	if !ok {
		return false
	}
	for _, raw := range asMapSlice(item["parts"]) {
		if part, ok := raw.(map[string]any); ok {
			if _, has := part["functionCall"]; has {
				return true
			}
		}
	}
	return false
}

// claudeGeminiHasFunctionResponse 判断单条 Gemini content 是否包含 functionResponse part。
func claudeGeminiHasFunctionResponse(content any) bool {
	item, ok := content.(map[string]any)
	if !ok {
		return false
	}
	for _, raw := range asMapSlice(item["parts"]) {
		if part, ok := raw.(map[string]any); ok {
			if _, has := part["functionResponse"]; has {
				return true
			}
		}
	}
	return false
}

// claudeGeminiSplitFunctionResponseParts 将混有 functionResponse 与普通文本/媒体的 user parts 拆分为两组，
// 防止 Vertex/Gemini 拒收同一 turn 内 functionResponse 后面紧跟 text 的请求。
func claudeGeminiSplitFunctionResponseParts(parts []any) ([]any, []any, bool) {
	fnResps := make([]any, 0, len(parts))
	rest := make([]any, 0, len(parts))
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, isResp := part["functionResponse"]; isResp {
			fnResps = append(fnResps, part)
		} else {
			rest = append(rest, part)
		}
	}
	if len(fnResps) == 0 || len(rest) == 0 {
		return nil, nil, false
	}
	return fnResps, rest, true
}

// claudeGeminiConvertMessagesToContents 将 Claude messages 直接转换为 Gemini contents，
// 完成工具名预扫描、shadow/内联签名恢复、mid-conversation system 延迟、以及拆轮处理。
func claudeGeminiConvertMessagesToContents(rawMessages []any, scope geminiShadowScope, supportsMultimodal bool) ([]any, int, error) {
	messages := claudeGeminiCoalesceSplitToolResults(rawMessages)
	toolNameByID := map[string]string{}
	thoughtSigByID := map[string]string{}

	// 预扫描历史 assistant tool_use 块，确保即使 shadow 过期也能正确解析 tool_result 的函数名。
	for _, msg := range messages {
		if !strings.EqualFold(strings.TrimSpace(stringValue(msg["role"])), "assistant") {
			continue
		}
		blocks, _ := msg["content"].([]any)
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok || stringValue(block["type"]) != "tool_use" {
				continue
			}
			rawID := stringValue(block["id"])
			baseID, inlineSig := splitGeminiToolSignature(rawID)
			name := strings.TrimSpace(stringValue(block["name"]))
			if rawID != "" && name != "" {
				toolNameByID[rawID] = name
			}
			if baseID != "" && name != "" {
				toolNameByID[baseID] = name
			}
			if sig := strings.TrimSpace(firstNonEmpty(
				inlineSig,
				stringValue(block["thoughtSignature"]),
				stringValue(block["thought_signature"]),
			)); sig != "" && baseID != "" {
				thoughtSigByID[baseID] = sig
			}
		}
	}

	leadingSystem := 0
	for leadingSystem < len(messages) && claudeGeminiIsSystemMessage(messages[leadingSystem]) {
		leadingSystem++
	}

	contents := make([]any, 0, len(messages))
	deferredSystem := make([]any, 0, 2)
	currentTurnStart := 0

	appendContent := func(role string, parts []any, preserveSeparateUser bool) {
		if len(parts) == 0 {
			return
		}
		if len(contents) > 0 && !preserveSeparateUser {
			prev, _ := contents[len(contents)-1].(map[string]any)
			if stringValue(prev["role"]) == role {
				// 不把普通文本/媒体并入上一条含 functionResponse 的 user content。
				if role != "user" || (!claudeGeminiHasFunctionResponse(prev) && !claudeGeminiHasFunctionResponse(map[string]any{"parts": parts})) {
					prevParts, _ := prev["parts"].([]any)
					prev["parts"] = append(prevParts, parts...)
					return
				}
			}
		}
		contents = append(contents, map[string]any{"role": role, "parts": parts})
	}

	for _, msg := range messages[leadingSystem:] {
		if len(deferredSystem) > 0 && (len(contents) == 0 || !claudeGeminiHasFunctionCall(contents[len(contents)-1])) {
			for _, sysItem := range deferredSystem {
				sysMap, _ := sysItem.(map[string]any)
				appendContent("user", asMapSlice(sysMap["parts"]), false)
			}
			deferredSystem = deferredSystem[:0]
			currentTurnStart = len(contents)
		}

		if claudeGeminiIsSystemMessage(msg) {
			texts := make([]string, 0, 2)
			if err := claudeGeminiCollectSystemTexts(msg["content"], &texts); err != nil {
				return nil, 0, err
			}
			if len(texts) > 0 {
				parts := make([]any, 0, len(texts))
				for _, t := range texts {
					parts = append(parts, map[string]any{"text": t})
				}
				deferredSystem = append(deferredSystem, map[string]any{"role": "user", "parts": parts})
			}
			continue
		}

		role := strings.ToLower(strings.TrimSpace(stringValue(msg["role"])))
		if role == "" {
			role = "user"
		}
		geminiRole := "user"
		if role == "assistant" {
			geminiRole = "model"
		}

		parts, err := claudeGeminiConvertBlocksToParts(msg["content"], role, scope, toolNameByID, thoughtSigByID, supportsMultimodal)
		if err != nil {
			return nil, 0, err
		}
		if len(parts) == 0 {
			continue
		}

		if role == "assistant" {
			appendContent(geminiRole, parts, false)
			continue
		}

		if fnResps, rest, split := claudeGeminiSplitFunctionResponseParts(parts); split {
			appendContent("user", fnResps, true)
			appendContent("user", rest, true)
			continue
		}

		if !claudeGeminiHasFunctionResponse(map[string]any{"parts": parts}) {
			currentTurnStart = len(contents) + 1
		}
		appendContent("user", parts, false)
	}

	if len(deferredSystem) > 0 {
		for _, sysItem := range deferredSystem {
			sysMap, _ := sysItem.(map[string]any)
			appendContent("user", asMapSlice(sysMap["parts"]), false)
		}
		currentTurnStart = len(contents)
	}

	return contents, currentTurnStart, nil
}

// claudeGeminiConvertBlocksToParts 将单条 Claude 消息的 content 转换为 Gemini parts 数组。
func claudeGeminiConvertBlocksToParts(content any, role string, scope geminiShadowScope, toolNameByID map[string]string, thoughtSigByID map[string]string, supportsMultimodal bool) ([]any, error) {
	if content == nil {
		return nil, nil
	}
	if text, ok := content.(string); ok {
		if text == "" {
			return nil, nil
		}
		return []any{map[string]any{"text": text}}, nil
	}
	blocks, ok := content.([]any)
	if !ok {
		return nil, fmt.Errorf("Anthropic message content must be a string or array")
	}

	parts := make([]any, 0, len(blocks))
	usedIDs := map[string]int{}

	for position, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		blockType := strings.ToLower(strings.TrimSpace(stringValue(block["type"])))
		switch blockType {
		case "text":
			if text := stringValue(block["text"]); text != "" {
				parts = append(parts, map[string]any{"text": text})
			}
		case "image":
			part, err := claudeGeminiImageBlockToPart(block)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, part)
			}
		case "document":
			part, err := claudeGeminiDocumentBlockToPart(block)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, part)
			}
		case "tool_use":
			if role != "assistant" {
				return nil, fmt.Errorf("tool_use blocks are only valid in assistant messages")
			}
			name := strings.TrimSpace(stringValue(block["name"]))
			if name == "" {
				continue
			}
			rawID := stringValue(block["id"])
			baseID, inlineSig := splitGeminiToolSignature(rawID)
			baseID = strings.TrimSpace(baseID)
			if baseID == "" {
				baseID = sanitizeGeminiToolCallID("", name, position)
			}
			if count := usedIDs[baseID]; count > 0 && !claudeGeminiIsSynthesizedCallID(baseID) {
				baseID = fmt.Sprintf("%s_%d", baseID, count+1)
			}
			usedIDs[baseID]++

			args, err := chatToolArgumentsObject(block["input"])
			if err != nil {
				return nil, fmt.Errorf("tool_use %q has invalid input: %w", name, err)
			}
			toolNameByID[rawID] = name
			toolNameByID[baseID] = name

			fnCall := map[string]any{"name": name, "args": args}
			if baseID != "" && !claudeGeminiIsSynthesizedCallID(baseID) {
				fnCall["id"] = baseID
			}

			sig := strings.TrimSpace(geminiShadows.lookupSignature(scope, baseID, name))
			if sig == "" {
				sig = strings.TrimSpace(firstNonEmpty(
					inlineSig,
					thoughtSigByID[baseID],
					stringValue(block["thoughtSignature"]),
					stringValue(block["thought_signature"]),
				))
			}
			if sig == "" && (scope.SessionID == "" || scope.ProviderID == "") {
				sig = lookupGeminiToolSignature(baseID, name)
			}
			if sig == "" && scope.SessionID == "" && rawID != "" {
				sig = lookupGeminiToolSignature(rawID, name)
			}

			part := map[string]any{"functionCall": fnCall}
			if sig != "" {
				part["thoughtSignature"] = sig
				rememberGeminiToolSignature(baseID, name, sig)
				if encodedArgs, err := json.Marshal(args); err == nil {
					geminiShadows.recordCall(scope, geminiShadowCall{
						CallID:    baseID,
						Name:      name,
						Arguments: string(encodedArgs),
						Signature: sig,
					})
				}
			}
			parts = append(parts, part)

		case "tool_result":
			toolUseID := strings.TrimSpace(stringValue(block["tool_use_id"]))
			baseID, _ := splitGeminiToolSignature(toolUseID)
			baseID = strings.TrimSpace(baseID)
			name := firstNonEmpty(
				toolNameByID[toolUseID],
				toolNameByID[baseID],
				geminiShadows.lookupName(scope, baseID),
			)
			if name == "" {
				// 兜底扫同一消息体内的 tool_use 块，兼容非典型调用顺序。
				for _, peerRaw := range blocks {
					peer, _ := peerRaw.(map[string]any)
					if peer != nil && stringValue(peer["type"]) == "tool_use" && stringValue(peer["id"]) == toolUseID {
						name = strings.TrimSpace(stringValue(peer["name"]))
						break
					}
				}
			}
			if name == "" {
				if baseID != "" && !claudeGeminiIsSynthesizedCallID(baseID) {
					name = baseID
				} else {
					return nil, fmt.Errorf("unable to resolve Gemini functionResponse.name for tool_use_id %q", toolUseID)
				}
			}

			respObj, mediaParts := claudeGeminiPlanToolResult(block["content"])
			fnResp := map[string]any{"name": name, "response": respObj}
			if baseID != "" && !claudeGeminiIsSynthesizedCallID(baseID) {
				fnResp["id"] = baseID
			}
			if supportsMultimodal && len(mediaParts) > 0 {
				fnResp["parts"] = mediaParts
				parts = append(parts, map[string]any{"functionResponse": fnResp})
			} else {
				parts = append(parts, map[string]any{"functionResponse": fnResp})
				if len(mediaParts) > 0 {
					parts = append(parts, map[string]any{"text": fmt.Sprintf("[tool result media for %s]", firstNonEmpty(toolUseID, name))})
					parts = append(parts, mediaParts...)
				}
			}

		case "thinking", "redacted_thinking":
			// Claude thinking 签名无法被 Gemini 验签，外发时跳过；
			// 若确有 Gemini 原生签名（非 Claude 密文）也仅绑定在 functionCall/text part 上。
			continue
		}
	}

	return parts, nil
}

// claudeGeminiImageBlockToPart 将 Claude image 内容块转为 Gemini inlineData 或 fileData。
func claudeGeminiImageBlockToPart(block map[string]any) (map[string]any, error) {
	source, _ := block["source"].(map[string]any)
	if source == nil {
		return nil, fmt.Errorf("Gemini image block missing source")
	}
	switch strings.ToLower(strings.TrimSpace(stringValue(source["type"]))) {
	case "base64":
		return map[string]any{
			"inlineData": map[string]any{
				"mimeType": firstNonEmpty(stringValue(source["media_type"]), "image/png"),
				"data":     stringValue(source["data"]),
			},
		}, nil
	case "url":
		url := strings.TrimSpace(stringValue(source["url"]))
		if strings.HasPrefix(url, "data:") {
			if mimeType, data, ok := splitDataURL(url); ok {
				return map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": data}}, nil
			}
		}
		if url == "" {
			return nil, nil
		}
		return map[string]any{
			"fileData": map[string]any{
				"mimeType": firstNonEmpty(stringValue(source["media_type"]), guessGeminiMimeType(url)),
				"fileUri":  url,
			},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported Gemini image source type %q", stringValue(source["type"]))
	}
}

// claudeGeminiDocumentBlockToPart 将 Claude document 内容块转为 Gemini 文本 part 或 inlineData/fileData。
func claudeGeminiDocumentBlockToPart(block map[string]any) (map[string]any, error) {
	source, _ := block["source"].(map[string]any)
	if source == nil {
		return nil, fmt.Errorf("Gemini document block missing source")
	}
	sourceType := strings.ToLower(strings.TrimSpace(stringValue(source["type"])))
	switch sourceType {
	case "text":
		text := stringValue(source["data"])
		if text == "" {
			text = stringValue(source["text"])
		}
		if text == "" {
			return nil, nil
		}
		if title := strings.TrimSpace(stringValue(block["title"])); title != "" {
			text = fmt.Sprintf("[%s]\n%s", title, text)
		}
		return map[string]any{"text": text}, nil
	case "base64":
		mediaType := firstNonEmpty(stringValue(source["media_type"]), "application/pdf")
		if strings.HasPrefix(strings.ToLower(mediaType), "text/") {
			if decoded, err := decodeBase64String(stringValue(source["data"])); err == nil && decoded != "" {
				return map[string]any{"text": decoded}, nil
			}
		}
		return map[string]any{
			"inlineData": map[string]any{
				"mimeType": mediaType,
				"data":     stringValue(source["data"]),
			},
		}, nil
	case "url":
		url := strings.TrimSpace(stringValue(source["url"]))
		if url == "" {
			return nil, nil
		}
		return map[string]any{
			"fileData": map[string]any{
				"mimeType": firstNonEmpty(stringValue(source["media_type"]), "application/pdf"),
				"fileUri":  url,
			},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported Gemini document source type %q", sourceType)
	}
}

// claudeGeminiPlanToolResult 拆分 Claude tool_result 中的文本与内嵌图片，
// 返回 functionResponse.response 对象以及可挂载的 Gemini 多模态 parts。
func claudeGeminiPlanToolResult(content any) (map[string]any, []any) {
	if content == nil {
		return map[string]any{"content": ""}, nil
	}
	if text, ok := content.(string); ok {
		return map[string]any{"content": text}, nil
	}
	blocks, ok := content.([]any)
	if !ok {
		return map[string]any{"content": content}, nil
	}
	texts := make([]string, 0, len(blocks))
	mediaParts := make([]any, 0, 2)
	otherBlocks := make([]any, 0, len(blocks))
	for _, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch stringValue(block["type"]) {
		case "text":
			if t := stringValue(block["text"]); t != "" {
				texts = append(texts, t)
			}
		case "image":
			if part, err := claudeGeminiImageBlockToPart(block); err == nil && part != nil {
				mediaParts = append(mediaParts, part)
				texts = append(texts, "[media attached]")
			}
		default:
			otherBlocks = append(otherBlocks, block)
		}
	}
	if len(texts) > 0 {
		return map[string]any{"content": strings.Join(texts, "\n")}, mediaParts
	}
	if len(otherBlocks) > 0 {
		return map[string]any{"content": otherBlocks}, mediaParts
	}
	return map[string]any{"content": blocks}, mediaParts
}

// claudeGeminiEnsureEndsWithUser 在消息历史以 model 结尾时补齐 user turn，满足 Gemini 校验约束。
func claudeGeminiEnsureEndsWithUser(contents []any) []any {
	if len(contents) == 0 {
		return contents
	}
	last, _ := contents[len(contents)-1].(map[string]any)
	if stringValue(last["role"]) != "model" {
		return contents
	}
	return ensureGeminiEndsWithUser(contents)
}

// claudeGeminiRequiresThoughtSignature 判断模型是否属于 Gemini 3+ 强制校验思考签名的版本。
func claudeGeminiRequiresThoughtSignature(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	version, ok := strings.CutPrefix(name, "gemini-")
	if !ok {
		return false
	}
	digits := ""
	for i := 0; i < len(version); i++ {
		if version[i] >= '0' && version[i] <= '9' {
			digits += string(version[i])
		} else {
			break
		}
	}
	major, err := strconv.Atoi(digits)
	return err == nil && major >= 3
}

// claudeGeminiFillSkipThoughtSignatures 为当前轮次中缺少签名的首条 functionCall 填充跳过校验占位符。
func claudeGeminiFillSkipThoughtSignatures(contents []any) int {
	filled := 0
	for _, raw := range contents {
		content, _ := raw.(map[string]any)
		if content == nil || stringValue(content["role"]) != "model" {
			continue
		}
		for _, rawPart := range asMapSlice(content["parts"]) {
			part, _ := rawPart.(map[string]any)
			if part == nil {
				continue
			}
			if _, hasCall := part["functionCall"]; !hasCall {
				continue
			}
			sig := firstNonEmpty(stringValue(part["thoughtSignature"]), stringValue(part["thought_signature"]))
			if strings.TrimSpace(sig) == "" {
				delete(part, "thought_signature")
				part["thoughtSignature"] = claudeGeminiSkipThoughtSignature
				filled++
			}
			// Gemini 只校验每个 model 步骤里的第一个 functionCall 签名。
			break
		}
	}
	return filled
}

// claudeGeminiBuildGenerationConfig 映射 Claude 采样参数、停止串、结构化输出和 thinking 到 Gemini generationConfig。
func claudeGeminiBuildGenerationConfig(claudeReq map[string]any, model string) map[string]any {
	config := map[string]any{}
	if value, ok := claudeReq["max_tokens"]; ok {
		config["maxOutputTokens"] = value
	}
	for src, dst := range map[string]string{
		"temperature":    "temperature",
		"top_p":          "topP",
		"top_k":          "topK",
		"stop_sequences": "stopSequences",
	} {
		if value, ok := claudeReq[src]; ok {
			config[dst] = value
		}
	}
	if outCfg, ok := claudeReq["output_config"].(map[string]any); ok {
		if format, ok := outCfg["format"].(map[string]any); ok {
			switch strings.ToLower(strings.TrimSpace(stringValue(format["type"]))) {
			case "json_object":
				config["responseMimeType"] = "application/json"
			case "json_schema":
				config["responseMimeType"] = "application/json"
				if schema, ok := format["schema"].(map[string]any); ok {
					config["responseSchema"] = toGeminiSchema(schema)
				}
			}
		}
	}
	if thinking := claudeGeminiBuildThinkingConfig(claudeReq, model); thinking != nil {
		config["thinkingConfig"] = thinking
	}
	return config
}

type claudeGeminiThinkingMode struct {
	isBudget bool
	off      int
	minimal  bool
	medium   bool
}

// claudeGeminiThinkingControl 解析模型所属的 Gemini thinking 控制方式（2.5 用 thinkingBudget，3/4 用 thinkingLevel）。
func claudeGeminiThinkingControl(model string) (claudeGeminiThinkingMode, bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	for _, seg := range strings.Split(name, "-") {
		switch seg {
		case "image", "tts", "live", "audio", "transcribe", "translate", "embedding":
			return claudeGeminiThinkingMode{}, false
		}
	}
	parts := strings.Split(name, "-")
	if len(parts) > 0 {
		switch parts[len(parts)-1] {
		case "minimal", "low", "medium", "high":
			return claudeGeminiThinkingMode{}, false
		}
	}
	rest, ok := strings.CutPrefix(name, "gemini-")
	if !ok {
		return claudeGeminiThinkingMode{}, false
	}
	dash := strings.IndexByte(rest, '-')
	if dash <= 0 || dash == len(rest)-1 {
		return claudeGeminiThinkingMode{}, false
	}
	verStr, family := rest[:dash], rest[dash+1:]
	majorStr, minorStr, hasDot := strings.Cut(verStr, ".")
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return claudeGeminiThinkingMode{}, false
	}
	minor := 0
	if hasDot {
		minor, err = strconv.Atoi(minorStr)
		if err != nil {
			return claudeGeminiThinkingMode{}, false
		}
	}
	if major >= 3 {
		minimal := strings.HasPrefix(family, "flash-lite") ||
			(strings.HasPrefix(family, "flash") && major == 3 && (minor == 0 || minor == 6))
		medium := !(major == 3 && minor == 0 && strings.HasPrefix(family, "pro"))
		return claudeGeminiThinkingMode{isBudget: false, minimal: minimal, medium: medium}, true
	}
	if major == 2 && minor == 5 {
		if strings.HasPrefix(family, "pro") {
			return claudeGeminiThinkingMode{isBudget: true, off: 128}, true
		}
		if strings.HasPrefix(family, "flash") {
			return claudeGeminiThinkingMode{isBudget: true, off: 0}, true
		}
	}
	return claudeGeminiThinkingMode{}, false
}

// claudeGeminiRequestedThinking 从 Claude thinking 与 output_config.effort 提取思考请求状态（off=true 表示显式关闭）。
func claudeGeminiRequestedThinking(claudeReq map[string]any) (effort string, off bool, specified bool) {
	thinking, _ := claudeReq["thinking"].(map[string]any)
	thinkingType := strings.ToLower(strings.TrimSpace(stringValue(thinking["type"])))
	if outCfg, ok := claudeReq["output_config"].(map[string]any); ok {
		if rawEffort := strings.ToLower(strings.TrimSpace(stringValue(outCfg["effort"]))); rawEffort != "" {
			switch rawEffort {
			case "low", "medium", "high", "xhigh", "max":
				if thinkingType == "" || thinkingType == "disabled" {
					return "", true, true
				}
				return rawEffort, false, true
			default:
				return "", false, false
			}
		}
	}
	switch thinkingType {
	case "disabled":
		return "", true, true
	case "adaptive":
		return "xhigh", false, true
	case "enabled":
		budget, hasBudget := intFromAny(thinking["budget_tokens"])
		if !hasBudget || budget >= 16000 {
			return "high", false, true
		}
		if budget < 4000 {
			return "low", false, true
		}
		return "medium", false, true
	default:
		return "", false, false
	}
}

// claudeGeminiBuildThinkingConfig 依据 cc-switch 官方档位规则生成 Gemini thinkingConfig，
// 开启思考时附带 includeThoughts=true，确保支持思考的客户端可以接收推理过程。
func claudeGeminiBuildThinkingConfig(claudeReq map[string]any, model string) map[string]any {
	mode, ok := claudeGeminiThinkingControl(model)
	if !ok {
		return nil
	}
	effort, off, specified := claudeGeminiRequestedThinking(claudeReq)
	if !specified {
		return nil
	}
	if mode.isBudget {
		budget := mode.off
		if !off {
			switch effort {
			case "low":
				budget = 1024
			case "medium":
				budget = 8192
			default:
				budget = 24576
			}
		}
		cfg := map[string]any{"thinkingBudget": budget}
		if !off {
			cfg["includeThoughts"] = true
		}
		return cfg
	}
	level := "high"
	if off {
		if mode.minimal {
			level = "minimal"
		} else {
			level = "low"
		}
	} else {
		switch effort {
		case "low":
			level = "low"
		case "medium":
			if mode.medium {
				level = "medium"
			}
		default:
			level = "high"
		}
	}
	cfg := map[string]any{"thinkingLevel": level}
	if !off {
		cfg["includeThoughts"] = true
	}
	return cfg
}

// claudeGeminiConvertTools 将 Claude tools 转为 Gemini functionDeclarations（双通道 Schema 策略）。
func claudeGeminiConvertTools(rawTools any) []any {
	tools := asMapSlice(rawTools)
	if len(tools) == 0 {
		return nil
	}
	decls := make([]any, 0, len(tools))
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(stringValue(tool["type"])), "BatchTool") {
			continue
		}
		name := strings.TrimSpace(stringValue(tool["name"]))
		if name == "" {
			continue
		}
		schema, _ := tool["input_schema"].(map[string]any)
		decls = append(decls, claudeGeminiBuildFunctionDeclaration(name, stringValue(tool["description"]), schema))
	}
	return decls
}

// claudeGeminiBuildFunctionDeclaration 按 cc-switch gemini_schema.rs 双通道规则构建函数声明：
// 若包含 Gemini parameters 子集不支持的关键字（如 additionalProperties、$defs、oneOf、allOf 等）
// 则走 parametersJsonSchema，否则走降级清洗后的 parameters。
func claudeGeminiBuildFunctionDeclaration(name, description string, inputSchema map[string]any) map[string]any {
	decl := map[string]any{
		"name":        name,
		"description": description,
	}
	normalized := claudeGeminiEnsureObjectSchema(claudeGeminiNormalizeJSONSchema(inputSchema))
	if claudeGeminiRequiresParametersJSONSchema(normalized) {
		decl["parametersJsonSchema"] = normalized
		return decl
	}
	sanitized := claudeGeminiAdaptEnumForParameters(normalized)
	decl["parameters"] = toGeminiSchema(sanitized)
	return decl
}

// claudeGeminiEnsureObjectSchema 为空对象或缺少 type 的顶层参数 schema 补全 type:"object" 与 properties:{}。
func claudeGeminiEnsureObjectSchema(schema map[string]any) map[string]any {
	if schema == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	out := cloneAnyMap(schema)
	if _, hasType := out["type"]; !hasType {
		out["type"] = "object"
	}
	if strings.EqualFold(strings.TrimSpace(stringValue(out["type"])), "object") {
		if _, hasProps := out["properties"]; !hasProps {
			out["properties"] = map[string]any{}
		}
	}
	return out
}

// claudeGeminiNormalizeJSONSchema 递归移除 $schema 与 $id 元字段。
func claudeGeminiNormalizeJSONSchema(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := cloneAnyMap(schema)
	delete(out, "$schema")
	delete(out, "$id")
	if props, ok := out["properties"].(map[string]any); ok {
		nextProps := make(map[string]any, len(props))
		for k, v := range props {
			if sub, ok := v.(map[string]any); ok {
				nextProps[k] = claudeGeminiNormalizeJSONSchema(sub)
			} else {
				nextProps[k] = v
			}
		}
		out["properties"] = nextProps
	}
	if items, ok := out["items"].(map[string]any); ok {
		out["items"] = claudeGeminiNormalizeJSONSchema(items)
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		if arr, ok := out[key].([]any); ok {
			nextArr := make([]any, 0, len(arr))
			for _, item := range arr {
				if sub, ok := item.(map[string]any); ok {
					nextArr = append(nextArr, claudeGeminiNormalizeJSONSchema(sub))
				} else {
					nextArr = append(nextArr, item)
				}
			}
			out[key] = nextArr
		}
	}
	for _, key := range []string{"not", "if", "then", "else", "additionalProperties"} {
		if sub, ok := out[key].(map[string]any); ok {
			out[key] = claudeGeminiNormalizeJSONSchema(sub)
		}
	}
	return out
}

// claudeGeminiRequiresParametersJSONSchema 判断 schema 是否超出 Gemini parameters 子集，需使用 parametersJsonSchema。
func claudeGeminiRequiresParametersJSONSchema(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	for key, val := range schema {
		switch key {
		case "type":
			if _, isArr := val.([]any); isArr {
				return true
			}
		case "format", "title", "description", "nullable", "enum", "maxItems", "minItems",
			"required", "minProperties", "maxProperties", "minLength", "maxLength",
			"pattern", "example", "propertyOrdering", "default", "minimum", "maximum":
		case "properties":
			props, ok := val.(map[string]any)
			if !ok {
				return true
			}
			for _, subRaw := range props {
				if sub, ok := subRaw.(map[string]any); ok && claudeGeminiRequiresParametersJSONSchema(sub) {
					return true
				}
			}
		case "items":
			sub, ok := val.(map[string]any)
			if !ok || claudeGeminiRequiresParametersJSONSchema(sub) {
				return true
			}
		case "anyOf":
			arr, ok := val.([]any)
			if !ok {
				return true
			}
			for _, item := range arr {
				if sub, ok := item.(map[string]any); ok && claudeGeminiRequiresParametersJSONSchema(sub) {
					return true
				}
			}
		default:
			// 包含 $ref/$defs/definitions/additionalProperties/oneOf/allOf/const/not 等富 JSON Schema 关键字。
			return true
		}
	}
	return false
}

// claudeGeminiAdaptEnumForParameters 将 parameters 通道下非 string 类型的 enum 降级写入 description，
// 防止 Gemini 报 enum[0] (TYPE_STRING) 错误。
func claudeGeminiAdaptEnumForParameters(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := cloneAnyMap(schema)
	if enumVals, ok := out["enum"].([]any); ok && len(enumVals) > 0 {
		nodeType := strings.ToLower(strings.TrimSpace(stringValue(out["type"])))
		if nodeType == "string" {
			strVals := make([]any, 0, len(enumVals))
			for _, v := range enumVals {
				if s, ok := v.(string); ok {
					strVals = append(strVals, s)
				}
			}
			if len(strVals) > 0 {
				out["enum"] = strVals
			} else {
				delete(out, "enum")
			}
		} else {
			hasNonString := false
			labels := make([]string, 0, len(enumVals))
			for _, v := range enumVals {
				if _, ok := v.(string); !ok {
					hasNonString = true
				}
				if encoded, err := json.Marshal(v); err == nil {
					labels = append(labels, string(encoded))
				}
			}
			if hasNonString {
				delete(out, "enum")
				if len(labels) > 0 {
					hint := "Allowed values: " + strings.Join(labels, ", ")
					if desc := strings.TrimSpace(stringValue(out["description"])); desc != "" {
						out["description"] = desc + " (" + hint + ")"
					} else {
						out["description"] = hint
					}
				}
			}
		}
	}
	if props, ok := out["properties"].(map[string]any); ok {
		next := make(map[string]any, len(props))
		for k, v := range props {
			if sub, ok := v.(map[string]any); ok {
				next[k] = claudeGeminiAdaptEnumForParameters(sub)
			} else {
				next[k] = v
			}
		}
		out["properties"] = next
	}
	if items, ok := out["items"].(map[string]any); ok {
		out["items"] = claudeGeminiAdaptEnumForParameters(items)
	}
	if anyOf, ok := out["anyOf"].([]any); ok {
		next := make([]any, 0, len(anyOf))
		for _, item := range anyOf {
			if sub, ok := item.(map[string]any); ok {
				next = append(next, claudeGeminiAdaptEnumForParameters(sub))
			} else {
				next = append(next, item)
			}
		}
		out["anyOf"] = next
	}
	return out
}

// claudeGeminiMapToolChoice 将 Claude tool_choice 映射为 Gemini toolConfig。
func claudeGeminiMapToolChoice(raw any) (map[string]any, error) {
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
		default:
			return nil, fmt.Errorf("unsupported tool_choice string %q", typed)
		}
	case map[string]any:
		kind := strings.ToLower(strings.TrimSpace(stringValue(typed["type"])))
		switch kind {
		case "":
			return nil, nil
		case "auto":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}, nil
		case "none":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}, nil
		case "any":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}, nil
		case "tool":
			name := strings.TrimSpace(stringValue(typed["name"]))
			cfg := map[string]any{"mode": "ANY"}
			if name != "" {
				cfg["allowedFunctionNames"] = []any{name}
			}
			return map[string]any{"functionCallingConfig": cfg}, nil
		default:
			return nil, fmt.Errorf("unsupported tool_choice type %q", kind)
		}
	default:
		return nil, nil
	}
}

// claudeGeminiUsagePayload 构造 Anthropic 规范的 usage 对象（input_tokens 已扣减缓存读/写）。
func claudeGeminiUsagePayload(usage TokenUsage) map[string]any {
	out := map[string]any{
		"input_tokens":  claudeExclusiveInputTokens(usage, usage.CacheWriteTokens),
		"output_tokens": usage.OutputTokens,
	}
	if usage.CacheTokens > 0 {
		out["cache_read_input_tokens"] = usage.CacheTokens
	}
	if usage.CacheWriteTokens > 0 {
		out["cache_creation_input_tokens"] = usage.CacheWriteTokens
	}
	return out
}

// claudeGeminiMapFinishReasonToClaude 将 Gemini finishReason 映射为 Claude stop_reason。
func claudeGeminiMapFinishReasonToClaude(reason string, hasToolUse bool, visibleText string, clientStopSequences []string) string {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "RECITATION", "SPII", "BLOCKLIST", "PROHIBITED_CONTENT", "IMAGE_PROHIBITED_CONTENT":
		return "refusal"
	default:
		if hasToolUse {
			return "tool_use"
		}
		if len(clientStopSequences) > 0 && matchedStopSequence(visibleText, clientStopSequences) != "" {
			return "stop_sequence"
		}
		return "end_turn"
	}
}

// geminiToClaudeResponseDirect 直接将原生 Gemini 响应体（单 JSON 或缓冲 SSE）转换为 Anthropic Messages JSON（1-hop）。
func geminiToClaudeResponseDirect(body []byte, model string, scope geminiShadowScope, declaredTools map[string]struct{}, clientStopSequences ...string) ([]byte, TokenUsage, error) {
	if message, code, ok := geminiErrorFromBody(body); ok {
		return geminiErrorAsClaude(message, code), TokenUsage{}, nil
	}
	response, err := geminiResponseBodyToMap(body)
	if err != nil {
		return nil, TokenUsage{}, err
	}
	if message, code, ok := geminiErrorFromMap(response); ok {
		return geminiErrorAsClaude(message, code), TokenUsage{}, nil
	}

	usage := geminiUsageFromMap(asMapValue(response["usageMetadata"]))
	respID := firstNonEmpty(stringValue(response["responseId"]), fmt.Sprintf("msg_%d", time.Now().UnixNano()))
	respModel := firstNonEmpty(model, stringValue(response["modelVersion"]))

	if feedback, ok := response["promptFeedback"].(map[string]any); ok {
		if blockReason := strings.TrimSpace(stringValue(feedback["blockReason"])); blockReason != "" {
			out := map[string]any{
				"id":            respID,
				"type":          "message",
				"role":          "assistant",
				"model":         respModel,
				"content":       []any{map[string]any{"type": "text", "text": fmt.Sprintf("Request blocked by Gemini safety filters: %s", blockReason)}},
				"stop_reason":   "refusal",
				"stop_sequence": nil,
				"usage":         claudeGeminiUsagePayload(usage),
			}
			encoded, err := json.Marshal(out)
			return encoded, usage, err
		}
	}

	candidates := asMapSlice(response["candidates"])
	if len(candidates) == 0 {
		return nil, usage, fmt.Errorf("Gemini response has no candidates")
	}
	candidate, _ := candidates[0].(map[string]any)
	contentMap, _ := candidate["content"].(map[string]any)
	parts := asMapSlice(contentMap["parts"])

	blocks := make([]any, 0, len(parts))
	var visibleBuilder strings.Builder
	hasToolUse := false
	usedIDs := map[string]int{}

	for position, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		sig := strings.TrimSpace(firstNonEmpty(stringValue(part["thoughtSignature"]), stringValue(part["thought_signature"])))

		if call, ok := part["functionCall"].(map[string]any); ok {
			rawName := strings.TrimPrefix(strings.TrimPrefix(stringValue(call["name"]), "default_api:"), "default_api.")
			name := restoreDeclaredToolName(strings.TrimSpace(rawName), declaredTools)
			if name == "" {
				continue
			}
			args, err := chatToolArgumentsObject(call["args"])
			if err != nil {
				return nil, usage, err
			}
			rawID := strings.TrimSpace(stringValue(call["id"]))
			callID := rawID
			if callID == "" {
				callID = claudeGeminiSynthesizeCallID()
			} else if count := usedIDs[callID]; count > 0 {
				callID = fmt.Sprintf("%s_%d", callID, count+1)
			}
			usedIDs[callID]++

			if sig != "" {
				rememberGeminiToolSignature(callID, name, sig)
			}
			if encodedArgs, err := json.Marshal(args); err == nil {
				geminiShadows.recordCall(scope, geminiShadowCall{
					CallID:    callID,
					Name:      name,
					Arguments: string(encodedArgs),
					Signature: sig,
				})
			}
			blocks = append(blocks, map[string]any{
				"type":  "tool_use",
				"id":    callID,
				"name":  name,
				"input": args,
			})
			hasToolUse = true
			continue
		}

		if thought, _ := part["thought"].(bool); thought {
			text := stringValue(part["text"])
			if text != "" || sig != "" {
				block := map[string]any{
					"type":     "thinking",
					"thinking": text,
				}
				if sig != "" {
					block["signature"] = sig
				}
				blocks = append(blocks, block)
			}
			continue
		}

		if text := stringValue(part["text"]); text != "" {
			visibleBuilder.WriteString(text)
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": text,
			})
		}
		_ = position
	}

	visibleText := visibleBuilder.String()
	stopReason := claudeGeminiMapFinishReasonToClaude(stringValue(candidate["finishReason"]), hasToolUse, visibleText, clientStopSequences)
	var stopSeq any
	if stopReason == "stop_sequence" {
		if matched := matchedStopSequence(visibleText, clientStopSequences); matched != "" {
			stopSeq = matched
		}
	}

	out := map[string]any{
		"id":            respID,
		"type":          "message",
		"role":          "assistant",
		"model":         respModel,
		"content":       blocks,
		"stop_reason":   stopReason,
		"stop_sequence": stopSeq,
		"usage":         claudeGeminiUsagePayload(usage),
	}
	encoded, err := json.Marshal(out)
	return encoded, usage, err
}

// geminiToClaudeRequestDirect 直接将 Gemini generateContent 请求转换为 Claude Messages 请求（1-hop）。
func geminiToClaudeRequestDirect(geminiReq map[string]any, model string, maxTokensOverride int) (map[string]any, error) {
	if geminiReq == nil {
		return nil, fmt.Errorf("empty Gemini request")
	}
	claudeReq := map[string]any{
		"model":      model,
		"max_tokens": effectiveClaudeMaxTokens(model, maxTokensOverride),
	}
	if stream, ok := geminiReq["stream"].(bool); ok && stream {
		claudeReq["stream"] = true
	} else {
		claudeReq["stream"] = false
	}

	if sysText := geminiSystemText(geminiReq["systemInstruction"]); sysText != "" {
		claudeReq["system"] = sysText
	}

	messages, err := geminiClaudeContentsToMessages(asMapSlice(geminiReq["contents"]))
	if err != nil {
		return nil, err
	}
	claudeReq["messages"] = messages

	if cfg, ok := geminiReq["generationConfig"].(map[string]any); ok {
		for src, dst := range map[string]string{
			"temperature":   "temperature",
			"topP":          "top_p",
			"topK":          "top_k",
			"stopSequences": "stop_sequences",
		} {
			if value, exists := cfg[src]; exists {
				claudeReq[dst] = value
			}
		}
		if mime := strings.ToLower(strings.TrimSpace(stringValue(cfg["responseMimeType"]))); mime == "application/json" {
			if schema, ok := cfg["responseSchema"].(map[string]any); ok && len(schema) > 0 {
				setClaudeOutputConfigFormat(claudeReq, map[string]any{
					"type":   "json_schema",
					"schema": schema,
				})
			}
		}
		if thinkingCfg, ok := cfg["thinkingConfig"].(map[string]any); ok {
			geminiClaudeApplyThinkingConfig(claudeReq, thinkingCfg, model)
		}
	}

	if tools := geminiClaudeToolDeclsToClaude(geminiReq["tools"]); len(tools) > 0 {
		claudeReq["tools"] = tools
	}
	if choice := geminiClaudeToolConfigToChoice(geminiReq["toolConfig"]); choice != nil {
		claudeReq["tool_choice"] = choice
	}

	sanitizeClaudeStopSequences(claudeReq)
	applyClaudeCacheMarks(claudeReq, nil)
	return claudeReq, nil
}

// geminiClaudeContentsToMessages 将 Gemini contents 转换为严格 user/assistant 交替的 Claude messages。
func geminiClaudeContentsToMessages(rawContents []any) ([]any, error) {
	messages := make([]any, 0, len(rawContents))
	callCounter := 0
	callIDsByName := map[string][]string{}

	appendMsg := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if len(messages) > 0 {
			prev, _ := messages[len(messages)-1].(map[string]any)
			if stringValue(prev["role"]) == role {
				prevBlocks, _ := prev["content"].([]any)
				prev["content"] = append(prevBlocks, blocks...)
				return
			}
		}
		messages = append(messages, map[string]any{"role": role, "content": blocks})
	}

	for _, raw := range rawContents {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		rawRole := strings.ToLower(strings.TrimSpace(stringValue(item["role"])))
		role := "user"
		switch rawRole {
		case "", "user", "tool", "function":
			role = "user"
		case "model", "assistant":
			role = "assistant"
		default:
			return nil, fmt.Errorf("unsupported Gemini role %q", rawRole)
		}

		blocks := make([]any, 0, 4)
		for _, rawPart := range asMapSlice(item["parts"]) {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if call, ok := part["functionCall"].(map[string]any); ok {
				name := strings.TrimSpace(stringValue(call["name"]))
				if name == "" {
					continue
				}
				callCounter++
				callID := strings.TrimSpace(stringValue(call["id"]))
				if callID == "" {
					callID = fmt.Sprintf("call_%s_%d", name, callCounter)
				}
				callIDsByName[name] = append(callIDsByName[name], callID)
				inputObj := map[string]any{}
				if m, ok := call["args"].(map[string]any); ok && m != nil {
					inputObj = m
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    callID,
					"name":  name,
					"input": inputObj,
				})
				continue
			}

			if resp, ok := part["functionResponse"].(map[string]any); ok {
				name := strings.TrimSpace(stringValue(resp["name"]))
				callID := strings.TrimSpace(stringValue(resp["id"]))
				if callID == "" && len(callIDsByName[name]) > 0 {
					callID = callIDsByName[name][0]
					callIDsByName[name] = callIDsByName[name][1:]
				}
				if callID == "" {
					callCounter++
					callID = fmt.Sprintf("call_%s_%d", firstNonEmpty(name, "tool"), callCounter)
				}
				encoded, err := json.Marshal(resp["response"])
				if err != nil {
					encoded = []byte("{}")
				}
				blocks = append(blocks, map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     string(encoded),
				})
				continue
			}

			if inline, ok := part["inlineData"].(map[string]any); ok {
				mime := strings.TrimSpace(stringValue(inline["mimeType"]))
				data := strings.TrimSpace(stringValue(inline["data"]))
				if data == "" {
					continue
				}
				if strings.HasPrefix(mime, "image/") {
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mime,
							"data":       data,
						},
					})
				} else {
					blocks = append(blocks, map[string]any{
						"type": "document",
						"source": map[string]any{
							"type":       "base64",
							"media_type": firstNonEmpty(mime, "application/pdf"),
							"data":       data,
						},
					})
				}
				continue
			}

			if file, ok := part["fileData"].(map[string]any); ok {
				uri := strings.TrimSpace(stringValue(file["fileUri"]))
				mime := strings.TrimSpace(stringValue(file["mimeType"]))
				if uri != "" && strings.HasPrefix(mime, "image/") {
					blocks = append(blocks, map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "url", "url": uri},
					})
				} else if uri != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": fmt.Sprintf("[file: %s]", uri)})
				}
				continue
			}

			if thought, _ := part["thought"].(bool); thought {
				// 跳过无原生 Anthropic 签名的 Gemini 思考片段，避免 Claude API 报无效签名 400。
				continue
			}

			if text := stringValue(part["text"]); text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
			}
		}
		appendMsg(role, blocks)
	}
	return messages, nil
}

// geminiClaudeToolDeclsToClaude 将 Gemini tools[].functionDeclarations 转为 Claude tools 数组。
func geminiClaudeToolDeclsToClaude(rawTools any) []any {
	out := make([]any, 0, 4)
	for _, rawTool := range asMapSlice(rawTools) {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		for _, rawDecl := range asMapSlice(tool["functionDeclarations"]) {
			decl, ok := rawDecl.(map[string]any)
			if !ok {
				continue
			}
			name := strings.TrimSpace(stringValue(decl["name"]))
			if name == "" {
				continue
			}
			item := map[string]any{"name": name}
			if desc := stringValue(decl["description"]); desc != "" {
				item["description"] = desc
			}
			if schema, ok := decl["parametersJsonSchema"].(map[string]any); ok && len(schema) > 0 {
				item["input_schema"] = normalizeFunctionInputSchema(map[string]any{"parameters": schema})
			} else if params, ok := decl["parameters"].(map[string]any); ok && len(params) > 0 {
				item["input_schema"] = normalizeFunctionInputSchema(map[string]any{"parameters": params})
			} else {
				item["input_schema"] = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			out = append(out, item)
		}
	}
	return out
}

// geminiClaudeToolConfigToChoice 将 Gemini toolConfig 映射为 Claude tool_choice。
func geminiClaudeToolConfigToChoice(raw any) any {
	cfg, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	calling, ok := cfg["functionCallingConfig"].(map[string]any)
	if !ok {
		return nil
	}
	switch strings.ToUpper(strings.TrimSpace(stringValue(calling["mode"]))) {
	case "NONE":
		return map[string]any{"type": "none"}
	case "AUTO":
		return map[string]any{"type": "auto"}
	case "ANY":
		allowed := stringSlice(calling["allowedFunctionNames"])
		if len(allowed) > 0 {
			return map[string]any{"type": "tool", "name": allowed[0]}
		}
		return map[string]any{"type": "any"}
	default:
		return nil
	}
}

// geminiClaudeApplyThinkingConfig 把 Gemini thinkingConfig 转为目标 Claude 模型兼容的 thinking / output_config。
func geminiClaudeApplyThinkingConfig(claudeReq map[string]any, thinkingCfg map[string]any, model string) {
	if level := strings.ToLower(strings.TrimSpace(stringValue(thinkingCfg["thinkingLevel"]))); level != "" {
		switch level {
		case "minimal", "none":
			if claudeModelRequiresAdaptiveThinking(model) {
				applyAdaptiveThinking(claudeReq, "low")
			} else {
				claudeReq["thinking"] = map[string]any{"type": "disabled"}
			}
		case "low":
			if claudeModelSupportsAdaptiveThinking(model) {
				applyAdaptiveThinking(claudeReq, "low")
			} else {
				applyEnabledThinking(claudeReq, 1024)
			}
		case "medium":
			if claudeModelSupportsAdaptiveThinking(model) {
				applyAdaptiveThinking(claudeReq, "medium")
			} else {
				applyEnabledThinking(claudeReq, 8192)
			}
		default:
			if claudeModelSupportsAdaptiveThinking(model) {
				applyAdaptiveThinking(claudeReq, "high")
			} else {
				applyEnabledThinking(claudeReq, 24576)
			}
		}
		normalizeClaudeTemperatureForThinking(claudeReq)
		return
	}

	if budget, ok := intFromAny(thinkingCfg["thinkingBudget"]); ok {
		if budget <= 0 {
			if claudeModelRequiresAdaptiveThinking(model) {
				applyAdaptiveThinking(claudeReq, "low")
			} else {
				claudeReq["thinking"] = map[string]any{"type": "disabled"}
			}
			return
		}
		if budget < thinkingBudgetFloor {
			budget = thinkingBudgetFloor
		}
		if claudeModelRequiresAdaptiveThinking(model) {
			effort := "high"
			if budget <= 4096 {
				effort = "low"
			} else if budget <= 10000 {
				effort = "medium"
			}
			applyAdaptiveThinking(claudeReq, effort)
		} else {
			applyEnabledThinking(claudeReq, budget)
		}
		normalizeClaudeTemperatureForThinking(claudeReq)
	}
}

// geminiClaudeMapFinishReasonToGemini 将 Claude stop_reason 映射为 Gemini FinishReason。
func geminiClaudeMapFinishReasonToGemini(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "max_tokens":
		return "MAX_TOKENS"
	case "refusal":
		return "SAFETY"
	case "end_turn", "stop_sequence", "tool_use":
		return "STOP"
	default:
		if strings.TrimSpace(reason) == "" {
			return "STOP"
		}
		return "OTHER"
	}
}

// claudeToGeminiResponseDirect 直接将 Claude Messages JSON 响应转为原生 Gemini generateContent 响应（1-hop）。
func claudeToGeminiResponseDirect(claudeBody []byte, model string) ([]byte, TokenUsage, error) {
	var payload map[string]any
	if err := json.Unmarshal(claudeBody, &payload); err != nil {
		return nil, TokenUsage{}, err
	}
	if errVal, ok := payload["error"]; ok {
		message, code := errorMessageFromValue(errVal, "upstream request failed")
		body, err := json.Marshal(map[string]any{
			"error": map[string]any{
				"code":    400,
				"message": message,
				"status":  firstNonEmpty(strings.ToUpper(code), "INVALID_ARGUMENT"),
			},
		})
		return body, TokenUsage{}, err
	}

	usage := ParseClaudeUsage(claudeBody)
	if isClaudeThinkingOnlyEmptyChat(payload) {
		return nil, usage, errThinkingOnlyEmptyResponse
	}

	parts := make([]any, 0, 4)
	for _, raw := range asMapSlice(payload["content"]) {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch stringValue(block["type"]) {
		case "thinking":
			if text := stringValue(block["thinking"]); text != "" {
				parts = append(parts, map[string]any{"text": text, "thought": true})
			}
		case "text":
			if text := stringValue(block["text"]); text != "" {
				parts = append(parts, map[string]any{"text": text})
			}
		case "tool_use", "server_tool_use", "mcp_tool_use":
			name := strings.TrimSpace(stringValue(block["name"]))
			if name == "" {
				continue
			}
			args := map[string]any{}
			if m, ok := block["input"].(map[string]any); ok && m != nil {
				args = m
			}
			fnCall := map[string]any{"name": name, "args": args}
			if id := strings.TrimSpace(stringValue(block["id"])); id != "" {
				fnCall["id"] = id
			}
			parts = append(parts, map[string]any{"functionCall": fnCall})
		}
	}

	candidate := map[string]any{
		"content":      map[string]any{"role": "model", "parts": parts},
		"finishReason": geminiClaudeMapFinishReasonToGemini(stringValue(payload["stop_reason"])),
	}
	out := map[string]any{
		"candidates":   []any{candidate},
		"modelVersion": firstNonEmpty(model, stringValue(payload["model"])),
	}
	if usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheTokens > 0 || usage.CacheWriteTokens > 0 {
		out["usageMetadata"] = geminiUsageMetadata(usage)
	}
	encoded, err := json.Marshal(out)
	return encoded, usage, err
}

// decodeBase64String 尝试按标准或 RawStd 解码内嵌文本类 base64 文档内容。
func decodeBase64String(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return "", nil
	}
	decoded, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(cleaned)
		if err != nil {
			return "", err
		}
	}
	return string(decoded), nil
}
