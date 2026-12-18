package gateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// claudeGeminiStreamToolCall 记录流式响应中单个 Gemini functionCall 的累计快照。
type claudeGeminiStreamToolCall struct {
	ID         string
	Synthed    bool
	Name       string
	Args       map[string]any
	Signature  string
	RecordedID string
}

// claudeGeminiWriteSSE 向客户端写入一条 Claude Messages SSE 事件并立即 Flush。
func claudeGeminiWriteSSE(w http.ResponseWriter, event string, payload any) error {
	return writeClaudeSSE(w, event, payload)
}

// claudeGeminiMergeToolCallSnapshots 将单帧到达的 functionCall 列表合并到流式快照列表：
// 同时兼容 Vertex 累计快照流（同位置同参数重复推送 / 后续帧补出真实 id 或 thoughtSignature）
// 与 Google 官方增量流（每帧只发新增调用，无 id 时按参数区分并行调用）。
func claudeGeminiMergeToolCallSnapshots(snapshots []claudeGeminiStreamToolCall, incoming []claudeGeminiStreamToolCall) []claudeGeminiStreamToolCall {
	for position, call := range incoming {
		matchedIdx := -1
		if !call.Synthed && call.ID != "" {
			for i := range snapshots {
				if !snapshots[i].Synthed && snapshots[i].ID == call.ID {
					matchedIdx = i
					break
				}
			}
			// 兼容首帧无 id（已合成）后续帧补齐真实 id 的累计流。
			if matchedIdx < 0 && position < len(snapshots) && snapshots[position].Synthed && snapshots[position].Name == call.Name {
				matchedIdx = position
			}
		} else if position < len(snapshots) && snapshots[position].Synthed && snapshots[position].Name == call.Name {
			if len(snapshots[position].Args) == 0 || reflect.DeepEqual(snapshots[position].Args, call.Args) {
				matchedIdx = position
			}
		}

		if matchedIdx >= 0 {
			existing := snapshots[matchedIdx]
			if call.Synthed {
				call.ID = existing.ID
				call.Synthed = existing.Synthed
			}
			if call.Signature == "" {
				call.Signature = existing.Signature
			}
			if len(call.Args) == 0 && len(existing.Args) > 0 {
				call.Args = existing.Args
			}
			snapshots[matchedIdx] = call
			continue
		}

		if call.ID == "" {
			call.ID = claudeGeminiSynthesizeCallID()
			call.Synthed = true
		}
		snapshots = append(snapshots, call)
	}
	return snapshots
}

// claudeGeminiAccumulateDelta 计算增量流与累计流共用的本次新增片段，返回 delta 与更新后的累计值。
func claudeGeminiAccumulateDelta(accumulated, incoming string) (string, string) {
	if incoming == "" {
		return "", accumulated
	}
	if accumulated != "" && strings.HasPrefix(incoming, accumulated) {
		delta := incoming[len(accumulated):]
		return delta, incoming
	}
	return incoming, accumulated + incoming
}

