package gateway

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 本文件实现「OpenAI Chat ↔ Gemini 上游」直转核心及 Gemini 公共工具函数；
// 「Claude ↔ Gemini」与「Responses ↔ Gemini」已升级为 1-hop 直接转换
// （分别位于 convert_gemini_claude_direct*.go 与 convert_gemini_responses_direct*.go）。
//
// Gemini 入站（客户端发 Gemini，上游是 Chat/Responses/Claude）已经在
// convert_gemini_openai.go 与 convert_gemini_claude_responses.go 中实现；
// 这里补的是 README 四协议矩阵里此前缺失的 Gemini 出站列。

const (
	geminiToolSignatureMarker = "|ts:"
	geminiSignatureTTL        = 6 * time.Hour
	geminiSignatureMaxEntries = 8192
)

type geminiSignatureEntry struct {
	signature string
	name      string
	expires   time.Time
}

var geminiSignatures = struct {
	sync.Mutex
	entries map[string]geminiSignatureEntry
}{entries: map[string]geminiSignatureEntry{}}

// rememberGeminiToolSignature 记住 Gemini 针对某次 functionCall 签发的 thoughtSignature。
// 客户端回传下一轮 tool result 时只带 call id，网关靠进程内映射把签名补回历史 functionCall。
func rememberGeminiToolSignature(callID, name, signature string) {
	callID = strings.TrimSpace(callID)
	signature = strings.TrimSpace(signature)
	if callID == "" || signature == "" {
		return
	}
	now := time.Now()
	geminiSignatures.Lock()
	defer geminiSignatures.Unlock()
	if len(geminiSignatures.entries) >= geminiSignatureMaxEntries {
		for key, entry := range geminiSignatures.entries {
			if now.After(entry.expires) {
				delete(geminiSignatures.entries, key)
			}
		}
		for key := range geminiSignatures.entries {
			if len(geminiSignatures.entries) < geminiSignatureMaxEntries {
				break
			}
			delete(geminiSignatures.entries, key)
		}
	}
	geminiSignatures.entries[callID] = geminiSignatureEntry{
		signature: signature,
		name:      strings.TrimSpace(name),
		expires:   now.Add(geminiSignatureTTL),
	}
}

// lookupGeminiToolSignature 按 call id 取回签名；工具名不一致的旧记录不复用，
// 防止不同工具的 call id 偶然碰撞时把签名挂错。
func lookupGeminiToolSignature(callID, name string) string {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return ""
	}
	now := time.Now()
	geminiSignatures.Lock()
	defer geminiSignatures.Unlock()
	entry, ok := geminiSignatures.entries[callID]
	if !ok {
		return ""
	}
	if now.After(entry.expires) {
		delete(geminiSignatures.entries, callID)
		return ""
	}
	if strings.TrimSpace(name) != "" && entry.name != "" && !strings.EqualFold(entry.name, strings.TrimSpace(name)) {
		return ""
	}
	return entry.signature
}

// openAIChatToGeminiRequest 把 Chat Completions 请求转成 Gemini generateContent 请求。
// 它是 geminiToOpenAIChatRequest 的逆过程，并保持相同的 tool-call ID 与 thoughtSignature 约定。
func openAIChatToGeminiRequest(chatReq map[string]any, model string) (map[string]any, error) {
	return openAIChatToGeminiRequestWithScope(chatReq, model, geminiShadowScope{})
}

