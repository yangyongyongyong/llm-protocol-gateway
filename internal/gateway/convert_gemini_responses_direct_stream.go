package gateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 本文件实现 OpenAI Responses ↔ Gemini 原生协议的 1-hop 流式直接转换：
// - streamGeminiToResponsesDirect（Responses 客户端 ← Gemini streamGenerateContent?alt=sse）
// - streamResponsesToGeminiDirect（Gemini 客户端 ← Responses SSE）

type geminiToResponsesDirectStreamState struct {
	w           http.ResponseWriter
	visGate     *visibilityGatedSSEWriter
	model       string
	responseID  string
	scope       geminiShadowScope
	toolCtx     *codexToolContext
	clientNames map[string]struct{}

	seq             int
	outputIndex     int
	responseCreated bool

	reasoningOpened bool
	reasoningClosed bool
	reasoningItemID string
	reasoningOutIdx int
	reasoningAccum  string
	reasoningSig    string

	messageOpened bool
	messageClosed bool
	messageItemID string
	messageOutIdx int
	textAccum     string

	toolSnapshots []claudeGeminiStreamToolCall
	outputItems   []map[string]any

	finishReason    string
	blockReason     string
	usage           TokenUsage
	reasoningTokens int64
	sawCandidate    bool
}

// newGeminiToResponsesDirectStreamState 创建 Gemini → Responses 流式直转状态机，使用可见性门控缓冲首帧，
// 以便在空流或仅思考无输出时触发上层的重试逻辑。
func newGeminiToResponsesDirectStreamState(w http.ResponseWriter, model string, scope geminiShadowScope, toolCtx *codexToolContext) *geminiToResponsesDirectStreamState {
	gate := newVisibilityGatedSSEWriter(w)
	return &geminiToResponsesDirectStreamState{
		w:           gate,
		visGate:     gate,
		model:       model,
		responseID:  fmt.Sprintf("resp_%d", time.Now().UnixNano()),
		scope:       scope,
		toolCtx:     toolCtx,
		clientNames: toolCtx.ClientToolNames(),
	}
}

// revealStream 解锁可见输出门控，并确保在首次实际输出到客户端前写入 SSE 响应头。
func (s *geminiToResponsesDirectStreamState) revealStream() {
	if !s.visGate.visible {
		if s.visGate.Header().Get("Content-Type") == "" {
			s.visGate.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		}
		if s.visGate.Header().Get("Cache-Control") == "" {
			s.visGate.Header().Set("Cache-Control", "no-cache")
		}
	}
	s.visGate.markVisible()
}

// nextSeq 递增并返回下一个 SSE 序号。
func (s *geminiToResponsesDirectStreamState) nextSeq() int {
	s.seq++
	return s.seq
}

// nextOutputIndex 分配下一个 output_index。
func (s *geminiToResponsesDirectStreamState) nextOutputIndex() int {
	idx := s.outputIndex
	s.outputIndex++
	return idx
}

// ensureResponseCreated 发送 response.created 与 response.in_progress。
func (s *geminiToResponsesDirectStreamState) ensureResponseCreated() error {
	if s.responseCreated {
		return nil
	}
	s.responseCreated = true
	response := map[string]any{
		"id":     s.responseID,
		"object": "response",
		"model":  s.model,
		"status": "in_progress",
		"output": []any{},
	}
	if err := writeResponsesSSEEvent(s.w, "response.created", map[string]any{
		"type":            "response.created",
		"sequence_number": s.nextSeq(),
		"response":        response,
	}); err != nil {
		return err
	}
	return writeResponsesSSEEvent(s.w, "response.in_progress", map[string]any{
		"type":            "response.in_progress",
		"sequence_number": s.nextSeq(),
		"response":        response,
	})
}