// streamGeminiToClaudeDirect 直接将原生 Gemini streamGenerateContent?alt=sse 流转换为 Anthropic Messages SSE（1-hop）。
// 参考 cc-switch streaming_gemini.rs：在收到首帧有效数据前不写响应头以保留空流重试能力，
// 保持 thinking -> text -> tool_use 块顺序、并行同名工具区分以及签名 shadow 记忆。
func streamGeminiToClaudeDirect(w http.ResponseWriter, reader io.Reader, model string, scope geminiShadowScope, declaredTools map[string]struct{}, clientStopSequences ...string) (TokenUsage, error) {
	messageID := fmt.Sprintf("msg_%d", time.Now().UnixNano())
	resolvedModel := strings.TrimSpace(model)
	usage := TokenUsage{}

	messageStarted := false
	nextBlockIndex := 0
	thinkingBlockOpen := false
	thinkingIndex := -1
	accumulatedThinking := ""
	thinkingSig := ""

	textBlockOpen := false
	textIndex := -1
	accumulatedText := ""

	toolCalls := make([]claudeGeminiStreamToolCall, 0, 4)
	latestFinishReason := ""
	blockedText := ""

	ensureStarted := func() error {
		if messageStarted {
			return nil
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		if err := claudeGeminiWriteSSE(w, "message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            messageID,
				"type":          "message",
				"role":          "assistant",
				"model":         resolvedModel,
				"content":       []any{},
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         claudeGeminiUsagePayload(usage),
			},
		}); err != nil {
			return err
		}
		messageStarted = true
		return nil
	}

	closeThinking := func() error {
		if !thinkingBlockOpen {
			return nil
		}
		if thinkingSig != "" {
			if err := claudeGeminiWriteSSE(w, "content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": thinkingIndex,
				"delta": map[string]any{
					"type":      "signature_delta",
					"signature": thinkingSig,
				},
			}); err != nil {
				return err
			}
		}
		if err := claudeGeminiWriteSSE(w, "content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": thinkingIndex,
		}); err != nil {
			return err
		}
		thinkingBlockOpen = false
		return nil
	}

	closeText := func() error {
		if !textBlockOpen {
			return nil
		}
		if err := claudeGeminiWriteSSE(w, "content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": textIndex,
		}); err != nil {
			return err
		}
		textBlockOpen = false
		return nil
	}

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
			if !messageStarted {
				return usage, fmt.Errorf("Gemini stream error %s: %s", code, message)
			}
			_ = claudeGeminiWriteSSE(w, "error", map[string]any{
				"type": "error",
				"error": map[string]any{
					"type":    "api_error",
					"message": message,
				},
			})
			return usage, nil
		}

		if id := strings.TrimSpace(stringValue(chunk["responseId"])); id != "" && !messageStarted {
			messageID = id
		}
		if mv := strings.TrimSpace(stringValue(chunk["modelVersion"])); mv != "" && resolvedModel == "" {
			resolvedModel = mv
		}
		if meta := asMapValue(chunk["usageMetadata"]); meta != nil {
			usage = mergeGeminiUsage(usage, geminiUsageFromMap(meta))
		}
		if feedback, ok := chunk["promptFeedback"].(map[string]any); ok {
			if reason := strings.TrimSpace(stringValue(feedback["blockReason"])); reason != "" {
				blockedText = fmt.Sprintf("Request blocked by Gemini safety filters: %s", reason)
				latestFinishReason = "SAFETY"
			}
		}

		if err := ensureStarted(); err != nil {
			return usage, err
		}

		candidates := asMapSlice(chunk["candidates"])
		if len(candidates) == 0 {
			continue
		}
		candidate, _ := candidates[0].(map[string]any)
		if candidate == nil {
			continue
		}
		if reason := strings.TrimSpace(stringValue(candidate["finishReason"])); reason != "" {
			latestFinishReason = reason
		}

		contentMap, _ := candidate["content"].(map[string]any)
		parts := asMapSlice(contentMap["parts"])
		if len(parts) == 0 {
			continue
		}

		var chunkThinking strings.Builder
		var chunkText strings.Builder
		incomingCalls := make([]claudeGeminiStreamToolCall, 0, 2)

		for _, rawPart := range parts {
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
					return usage, err
				}
				rawID := strings.TrimSpace(stringValue(call["id"]))
				synthed := rawID == ""
				incomingCalls = append(incomingCalls, claudeGeminiStreamToolCall{
					ID:        rawID,
					Synthed:   synthed,
					Name:      name,
					Args:      args,
					Signature: sig,
				})
				continue
			}

			if thought, _ := part["thought"].(bool); thought {
				if text := stringValue(part["text"]); text != "" {
					chunkThinking.WriteString(text)
				}
				if sig != "" {
					thinkingSig = sig
				}
				continue
			}

			if text := stringValue(part["text"]); text != "" {
				chunkText.WriteString(text)
			}
		}

		if len(incomingCalls) > 0 {
			toolCalls = claudeGeminiMergeToolCallSnapshots(toolCalls, incomingCalls)
		}

		if incomingThink := chunkThinking.String(); incomingThink != "" {
			delta, next := claudeGeminiAccumulateDelta(accumulatedThinking, incomingThink)
			accumulatedThinking = next
			if delta != "" && !textBlockOpen {
				if !thinkingBlockOpen {
					thinkingIndex = nextBlockIndex
					nextBlockIndex++
					thinkingBlockOpen = true
					if err := claudeGeminiWriteSSE(w, "content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": thinkingIndex,
						"content_block": map[string]any{
							"type":     "thinking",
							"thinking": "",
						},
					}); err != nil {
						return usage, err
					}
				}
				if err := claudeGeminiWriteSSE(w, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": thinkingIndex,
					"delta": map[string]any{
						"type":     "thinking_delta",
						"thinking": delta,
					},
				}); err != nil {
					return usage, err
				}
			}
		}

		if incomingText := chunkText.String(); incomingText != "" {
			delta, next := claudeGeminiAccumulateDelta(accumulatedText, incomingText)
			accumulatedText = next
			if delta != "" {
				if err := closeThinking(); err != nil {
					return usage, err
				}
				if !textBlockOpen {
					textIndex = nextBlockIndex
					nextBlockIndex++
					textBlockOpen = true
					if err := claudeGeminiWriteSSE(w, "content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": textIndex,
						"content_block": map[string]any{
							"type": "text",
							"text": "",
						},
					}); err != nil {
						return usage, err
					}
				}
				if err := claudeGeminiWriteSSE(w, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": textIndex,
					"delta": map[string]any{
						"type": "text_delta",
						"text": delta,
					},
				}); err != nil {
					return usage, err
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return usage, err
	}
	if !messageStarted {
		return usage, errThinkingOnlyEmptyResponse
	}

	if accumulatedText == "" && blockedText != "" {
		if err := closeThinking(); err != nil {
			return usage, err
		}
		textIndex = nextBlockIndex
		nextBlockIndex++
		textBlockOpen = true
		if err := claudeGeminiWriteSSE(w, "content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": textIndex,
			"content_block": map[string]any{
				"type": "text",
				"text": "",
			},
		}); err != nil {
			return usage, err
		}
		if err := claudeGeminiWriteSSE(w, "content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": textIndex,
			"delta": map[string]any{
				"type": "text_delta",
				"text": blockedText,
			},
		}); err != nil {
			return usage, err
		}
		accumulatedText = blockedText
	}

	if err := closeThinking(); err != nil {
		return usage, err
	}
	if err := closeText(); err != nil {
		return usage, err
	}

	for _, call := range toolCalls {
		encodedArgs, err := json.Marshal(call.Args)
		if err != nil {
			encodedArgs = []byte("{}")
		}
		if call.Signature != "" {
			rememberGeminiToolSignature(call.ID, call.Name, call.Signature)
		}
		geminiShadows.recordCall(scope, geminiShadowCall{
			CallID:    call.ID,
			Name:      call.Name,
			Arguments: string(encodedArgs),
			Signature: call.Signature,
		})

		idx := nextBlockIndex
		nextBlockIndex++
		if err := claudeGeminiWriteSSE(w, "content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": idx,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    call.ID,
				"name":  call.Name,
				"input": map[string]any{},
			},
		}); err != nil {
			return usage, err
		}
		if err := claudeGeminiWriteSSE(w, "content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": idx,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": string(encodedArgs),
			},
		}); err != nil {
			return usage, err
		}
		if err := claudeGeminiWriteSSE(w, "content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": idx,
		}); err != nil {
			return usage, err
		}
	}

	stopReason := claudeGeminiMapFinishReasonToClaude(latestFinishReason, len(toolCalls) > 0, accumulatedText, clientStopSequences)
	if blockedText != "" {
		stopReason = "refusal"
	}
	var stopSeq any
	if stopReason == "stop_sequence" {
		if matched := matchedStopSequence(accumulatedText, clientStopSequences); matched != "" {
			stopSeq = matched
		}
	}

	if err := claudeGeminiWriteSSE(w, "message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": stopSeq,
		},
		"usage": claudeGeminiUsagePayload(usage),
	}); err != nil {
		return usage, err
	}
	if err := claudeGeminiWriteSSE(w, "message_stop", map[string]any{
		"type": "message_stop",
	}); err != nil {
		return usage, err
	}
	return usage, nil
}

