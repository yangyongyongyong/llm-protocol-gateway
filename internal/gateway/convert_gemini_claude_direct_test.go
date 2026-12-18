package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDirectClaudeGeminiRequestMapsSystemCacheAndThinking 验证 Claude->Gemini 直转正确提升前导 system、
// 保留对话中段 system 在原位、过滤计费头、并按模型代际映射 thinkingBudget/thinkingLevel。
func TestDirectClaudeGeminiRequestMapsSystemCacheAndThinking(t *testing.T) {
	req := map[string]any{
		"model":      "gemini-2.5-pro",
		"max_tokens": 2048,
		"system": []any{
			map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1"},
			map[string]any{"type": "text", "text": "You are helpful."},
		},
		"thinking": map[string]any{"type": "enabled", "budget_tokens": 5000},
		"messages": []any{
			map[string]any{"role": "system", "content": "Follow JSON."},
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": "hello"},
			map[string]any{"role": "system", "content": "<total_tokens>100</total_tokens>"},
			map[string]any{"role": "user", "content": "next"},
		},
	}
	out, err := claudeToGeminiRequestDirect(req, "gemini-2.5-pro", geminiShadowScope{})
	if err != nil {
		t.Fatalf("claudeToGeminiRequestDirect failed: %v", err)
	}
	sysParts := asMapSlice(asMapValue(out["systemInstruction"])["parts"])
	if len(sysParts) != 1 || stringValue(asMapValue(sysParts[0])["text"]) != "You are helpful.\n\nFollow JSON." {
		t.Fatalf("unexpected systemInstruction: %#v", out["systemInstruction"])
	}
	contents := asMapSlice(out["contents"])
	if len(contents) != 3 {
		t.Fatalf("contents len = %d, want 3 (%#v)", len(contents), contents)
	}
	midSys := asMapValue(contents[2])
	midParts := asMapSlice(midSys["parts"])
	if stringValue(midSys["role"]) != "user" || len(midParts) != 2 || !strings.Contains(stringValue(asMapValue(midParts[0])["text"]), "<total_tokens>100</total_tokens>") {
		t.Fatalf("mid-conversation system not preserved in contents: %#v", midSys)
	}
	thinkingCfg := asMapValue(asMapValue(out["generationConfig"])["thinkingConfig"])
	if thinkingCfg["thinkingBudget"] != 8192 || thinkingCfg["includeThoughts"] != true {
		t.Fatalf("unexpected thinkingConfig for 2.5-pro: %#v", thinkingCfg)
	}

	req3 := map[string]any{
		"model":    "gemini-3-pro-preview",
		"thinking": map[string]any{"type": "adaptive"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	out3, err := claudeToGeminiRequestDirect(req3, "gemini-3-pro-preview", geminiShadowScope{})
	if err != nil {
		t.Fatalf("claudeToGeminiRequestDirect gemini-3 failed: %v", err)
	}
	tcfg3 := asMapValue(asMapValue(out3["generationConfig"])["thinkingConfig"])
	if tcfg3["thinkingLevel"] != "high" {
		t.Fatalf("unexpected thinkingLevel for gemini-3-pro: %#v", tcfg3)
	}
}

// TestDirectClaudeGeminiDualChannelToolSchemaAndEnumAdapt 验证双通道工具 Schema 选择（parameters vs parametersJsonSchema）
// 以及非 string enum 的降级保护与空对象 schema 补全。
func TestDirectClaudeGeminiDualChannelToolSchemaAndEnumAdapt(t *testing.T) {
	req := map[string]any{
		"model": "gemini-3-flash",
		"tools": []any{
			map[string]any{
				"name":        "ping",
				"description": "no-arg tool",
			},
			map[string]any{
				"name": "strict_tool",
				"input_schema": map[string]any{
					"$schema":              "https://json-schema.org/draft/2020-12/schema",
					"type":                 "object",
					"additionalProperties": false,
					"properties":           map[string]any{"q": map[string]any{"type": "string"}},
				},
			},
			map[string]any{
				"name": "bool_enum_tool",
				"input_schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"allowAsync": map[string]any{
							"type":        "boolean",
							"description": "Async flag",
							"enum":        []any{true},
						},
					},
				},
			},
			map[string]any{
				"type": "BatchTool",
				"name": "ignored_batch",
			},
		},
		"tool_choice": map[string]any{"type": "tool", "name": "strict_tool"},
		"messages":    []any{map[string]any{"role": "user", "content": "run"}},
	}
	out, err := claudeToGeminiRequestDirect(req, "gemini-3-flash", geminiShadowScope{})
	if err != nil {
		t.Fatalf("claudeToGeminiRequestDirect failed: %v", err)
	}
	decls := asMapSlice(asMapValue(asMapSlice(out["tools"])[0])["functionDeclarations"])
	if len(decls) != 3 {
		t.Fatalf("declarations len = %d, want 3", len(decls))
	}
	pingParams := asMapValue(asMapValue(decls[0])["parameters"])
	if pingParams["type"] != "object" {
		t.Fatalf("empty input_schema not promoted to object: %#v", decls[0])
	}
	strictDecl := asMapValue(decls[1])
	if strictDecl["parameters"] != nil || strictDecl["parametersJsonSchema"] == nil {
		t.Fatalf("additionalProperties schema must use parametersJsonSchema: %#v", strictDecl)
	}
	if asMapValue(strictDecl["parametersJsonSchema"])["$schema"] != nil {
		t.Fatalf("$schema must be stripped: %#v", strictDecl)
	}
	boolEnumDecl := asMapValue(decls[2])
	allowAsync := asMapValue(asMapValue(asMapValue(boolEnumDecl["parameters"])["properties"])["allowAsync"])
	if allowAsync["enum"] != nil || !strings.Contains(stringValue(allowAsync["description"]), "Allowed values: true") {
		t.Fatalf("non-string enum not degraded cleanly: %#v", allowAsync)
	}
	calling := asMapValue(asMapValue(out["toolConfig"])["functionCallingConfig"])
	if calling["mode"] != "ANY" {
		t.Fatalf("unexpected toolConfig: %#v", out["toolConfig"])
	}
}

