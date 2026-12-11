package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestResponsesToClaudeRequestDirectBasic(t *testing.T) {
	responsesReq := map[string]any{
		"model":        "claude-sonnet-5",
		"instructions": "You are helpful.",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "hi"},
		},
		"max_output_tokens": float64(1024),
		"reasoning":         map[string]any{"effort": "high"},
	}
	claudeReq, _, err := responsesToClaudeRequestDirect(responsesReq, "claude-sonnet-5", 0)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if claudeReq["system"] != "You are helpful." {
		t.Fatalf("system not carried: %v", claudeReq["system"])
	}
	msgs, ok := claudeReq["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages wrong: %#v", claudeReq["messages"])
	}
	first := msgs[0].(map[string]any)
	if first["role"] != "user" {
		t.Fatalf("first role not user: %v", first["role"])
	}
	if claudeReq["thinking"] == nil {
		t.Fatalf("thinking should be set for sonnet-5 with high effort")
	}
	if got := int(int64FromAny(claudeReq["max_tokens"])); got != 1024 {
		t.Fatalf("max_tokens should follow client max_output_tokens, got %d", got)
	}
}

func TestClaudeToResponsesDirectThinkingRoundTrip(t *testing.T) {
	claudeResp := map[string]any{
		"id":    "msg_123",
		"model": "claude-sonnet-5",
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "let me think", "signature": "sig-abc"},
			map[string]any{"type": "text", "text": "hello"},
			map[string]any{"type": "tool_use", "id": "tu_1", "name": "ExecCommand", "input": map[string]any{"cmd": "ls"}},
		},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": float64(10), "output_tokens": float64(5)},
	}
	body, _ := json.Marshal(claudeResp)
	clientTools := map[string]struct{}{"exec_command": {}}
	out, _, err := claudeToResponsesResponseDirect(body, "claude-sonnet-5", codexToolContextFromClientNames(clientTools))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	output := got["output"].([]any)
	if len(output) < 3 {
		t.Fatalf("expected 3 output items, got %d: %s", len(output), out)
	}
	// item 0: reasoning with encrypted_content
	reasoning := output[0].(map[string]any)
	if reasoning["type"] != "reasoning" {
		t.Fatalf("item0 not reasoning: %v", reasoning["type"])
	}
	enc, _ := reasoning["encrypted_content"].(string)
	if enc == "" {
		t.Fatalf("reasoning missing encrypted_content")
	}
	// Round-trip: decode should restore the signed block.
	block, ok := decodeAnthropicThinkingBlock(enc)
	if !ok || block["signature"] != "sig-abc" {
		t.Fatalf("encrypted_content round-trip failed: %#v", block)
	}
	// Feed the reasoning item back into a request and confirm the signed block
	// replays. The reasoning item must be followed by assistant output (here a
	// function_call) in the same turn — a bare trailing thinking block would be
	// rejected by Anthropic and is dropped by dropTrailingAssistantThinking.
	replayReq := map[string]any{
		"model": "claude-sonnet-5",
		"input": []any{
			reasoning,
			map[string]any{"type": "function_call", "call_id": "tu_1", "name": "exec_command", "arguments": `{"cmd":"ls"}`},
			map[string]any{"type": "function_call_output", "call_id": "tu_1", "output": "ok"},
		},
	}
	claudeReq, _, err := responsesToClaudeRequestDirect(replayReq, "claude-sonnet-5", 0)
	if err != nil {
		t.Fatalf("replay convert: %v", err)
	}
	replayMsgs := claudeReq["messages"].([]any)
	foundThinking := false
	for _, m := range replayMsgs {
		msg := m.(map[string]any)
		if blocks, ok := msg["content"].([]any); ok {
			for _, b := range blocks {
				if bm, ok := b.(map[string]any); ok && bm["type"] == "thinking" {
					foundThinking = true
				}
			}
		}
	}
	if !foundThinking {
		t.Fatalf("signed thinking block did not replay into claude request: %s", mustJSON(claudeReq))
	}

	// tool_use item should restore the client tool name.
	last := output[len(output)-1].(map[string]any)
	if last["type"] != "function_call" || last["name"] != "exec_command" {
		t.Fatalf("tool name not restored: %#v", last)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestClaudeToResponsesRequestDirectBasic(t *testing.T) {
	claudeReq := map[string]any{
		"model":      "gpt-5",
		"system":     "Be concise.",
		"max_tokens": float64(512),
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "lookup", "input": map[string]any{"q": "x"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": "ok"},
			}},
		},
		"tools": []any{
			map[string]any{
				"name":         "lookup",
				"description":  "look things up",
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
		"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(4096)},
	}
	responsesReq, err := claudeToResponsesRequestDirect(claudeReq, "gpt-5")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if responsesReq["instructions"] != "Be concise." {
		t.Fatalf("instructions: %v", responsesReq["instructions"])
	}
	input := responsesReq["input"].([]any)
	if len(input) < 3 {
		t.Fatalf("input too short: %s", mustJSON(responsesReq))
	}
	foundCall, foundOutput := false, false
	for _, item := range input {
		m := item.(map[string]any)
		switch m["type"] {
		case "function_call":
			foundCall = true
		case "function_call_output":
			foundOutput = true
		}
	}
	if !foundCall || !foundOutput {
		t.Fatalf("missing tool items: %s", mustJSON(responsesReq))
	}
	if responsesReq["tools"] == nil {
		t.Fatalf("tools not carried")
	}
	reasoning, _ := responsesReq["reasoning"].(map[string]any)
	if normalizeReasoningEffort(stringValue(reasoning["effort"])) != "low" {
		t.Fatalf("effort mapping wrong: %#v", reasoning)
	}
}

func TestClaudeToResponsesRequestDirectCarriesPDFDocument(t *testing.T) {
	claudeReq := map[string]any{
		"model":      "gpt-5.5",
		"max_tokens": float64(512),
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "summarize this pdf"},
				map[string]any{
					"type":     "document",
					"filename": "notes.pdf",
					"source": map[string]any{
						"type":       "base64",
						"media_type": "application/pdf",
						"data":       "JVBERi0xLjQK",
					},
				},
			}},
		},
	}
	responsesReq, err := claudeToResponsesRequestDirect(claudeReq, "gpt-5.5")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	input := responsesReq["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("expected one message item, got %d: %s", len(input), mustJSON(responsesReq))
	}
	content := input[0].(map[string]any)["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("expected text + input_file, got %#v", content)
	}
	file := content[1].(map[string]any)
	if file["type"] != "input_file" {
		t.Fatalf("document must become input_file, got %#v", file)
	}
	if file["filename"] != "notes.pdf" {
		t.Fatalf("filename lost: %#v", file)
	}
	if file["file_data"] != "data:application/pdf;base64,JVBERi0xLjQK" {
		t.Fatalf("unexpected file_data: %#v", file["file_data"])
	}
}