// appendReasoningDelta 输出思考摘要增量（按需打开 reasoning item）。
func (s *geminiToResponsesDirectStreamState) appendReasoningDelta(incoming string) error {
	delta, next := claudeGeminiAccumulateDelta(s.reasoningAccum, incoming)
	if delta == "" {
		return nil
	}
	if err := s.ensureResponseCreated(); err != nil {
		return err
	}
	if !s.reasoningOpened {
		s.reasoningOpened = true
		s.reasoningOutIdx = s.nextOutputIndex()
		s.reasoningItemID = fmt.Sprintf("rs_%s_%d", s.responseID, s.reasoningOutIdx)
		if err := writeResponsesSSEEvent(s.w, "response.output_item.added", map[string]any{
			"type":            "response.output_item.added",
			"sequence_number": s.nextSeq(),
			"output_index":    s.reasoningOutIdx,
			"item": map[string]any{
				"id":                s.reasoningItemID,
				"type":              "reasoning",
				"summary":           []any{},
				"encrypted_content": nil,
			},
		}); err != nil {
			return err
		}
		if err := writeResponsesSSEEvent(s.w, "response.reasoning_summary_part.added", map[string]any{
			"type":            "response.reasoning_summary_part.added",
			"sequence_number": s.nextSeq(),
			"item_id":         s.reasoningItemID,
			"output_index":    s.reasoningOutIdx,
			"summary_index":   0,
			"part":            map[string]any{"type": "summary_text", "text": ""},
		}); err != nil {
			return err
		}
	}
	s.reasoningAccum = next
	return writeResponsesSSEEvent(s.w, "response.reasoning_summary_text.delta", map[string]any{
		"type":            "response.reasoning_summary_text.delta",
		"sequence_number": s.nextSeq(),
		"item_id":         s.reasoningItemID,
		"output_index":    s.reasoningOutIdx,
		"summary_index":   0,
		"delta":           delta,
	})
}

// closeReasoningIfOpen 关闭已打开的 reasoning item 并记录到 outputItems。
func (s *geminiToResponsesDirectStreamState) closeReasoningIfOpen() error {
	if !s.reasoningOpened || s.reasoningClosed {
		return nil
	}
	s.reasoningClosed = true
	text := s.reasoningAccum
	if err := writeResponsesSSEEvent(s.w, "response.reasoning_summary_text.done", map[string]any{
		"type":            "response.reasoning_summary_text.done",
		"sequence_number": s.nextSeq(),
		"item_id":         s.reasoningItemID,
		"output_index":    s.reasoningOutIdx,
		"summary_index":   0,
		"text":            text,
	}); err != nil {
		return err
	}
	if err := writeResponsesSSEEvent(s.w, "response.reasoning_summary_part.done", map[string]any{
		"type":            "response.reasoning_summary_part.done",
		"sequence_number": s.nextSeq(),
		"item_id":         s.reasoningItemID,
		"output_index":    s.reasoningOutIdx,
		"summary_index":   0,
		"part":            map[string]any{"type": "summary_text", "text": text},
	}); err != nil {
		return err
	}
	var encrypted any
	if enc, ok := encodeGeminiThinkingPart(text, s.reasoningSig); ok {
		encrypted = enc
	}
	item := map[string]any{
		"id":                s.reasoningItemID,
		"type":              "reasoning",
		"summary":           []map[string]any{{"type": "summary_text", "text": text}},
		"encrypted_content": encrypted,
	}
	if err := writeResponsesSSEEvent(s.w, "response.output_item.done", map[string]any{
		"type":            "response.output_item.done",
		"sequence_number": s.nextSeq(),
		"output_index":    s.reasoningOutIdx,
		"item":            item,
	}); err != nil {
		return err
	}
	s.outputItems = append(s.outputItems, item)
	return nil
}

// appendTextDelta 输出可见正文增量（先关思考项，再解锁可见门控并流式发出 output_text.delta）。
func (s *geminiToResponsesDirectStreamState) appendTextDelta(incoming string) error {
	delta, next := claudeGeminiAccumulateDelta(s.textAccum, incoming)
	if delta == "" {
		return nil
	}
	if err := s.ensureResponseCreated(); err != nil {
		return err
	}
	if err := s.closeReasoningIfOpen(); err != nil {
		return err
	}
	s.revealStream()
	if !s.messageOpened {
		s.messageOpened = true
		s.messageOutIdx = s.nextOutputIndex()
		s.messageItemID = fmt.Sprintf("%s_msg_%d", s.responseID, s.messageOutIdx)
		if err := writeResponsesSSEEvent(s.w, "response.output_item.added", map[string]any{
			"type":            "response.output_item.added",
			"sequence_number": s.nextSeq(),
			"output_index":    s.messageOutIdx,
			"item": map[string]any{
				"id":      s.messageItemID,
				"type":    "message",
				"role":    "assistant",
				"status":  "in_progress",
				"content": []any{},
			},
		}); err != nil {
			return err
		}
		if err := writeResponsesSSEEvent(s.w, "response.content_part.added", map[string]any{
			"type":            "response.content_part.added",
			"sequence_number": s.nextSeq(),
			"item_id":         s.messageItemID,
			"output_index":    s.messageOutIdx,
			"content_index":   0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			},
		}); err != nil {
			return err
		}
	}
	s.textAccum = next
	return writeResponsesSSEEvent(s.w, "response.output_text.delta", map[string]any{
		"type":            "response.output_text.delta",
		"sequence_number": s.nextSeq(),
		"item_id":         s.messageItemID,
		"output_index":    s.messageOutIdx,
		"content_index":   0,
		"delta":           delta,
	})
}