// openAIChatToGeminiRequestWithScope 在 provider/session 作用域内恢复历史签名和工具名。
// 这是 CC Switch CodexChatHistoryStore/GeminiShadowStore 的核心思路：
// 结构化 tool_calls 原样保留，签名从本会话 shadow 补回，跨会话不复用。
func openAIChatToGeminiRequestWithScope(chatReq map[string]any, model string, scope geminiShadowScope) (map[string]any, error) {
	if chatReq == nil {
		return nil, fmt.Errorf("empty Chat request")
	}
	messages := asMapSlice(chatReq["messages"])
	contents := make([]any, 0, len(messages))
	systemTexts := make([]string, 0, 2)
	toolNames := map[string]string{}

	for _, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(stringValue(message["role"])))
		switch role {
		case "system", "developer":
			if text := chatContentText(message["content"]); strings.TrimSpace(text) != "" {
				systemTexts = append(systemTexts, text)
			}
		case "assistant":
			parts := make([]any, 0, 3)
			if text := chatContentText(message["content"]); strings.TrimSpace(text) != "" {
				parts = append(parts, map[string]any{"text": text})
			}
			if thinking := firstNonEmpty(stringValue(message["reasoning_content"]), stringValue(message["reasoning"])); strings.TrimSpace(thinking) != "" {
				parts = append(parts, map[string]any{"text": thinking, "thought": true})
			}
			usedIDs := map[string]int{}
			for position, rawCall := range asMapSlice(message["tool_calls"]) {
				call, ok := rawCall.(map[string]any)
				if !ok {
					continue
				}
				fn, _ := call["function"].(map[string]any)
				name := strings.TrimSpace(stringValue(fn["name"]))
				if name == "" {
					name = strings.TrimSpace(stringValue(call["name"]))
				}
				if name == "" {
					continue
				}
				args, err := chatToolArgumentsObject(fn["arguments"])
				if err != nil {
					return nil, fmt.Errorf("tool call %q has invalid arguments: %w", name, err)
				}
				rawID := stringValue(call["id"])
				baseID, inlineSignature := splitGeminiToolSignature(rawID)
				baseID = strings.TrimSpace(baseID)
				if baseID == "" {
					baseID = sanitizeGeminiToolCallID("", name, position)
				}
				if count := usedIDs[baseID]; count > 0 {
					baseID = fmt.Sprintf("%s_%d", baseID, count+1)
				}
				usedIDs[baseID]++
				signature := geminiShadows.lookupSignature(scope, baseID, name)
				if signature == "" {
					signature = strings.TrimSpace(inlineSignature)
				}
				if signature == "" && (scope.SessionID == "" || scope.ProviderID == "") {
					signature = lookupGeminiToolSignature(baseID, name)
				}
				if signature == "" && scope.SessionID == "" && rawID != "" {
					signature = lookupGeminiToolSignature(rawID, name)
				}
				toolNames[rawID] = name
				toolNames[baseID] = name
				functionCall := map[string]any{"name": name, "args": args, "id": baseID}
				part := map[string]any{"functionCall": functionCall}
				if signature != "" {
					part["thoughtSignature"] = signature
					rememberGeminiToolSignature(baseID, name, signature)
					// 内联签名或旧全局表恢复出的签名也要回填到会话 shadow，
					// 这样下一轮只带 function_call_output 时仍能恢复完整调用。
					encodedArgs, err := json.Marshal(args)
					if err != nil {
						return nil, fmt.Errorf("tool call %q arguments cannot be encoded: %w", name, err)
					}
					geminiShadows.recordCall(scope, geminiShadowCall{
						CallID:    baseID,
						Name:      name,
						Arguments: string(encodedArgs),
						Signature: signature,
					})
				}
				parts = append(parts, part)
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "model", "parts": parts})
			}
		case "tool", "function":
			rawID := firstNonEmpty(stringValue(message["tool_call_id"]), stringValue(message["id"]))
			name := strings.TrimSpace(stringValue(message["name"]))
			baseID, _ := splitGeminiToolSignature(rawID)
			if name == "" {
				name = firstNonEmpty(toolNames[rawID], toolNames[baseID], geminiShadows.lookupName(scope, baseID))
			}
			if name == "" {
				name = firstNonEmpty(baseID, "tool")
			}
			responseObject, mediaParts := chatToolResultToGemini(message["content"])
			functionResponse := map[string]any{"name": name, "response": responseObject}
			if baseID != "" {
				// Gemini 返回的真实 id 必须原样回放，不能清洗字符或重新编号，
				// 否则 functionCall/functionResponse 和 thoughtSignature 会失去绑定。
				functionResponse["id"] = baseID
			}
			parts := []any{map[string]any{"functionResponse": functionResponse}}
			if len(mediaParts) > 0 {
				if geminiSupportsMultimodalFunctionResponse(model) {
					functionResponse["parts"] = mediaParts
				} else {
					parts = append(parts, map[string]any{"text": fmt.Sprintf("[tool result media for %s]", name)})
					parts = append(parts, mediaParts...)
				}
			}
			contents = append(contents, map[string]any{"role": "user", "parts": parts})
		default:
			parts := chatContentToGeminiParts(message["content"])
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "user", "parts": parts})
			}
		}
	}

	contents = mergeGeminiContents(contents)
	contents = ensureGeminiEndsWithUser(contents)
	body := map[string]any{"contents": contents}
	if len(systemTexts) > 0 {
		parts := make([]any, 0, len(systemTexts))
		for _, text := range systemTexts {
			parts = append(parts, map[string]any{"text": text})
		}
		body["systemInstruction"] = map[string]any{"parts": parts}
	}
	if generation := geminiGenerationConfigFromChat(chatReq, model); len(generation) > 0 {
		body["generationConfig"] = generation
	}
	if tools := geminiToolsFromChat(chatReq["tools"]); len(tools) > 0 {
		body["tools"] = []any{map[string]any{"functionDeclarations": tools}}
	}
	if toolConfig := geminiToolConfigFromChat(chatReq["tool_choice"]); toolConfig != nil {
		body["toolConfig"] = toolConfig
	}
	return body, nil
}

// chatContentText 把 Chat 的字符串内容或 content-part 数组压平成纯文本。
// 只收集文本片段，图片和工具结果由各自处理器处理。
func chatContentText(content any) string {
	switch typed := content.(type) {
	case string:
		return typed
	case []any:
		texts := make([]string, 0, len(typed))
		for _, raw := range typed {
			switch part := raw.(type) {
			case string:
				texts = append(texts, part)
			case map[string]any:
				if text := stringValue(part["text"]); text != "" {
					texts = append(texts, text)
				}
			}
		}
		return strings.Join(texts, "\n")
	case map[string]any:
		return stringValue(typed["text"])
	default:
		return stringValue(content)
	}
}

// chatContentToGeminiParts 把 Chat content 转为 Gemini parts，
// 同时处理 image_url / input_image 的 data URL 和 HTTP 文件引用。
func chatContentToGeminiParts(content any) []any {
	switch typed := content.(type) {
	case string:
		if typed != "" {
			return []any{map[string]any{"text": typed}}
		}
	case []any:
		parts := make([]any, 0, len(typed))
		for _, raw := range typed {
			switch part := raw.(type) {
			case string:
				if part != "" {
					parts = append(parts, map[string]any{"text": part})
				}
			case map[string]any:
				kind := strings.ToLower(strings.TrimSpace(stringValue(part["type"])))
				switch kind {
				case "image_url", "input_image", "image":
					if image := chatImageURLToGeminiPart(part); image != nil {
						parts = append(parts, image)
					}
				case "file", "document":
					if file := chatFilePartToGeminiPart(part); file != nil {
						parts = append(parts, file)
					}
				default:
					if text := stringValue(part["text"]); text != "" {
						parts = append(parts, map[string]any{"text": text})
					}
				}
			}
		}
		return parts
	case map[string]any:
		return chatContentToGeminiParts([]any{typed})
	}
	return nil
}