// claudeToGeminiStreamBlock 记录 Claude SSE 流中单个内容块的局部状态。
type claudeToGeminiStreamBlock struct {
	Kind string
	ID   string
	Name string
	Args strings.Builder
}

// streamClaudeToGeminiDirect 直接将 Claude Messages SSE 流转换为原生 Gemini alt=sse 流（1-hop）。
func streamClaudeToGeminiDirect(w http.ResponseWriter, reader io.Reader, model string) (TokenUsage, error) {
	usage := TokenUsage{}
	resolvedModel := strings.TrimSpace(model)
	headersWritten := false
	sentAnything := false
	usageEmitted := false
	flusher, _ := w.(http.Flusher)

	blocks := map[int]*claudeToGeminiStreamBlock{}
	currentEvent := ""
	var dataLines []string

	writeChunk := func(chunk map[string]any) error {
		if !headersWritten {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			headersWritten = true
		}
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", encoded); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		sentAnything = true
		return nil
	}

	flushEvent := func(eventName, payload string) error {
		if strings.TrimSpace(payload) == "" || strings.TrimSpace(payload) == "[DONE]" {
			return nil
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return nil
		}
		if eventName == "" {
			eventName = stringValue(ev["type"])
		}

		switch eventName {
		case "error":
			msg, code := errorMessageFromValue(ev["error"], "upstream Claude stream error")
			if !headersWritten {
				return fmt.Errorf("Claude stream error %s: %s", code, msg)
			}
			_ = writeChunk(map[string]any{
				"error": map[string]any{
					"code":    400,
					"message": msg,
					"status":  firstNonEmpty(strings.ToUpper(code), "INVALID_ARGUMENT"),
				},
			})
		case "message_start":
			if msg, ok := ev["message"].(map[string]any); ok {
				if m := strings.TrimSpace(stringValue(msg["model"])); m != "" && resolvedModel == "" {
					resolvedModel = m
				}
				if uMap, ok := msg["usage"].(map[string]any); ok {
					parsed := parseClaudeUsageMap(uMap)
					if usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.CacheTokens == 0 && usage.CacheWriteTokens == 0 {
						usage = parsed
					} else {
						usage = mergeGeminiUsage(usage, parsed)
					}
				}
			}
		case "content_block_start":
			idx, _ := intFromAny(ev["index"])
			block, _ := ev["content_block"].(map[string]any)
			if block == nil {
				return nil
			}
			blocks[idx] = &claudeToGeminiStreamBlock{
				Kind: strings.TrimSpace(stringValue(block["type"])),
				ID:   strings.TrimSpace(stringValue(block["id"])),
				Name: strings.TrimSpace(stringValue(block["name"])),
			}
		case "content_block_delta":
			idx, _ := intFromAny(ev["index"])
			delta, _ := ev["delta"].(map[string]any)
			if delta == nil {
				return nil
			}
			switch stringValue(delta["type"]) {
			case "thinking_delta":
				if text := stringValue(delta["thinking"]); text != "" {
					return writeChunk(map[string]any{
						"candidates": []any{map[string]any{
							"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": text, "thought": true}}},
						}},
						"modelVersion": resolvedModel,
					})
				}
			case "text_delta":
				if text := stringValue(delta["text"]); text != "" {
					return writeChunk(map[string]any{
						"candidates": []any{map[string]any{
							"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}},
						}},
						"modelVersion": resolvedModel,
					})
				}
			case "input_json_delta":
				if b := blocks[idx]; b != nil {
					b.Args.WriteString(stringValue(delta["partial_json"]))
				}
			}
		case "content_block_stop":
			idx, _ := intFromAny(ev["index"])
			b := blocks[idx]
			if b == nil {
				return nil
			}
			delete(blocks, idx)
			if b.Kind == "tool_use" && b.Name != "" {
				args := map[string]any{}
				if rawArgs := strings.TrimSpace(b.Args.String()); rawArgs != "" {
					if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
						return fmt.Errorf("tool call %q has invalid JSON arguments: %w", b.Name, err)
					}
				}
				fnCall := map[string]any{"name": b.Name, "args": args}
				if b.ID != "" {
					fnCall["id"] = b.ID
				}
				return writeChunk(map[string]any{
					"candidates": []any{map[string]any{
						"content": map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": fnCall}}},
					}},
					"modelVersion": resolvedModel,
				})
			}
		case "message_delta":
			if uMap, ok := ev["usage"].(map[string]any); ok {
				parsed := parseClaudeUsageMap(uMap)
				if parsed.InputTokens > 0 || parsed.CacheTokens > 0 || parsed.CacheWriteTokens > 0 {
					usage.InputTokens = parsed.InputTokens
					usage.CacheTokens = parsed.CacheTokens
					if parsed.CacheWriteTokens > 0 {
						usage.CacheWriteTokens = parsed.CacheWriteTokens
					}
				}
				if parsed.OutputTokens > 0 {
					usage.OutputTokens = parsed.OutputTokens
				}
			}
			delta, _ := ev["delta"].(map[string]any)
			if stopReason := stringValue(delta["stop_reason"]); stopReason != "" {
				chunk := map[string]any{
					"candidates": []any{map[string]any{
						"finishReason": geminiClaudeMapFinishReasonToGemini(stopReason),
					}},
					"modelVersion": resolvedModel,
				}
				if usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheTokens > 0 || usage.CacheWriteTokens > 0 {
					chunk["usageMetadata"] = geminiUsageMetadata(usage)
					usageEmitted = true
				}
				return writeChunk(chunk)
			}
		}
		return nil
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 {
				if err := flushEvent(currentEvent, strings.Join(dataLines, "\n")); err != nil {
					return usage, err
				}
				dataLines = dataLines[:0]
			}
			currentEvent = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return usage, err
	}
	if len(dataLines) > 0 {
		if err := flushEvent(currentEvent, strings.Join(dataLines, "\n")); err != nil {
			return usage, err
		}
	}
	if !sentAnything {
		return usage, errThinkingOnlyEmptyResponse
	}
	if !usageEmitted && (usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheTokens > 0 || usage.CacheWriteTokens > 0) {
		if err := writeChunk(map[string]any{
			"usageMetadata": geminiUsageMetadata(usage),
			"modelVersion":  resolvedModel,
		}); err != nil {
			return usage, err
		}
	}
	return usage, nil
}