// TestDirectClaudeGeminiSplitsToolResultsAndCoalescesParallel 验证并行 tool_result 合并、
// tool_result 后附带文本拆分成独立 user turn，以及 Gemini 3+ 缺签名时仅补每步首个 functionCall。
func TestDirectClaudeGeminiSplitsToolResultsAndCoalescesParallel(t *testing.T) {
	req := map[string]any{
		"model": "gemini-3-flash",
		"messages": []any{
			map[string]any{"role": "user", "content": "check two files"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "gemini_synth_abc1", "name": "read", "input": map[string]any{"path": "a.go"}},
					map[string]any{"type": "tool_use", "id": "gemini_synth_abc2", "name": "read", "input": map[string]any{"path": "b.go"}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "gemini_synth_abc1", "content": "A"},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "gemini_synth_abc2", "content": "B"},
					map[string]any{"type": "text", "text": "summarize now"},
				},
			},
		},
	}
	out, err := claudeToGeminiRequestDirect(req, "gemini-3-flash", geminiShadowScope{})
	if err != nil {
		t.Fatalf("claudeToGeminiRequestDirect failed: %v", err)
	}
	contents := asMapSlice(out["contents"])
	if len(contents) != 4 {
		t.Fatalf("contents len = %d, want 4 (%#v)", len(contents), contents)
	}
	modelParts := asMapSlice(asMapValue(contents[1])["parts"])
	if len(modelParts) != 2 {
		t.Fatalf("model parts = %d, want 2", len(modelParts))
	}
	if _, hasID := asMapValue(asMapValue(modelParts[0])["functionCall"])["id"]; hasID {
		t.Fatalf("synthesized id must be stripped before sending to Gemini: %#v", modelParts[0])
	}
	if asMapValue(modelParts[0])["thoughtSignature"] != claudeGeminiSkipThoughtSignature {
		t.Fatalf("first unsigned functionCall missing skip signature: %#v", modelParts[0])
	}
	if asMapValue(modelParts[1])["thoughtSignature"] != nil {
		t.Fatalf("second parallel functionCall should not receive skip signature: %#v", modelParts[1])
	}
	fnRespParts := asMapSlice(asMapValue(contents[2])["parts"])
	if len(fnRespParts) != 2 {
		t.Fatalf("coalesced functionResponse parts = %d, want 2 (%#v)", len(fnRespParts), fnRespParts)
	}
	trailingParts := asMapSlice(asMapValue(contents[3])["parts"])
	if len(trailingParts) != 1 || stringValue(asMapValue(trailingParts[0])["text"]) != "summarize now" {
		t.Fatalf("trailing text not split into separate user turn: %#v", contents[3])
	}
}