// chatImageURLToGeminiPart 把 Chat 的 image_url 映射为 Gemini：
// data URL 转 inlineData，远端 URL 转 fileData。
func chatImageURLToGeminiPart(part map[string]any) map[string]any {
	raw := part["image_url"]
	if raw == nil {
		raw = part["url"]
	}
	url := ""
	switch typed := raw.(type) {
	case string:
		url = typed
	case map[string]any:
		url = stringValue(typed["url"])
	}
	url = strings.TrimSpace(url)
	if url == "" {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(url), "data:") {
		header, data, ok := strings.Cut(url, ",")
		if !ok || data == "" {
			return nil
		}
		mime := strings.TrimPrefix(header, "data:")
		if index := strings.IndexByte(mime, ';'); index >= 0 {
			mime = mime[:index]
		}
		if mime == "" {
			mime = "application/octet-stream"
		}
		return map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}}
	}
	return map[string]any{"fileData": map[string]any{"mimeType": guessGeminiMimeType(url), "fileUri": url}}
}

// chatFilePartToGeminiPart 同时接受 Chat file part 和已经进入 Chat 中间层的
// Anthropic 风格 base64 source。
func chatFilePartToGeminiPart(part map[string]any) map[string]any {
	for _, carrier := range []map[string]any{part, asMapValue(part["file"]), asMapValue(part["source"])} {
		if carrier == nil {
			continue
		}
		if data := stringValue(carrier["data"]); data != "" {
			mime := firstNonEmpty(stringValue(carrier["mimeType"]), stringValue(carrier["media_type"]))
			if mime == "" {
				mime = "application/octet-stream"
			}
			return map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}}
		}
		if uri := firstNonEmpty(stringValue(carrier["fileUri"]), stringValue(carrier["file_url"]), stringValue(carrier["url"])); uri != "" {
			mime := firstNonEmpty(stringValue(carrier["mimeType"]), stringValue(carrier["media_type"]), guessGeminiMimeType(uri))
			return map[string]any{"fileData": map[string]any{"mimeType": mime, "fileUri": uri}}
		}
	}
	return nil
}

// asMapValue 安全地把任意值断言为 map[string]any，失败时返回 nil。
func asMapValue(value any) map[string]any {
	typed, _ := value.(map[string]any)
	return typed
}

// guessGeminiMimeType 按 URL 扩展名推断 Gemini 文件 MIME，未知图片默认 image/jpeg。
func guessGeminiMimeType(url string) string {
	lower := strings.ToLower(strings.SplitN(url, "?", 2)[0])
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".pdf"):
		return "application/pdf"
	default:
		return "image/jpeg"
	}
}

// chatToolArgumentsObject 解析 OpenAI 的 JSON 字符串 arguments，得到 Gemini 需要的对象。
// 非对象 JSON 值会包在 "value" 下，避免静默丢失。
func chatToolArgumentsObject(raw any) (map[string]any, error) {
	switch typed := raw.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return typed, nil
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return map[string]any{}, nil
		}
		var value any
		if err := json.Unmarshal([]byte(trimmed), &value); err != nil {
			return nil, err
		}
		if object, ok := value.(map[string]any); ok {
			return object, nil
		}
		return map[string]any{"value": value}, nil
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal(encoded, &value); err != nil {
			return nil, err
		}
		if object, ok := value.(map[string]any); ok {
			return object, nil
		}
		return map[string]any{"value": value}, nil
	}
}

// chatToolResultToGemini 把一条 Chat tool 消息转成 Gemini functionResponse，
// 并单独返回结果中携带的图片或文件 parts。
func chatToolResultToGemini(content any) (map[string]any, []any) {
	if object, ok := content.(map[string]any); ok {
		return object, nil
	}
	text := chatContentText(content)
	media := chatContentToGeminiParts(content)
	filtered := make([]any, 0, len(media))
	for _, raw := range media {
		part, _ := raw.(map[string]any)
		if part == nil {
			continue
		}
		if _, inline := part["inlineData"]; inline {
			filtered = append(filtered, part)
			continue
		}
		if _, file := part["fileData"]; file {
			filtered = append(filtered, part)
			continue
		}
	}
	trimmed := strings.TrimSpace(text)
	if trimmed != "" {
		var parsed any
		if json.Unmarshal([]byte(trimmed), &parsed) == nil {
			if object, ok := parsed.(map[string]any); ok {
				return object, filtered
			}
			return map[string]any{"result": parsed}, filtered
		}
		return map[string]any{"result": text}, filtered
	}
	if len(media) > 0 {
		return map[string]any{"result": ""}, filtered
	}
	return map[string]any{"result": ""}, nil
}

// geminiSupportsMultimodalFunctionResponse 判断目标 Gemini 型号是否支持
// functionResponse 中携带多模态 parts。
func geminiSupportsMultimodalFunctionResponse(model string) bool {
	lower := strings.ToLower(model)
	return strings.Contains(lower, "gemini-3") || strings.Contains(lower, "gemini-4")
}

// geminiGenerationConfigFromChat 把 Chat 的采样、JSON 输出和思考深度字段
// 映射到 Gemini generationConfig；未知字段不向前透传。
func geminiGenerationConfigFromChat(chatReq map[string]any, model string) map[string]any {
	config := map[string]any{}
	if value, ok := chatReq["max_completion_tokens"]; ok {
		config["maxOutputTokens"] = value
	} else if value, ok := chatReq["max_tokens"]; ok {
		config["maxOutputTokens"] = value
	}
	for source, target := range map[string]string{
		"temperature": "temperature",
		"top_p":       "topP",
		"top_k":       "topK",
	} {
		if value, ok := chatReq[source]; ok {
			config[target] = value
		}
	}
	if stop := chatStopSequences(chatReq["stop"]); len(stop) > 0 {
		config["stopSequences"] = stop
	}
	if format, ok := chatReq["response_format"].(map[string]any); ok {
		switch strings.ToLower(strings.TrimSpace(stringValue(format["type"]))) {
		case "json_object":
			config["responseMimeType"] = "application/json"
		case "json_schema":
			config["responseMimeType"] = "application/json"
			jsonSchema, _ := format["json_schema"].(map[string]any)
			if schema, ok := jsonSchema["schema"].(map[string]any); ok {
				config["responseSchema"] = toGeminiSchema(schema)
			}
		}
	}
	if thinking := geminiThinkingConfig(chatReq, model); thinking != nil {
		config["thinkingConfig"] = thinking
	}
	return config
}