func TestResponsesToClaudeResponseDirectRoundTrip(t *testing.T) {
	claudeResp := map[string]any{
		"id":    "msg_abc",
		"model": "claude-sonnet-5",
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "plan", "signature": "sig-1"},
			map[string]any{"type": "text", "text": "done"},
		},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": float64(3), "output_tokens": float64(2)},
	}
	body, _ := json.Marshal(claudeResp)
	responsesBody, _, err := claudeToResponsesResponseDirect(body, "claude-sonnet-5", nil)
	if err != nil {
		t.Fatalf("claude→responses: %v", err)
	}
	back, _, err := responsesToClaudeResponseDirect(responsesBody, "claude-sonnet-5")
	if err != nil {
		t.Fatalf("responses→claude: %v", err)
	}
	var got map[string]any
	_ = json.Unmarshal(back, &got)
	content := got["content"].([]any)
	foundThinking, foundText := false, false
	for _, raw := range content {
		block := raw.(map[string]any)
		switch block["type"] {
		case "thinking", "redacted_thinking":
			foundThinking = true
			if block["signature"] != "sig-1" {
				t.Fatalf("signature lost: %#v", block)
			}
		case "text":
			foundText = strings.Contains(stringValue(block["text"]), "done")
		}
	}
	if !foundThinking || !foundText {
		t.Fatalf("round-trip content wrong: %s", back)
	}
}