// TestDirectClaudeGeminiResponseAndShadowReplay 验证 Gemini->Claude 非流式响应保留思考、工具调用、
// 缓存读扣减及 shadow thoughtSignature 跨轮自动回放。
func TestDirectClaudeGeminiResponseAndShadowReplay(t *testing.T) {
	scope := geminiShadowScope{ProviderID: "prov-direct", SessionID: "sess-direct-1"}
	geminiResp := `{
		"responseId": "resp_g_1",
		"modelVersion": "gemini-3-pro",
		"candidates": [{
			"content": {
				"role": "model",
				"parts": [
					{"text": "let me check", "thought": true, "thoughtSignature": "think-sig"},
					{"text": "running tool"},
					{"functionCall": {"id": "call_real_1", "name": "Exec_Command", "args": {"cmd": "pwd"}}, "thoughtSignature": "sig-real-1"}
				]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 1000,
			"candidatesTokenCount": 50,
			"thoughtsTokenCount": 10,
			"cachedContentTokenCount": 800
		}
	}`
	declared := map[string]struct{}{"exec_command": {}}
	body, usage, err := geminiToClaudeResponseDirect([]byte(geminiResp), "gemini-3-pro", scope, declared)
	if err != nil {
		t.Fatalf("geminiToClaudeResponseDirect failed: %v", err)
	}
	if usage.InputTokens != 1000 || usage.CacheTokens != 800 || usage.OutputTokens != 60 {
		t.Fatalf("unexpected inclusive usage: %#v", usage)
	}
	var claude map[string]any
	if err := json.Unmarshal(body, &claude); err != nil {
		t.Fatalf("unmarshal claude: %v", err)
	}
	if claude["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %v, want tool_use", claude["stop_reason"])
	}
	u := asMapValue(claude["usage"])
	if int64FromAny(u["input_tokens"]) != 200 || int64FromAny(u["cache_read_input_tokens"]) != 800 || int64FromAny(u["output_tokens"]) != 60 {
		t.Fatalf("unexpected exclusive claude usage: %#v", u)
	}
	blocks := asMapSlice(claude["content"])
	if len(blocks) != 3 || stringValue(asMapValue(blocks[2])["name"]) != "exec_command" {
		t.Fatalf("unexpected claude content blocks: %#v", blocks)
	}

	// 下一轮客户端只带回 tool_use id（不含 thoughtSignature），直转请求应从 shadow 补回。
	nextReq := map[string]any{
		"model": "gemini-3-pro",
		"messages": []any{
			map[string]any{"role": "user", "content": "pwd"},
			map[string]any{"role": "assistant", "content": []any{blocks[2]}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call_real_1", "content": "/tmp"}}},
		},
	}
	nextGemini, err := claudeToGeminiRequestDirect(nextReq, "gemini-3-pro", scope)
	if err != nil {
		t.Fatalf("next claudeToGeminiRequestDirect failed: %v", err)
	}
	modelTurn := asMapValue(asMapSlice(nextGemini["contents"])[1])
	callPart := asMapValue(asMapSlice(modelTurn["parts"])[0])
	if callPart["thoughtSignature"] != "sig-real-1" {
		t.Fatalf("thoughtSignature not replayed from shadow: %#v", callPart)
	}
}