// chatStopSequences 归一化 Chat 的 stop 字段为 Gemini stopSequences 数组。
func chatStopSequences(raw any) []any {
	switch typed := raw.(type) {
	case string:
		if strings.TrimSpace(typed) != "" {
			return []any{typed}
		}
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			if text := stringValue(item); strings.TrimSpace(text) != "" {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

// geminiThinkingConfig 把 reasoning_effort / reasoning.effort 映射到
// Gemini 2.5 的 thinkingBudget 或 Gemini 3/4 的 thinkingLevel。
func geminiThinkingConfig(chatReq map[string]any, model string) map[string]any {
	effort := strings.ToLower(strings.TrimSpace(stringValue(chatReq["reasoning_effort"])))
	if effort == "" {
		if reasoning, ok := chatReq["reasoning"].(map[string]any); ok {
			effort = strings.ToLower(strings.TrimSpace(stringValue(reasoning["effort"])))
		}
	}
	if effort == "" {
		return nil
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(model, "gemini-2.5") {
		off := 0
		if strings.Contains(model, "2.5-pro") {
			off = 128
		}
		budget := off
		switch effort {
		case "minimal", "low":
			budget = 1024
		case "medium":
			budget = 8192
		case "high", "xhigh", "max":
			budget = 24576
		}
		return map[string]any{"thinkingBudget": budget}
	}
	if strings.Contains(model, "gemini-3") || strings.Contains(model, "gemini-4") {
		level := "high"
		switch effort {
		case "none", "minimal", "low":
			level = "low"
		case "medium":
			level = "medium"
		}
		return map[string]any{"thinkingLevel": level}
	}
	return nil
}

// geminiToolsFromChat 把 Chat function tools 映射为 Gemini functionDeclarations。
func geminiToolsFromChat(raw any) []any {
	out := make([]any, 0, 4)
	for _, item := range asMapSlice(raw) {
		tool, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if kind := strings.ToLower(strings.TrimSpace(stringValue(tool["type"]))); kind != "" && kind != "function" {
			continue
		}
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			fn = tool
		}
		name := strings.TrimSpace(stringValue(fn["name"]))
		if name == "" {
			continue
		}
		declaration := map[string]any{"name": name}
		if description := stringValue(fn["description"]); strings.TrimSpace(description) != "" {
			declaration["description"] = description
		}
		if params, ok := fn["parameters"].(map[string]any); ok && len(params) > 0 {
			normalized := normalizeFunctionInputSchema(map[string]any{"parameters": params})
			declaration["parameters"] = toGeminiSchema(normalized)
		}
		out = append(out, declaration)
	}
	return out
}

// toGeminiSchema 把 JSON Schema 收敛为 Gemini functionDeclarations 可接受的子集。
// 仅 Gemini 支持的富 schema 关键字会丢弃，不支持的 union 取首个有效分支。
func toGeminiSchema(schema map[string]any) map[string]any {
	if schema == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	out := map[string]any{}
	kind := geminiSchemaType(schema)
	if kind == "" {
		if _, ok := schema["properties"]; ok {
			kind = "object"
		} else if _, ok := schema["items"]; ok {
			kind = "array"
		} else {
			kind = "string"
		}
	}
	out["type"] = kind
	if description := stringValue(schema["description"]); strings.TrimSpace(description) != "" {
		out["description"] = description
	}
	if nullable, _ := schema["nullable"].(bool); nullable {
		out["nullable"] = true
	}
	if format := stringValue(schema["format"]); format != "" {
		out["format"] = format
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		values := make([]any, 0, len(enum))
		for _, value := range enum {
			values = append(values, fmt.Sprint(value))
		}
		out["enum"] = values
	}
	if properties, ok := schema["properties"].(map[string]any); ok {
		converted := map[string]any{}
		for name, raw := range properties {
			if child, ok := raw.(map[string]any); ok {
				converted[name] = toGeminiSchema(child)
			}
		}
		out["properties"] = converted
	}
	if kind == "object" {
		if _, ok := out["properties"]; !ok {
			out["properties"] = map[string]any{}
		}
	}
	if required, ok := schema["required"].([]any); ok && len(required) > 0 {
		values := make([]any, 0, len(required))
		for _, item := range required {
			if name := stringValue(item); name != "" {
				values = append(values, name)
			}
		}
		if len(values) > 0 {
			out["required"] = values
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		out["items"] = toGeminiSchema(items)
	}
	if kind == "array" {
		if _, ok := out["items"]; !ok {
			out["items"] = map[string]any{"type": "string"}
		}
	}
	for _, union := range []string{"anyOf", "oneOf", "allOf"} {
		if branches, ok := schema[union].([]any); ok {
			for _, raw := range branches {
				if branch, ok := raw.(map[string]any); ok {
					return toGeminiSchema(branch)
				}
			}
		}
	}
	return out
}

// geminiSchemaType 读取 schema.type，兼容字符串和含 null 的类型数组。
func geminiSchemaType(schema map[string]any) string {
	switch typed := schema["type"].(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(typed))
	case []any:
		for _, raw := range typed {
			name := strings.ToLower(strings.TrimSpace(stringValue(raw)))
			if name != "" && name != "null" {
				return name
			}
		}
	}
	return ""
}

// geminiToolConfigFromChat 把 Chat tool_choice 映射为 Gemini functionCallingConfig。
func geminiToolConfigFromChat(raw any) map[string]any {
	switch typed := raw.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "none":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
		case "required":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}
		case "auto":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}
		}
	case map[string]any:
		name := ""
		if fn, ok := typed["function"].(map[string]any); ok {
			name = stringValue(fn["name"])
		}
		if name == "" {
			name = stringValue(typed["name"])
		}
		if name != "" {
			return map[string]any{"functionCallingConfig": map[string]any{
				"mode":                 "ANY",
				"allowedFunctionNames": []any{name},
			}}
		}
	}
	return nil
}