func TestResponsesToClaudeDropsTrailingThinking(t *testing.T) {
	encOnly, _ := encodeAnthropicThinkingBlock(map[string]any{"type": "thinking", "thinking": "", "signature": "sig-1"})
	encTail, _ := encodeAnthropicThinkingBlock(map[string]any{"type": "thinking", "thinking": "draft", "signature": "sig-2"})

	// Replays an interrupted turn: reasoning with no follow-up output, then the
	// user speaks again. Upstream Anthropic rejects assistant messages ending in
	// thinking ("The final block in an assistant message cannot be `thinking`").
	responsesReq := map[string]any{
		"model": "claude-sonnet-5",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "hi"},
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "partial answer"}}},
			map[string]any{"type": "reasoning", "encrypted_content": encTail},
			map[string]any{"type": "message", "role": "user", "content": "continue"},
			map[string]any{"type": "reasoning", "encrypted_content": encOnly},
			map[string]any{"type": "message", "role": "user", "content": "again"},
		},
	}
	claudeReq, _, err := responsesToClaudeRequestDirect(responsesReq, "claude-sonnet-5", 0)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	msgs := claudeReq["messages"].([]any)
	for i, m := range msgs {
		msg := m.(map[string]any)
		blocks, ok := msg["content"].([]any)
		if !ok || len(blocks) == 0 {
			t.Fatalf("message %d has no content blocks: %s", i, mustJSON(claudeReq))
		}
		if msg["role"] != "assistant" {
			continue
		}
		last := blocks[len(blocks)-1].(map[string]any)
		if lt := stringValue(last["type"]); lt == "thinking" || lt == "redacted_thinking" {
			t.Fatalf("assistant message %d still ends with %s: %s", i, lt, mustJSON(claudeReq))
		}
	}
	// The thinking-only assistant turn is dropped and the surrounding user
	// messages merge, so roles must still alternate starting from user.
	for i, m := range msgs {
		msg := m.(map[string]any)
		want := "user"
		if i%2 == 1 {
			want = "assistant"
		}
		if msg["role"] != want {
			t.Fatalf("message %d role = %v, want %s: %s", i, msg["role"], want, mustJSON(claudeReq))
		}
	}
}

// Claude Code 的权限分类器会发 max_tokens: 1 的小请求；OpenCode Go 的 SubQ
// 上游要求 max_output_tokens >= 16，转换时必须兜底下限，否则这类请求全部
// 400，表现为分类器不可用、工具调用被拦。
func TestClaudeToResponsesRequestFloorsTinyOutputBudget(t *testing.T) {
	cases := []struct {
		name  string
		input any
		want  any
	}{
		{"one", float64(1), responsesMinOutputTokens},
		{"eight", float64(8), responsesMinOutputTokens},
		{"sixteen", float64(16), float64(16)},
		{"large", float64(4096), float64(4096)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := map[string]any{
				"max_tokens": tc.input,
				"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
			}
			out, err := claudeToResponsesRequestDirect(req, "subq-savant-1.4-free")
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if got := out["max_output_tokens"]; got != tc.want {
				t.Fatalf("max_output_tokens = %v, want %v", got, tc.want)
			}
		})
	}
}

// SubQ 的内容策略过滤返回 200 + status:"failed" + error:null；转换时必须把
// incomplete_details.reason 带出来，不能退化成 "upstream request failed"。
func TestResponsesFailedBodyKeepsTheReason(t *testing.T) {
	body := []byte(`{"id":"resp_1","object":"response","status":"failed","error":null,"incomplete_details":{"reason":"content_filter"},"output":[]}`)
	out, _, err := responsesToClaudeResponseDirect(body, "subq-savant-1.4-free")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	errObj, _ := payload["error"].(map[string]any)
	msg := stringValue(errObj["message"])
	if !strings.Contains(msg, "content_filter") {
		t.Fatalf("error message = %q, want the content_filter reason", msg)
	}
	if strings.Contains(msg, "upstream request failed") {
		t.Fatalf("error message kept the placeholder: %q", msg)
	}
}