// TestDirectClaudeGeminiStreamPreservesThinkingParallelCallsAndCache 验证 Gemini->Claude 1-hop 流式
// 正确处理思考块、累计/增量文本、并行空 id 工具调用去重以及尾帧缓存统计。
func TestDirectClaudeGeminiStreamPreservesThinkingParallelCallsAndCache(t *testing.T) {
	scope := geminiShadowScope{ProviderID: "prov-stream", SessionID: "sess-stream-1"}
	sse := strings.Join([]string{
		`data: {"responseId":"resp_s1","modelVersion":"gemini-3-flash","candidates":[{"content":{"parts":[{"text":"plan","thought":true,"thoughtSignature":"t-sig"}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"text":"hel"}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"","name":"read","args":{"p":"1"}},"thoughtSignature":"sig-a"},{"functionCall":{"id":"","name":"read","args":{"p":"2"}}}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"","name":"read","args":{"p":"1"}}},{"functionCall":{"id":"","name":"read","args":{"p":"2"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":500,"candidatesTokenCount":20,"cachedContentTokenCount":400}}`,
		"",
	}, "\n\n")

	rec := httptest.NewRecorder()
	usage, err := streamGeminiToClaudeDirect(rec, strings.NewReader(sse), "gemini-3-flash", scope, nil)
	if err != nil {
		t.Fatalf("streamGeminiToClaudeDirect failed: %v", err)
	}
	if usage.InputTokens != 500 || usage.CacheTokens != 400 || usage.OutputTokens != 20 {
		t.Fatalf("unexpected stream usage: %#v", usage)
	}
	out := rec.Body.String()
	for _, want := range []string{
		`"type":"thinking_delta"`,
		`"signature":"t-sig","type":"signature_delta"`,
		`"text":"hel"`,
		`"text":"lo"`,
		`"stop_reason":"tool_use"`,
		`"input_tokens":100`,
		`"cache_read_input_tokens":400`,
		`"type":"message_stop"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream missing %q:\n%s", want, out)
		}
	}
	if count := strings.Count(out, `"type":"tool_use"`); count != 2 {
		t.Fatalf("parallel tool_use count = %d, want 2:\n%s", count, out)
	}
}

// TestDirectGeminiClaudeRoundTripStreamAndNonStream 验证 Gemini->Claude 1-hop 双向（流式+非流式）
// 保留 system、工具声明、缓存读写及思考输出。
func TestDirectGeminiClaudeRoundTripStreamAndNonStream(t *testing.T) {
	gemReq := map[string]any{
		"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": "be concise"}}},
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "run ls"}}},
		},
		"tools": []any{map[string]any{
			"functionDeclarations": []any{map[string]any{
				"name":                 "bash",
				"description":          "run shell",
				"parametersJsonSchema": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"cmd": map[string]any{"type": "string"}}},
			}},
		}},
		"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}},
		"generationConfig": map[string]any{
			"temperature":    0.2,
			"thinkingConfig": map[string]any{"thinkingLevel": "medium"},
		},
	}
	claudeReq, err := geminiToClaudeRequestDirect(gemReq, "claude-sonnet-4-6", 4096)
	if err != nil {
		t.Fatalf("geminiToClaudeRequestDirect failed: %v", err)
	}
	if claudeReq["system"] != "be concise" || claudeReq["max_tokens"] != 4096 {
		t.Fatalf("unexpected claudeReq header: %#v", claudeReq)
	}
	if asMapValue(claudeReq["tool_choice"])["type"] != "auto" {
		t.Fatalf("unexpected tool_choice: %#v", claudeReq["tool_choice"])
	}

	// 非流式 Claude -> Gemini
	claudeResp := `{"id":"msg_c1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"ok"},{"type":"tool_use","id":"tu_1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":50,"output_tokens":15,"cache_read_input_tokens":300,"cache_creation_input_tokens":100}}`
	gemBody, usage, err := claudeToGeminiResponseDirect([]byte(claudeResp), "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("claudeToGeminiResponseDirect failed: %v", err)
	}
	if usage.InputTokens != 450 || usage.CacheTokens != 300 || usage.CacheWriteTokens != 100 || usage.OutputTokens != 15 {
		t.Fatalf("unexpected non-stream usage: %#v", usage)
	}
	if !strings.Contains(string(gemBody), `"cachedContentTokenCount":300`) || !strings.Contains(string(gemBody), `"thought":true`) {
		t.Fatalf("unexpected gemBody: %s", gemBody)
	}

	// 流式 Claude -> Gemini
	claudeSSE := strings.Join([]string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":50,\"cache_read_input_tokens\":300,\"cache_creation_input_tokens\":100}}}",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hmm\"}}",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"bash\",\"input\":{}}}",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":15}}",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}",
		"",
	}, "\n\n")
	rec := httptest.NewRecorder()
	sUsage, err := streamClaudeToGeminiDirect(rec, strings.NewReader(claudeSSE), "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("streamClaudeToGeminiDirect failed: %v", err)
	}
	if sUsage.InputTokens != 450 || sUsage.CacheTokens != 300 || sUsage.CacheWriteTokens != 100 || sUsage.OutputTokens != 15 {
		t.Fatalf("unexpected stream usage: %#v", sUsage)
	}
	sOut := rec.Body.String()
	for _, want := range []string{`"thought":true`, `"functionCall"`, `"finishReason":"STOP"`, `"cachedContentTokenCount":300`} {
		if !strings.Contains(sOut, want) {
			t.Fatalf("gemini stream missing %q:\n%s", want, sOut)
		}
	}
}