// mergeGeminiContents 合并相邻同角色 contents，保持 Gemini 对话角色交替约束。
func mergeGeminiContents(contents []any) []any {
	merged := make([]any, 0, len(contents))
	for _, raw := range contents {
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
			previous, _ := merged[len(merged)-1].(map[string]any)
			if stringValue(previous["role"]) == role {
				previousParts, _ := previous["parts"].([]any)
				previous["parts"] = append(previousParts, parts...)
				continue
			}
		}
		merged = append(merged, map[string]any{"role": role, "parts": parts})
	}
	return merged
}

// ensureGeminiEndsWithUser 确保 Gemini contents 以 user 结束；
// 模型尾条只有 functionCall 时补一个空的 functionResponse。
func ensureGeminiEndsWithUser(contents []any) []any {
	if len(contents) == 0 {
		return []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "Continue."}}}}
	}
	last, _ := contents[len(contents)-1].(map[string]any)
	if stringValue(last["role"]) != "model" {
		return contents
	}
	parts := asMapSlice(last["parts"])
	responses := make([]any, 0, len(parts))
	for _, raw := range parts {
		part, _ := raw.(map[string]any)
		call, _ := part["functionCall"].(map[string]any)
		name := stringValue(call["name"])
		if name == "" {
			continue
		}
		response := map[string]any{"name": name, "response": map[string]any{"result": ""}}
		if id := stringValue(call["id"]); id != "" {
			response["id"] = id
		}
		responses = append(responses, map[string]any{"functionResponse": response})
	}
	if len(responses) == 0 {
		responses = append(responses, map[string]any{"text": "Continue."})
	}
	return append(contents, map[string]any{"role": "user", "parts": responses})
}

// splitGeminiToolSignature 从带 |ts: 标记的 call id 拆出基础 id 和签名。
func splitGeminiToolSignature(id string) (string, string) {
	index := strings.LastIndex(id, geminiToolSignatureMarker)
	if index < 0 {
		return id, ""
	}
	return id[:index], id[index+len(geminiToolSignatureMarker):]
}

// geminiResponseCallID 优先保留 Gemini 真实 functionCall.id；缺失时按响应和位置生成稳定 id。
// CC Switch 不在响应侧丢掉上游 id，否则下一轮 functionResponse 没法精确配对。
func geminiResponseCallID(raw, name, seed string, position int) string {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		// 真实 Gemini id 是后续 functionResponse 和签名查找的键，必须逐字保留。
		return raw
	}
	seed = strings.TrimSpace(seed)
	if seed == "" {
		seed = "gemini"
	}
	sum := sha256.Sum256([]byte(seed + "\x00" + name + "\x00" + fmt.Sprintf("%d", position)))
	return "call_" + sanitizeGeminiName(name) + "_" + hex.EncodeToString(sum[:8])
}

// sanitizeGeminiToolCallID 生成 Claude 和 Responses 客户端可接受的 call id。
// Gemini 常省略 id，稳定前缀加随机后缀可保证并行调用不冲突并作为签名映射键。
func sanitizeGeminiToolCallID(raw, name string, position int) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "call_" + sanitizeGeminiName(name)
		if position > 0 {
			raw = fmt.Sprintf("%s_%d", raw, position+1)
		}
		return raw + "_" + geminiRandomHex(4)
	}
	var builder strings.Builder
	for _, char := range raw {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '_', char == '-':
			builder.WriteRune(char)
		default:
			builder.WriteByte('_')
		}
	}
	cleaned := strings.Trim(builder.String(), "_-")
	if cleaned == "" {
		cleaned = "call_" + sanitizeGeminiName(name)
	}
	if len(cleaned) > 56 {
		cleaned = strings.TrimRight(cleaned[:56], "_-")
	}
	return cleaned
}

// sanitizeGeminiName 把工具名清洗为 Gemini 允许的字母数字下划线形式。
func sanitizeGeminiName(name string) string {
	var builder strings.Builder
	for _, char := range name {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '_':
			builder.WriteRune(char)
		default:
			builder.WriteByte('_')
		}
		if builder.Len() >= 24 {
			break
		}
	}
	if builder.Len() == 0 {
		return "tool"
	}
	return builder.String()
}

// geminiRandomHex 生成指定字节数的随机十六进制串，熵源失败时退回时间戳。
func geminiRandomHex(bytesCount int) string {
	if bytesCount <= 0 {
		bytesCount = 4
	}
	buffer := make([]byte, bytesCount)
	if _, err := rand.Read(buffer); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buffer)
}

// geminiToOpenAIChatResponse 把 Gemini JSON 响应或缓冲后的 Gemini SSE 响应，
// 转成 OpenAI Chat completion。
func geminiToOpenAIChatResponse(body []byte, model string) ([]byte, TokenUsage, error) {
	return geminiToOpenAIChatResponseWithScope(body, model, geminiShadowScope{})
}