// closeMessageIfOpen 关闭已打开的 assistant message item 并记入 outputItems。
func (s *geminiToResponsesDirectStreamState) closeMessageIfOpen(phase string) error {
	if !s.messageOpened || s.messageClosed {
		return nil
	}
	s.messageClosed = true
	text := s.textAccum
	if err := writeResponsesSSEEvent(s.w, "response.output_text.done", map[string]any{
		"type":            "response.output_text.done",
		"sequence_number": s.nextSeq(),
		"item_id":         s.messageItemID,
		"output_index":    s.messageOutIdx,
		"content_index":   0,
		"text":            text,
	}); err != nil {
		return err
	}
	if err := writeResponsesSSEEvent(s.w, "response.content_part.done", map[string]any{
		"type":            "response.content_part.done",
		"sequence_number": s.nextSeq(),
		"item_id":         s.messageItemID,
		"output_index":    s.messageOutIdx,
		"content_index":   0,
		"part": map[string]any{
			"type":        "output_text",
			"text":        text,
			"annotations": []any{},
		},
	}); err != nil {
		return err
	}
	item := map[string]any{
		"id":     s.messageItemID,
		"type":   "message",
		"role":   "assistant",
		"status": "completed",
		"content": []map[string]any{{
			"type":        "output_text",
			"text":        text,
			"annotations": []any{},
		}},
	}
	if phase != "" {
		item["phase"] = phase
	}
	if err := writeResponsesSSEEvent(s.w, "response.output_item.done", map[string]any{
		"type":            "response.output_item.done",
		"sequence_number": s.nextSeq(),
		"output_index":    s.messageOutIdx,
		"item":            item,
	}); err != nil {
		return err
	}
	s.outputItems = append(s.outputItems, item)
	return nil
}