// TestDirectClaudeGeminiEmptyStreamAndSafetyRefusal 验证空流在写响应头前返回可重试错误，
// 以及 promptFeedback.blockReason 在流式与非流式下均正确映射为 refusal。
func TestDirectClaudeGeminiEmptyStreamAndSafetyRefusal(t *testing.T) {
	emptyRec := httptest.NewRecorder()
	_, err := streamGeminiToClaudeDirect(emptyRec, strings.NewReader("data: [DONE]\n\n"), "gemini-3-flash", geminiShadowScope{}, nil)
	if err == nil {
		t.Fatal("expected error for empty Gemini SSE stream")
	}
	if emptyRec.Body.Len() != 0 {
		t.Fatalf("empty stream must not write response body before failing: %q", emptyRec.Body.String())
	}

	blockedResp := `{"responseId":"resp_blk","modelVersion":"gemini-3-flash","promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":0}}`
	body, _, err := geminiToClaudeResponseDirect([]byte(blockedResp), "gemini-3-flash", geminiShadowScope{}, nil)
	if err != nil {
		t.Fatalf("geminiToClaudeResponseDirect blocked failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal blocked: %v", err)
	}
	if parsed["stop_reason"] != "refusal" {
		t.Fatalf("stop_reason = %v, want refusal", parsed["stop_reason"])
	}

	blockedSSE := "data: {\"responseId\":\"resp_blk_s\",\"promptFeedback\":{\"blockReason\":\"PROHIBITED_CONTENT\"},\"usageMetadata\":{\"promptTokenCount\":12}}\n\n"
	rec := httptest.NewRecorder()
	if _, err := streamGeminiToClaudeDirect(rec, strings.NewReader(blockedSSE), "gemini-3-flash", geminiShadowScope{}, nil); err != nil {
		t.Fatalf("stream blocked failed: %v", err)
	}
	if !strings.Contains(rec.Body.String(), `"stop_reason":"refusal"`) {
		t.Fatalf("blocked stream missing refusal: %s", rec.Body.String())
	}
}

// TestDirectClaudeGeminiDeferredSystemBetweenToolCallAndResult 验证夹在 tool_use 与 tool_result 之间的
// mid-conversation system 消息会被延迟到 functionResponse 之后，避免打断工具配对。
func TestDirectClaudeGeminiDeferredSystemBetweenToolCallAndResult(t *testing.T) {
	req := map[string]any{
		"model": "gemini-3-flash",
		"messages": []any{
			map[string]any{"role": "user", "content": "check"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "call_1", "name": "ping", "input": map[string]any{}},
			}},
			map[string]any{"role": "system", "content": "steer reminder"},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "pong"},
			}},
			map[string]any{"role": "user", "content": "continue"},
		},
	}
	out, err := claudeToGeminiRequestDirect(req, "gemini-3-flash", geminiShadowScope{})
	if err != nil {
		t.Fatalf("claudeToGeminiRequestDirect failed: %v", err)
	}
	contents := asMapSlice(out["contents"])
	if len(contents) < 4 {
		t.Fatalf("unexpected contents len %d: %#v", len(contents), contents)
	}
	afterModel := asMapValue(contents[2])
	if !claudeGeminiHasFunctionResponse(afterModel) {
		t.Fatalf("model functionCall must be followed directly by functionResponse, got: %#v", afterModel)
	}
	steerTurn := asMapValue(contents[3])
	if !strings.Contains(stringValue(asMapValue(asMapSlice(steerTurn["parts"])[0])["text"]), "steer reminder") {
		t.Fatalf("deferred system message missing after functionResponse: %#v", steerTurn)
	}
}