// geminiToOpenAIChatResponseWithScope 在指定 Gemini shadow 作用域内转换非流式响应。
func geminiToOpenAIChatResponseWithScope(body []byte, model string, scope geminiShadowScope) ([]byte, TokenUsage, error) {
	if message, code, ok := geminiErrorFromBody(body); ok {
		return geminiErrorAsOpenAI(message, code), TokenUsage{}, nil
	}
	response, err := geminiResponseBodyToMap(body)
	if err != nil {
		return nil, TokenUsage{}, err
	}
	chat, usage, err := geminiResponseMapToChatWithScope(response, model, scope)
	if err != nil {
		return nil, usage, err
	}
	encoded, err := json.Marshal(chat)
	return encoded, usage, err
}

// geminiResponseMapToChat 把解析后的 Gemini 响应对象转成 Chat completion，
// 同时保留思考文本、工具调用、finish_reason 与用量。
func geminiResponseMapToChat(response map[string]any, model string) (map[string]any, TokenUsage, error) {
	return geminiResponseMapToChatWithScope(response, model, geminiShadowScope{})
}

// geminiResponseMapToChatWithScope 保留 Gemini 真实工具 id，并记录本会话签名元数据。
func geminiResponseMapToChatWithScope(response map[string]any, model string, scope geminiShadowScope) (map[string]any, TokenUsage, error) {
	usage := geminiUsageFromMap(asMapValue(response["usageMetadata"]))
	if feedback, ok := response["promptFeedback"].(map[string]any); ok && stringValue(feedback["blockReason"]) != "" {
		message := "Request blocked by Gemini safety filters: " + stringValue(feedback["blockReason"])
		return map[string]any{
			"id":      "chatcmpl-" + geminiRandomHex(12),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   firstNonEmpty(stringValue(response["modelVersion"]), model),
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": message},
				"finish_reason": "content_filter",
			}},
			"usage": geminiTokenUsageAsChat(usage),
		}, usage, nil
	}
	candidates := asMapSlice(response["candidates"])
	if len(candidates) == 0 {
		return nil, usage, fmt.Errorf("Gemini response has no candidates")
	}
	candidate, _ := candidates[0].(map[string]any)
	content, _ := candidate["content"].(map[string]any)
	responseSeed := firstNonEmpty(stringValue(response["responseId"]), stringValue(response["id"]))
	if responseSeed == "" {
		responseSeed = "gemini-" + geminiRandomHex(12)
	}
	texts := make([]string, 0, 4)
	reasoning := make([]string, 0, 2)
	toolCalls := make([]any, 0, 2)
	for position, raw := range asMapSlice(content["parts"]) {
		part, _ := raw.(map[string]any)
		if part == nil {
			continue
		}
		if call, ok := part["functionCall"].(map[string]any); ok {
			name := strings.TrimPrefix(strings.TrimPrefix(stringValue(call["name"]), "default_api:"), "default_api.")
			if name == "" {
				continue
			}
			args, err := chatToolArgumentsObject(call["args"])
			if err != nil {
				return nil, usage, fmt.Errorf("Gemini tool call %q has invalid args: %w", name, err)
			}
			callID := geminiResponseCallID(stringValue(call["id"]), name, responseSeed, position)
			encodedArgs, err := json.Marshal(args)
			if err != nil {
				return nil, usage, err
			}
			signature := strings.TrimSpace(stringValue(part["thoughtSignature"]))
			if signature != "" {
				rememberGeminiToolSignature(callID, name, signature)
			}
			geminiShadows.recordCall(scope, geminiShadowCall{
				CallID: callID, Name: name, Arguments: string(encodedArgs), Signature: signature,
			})
			toolCalls = append(toolCalls, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(encodedArgs),
				},
			})
			continue
		}
		if thought, _ := part["thought"].(bool); thought {
			if text := stringValue(part["text"]); text != "" {
				reasoning = append(reasoning, text)
			}
			continue
		}
		if text := stringValue(part["text"]); text != "" {
			texts = append(texts, text)
		}
	}
	message := map[string]any{"role": "assistant"}
	if len(texts) > 0 {
		message["content"] = strings.Join(texts, "")
	} else {
		message["content"] = nil
	}
	if len(reasoning) > 0 {
		message["reasoning_content"] = strings.Join(reasoning, "")
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	finish := geminiFinishToChat(stringValue(candidate["finishReason"]), len(toolCalls) > 0)
	return map[string]any{
		"id":      "chatcmpl-" + geminiRandomHex(12),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   firstNonEmpty(stringValue(response["modelVersion"]), model),
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": geminiTokenUsageAsChat(usage),
	}, usage, nil
}

// geminiFinishToChat 把 Gemini finishReason 映射为 Chat finish_reason。
func geminiFinishToChat(reason string, hasTools bool) string {
	if hasTools {
		return "tool_calls"
	}
	upper := strings.ToUpper(strings.TrimSpace(reason))
	upper = strings.TrimPrefix(upper, "FINISH_REASON_")
	switch upper {
	case "STOP":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_PROHIBITED_CONTENT":
		return "content_filter"
	default:
		return "stop"
	}
}

// geminiUsageFromMap 从 Gemini usageMetadata 提取输入、输出、思考与缓存 token。
func geminiUsageFromMap(meta map[string]any) TokenUsage {
	if meta == nil {
		return TokenUsage{}
	}
	input, _ := intFromAny(meta["promptTokenCount"])
	candidates, _ := intFromAny(meta["candidatesTokenCount"])
	thoughts, _ := intFromAny(meta["thoughtsTokenCount"])
	cached, _ := intFromAny(meta["cachedContentTokenCount"])
	if cached == 0 {
		cached = geminiModalityTokenSum(meta["cacheTokensDetails"])
	}
	return TokenUsage{
		InputTokens:  int64(input),
		OutputTokens: int64(candidates + thoughts),
		CacheTokens:  int64(cached),
	}
}