// emitToolCalls 将合并后的 toolSnapshots 逐一记录 shadow 并发送对应的 Responses 工具调用事件。
func (s *geminiToResponsesDirectStreamState) emitToolCalls() error {
	if len(s.toolSnapshots) == 0 {
		return nil
	}
	if err := s.ensureResponseCreated(); err != nil {
		return err
	}
	if err := s.closeReasoningIfOpen(); err != nil {
		return err
	}
	if err := s.closeMessageIfOpen("commentary"); err != nil {
		return err
	}
	s.revealStream()

	for _, call := range s.toolSnapshots {
		callID := sanitizeResponsesCallID(call.ID)
		argsMap := call.Args
		if argsMap == nil {
			argsMap = map[string]any{}
		}
		argsBytes, _ := json.Marshal(argsMap)
		argsJSON := emptyArgsFallback(string(argsBytes))

		if call.Signature != "" {
			rememberGeminiToolSignature(callID, call.Name, call.Signature)
		}
		geminiShadows.recordCall(s.scope, geminiShadowCall{
			CallID:    callID,
			Name:      call.Name,
			Arguments: argsJSON,
			Signature: call.Signature,
		})

		outIdx := s.nextOutputIndex()
		itemID := fmt.Sprintf("fc_%s_%d", s.responseID, outIdx)

		var addedItem map[string]any
		var doneItem map[string]any
		if s.toolCtx != nil {
			addedItem = s.toolCtx.buildResponsesToolCallItem(itemID, callID, call.Name, "", "in_progress")
			addedItem["id"] = itemID
			doneItem = s.toolCtx.buildResponsesToolCallItem(itemID, callID, call.Name, argsJSON, "completed")
			doneItem["id"] = itemID
		} else {
			name := sanitizeResponsesToolName(call.Name, s.clientNames)
			addedItem = map[string]any{
				"id":        itemID,
				"type":      "function_call",
				"call_id":   callID,
				"name":      name,
				"arguments": "",
				"status":    "in_progress",
			}
			doneItem = map[string]any{
				"id":        itemID,
				"type":      "function_call",
				"call_id":   callID,
				"name":      name,
				"arguments": argsJSON,
				"status":    "completed",
			}
		}

		if err := writeResponsesSSEEvent(s.w, "response.output_item.added", map[string]any{
			"type":            "response.output_item.added",
			"sequence_number": s.nextSeq(),
			"output_index":    outIdx,
			"item":            addedItem,
		}); err != nil {
			return err
		}

		switch stringValue(doneItem["type"]) {
		case "custom_tool_call":
			inputStr := stringValue(doneItem["input"])
			if inputStr != "" {
				if err := writeResponsesSSEEvent(s.w, "response.custom_tool_call_input.delta", map[string]any{
					"type":            "response.custom_tool_call_input.delta",
					"sequence_number": s.nextSeq(),
					"item_id":         itemID,
					"output_index":    outIdx,
					"delta":           inputStr,
				}); err != nil {
					return err
				}
			}
			if err := writeResponsesSSEEvent(s.w, "response.custom_tool_call_input.done", map[string]any{
				"type":            "response.custom_tool_call_input.done",
				"sequence_number": s.nextSeq(),
				"item_id":         itemID,
				"output_index":    outIdx,
				"input":           inputStr,
			}); err != nil {
				return err
			}
		case "tool_search_call":
			// tool_search_call 参数直接落到 output_item.done。
		default:
			if err := writeResponsesSSEEvent(s.w, "response.function_call_arguments.delta", map[string]any{
				"type":            "response.function_call_arguments.delta",
				"sequence_number": s.nextSeq(),
				"item_id":         itemID,
				"output_index":    outIdx,
				"delta":           argsJSON,
			}); err != nil {
				return err
			}
			if err := writeResponsesSSEEvent(s.w, "response.function_call_arguments.done", map[string]any{
				"type":            "response.function_call_arguments.done",
				"sequence_number": s.nextSeq(),
				"item_id":         itemID,
				"output_index":    outIdx,
				"name":            stringValue(doneItem["name"]),
				"arguments":       argsJSON,
			}); err != nil {
				return err
			}
		}

		if err := writeResponsesSSEEvent(s.w, "response.output_item.done", map[string]any{
			"type":            "response.output_item.done",
			"sequence_number": s.nextSeq(),
			"output_index":    outIdx,
			"item":            doneItem,
		}); err != nil {
			return err
		}
		s.outputItems = append(s.outputItems, doneItem)
	}
	return nil
}

// finalize 收尾发出所有尚未关闭的块与终态事件（response.completed / response.incomplete）。
func (s *geminiToResponsesDirectStreamState) finalize() error {
	status, incompleteReason := geminiResponseMapStatus(s.finishReason, s.blockReason)
	if !s.sawCandidate && len(s.toolSnapshots) == 0 && s.textAccum == "" && s.reasoningAccum == "" && s.blockReason == "" {
		return fmt.Errorf("gemini stream ended without any candidates")
	}

	if err := s.emitToolCalls(); err != nil {
		return err
	}
	if err := s.closeReasoningIfOpen(); err != nil {
		return err
	}
	phase := "final_answer"
	if incompleteReason != "" {
		phase = ""
	}
	if err := s.closeMessageIfOpen(phase); err != nil {
		return err
	}

	// 若流中完全没有任何可见正文或工具调用（仅思考或纯空候选）：
	// 如果是安全拦截或截断（status == incomplete），仍允许透传终态；否则交由空流重试机制重发。
	if !s.visGate.visible && status == "completed" {
		if s.reasoningAccum != "" {
			return fmt.Errorf("gemini stream ended with thinking-only output: %w", errThinkingOnlyEmptyResponse)
		}
		return fmt.Errorf("gemini stream ended with no visible output")
	}
	s.revealStream()
	if err := s.ensureResponseCreated(); err != nil {
		return err
	}

	if s.blockReason != "" && s.textAccum == "" && len(s.outputItems) == 0 {
		blockedText := fmt.Sprintf("Request blocked by Gemini safety filters: %s", s.blockReason)
		s.textAccum = blockedText
		s.outputItems = append(s.outputItems, map[string]any{
			"id":      fmt.Sprintf("%s_msg_0", s.responseID),
			"type":    "message",
			"role":    "assistant",
			"status":  "completed",
			"content": []map[string]any{{"type": "output_text", "text": blockedText, "annotations": []any{}}},
		})
	}

	phaseOutput(toAnySlice(s.outputItems), incompleteReason == "")
	usageMap := responsesUsagePayload(s.usage)
	usageMap["output_tokens_details"] = map[string]any{"reasoning_tokens": s.reasoningTokens}

	response := map[string]any{
		"id":          s.responseID,
		"object":      "response",
		"model":       s.model,
		"status":      status,
		"output_text": s.textAccum,
		"output":      s.outputItems,
		"usage":       usageMap,
	}
	eventName := "response.completed"
	if incompleteReason != "" {
		response["incomplete_details"] = map[string]any{"reason": incompleteReason}
		eventName = "response.incomplete"
	}
	return writeResponsesSSEEvent(s.w, eventName, map[string]any{
		"type":            eventName,
		"sequence_number": s.nextSeq(),
		"response":        response,
	})
}