// geminiModalityTokenSum 汇总按模态拆分的 token 明细，
// 作为缺少 cachedContentTokenCount 时的缓存回退。
func geminiModalityTokenSum(raw any) int {
	total := 0
	for _, item := range asMapSlice(raw) {
		part, _ := item.(map[string]any)
		if part == nil {
			continue
		}
		value, _ := intFromAny(firstNonEmptyValue(part["tokenCount"], part["token_count"]))
		total += value
	}
	return total
}

// firstNonEmptyValue 返回第一个可转为非空字符串的值。
func firstNonEmptyValue(values ...any) any {
	for _, value := range values {
		if value != nil && stringValue(value) != "" {
			return value
		}
	}
	return nil
}

// mergeGeminiUsage 合并多帧 Gemini 用量，逐字段取最大值以避免丢尾帧。
func mergeGeminiUsage(base, incoming TokenUsage) TokenUsage {
	return TokenUsage{
		InputTokens:      max(base.InputTokens, incoming.InputTokens),
		OutputTokens:     max(base.OutputTokens, incoming.OutputTokens),
		CacheTokens:      max(base.CacheTokens, incoming.CacheTokens),
		CacheWriteTokens: max(base.CacheWriteTokens, incoming.CacheWriteTokens),
	}
}

// geminiTokenUsageAsChat 把内部 TokenUsage 转成 OpenAI Chat usage 对象。
func geminiTokenUsageAsChat(usage TokenUsage) map[string]any {
	out := map[string]any{
		"prompt_tokens":     usage.InputTokens,
		"completion_tokens": usage.OutputTokens,
		"total_tokens":      usage.InputTokens + usage.OutputTokens,
	}
	if usage.CacheTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.CacheTokens}
	}
	if usage.CacheWriteTokens > 0 {
		out["cache_creation_input_tokens"] = usage.CacheWriteTokens
	}
	return out
}

// geminiResponseBodyToMap 接受单 JSON、JSON 数组或 Gemini alt=sse 响应体，
// 并折叠成一个 Gemini 响应对象。
func geminiResponseBodyToMap(body []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty Gemini response")
	}
	if trimmed[0] == '{' {
		var response map[string]any
		if err := json.Unmarshal(trimmed, &response); err != nil {
			return nil, err
		}
		return response, nil
	}
	chunks, err := geminiBodyChunks(trimmed)
	if err != nil {
		return nil, err
	}
	return mergeGeminiResponseChunks(chunks), nil
}

// geminiBodyChunks 从 JSON 数组或 alt=sse 文本中提取 Gemini 响应分块。
func geminiBodyChunks(body []byte) ([]map[string]any, error) {
	chunks := make([]map[string]any, 0, 4)
	if body[0] == '[' {
		var values []map[string]any
		if err := json.Unmarshal(body, &values); err != nil {
			return nil, err
		}
		return values, nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		chunks = append(chunks, chunk)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("Gemini response cannot be parsed")
	}
	return chunks, nil
}

// mergeGeminiResponseChunks 把多个 Gemini 分块合并成单响应，
// 聚合 parts、finishReason 和 usageMetadata。
func mergeGeminiResponseChunks(chunks []map[string]any) map[string]any {
	merged := map[string]any{}
	parts := make([]any, 0, 4)
	usage := TokenUsage{}
	finish := ""
	for _, chunk := range chunks {
		for key, value := range chunk {
			switch key {
			case "candidates":
				for _, raw := range asMapSlice(value) {
					candidate, _ := raw.(map[string]any)
					if candidate == nil {
						continue
					}
					if reason := stringValue(candidate["finishReason"]); reason != "" {
						finish = reason
					}
					content, _ := candidate["content"].(map[string]any)
					parts = append(parts, asMapSlice(content["parts"])...)
				}
			case "usageMetadata":
				usage = mergeGeminiUsage(usage, geminiUsageFromMap(asMapValue(value)))
			default:
				if _, exists := merged[key]; !exists || merged[key] == nil || merged[key] == "" {
					merged[key] = value
				}
			}
		}
	}
	candidate := map[string]any{"content": map[string]any{"role": "model", "parts": parts}}
	if finish != "" {
		candidate["finishReason"] = finish
	}
	merged["candidates"] = []any{candidate}
	if usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheTokens > 0 {
		meta := map[string]any{
			"promptTokenCount":        usage.InputTokens,
			"candidatesTokenCount":    usage.OutputTokens,
			"cachedContentTokenCount": usage.CacheTokens,
		}
		merged["usageMetadata"] = meta
	}
	return merged
}

// geminiToOpenAIChatStream 把 Gemini alt=sse 流转换为 OpenAI Chat Completions SSE。
// Gemini 没有 [DONE] 终止帧，这里为 Chat 客户端补齐。
func geminiToOpenAIChatStream(w http.ResponseWriter, reader io.Reader, model string) (TokenUsage, error) {
	return geminiToOpenAIChatStreamWithScope(w, reader, model, geminiShadowScope{})
}