// streamGeminiToResponsesDirect 1-hop 直接把原生 Gemini streamGenerateContent?alt=sse 流
// 转换为 OpenAI Responses SSE，完整透传 cached_tokens、思考摘要与 Codex 工具调用。
func streamGeminiToResponsesDirect(w http.ResponseWriter, reader io.Reader, model string, scope geminiShadowScope, toolCtx *codexToolContext, clientStopSequences ...string) (TokenUsage, error) {
	_ = clientStopSequences
	state := newGeminiToResponsesDirectStreamState(w, model, scope, toolCtx)

	r := countingReader{r: reader}
	scanner := bufio.NewScanner(&r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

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
		if msg, code, ok := geminiErrorFromMap(chunk); ok {
			return state.usage, fmt.Errorf("%s (%s)", msg, code)
		}
		if id := stringValue(chunk["responseId"]); id != "" && !state.responseCreated {
			if strings.HasPrefix(id, "resp_") {
				state.responseID = id
			} else {
				state.responseID = "resp_" + id
			}
		}
		if mv := stringValue(chunk["modelVersion"]); mv != "" && state.model == "" {
			state.model = mv
		}
		if meta, ok := chunk["usageMetadata"].(map[string]any); ok {
			state.usage = mergeGeminiUsage(state.usage, geminiUsageFromMap(meta))
			if rt := geminiThoughtsTokenCount(meta); rt > state.reasoningTokens {
				state.reasoningTokens = rt
			}
		}
		if promptFeedback, ok := chunk["promptFeedback"].(map[string]any); ok {
			if br := stringValue(promptFeedback["blockReason"]); br != "" {
				state.blockReason = br
			}
		}

		candidates := asMapSlice(chunk["candidates"])
		if len(candidates) == 0 {
			continue
		}
		candidate, ok := candidates[0].(map[string]any)
		if !ok {
			continue
		}
		state.sawCandidate = true
		if fr := stringValue(candidate["finishReason"]); fr != "" {
			state.finishReason = fr
		}

		content, _ := candidate["content"].(map[string]any)
		parts := asMapSlice(content["parts"])
		incomingTools := make([]claudeGeminiStreamToolCall, 0)
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			sig := strings.TrimSpace(firstNonEmpty(stringValue(part["thoughtSignature"]), stringValue(part["thought_signature"])))
			if isThought, _ := part["thought"].(bool); isThought {
				if sig != "" {
					state.reasoningSig = sig
				}
				if t := stringValue(part["text"]); t != "" {
					if err := state.appendReasoningDelta(t); err != nil {
						return state.usage, err
					}
				}
				continue
			}
			if t := stringValue(part["text"]); t != "" {
				if err := state.appendTextDelta(t); err != nil {
					return state.usage, err
				}
			}
			if call, ok := part["functionCall"].(map[string]any); ok {
				name := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(stringValue(call["name"])), "default_api:"), "default_api.")
				if name == "" {
					continue
				}
				rawID := strings.TrimSpace(stringValue(call["id"]))
				argsMap := asMapValue(call["args"])
				if argsMap == nil {
					argsMap = map[string]any{}
				}
				incomingTools = append(incomingTools, claudeGeminiStreamToolCall{
					ID:        rawID,
					Synthed:   rawID == "",
					Name:      name,
					Args:      argsMap,
					Signature: sig,
				})
			}
		}
		if len(incomingTools) > 0 {
			state.toolSnapshots = claudeGeminiMergeToolCallSnapshots(state.toolSnapshots, incomingTools)
		}
	}
	if err := scanner.Err(); err != nil {
		return state.usage, err
	}
	if err := state.finalize(); err != nil {
		return state.usage, err
	}
	return state.usage, nil
}