// geminiToOpenAIChatStreamWithScope 在 provider/session 作用域内转换 Gemini SSE。
func geminiToOpenAIChatStreamWithScope(w http.ResponseWriter, reader io.Reader, model string, scope geminiShadowScope) (TokenUsage, error) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)
	chunkID := "chatcmpl-" + geminiRandomHex(12)
	created := time.Now().Unix()
	usage := TokenUsage{}
	roleSent := false
	toolIndex := 0
	hasToolCalls := false
	finishReason := ""

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if message, code, ok := geminiErrorFromMap(chunk); ok {
			return usage, fmt.Errorf("Gemini stream error %s: %s", code, message)
		}
		if feedback, ok := chunk["promptFeedback"].(map[string]any); ok && stringValue(feedback["blockReason"]) != "" {
			finishReason = "SAFETY"
		}
		if meta := asMapValue(chunk["usageMetadata"]); meta != nil {
			usage = mergeGeminiUsage(usage, geminiUsageFromMap(meta))
		}
		for _, rawCandidate := range asMapSlice(chunk["candidates"]) {
			candidate, _ := rawCandidate.(map[string]any)
			if candidate == nil {
				continue
			}
			if reason := stringValue(candidate["finishReason"]); reason != "" {
				finishReason = reason
			}
			content, _ := candidate["content"].(map[string]any)
			for _, rawPart := range asMapSlice(content["parts"]) {
				part, _ := rawPart.(map[string]any)
				if part == nil {
					continue
				}
				if call, ok := part["functionCall"].(map[string]any); ok {
					name := strings.TrimPrefix(strings.TrimPrefix(stringValue(call["name"]), "default_api:"), "default_api.")
					if name == "" {
						continue
					}
					args, err := chatToolArgumentsObject(call["args"])
					if err != nil {
						return usage, err
					}
					callSeed := firstNonEmpty(stringValue(chunk["responseId"]), stringValue(chunk["id"]), chunkID)
					callID := geminiResponseCallID(stringValue(call["id"]), name, callSeed, toolIndex)
					encodedArgs, err := json.Marshal(args)
					if err != nil {
						return usage, err
					}
					signature := strings.TrimSpace(stringValue(part["thoughtSignature"]))
					if signature != "" {
						rememberGeminiToolSignature(callID, name, signature)
					}
					geminiShadows.recordCall(scope, geminiShadowCall{
						CallID: callID, Name: name, Arguments: string(encodedArgs), Signature: signature,
					})
					delta := map[string]any{"tool_calls": []any{map[string]any{
						"index": toolIndex,
						"id":    callID,
						"type":  "function",
						"function": map[string]any{
							"name":      name,
							"arguments": string(encodedArgs),
						},
					}}}
					if !roleSent {
						delta["role"] = "assistant"
						roleSent = true
					}
					if err := writeOpenAIStreamChunk(w, flusher, chunkID, created, model, delta, nil); err != nil {
						return usage, err
					}
					toolIndex++
					hasToolCalls = true
					continue
				}
				if thought, _ := part["thought"].(bool); thought {
					if text := stringValue(part["text"]); text != "" {
						delta := map[string]any{"reasoning_content": text}
						if !roleSent {
							delta["role"] = "assistant"
							roleSent = true
						}
						if err := writeOpenAIStreamChunk(w, flusher, chunkID, created, model, delta, nil); err != nil {
							return usage, err
						}
					}
					continue
				}
				if text := stringValue(part["text"]); text != "" {
					delta := map[string]any{"content": text}
					if !roleSent {
						delta["role"] = "assistant"
						roleSent = true
					}
					if err := writeOpenAIStreamChunk(w, flusher, chunkID, created, model, delta, nil); err != nil {
						return usage, err
					}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return usage, err
	}
	if !roleSent {
		if err := writeOpenAIStreamChunk(w, flusher, chunkID, created, model, map[string]any{"role": "assistant"}, nil); err != nil {
			return usage, err
		}
	}
	finish := geminiFinishToChat(finishReason, hasToolCalls)
	if err := writeOpenAIStreamChunk(w, flusher, chunkID, created, model, map[string]any{}, finish); err != nil {
		return usage, err
	}
	if usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheTokens > 0 {
		if err := writeOpenAIStreamUsage(w, flusher, chunkID, created, model, usage); err != nil {
			return usage, err
		}
	}
	if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
		return usage, err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return usage, nil
}

// writeOpenAIStreamChunk 写一条 Chat completion chunk SSE 并立即刷新。
func writeOpenAIStreamChunk(w http.ResponseWriter, flusher http.Flusher, id string, created int64, model string, delta map[string]any, finish any) error {
	payload := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
	if err := writeOpenAISSEChunk(w, payload); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// writeOpenAIStreamUsage 写一条只携带 usage 的 Chat completion chunk SSE。
func writeOpenAIStreamUsage(w http.ResponseWriter, flusher http.Flusher, id string, created int64, model string, usage TokenUsage) error {
	payload := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{},
		"usage":   geminiTokenUsageAsChat(usage),
	}
	if err := writeOpenAISSEChunk(w, payload); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// geminiErrorFromBody 解析 Gemini 错误响应体，返回 message、code 与是否存在错误。
func geminiErrorFromBody(body []byte) (string, string, bool) {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return "", "", false
	}
	obj, _ := value.(map[string]any)
	return geminiErrorFromMap(obj)
}

// geminiErrorFromMap 从已解析的 Gemini 响应对象中提取错误信封。
func geminiErrorFromMap(obj map[string]any) (string, string, bool) {
	if obj == nil {
		return "", "", false
	}
	errObj, _ := obj["error"].(map[string]any)
	if errObj == nil {
		return "", "", false
	}
	message := firstNonEmpty(stringValue(errObj["message"]), stringValue(errObj["status"]))
	code := firstNonEmpty(stringValue(errObj["status"]), stringValue(errObj["code"]))
	if message == "" {
		message = "Gemini upstream error"
	}
	return message, code, true
}

// geminiErrorAsOpenAI 把 Gemini 错误转成 OpenAI 兼容的错误 JSON。
func geminiErrorAsOpenAI(message, code string) []byte {
	body := map[string]any{"error": map[string]any{"message": message, "type": "upstream_error"}}
	if code != "" {
		body["error"].(map[string]any)["code"] = code
	}
	encoded, _ := json.Marshal(body)
	return encoded
}