// ---------------- 方向 2 流式：Gemini 客户端 ← OpenAI Responses SSE ----------------

// streamResponsesToGeminiDirect 1-hop 直接将 OpenAI Responses SSE 流转换为 Gemini SSE 流。
func streamResponsesToGeminiDirect(w http.ResponseWriter, reader io.Reader, model string) (TokenUsage, error) {
	var usage TokenUsage
	var reasoningTokens int64
	resolvedModel := model
	headersWritten := false
	flusher, _ := w.(http.Flusher)

	ensureHeaders := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
	}

	writeGeminiChunk := func(candidate map[string]any, meta map[string]any) error {
		ensureHeaders()
		chunk := map[string]any{
			"candidates":   []any{candidate},
			"modelVersion": resolvedModel,
		}
		if len(meta) > 0 {
			chunk["usageMetadata"] = meta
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
		return nil
	}

	type pendingRespTool struct {
		itemID   string
		callID   string
		name     string
		itemType string
		args     strings.Builder
		emitted  bool
	}
	toolsByItemID := make(map[string]*pendingRespTool)
	toolsByOutIdx := make(map[int]*pendingRespTool)

	finishReason := ""
	sentAnyPart := false
	closed := false

	r := countingReader{r: reader}
	scanner := bufio.NewScanner(&r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	eventName := ""

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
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
		if errVal, ok := chunk["error"]; ok && errVal != nil {
			msg, _ := errorMessageFromValue(errVal, "upstream stream error")
			return usage, fmt.Errorf("%s", msg)
		}

		if response, ok := chunk["response"].(map[string]any); ok {
			if mv := stringValue(response["model"]); mv != "" {
				resolvedModel = mv
			}
			if usageMap, ok := response["usage"].(map[string]any); ok {
				if parsed := responsesUsageFromUsageMap(usageMap); parsed.hasReportedTokens() {
					usage = parsed
				}
				if rt := responsesReasoningTokenCount(usageMap); rt > reasoningTokens {
					reasoningTokens = rt
				}
			}
			if status := stringValue(response["status"]); status != "" {
				finishReason = responsesStatusToGeminiFinishReason(status, response["incomplete_details"])
			}
		}
		if chunkUsage := ParseResponsesUsage([]byte(payload)); chunkUsage.hasReportedTokens() {
			usage = chunkUsage
		}
		if rt := responsesReasoningTokenCount(asMapValue(chunk["usage"])); rt > reasoningTokens {
			reasoningTokens = rt
		}

		kind := eventName
		if typed := stringValue(chunk["type"]); typed != "" {
			kind = typed
		}
		outIdx := -1
		if raw, exists := chunk["output_index"]; exists {
			outIdx = int(int64FromAny(raw))
		}

		switch kind {
		case "response.output_text.delta":
			if delta := stringValue(chunk["delta"]); delta != "" {
				sentAnyPart = true
				if err := writeGeminiChunk(map[string]any{
					"content": map[string]any{
						"role":  "model",
						"parts": []any{map[string]any{"text": delta}},
					},
				}, nil); err != nil {
					return usage, err
				}
			}

		case "response.reasoning_summary_text.delta":
			if delta := stringValue(chunk["delta"]); delta != "" {
				sentAnyPart = true
				if err := writeGeminiChunk(map[string]any{
					"content": map[string]any{
						"role":  "model",
						"parts": []any{map[string]any{"text": delta, "thought": true}},
					},
				}, nil); err != nil {
					return usage, err
				}
			}

		case "response.output_item.added":
			if item, ok := chunk["item"].(map[string]any); ok {
				itemType := stringValue(item["type"])
				if itemType == "function_call" || itemType == "custom_tool_call" {
					call := &pendingRespTool{
						itemID:   stringValue(item["id"]),
						callID:   stringValue(item["call_id"]),
						name:     stringValue(item["name"]),
						itemType: itemType,
					}
					if call.itemID != "" {
						toolsByItemID[call.itemID] = call
					}
					if outIdx >= 0 {
						toolsByOutIdx[outIdx] = call
					}
				}
			}

		case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			call := toolsByItemID[stringValue(chunk["item_id"])]
			if call == nil && outIdx >= 0 {
				call = toolsByOutIdx[outIdx]
			}
			if call != nil {
				call.args.WriteString(stringValue(chunk["delta"]))
			}

		case "response.output_item.done":
			if item, ok := chunk["item"].(map[string]any); ok {
				itemType := stringValue(item["type"])
				if itemType == "function_call" || itemType == "custom_tool_call" {
					call := toolsByItemID[stringValue(item["id"])]
					if call == nil && outIdx >= 0 {
						call = toolsByOutIdx[outIdx]
					}
					name := stringValue(item["name"])
					callID := stringValue(item["call_id"])
					rawArgs := chatToolCallArgumentsFromResponsesItem(item, itemType)
					if call != nil {
						if name == "" {
							name = call.name
						}
						if callID == "" {
							callID = call.callID
						}
						if strings.TrimSpace(rawArgs) == "" || rawArgs == "{}" {
							if accum := call.args.String(); strings.TrimSpace(accum) != "" {
								rawArgs = accum
							}
						}
						if call.emitted {
							continue
						}
						call.emitted = true
					}
					if name != "" {
						argsObj := map[string]any{}
						if strings.TrimSpace(rawArgs) != "" {
							if err := json.Unmarshal([]byte(rawArgs), &argsObj); err != nil {
								argsObj = map[string]any{"raw": rawArgs}
							}
						}
						fc := map[string]any{"name": name, "args": argsObj}
						if callID != "" {
							fc["id"] = callID
						}
						sentAnyPart = true
						if err := writeGeminiChunk(map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"functionCall": fc}},
							},
						}, nil); err != nil {
							return usage, err
						}
					}
				}
			}

		case "response.completed", "response.incomplete":
			closed = true
			if finishReason == "" {
				if kind == "response.incomplete" {
					finishReason = "MAX_TOKENS"
				} else {
					finishReason = "STOP"
				}
			}
			// 兜底：若前面没有通过增量输出任何文本，从 completed response 里提取。
			if !sentAnyPart {
				if resp, ok := chunk["response"].(map[string]any); ok {
					if bodyBytes, err := json.Marshal(resp); err == nil {
						if gemBody, _, convErr := responsesToGeminiResponseDirect(bodyBytes, resolvedModel); convErr == nil {
							var gemMap map[string]any
							if json.Unmarshal(gemBody, &gemMap) == nil {
								if cands := asMapSlice(gemMap["candidates"]); len(cands) > 0 {
									if cand, ok := cands[0].(map[string]any); ok {
										meta, _ := gemMap["usageMetadata"].(map[string]any)
										return usage, writeGeminiChunk(cand, meta)
									}
								}
							}
						}
					}
				}
			}
			var meta map[string]any
			if usage.hasReportedTokens() {
				meta = geminiUsageMetadataWithReasoning(usage, reasoningTokens)
			}
			if err := writeGeminiChunk(map[string]any{
				"content":      map[string]any{"role": "model", "parts": []any{}},
				"finishReason": finishReason,
			}, meta); err != nil {
				return usage, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return usage, err
	}
	if !closed {
		if !sentAnyPart && !usage.hasReportedTokens() {
			return usage, fmt.Errorf("responses stream ended without completion")
		}
		if finishReason == "" {
			finishReason = "STOP"
		}
		var meta map[string]any
		if usage.hasReportedTokens() {
			meta = geminiUsageMetadataWithReasoning(usage, reasoningTokens)
		}
		if err := writeGeminiChunk(map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{}},
			"finishReason": finishReason,
		}, meta); err != nil {
			return usage, err
		}
	}
	return usage, nil
}
