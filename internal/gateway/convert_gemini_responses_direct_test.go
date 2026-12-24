package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDirectResponsesGeminiRequestMapsSystemToolsReasoningAndSchema 验证 Responses → Gemini 1-hop 请求转换：
// system/developer 合并、Codex custom/namespace/tool_search/strict/非 string enum 工具、thinkingConfig、mid-system 延迟与多模态工具结果。
func TestDirectResponsesGeminiRequestMapsSystemToolsReasoningAndSchema(t *testing.T) {
	req := map[string]any{
		"model":             "gemini-4-hydrogen",
		"instructions":      "You are a strict coding agent.",
		"max_output_tokens": 2048,
		"temperature":       0.2,
		"top_p":             0.9,
		"stop":              []any{"END_TURN"},
		"reasoning":         map[string]any{"effort": "high"},
		"text": map[string]any{
			"format": map[string]any{
				"type": "json_schema",
				"schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"ok": map[string]any{"type": "boolean"},
					},
					"required": []any{"ok"},
				},
			},
		},
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "plain_enum",
				"description": "Plain boolean enum tool",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"flag": map[string]any{
							"type":        "boolean",
							"enum":        []any{true},
							"description": "Enable flag",
						},
					},
				},
			},
			map[string]any{
				"type":        "function",
				"name":        "strict_lookup",
				"description": "Strict schema tool",
				"strict":      true,
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string"},
					},
				},
			},
			map[string]any{
				"type":   "custom",
				"name":   "apply_patch",
				"format": map[string]any{"type": "grammar", "syntax": "lark"},
			},
			map[string]any{
				"type":        "namespace",
				"name":        "mcp_fs",
				"description": "Filesystem tools",
				"tools": []any{
					map[string]any{
						"type": "function",
						"name": "read_file",
						"parameters": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"path": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
			map[string]any{"type": "tool_search"},
		},
		"tool_choice": map[string]any{
			"type":      "function",
			"name":      "read_file",
			"namespace": "mcp_fs",
		},
		"input": []any{
			map[string]any{"type": "message", "role": "developer", "content": "Prefer concise edits."},
			map[string]any{"type": "message", "role": "user", "content": "Inspect and patch."},
			map[string]any{
				"type":      "function_call",
				"call_id":   "call_ns_1",
				"name":      "read_file",
				"namespace": "mcp_fs",
				"arguments": `{"path":"a.go"}`,
			},
			map[string]any{
				"type":    "function_call_output",
				"call_id": "call_ns_1",
				"output": []any{
					map[string]any{"type": "input_text", "text": "file contents"},
					map[string]any{"type": "input_image", "image_url": "data:image/png;base64,AAAA"},
				},
			},
		},
	}

	scope := geminiShadowScope{ProviderID: "pod", SessionID: "sess-direct-1"}
	geminiReq, toolCtx, err := responsesToGeminiRequestDirect(req, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("responsesToGeminiRequestDirect failed: %v", err)
	}
	if toolCtx == nil {
		t.Fatal("expected non-nil codexToolContext")
	}

	// systemInstruction 应合并 instructions 与前导 developer 消息。
	sysParts := asMapSlice(asMapValue(geminiReq["systemInstruction"])["parts"])
	if len(sysParts) != 2 {
		t.Fatalf("systemInstruction parts = %#v, want 2", sysParts)
	}

	// generationConfig 检查。
	genCfg := asMapValue(geminiReq["generationConfig"])
	if genCfg["maxOutputTokens"] != 2048 || genCfg["responseMimeType"] != "application/json" {
		t.Fatalf("unexpected generationConfig: %#v", genCfg)
	}
	thinkingCfg := asMapValue(genCfg["thinkingConfig"])
	if thinkingCfg["thinkingLevel"] != "high" || thinkingCfg["includeThoughts"] != true {
		t.Fatalf("unexpected thinkingConfig for gemini-4-hydrogen: %#v", thinkingCfg)
	}

	// toolConfig 检查 namespace 工具名是否映射为扁平名。
	fcCfg := asMapValue(asMapValue(geminiReq["toolConfig"])["functionCallingConfig"])
	if fcCfg["mode"] != "ANY" {
		t.Fatalf("toolConfig mode = %#v", fcCfg)
	}
	if allowed := stringSlice(fcCfg["allowedFunctionNames"]); len(allowed) != 1 || allowed[0] != "mcp_fs__read_file" {
		t.Fatalf("allowedFunctionNames = %#v, want [mcp_fs__read_file]", allowed)
	}

	// tools 双通道 Schema 与非 string enum 降级检查。
	toolsArr := asMapSlice(geminiReq["tools"])
	decls := asMapSlice(asMapValue(toolsArr[0])["functionDeclarations"])
	if len(decls) != 5 {
		t.Fatalf("functionDeclarations count = %d, want 5", len(decls))
	}
	plainDecl := asMapValue(decls[0])
	plainParams := asMapValue(plainDecl["parameters"])
	flagProp := asMapValue(asMapValue(plainParams["properties"])["flag"])
	if _, hasEnum := flagProp["enum"]; hasEnum {
		t.Fatalf("non-string enum must be removed from parameters: %#v", flagProp)
	}
	if !strings.Contains(stringValue(flagProp["description"]), "Allowed values: true") {
		t.Fatalf("expected non-string enum fallback in description: %#v", flagProp)
	}

	strictDecl := asMapValue(decls[1])
	strictJSONSchema := asMapValue(strictDecl["parametersJsonSchema"])
	if strictJSONSchema["additionalProperties"] != false {
		t.Fatalf("strict tool should route closed schema into parametersJsonSchema: %#v", strictDecl)
	}

	// contents 检查：Gemini 3+ 当前轮缺签名首条调用应填充 skip 占位，且多模态图片保留在 functionResponse.parts 内。
	contents := asMapSlice(geminiReq["contents"])
	if len(contents) != 3 {
		t.Fatalf("contents len = %d, want 3: %#v", len(contents), contents)
	}
	modelTurn := asMapValue(contents[1])
	fcPart := asMapValue(asMapSlice(modelTurn["parts"])[0])
	if fcPart["thoughtSignature"] != claudeGeminiSkipThoughtSignature {
		t.Fatalf("expected skip_thought_signature_validator on first model call, got %#v", fcPart)
	}
	if fcName := stringValue(asMapValue(fcPart["functionCall"])["name"]); fcName != "mcp_fs__read_file" {
		t.Fatalf("expected flattened tool name, got %q", fcName)
	}
	frTurn := asMapValue(contents[2])
	fr := asMapValue(asMapValue(asMapSlice(frTurn["parts"])[0])["functionResponse"])
	if len(asMapSlice(fr["parts"])) != 1 {
		t.Fatalf("gemini-4 should keep multimodal image inside functionResponse.parts: %#v", fr)
	}

	// 验证夹在 function_call 与 function_call_output 之间的 mid-turn system 会被延迟到 functionResponse 之后。
	midReq, _, err := responsesToGeminiRequestDirect(map[string]any{
		"model": "gemini-4-hydrogen",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "start"},
			map[string]any{"type": "function_call", "call_id": "c1", "name": "ping", "arguments": "{}"},
			map[string]any{"type": "message", "role": "system", "content": "Mid-turn reminder after tool completes."},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "pong"},
		},
	}, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("mid-turn system request failed: %v", err)
	}
	midContents := asMapSlice(midReq["contents"])
	if len(midContents) != 4 {
		t.Fatalf("midContents len = %d, want 4: %#v", len(midContents), midContents)
	}
	midSysTurn := asMapValue(midContents[3])
	if stringValue(midSysTurn["role"]) != "user" || !strings.Contains(stringValue(asMapValue(asMapSlice(midSysTurn["parts"])[0])["text"]), "Mid-turn reminder") {
		t.Fatalf("mid-turn system was not deferred after functionResponse: %#v", midSysTurn)
	}

	// Gemini 2.5 thinkingBudget 检查。
	gem25Req, _, err := responsesToGeminiRequestDirect(map[string]any{
		"model":     "gemini-2.5-pro",
		"reasoning": map[string]any{"effort": "medium"},
		"input":     "hi",
	}, "gemini-2.5-pro", scope)
	if err != nil {
		t.Fatalf("gemini-2.5-pro request failed: %v", err)
	}
	t25 := asMapValue(asMapValue(gem25Req["generationConfig"])["thinkingConfig"])
	if t25["thinkingBudget"] != 8192 || t25["includeThoughts"] != true {
		t.Fatalf("unexpected gemini-2.5 thinkingConfig: %#v", t25)
	}
}

// TestDirectResponsesGeminiResponseAndShadowReplay 验证非流式响应转换、Codex custom/namespace 还原、
// 缓存/思考 token 保留、shadow 自动补全与 thoughtSignature 跨轮回放（含合成 ID 剥离与不完整状态映射）。
func TestDirectResponsesGeminiResponseAndShadowReplay(t *testing.T) {
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "sess-shadow-replay"}
	firstReq := map[string]any{
		"model": "gemini-4-hydrogen",
		"tools": []any{
			map[string]any{"type": "custom", "name": "apply_patch"},
			map[string]any{
				"type": "namespace",
				"name": "mcp_git",
				"tools": []any{
					map[string]any{"type": "function", "name": "status", "parameters": map[string]any{"type": "object"}},
				},
			},
		},
		"input": "check status and patch",
	}
	_, toolCtx, err := responsesToGeminiRequestDirect(firstReq, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("first request failed: %v", err)
	}

	// Gemini 返回：thought(带 sig-think)、无 id 的 apply_patch 调用(带 sig-call-1)、带 default_api: 前缀的命名空间函数调用 + 缓存与思考用量。
	gemRespBody := `{
		"responseId": "gem_r1",
		"modelVersion": "gemini-4-hydrogen",
		"candidates": [{
			"content": {
				"role": "model",
				"parts": [
					{"text": "Need to inspect repo.", "thought": true, "thoughtSignature": "sig-think"},
					{"functionCall": {"name": "apply_patch", "args": {"input": "*** Begin Patch\n*** End Patch"}}, "thoughtSignature": "sig-call-1"},
					{"functionCall": {"id": "call_git_1", "name": "default_api:mcp_git__status", "args": {}}, "thoughtSignature": "sig-call-2"}
				]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 462370,
			"candidatesTokenCount": 500,
			"thoughtsTokenCount": 120,
			"cachedContentTokenCount": 450219
		}
	}`

	respBytes, usage, err := geminiToResponsesResponseDirect([]byte(gemRespBody), "gemini-4-hydrogen", scope, toolCtx)
	if err != nil {
		t.Fatalf("geminiToResponsesResponseDirect failed: %v", err)
	}
	if usage.InputTokens != 462370 || usage.CacheTokens != 450219 || usage.OutputTokens != 620 {
		t.Fatalf("unexpected usage: %#v", usage)
	}

	var respMap map[string]any
	if err := json.Unmarshal(respBytes, &respMap); err != nil {
		t.Fatalf("unmarshal responses body: %v", err)
	}
	usageOut := asMapValue(respMap["usage"])
	if int64FromAny(asMapValue(usageOut["input_tokens_details"])["cached_tokens"]) != 450219 {
		t.Fatalf("responses usage lost cached_tokens: %#v", usageOut)
	}
	if int64FromAny(asMapValue(usageOut["output_tokens_details"])["reasoning_tokens"]) != 120 {
		t.Fatalf("responses usage lost reasoning_tokens: %#v", usageOut)
	}

	output := asMapSlice(respMap["output"])
	if len(output) != 3 {
		t.Fatalf("expected 3 output items (reasoning + custom_tool_call + function_call), got %d: %#v", len(output), output)
	}
	reasoningItem := asMapValue(output[0])
	if !strings.HasPrefix(stringValue(reasoningItem["encrypted_content"]), geminiThinkingEncryptedPrefix) {
		t.Fatalf("expected luca-gemini-thinking-v1 encrypted_content, got %#v", reasoningItem)
	}
	customItem := asMapValue(output[1])
	if customItem["type"] != "custom_tool_call" || customItem["name"] != "apply_patch" {
		t.Fatalf("expected custom_tool_call apply_patch, got %#v", customItem)
	}
	synthCallID := stringValue(customItem["call_id"])
	if !claudeGeminiIsSynthesizedCallID(synthCallID) {
		t.Fatalf("expected synthesized gemini_synth_ id for omitted call id, got %q", synthCallID)
	}
	nsItem := asMapValue(output[2])
	if nsItem["type"] != "function_call" || nsItem["name"] != "status" || nsItem["namespace"] != "mcp_git" {
		t.Fatalf("expected restored namespace function_call, got %#v", nsItem)
	}

	// 第二轮：客户端携带 reasoning（加一条外部 encrypted_content 校验过滤）与仅带 output（previous_response_id 续跑）发起请求。
	secondReq := map[string]any{
		"model": "gemini-4-hydrogen",
		"tools": firstReq["tools"],
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "check status and patch"},
			reasoningItem,
			map[string]any{
				"type":              "reasoning",
				"summary":           []any{map[string]any{"type": "summary_text", "text": "foreign"}},
				"encrypted_content": "foreign-openai-ciphertext",
			},
			map[string]any{"type": "custom_tool_call_output", "call_id": synthCallID, "output": "patched"},
			map[string]any{"type": "function_call_output", "call_id": "call_git_1", "output": "clean"},
		},
	}

	secondGemini, _, err := responsesToGeminiRequestDirect(secondReq, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("second request failed: %v", err)
	}
	encodedSecond, _ := json.Marshal(secondGemini)
	secondText := string(encodedSecond)
	if strings.Contains(secondText, "foreign-openai-ciphertext") {
		t.Fatalf("foreign encrypted_content must be dropped: %s", secondText)
	}
	if !strings.Contains(secondText, `"thoughtSignature":"sig-think"`) {
		t.Fatalf("gemini thinking signature not replayed: %s", secondText)
	}
	if !strings.Contains(secondText, `"thoughtSignature":"sig-call-1"`) || !strings.Contains(secondText, `"thoughtSignature":"sig-call-2"`) {
		t.Fatalf("shadow signatures not replayed: %s", secondText)
	}
	if strings.Contains(secondText, claudeGeminiSynthIDPrefix) {
		t.Fatalf("synthesized call id leaked into upstream Gemini body: %s", secondText)
	}

	// 不完整响应与 safety blockReason 映射。
	blockedBytes, _, err := geminiToResponsesResponseDirect([]byte(`{
		"promptFeedback": {"blockReason": "SAFETY"},
		"usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 0}
	}`), "gemini-4-hydrogen", scope, nil)
	if err != nil {
		t.Fatalf("blocked response conversion failed: %v", err)
	}
	var blockedMap map[string]any
	_ = json.Unmarshal(blockedBytes, &blockedMap)
	if blockedMap["status"] != "incomplete" || asMapValue(blockedMap["incomplete_details"])["reason"] != "content_filter" {
		t.Fatalf("expected incomplete/content_filter, got %#v", blockedMap)
	}
}

// TestDirectResponsesGeminiStreamPreservesCacheToolsThinkingAndEmptyRetry 验证流式 1-hop Gemini → Responses：
// 思考流、文本流、并行空 ID 工具快照合并、custom_tool_call 事件、cached_tokens 透传、以及思考-only 空流保留重试能力。
func TestDirectResponsesGeminiStreamPreservesCacheToolsThinkingAndEmptyRetry(t *testing.T) {
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "sess-stream-1"}
	_, toolCtx, err := responsesToGeminiRequestDirect(map[string]any{
		"model": "gemini-4-hydrogen",
		"tools": []any{
			map[string]any{"type": "custom", "name": "apply_patch"},
			map[string]any{"type": "function", "name": "search", "parameters": map[string]any{"type": "object"}},
		},
		"input": "run tools",
	}, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("setup request failed: %v", err)
	}

	sse := strings.Join([]string{
		`data: {"responseId":"gem_s1","modelVersion":"gemini-4-hydrogen","candidates":[{"content":{"role":"model","parts":[{"text":"Thinking step","thought":true,"thoughtSignature":"sig-s-think"}]}}]}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Working "}]}}]}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Working now"},{"functionCall":{"name":"apply_patch","args":{"input":"patch-a"}},"thoughtSignature":"sig-patch"}]}}]}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"apply_patch","args":{"input":"patch-a"}}},{"functionCall":{"name":"search","args":{"q":"go"}},"thoughtSignature":"sig-search"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1200,"candidatesTokenCount":80,"thoughtsTokenCount":30,"cachedContentTokenCount":1000}}`,
		"",
	}, "\n\n")

	rec := httptest.NewRecorder()
	usage, err := streamGeminiToResponsesDirect(rec, strings.NewReader(sse), "gemini-4-hydrogen", scope, toolCtx)
	if err != nil {
		t.Fatalf("streamGeminiToResponsesDirect failed: %v", err)
	}
	if usage.InputTokens != 1200 || usage.CacheTokens != 1000 || usage.OutputTokens != 110 {
		t.Fatalf("unexpected stream usage: %#v", usage)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"event: response.created",
		"event: response.reasoning_summary_text.delta",
		`"delta":"Working "`,
		`"delta":"now"`,
		"event: response.custom_tool_call_input.delta",
		"event: response.function_call_arguments.done",
		"event: response.completed",
		`"cached_tokens":1000`,
		`"reasoning_tokens":30`,
		geminiThinkingEncryptedPrefix,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q:\n%s", want, body)
		}
	}
	// 并行空 ID 同名累积快照不能重复发出两个 apply_patch（检查 output_item.added 次数与 completed output 列表）。
	if count := strings.Count(body, `event: response.custom_tool_call_input.done`); count != 1 {
		t.Fatalf("expected 1 custom_tool_call_input.done event for merged apply_patch, got %d in:\n%s", count, body)
	}

	// 验证 thinking-only 空流：必须返回 errThinkingOnlyEmptyResponse 且不向 writer 写入任何字节。
	thinkingOnlySSE := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"silent thought","thought":true}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":0,"thoughtsTokenCount":10}}` + "\n\n"
	emptyRec := httptest.NewRecorder()
	_, emptyErr := streamGeminiToResponsesDirect(emptyRec, strings.NewReader(thinkingOnlySSE), "gemini-4-hydrogen", scope, nil)
	if !errors.Is(emptyErr, errThinkingOnlyEmptyResponse) {
		t.Fatalf("expected errThinkingOnlyEmptyResponse, got %v", emptyErr)
	}
	if emptyRec.Body.Len() != 0 {
		t.Fatalf("thinking-only failure must not write bytes before retry, wrote %d bytes: %s", emptyRec.Body.Len(), emptyRec.Body.String())
	}

	// 验证 MAX_TOKENS 映射为 response.incomplete。
	truncSSE := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":5}}` + "\n\n"
	truncRec := httptest.NewRecorder()
	if _, err := streamGeminiToResponsesDirect(truncRec, strings.NewReader(truncSSE), "gemini-4-hydrogen", scope, nil); err != nil {
		t.Fatalf("truncated stream failed: %v", err)
	}
	if !strings.Contains(truncRec.Body.String(), "event: response.incomplete") || !strings.Contains(truncRec.Body.String(), `"reason":"max_output_tokens"`) {
		t.Fatalf("expected response.incomplete with max_output_tokens:\n%s", truncRec.Body.String())
	}
}

// TestDirectGeminiResponsesRoundTripStreamAndNonStream 验证 Gemini → Responses 1-hop 双向转换（流式与非流式）。
func TestDirectGeminiResponsesRoundTripStreamAndNonStream(t *testing.T) {
	gemReq := map[string]any{
		"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": "Be precise."}}},
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "Read image"},
				map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "BBBB"}},
			}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{"text": "internal thought", "thought": true},
				map[string]any{"functionCall": map[string]any{"id": "fc_1", "name": "inspect", "args": map[string]any{"k": "v"}}},
			}},
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"functionResponse": map[string]any{"id": "fc_1", "name": "inspect", "response": map[string]any{"result": "ok"}}},
			}},
		},
		"tools": []any{
			map[string]any{
				"functionDeclarations": []any{
					map[string]any{
						"name":                 "inspect",
						"description":          "Inspect target",
						"parametersJsonSchema": map[string]any{"type": "object", "properties": map[string]any{"k": map[string]any{"type": "string"}}},
					},
				},
			},
		},
		"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY", "allowedFunctionNames": []any{"inspect"}}},
		"generationConfig": map[string]any{
			"maxOutputTokens": 512,
			"temperature":     0.3,
			"thinkingConfig":  map[string]any{"thinkingLevel": "medium", "includeThoughts": true},
		},
	}

	respReq, err := geminiToResponsesRequestDirect(gemReq, "gpt-5.4")
	if err != nil {
		t.Fatalf("geminiToResponsesRequestDirect failed: %v", err)
	}
	if respReq["instructions"] != "Be precise." || respReq["max_output_tokens"] != 512 {
		t.Fatalf("unexpected responses request: %#v", respReq)
	}
	if asMapValue(respReq["reasoning"])["effort"] != "medium" {
		t.Fatalf("expected reasoning effort medium, got %#v", respReq["reasoning"])
	}
	if asMapValue(respReq["tool_choice"])["name"] != "inspect" {
		t.Fatalf("unexpected tool_choice: %#v", respReq["tool_choice"])
	}
	inputItems := asMapSlice(respReq["input"])
	if len(inputItems) != 3 {
		t.Fatalf("expected 3 input items (thought skipped), got %d: %#v", len(inputItems), inputItems)
	}

	// 非流式 Responses → Gemini 响应。
	upstreamResp := `{
		"id": "resp_up_1",
		"object": "response",
		"status": "completed",
		"model": "gpt-5.4",
		"output": [
			{"type": "reasoning", "summary": [{"type": "summary_text", "text": "reasoned"}]},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "done"}]},
			{"type": "function_call", "call_id": "fc_2", "name": "inspect", "arguments": "{\"k\":\"x\"}"}
		],
		"usage": {
			"input_tokens": 300,
			"output_tokens": 50,
			"total_tokens": 350,
			"input_tokens_details": {"cached_tokens": 200},
			"output_tokens_details": {"reasoning_tokens": 15}
		}
	}`
	gemBytes, usage, err := responsesToGeminiResponseDirect([]byte(upstreamResp), "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("responsesToGeminiResponseDirect failed: %v", err)
	}
	if usage.InputTokens != 300 || usage.CacheTokens != 200 || usage.OutputTokens != 50 {
		t.Fatalf("unexpected non-stream usage: %#v", usage)
	}
	var gemOut map[string]any
	if err := json.Unmarshal(gemBytes, &gemOut); err != nil {
		t.Fatalf("unmarshal gemOut: %v", err)
	}
	meta := asMapValue(gemOut["usageMetadata"])
	if int64FromAny(meta["cachedContentTokenCount"]) != 200 || int64FromAny(meta["thoughtsTokenCount"]) != 15 || int64FromAny(meta["candidatesTokenCount"]) != 35 {
		t.Fatalf("unexpected Gemini usageMetadata: %#v", meta)
	}

	// 流式 Responses SSE → Gemini SSE。
	respSSE := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_s1","model":"gpt-5.4","status":"in_progress"}}`,
		``,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"step1"}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":2,"item":{"id":"fc_s","type":"function_call","call_id":"call_9","name":"inspect"}}`,
		``,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_s","output_index":2,"delta":"{\"k\":\"v\"}"}`,
		``,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"fc_s","type":"function_call","call_id":"call_9","name":"inspect"}}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_s1","model":"gpt-5.4","status":"completed","usage":{"input_tokens":500,"output_tokens":40,"input_tokens_details":{"cached_tokens":400},"output_tokens_details":{"reasoning_tokens":10}}}}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	sUsage, err := streamResponsesToGeminiDirect(rec, strings.NewReader(respSSE), "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("streamResponsesToGeminiDirect failed: %v", err)
	}
	if rec.Code != http.StatusOK || sUsage.CacheTokens != 400 || sUsage.OutputTokens != 40 {
		t.Fatalf("unexpected stream result code=%d usage=%#v", rec.Code, sUsage)
	}
	streamOut := rec.Body.String()
	for _, want := range []string{
		`"thought":true`,
		`"text":"hello"`,
		`"name":"inspect"`,
		`"cachedContentTokenCount":400`,
		`"thoughtsTokenCount":10`,
		`"finishReason":"STOP"`,
	} {
		if !strings.Contains(streamOut, want) {
			t.Fatalf("gemini stream missing %q:\n%s", want, streamOut)
		}
	}
}

// TestDirectResponsesGeminiSubagentForkToolBatchAlignment 验证 Codex 多子 Agent fork 插入合成 aborted
// function_call_output 导致 [fc1, fc2, fco2, fc3, fco3, fco1] 交错时，能正确对齐成单一 3:3 批次，
// 保留首个调用的 thoughtSignature 且不把历史误标为当前轮次。
func TestDirectResponsesGeminiSubagentForkToolBatchAlignment(t *testing.T) {
	req := map[string]any{
		"model": "gemini-4-hydrogen",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "start task"},
			map[string]any{
				"type":              "function_call",
				"call_id":           "call_1",
				"name":              "read_file",
				"arguments":         `{"path":"a.go"}`,
				"thought_signature": "sig-real-1",
			},
			map[string]any{"type": "function_call", "call_id": "call_2", "name": "read_file", "arguments": `{"path":"b.go"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_2", "output": "aborted"},
			map[string]any{"type": "function_call", "call_id": "call_3", "name": "read_file", "arguments": `{"path":"c.go"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_3", "output": "aborted"},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "real-content-1"},
			map[string]any{"type": "message", "role": "developer", "content": "subagent instructions"},
			map[string]any{"type": "message", "role": "user", "content": "continue subagent"},
		},
	}

	gemReq, _, err := responsesToGeminiRequestDirect(req, "gemini-4-hydrogen", geminiShadowScope{})
	if err != nil {
		t.Fatalf("responsesToGeminiRequestDirect failed: %v", err)
	}
	contents := asMapSlice(gemReq["contents"])
	if len(contents) != 4 {
		t.Fatalf("expected 4 contents (user, model(3 calls), user(3 responses), user), got %d: %#v", len(contents), contents)
	}

	modelTurn, _ := contents[1].(map[string]any)
	if stringValue(modelTurn["role"]) != "model" {
		t.Fatalf("expected contents[1] role=model, got %#v", modelTurn)
	}
	callParts := asMapSlice(modelTurn["parts"])
	if len(callParts) != 3 {
		t.Fatalf("expected 3 functionCall parts in model turn, got %d: %#v", len(callParts), callParts)
	}
	for idx, wantID := range []string{"call_1", "call_2", "call_3"} {
		part, _ := callParts[idx].(map[string]any)
		fc, _ := part["functionCall"].(map[string]any)
		if stringValue(fc["id"]) != wantID {
			t.Fatalf("call[%d] id=%q, want %q", idx, stringValue(fc["id"]), wantID)
		}
		if idx == 0 && stringValue(part["thoughtSignature"]) != "sig-real-1" {
			t.Fatalf("expected call_1 to keep sig-real-1, got %q", stringValue(part["thoughtSignature"]))
		}
	}

	respTurn, _ := contents[2].(map[string]any)
	if stringValue(respTurn["role"]) != "user" {
		t.Fatalf("expected contents[2] role=user, got %#v", respTurn)
	}
	respParts := asMapSlice(respTurn["parts"])
	if len(respParts) != 3 {
		t.Fatalf("expected 3 functionResponse parts in user turn, got %d: %#v", len(respParts), respParts)
	}
	for idx, wantID := range []string{"call_1", "call_2", "call_3"} {
		part, _ := respParts[idx].(map[string]any)
		fr, _ := part["functionResponse"].(map[string]any)
		if stringValue(fr["id"]) != wantID {
			t.Fatalf("response[%d] id=%q, want %q (must align with call order)", idx, stringValue(fr["id"]), wantID)
		}
	}
	fr0 := asMapValue(asMapValue(respParts[0])["functionResponse"])
	if stringValue(asMapValue(fr0["response"])["result"]) != "real-content-1" {
		t.Fatalf("expected call_1 response payload real-content-1, got %#v", fr0)
	}

	tailTurn := asMapValue(contents[3])
	if stringValue(tailTurn["role"]) != "user" || len(asMapSlice(tailTurn["parts"])) != 2 {
		t.Fatalf("expected contents[3] merged user turn with 2 text parts, got %#v", tailTurn)
	}
}

// TestDirectResponsesGeminiConsecutiveParallelBatchesNotOvermerged 验证连续两批并行工具调用
// [fc1, fc2, fco1, fco2, fc3, fc4, fco3, fco4] 在首轮归零时立即落盘，不会过度合并为单一 4:4 批次。
func TestDirectResponsesGeminiConsecutiveParallelBatchesNotOvermerged(t *testing.T) {
	req := map[string]any{
		"model": "gemini-4-hydrogen",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "run two batches"},
			map[string]any{"type": "function_call", "call_id": "c1", "name": "t", "arguments": `{}`, "thought_signature": "s1"},
			map[string]any{"type": "function_call", "call_id": "c2", "name": "t", "arguments": `{}`},
			map[string]any{"type": "function_call_output", "call_id": "c2", "output": "r2"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "r1"},
			map[string]any{"type": "function_call", "call_id": "c3", "name": "t", "arguments": `{}`, "thought_signature": "s3"},
			map[string]any{"type": "function_call", "call_id": "c4", "name": "t", "arguments": `{}`},
			map[string]any{"type": "function_call_output", "call_id": "c3", "output": "r3"},
			map[string]any{"type": "function_call_output", "call_id": "c4", "output": "r4"},
		},
	}

	gemReq, _, err := responsesToGeminiRequestDirect(req, "gemini-4-hydrogen", geminiShadowScope{})
	if err != nil {
		t.Fatalf("responsesToGeminiRequestDirect failed: %v", err)
	}
	contents := asMapSlice(gemReq["contents"])
	if len(contents) != 5 {
		t.Fatalf("expected 5 contents (user, model2, user2, model2, user2), got %d: %#v", len(contents), contents)
	}
	if len(asMapSlice(asMapValue(contents[1])["parts"])) != 2 || len(asMapSlice(asMapValue(contents[2])["parts"])) != 2 {
		t.Fatalf("batch 1 should stay 2:2, got model=%#v user=%#v", contents[1], contents[2])
	}
	if len(asMapSlice(asMapValue(contents[3])["parts"])) != 2 || len(asMapSlice(asMapValue(contents[4])["parts"])) != 2 {
		t.Fatalf("batch 2 should stay 2:2, got model=%#v user=%#v", contents[3], contents[4])
	}
}

// TestDirectResponsesGeminiMidBatchUserAndSystemDeferredAfterBatch 验证未闭合工具批期间夹杂的
// developer/user 消息会被延后到 user(functionResponses) 之后按原顺序输出。
func TestDirectResponsesGeminiMidBatchUserAndSystemDeferredAfterBatch(t *testing.T) {
	req := map[string]any{
		"model": "gemini-4-hydrogen",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "init"},
			map[string]any{"type": "function_call", "call_id": "c1", "name": "t", "arguments": `{}`, "thought_signature": "s1"},
			map[string]any{"type": "function_call", "call_id": "c2", "name": "t", "arguments": `{}`},
			map[string]any{"type": "function_call_output", "call_id": "c2", "output": "r2"},
			map[string]any{"type": "message", "role": "developer", "content": "mid-dev"},
			map[string]any{"type": "message", "role": "user", "content": "mid-user"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "r1"},
		},
	}

	gemReq, _, err := responsesToGeminiRequestDirect(req, "gemini-4-hydrogen", geminiShadowScope{})
	if err != nil {
		t.Fatalf("responsesToGeminiRequestDirect failed: %v", err)
	}
	contents := asMapSlice(gemReq["contents"])
	if len(contents) != 4 {
		t.Fatalf("expected 4 contents (user, model(2), user(2 fr), user(mid-dev+mid-user)), got %d: %#v", len(contents), contents)
	}
	if len(asMapSlice(asMapValue(contents[1])["parts"])) != 2 || len(asMapSlice(asMapValue(contents[2])["parts"])) != 2 {
		t.Fatalf("expected closed 2:2 tool batch before deferred messages, got %#v / %#v", contents[1], contents[2])
	}
	deferredParts := asMapSlice(asMapValue(contents[3])["parts"])
	if len(deferredParts) != 2 || stringValue(asMapValue(deferredParts[0])["text"]) != "mid-dev" || stringValue(asMapValue(deferredParts[1])["text"]) != "mid-user" {
		t.Fatalf("unexpected deferred text parts order: %#v", deferredParts)
	}
}

// TestDirectResponsesGeminiOrphanCallDoesNotHangOrFabricate 验证无对应 output 的真孤儿调用
// 既不会卡死也不会伪造 functionResponse，也不会污染相邻的正常 1:1 工具批。
func TestDirectResponsesGeminiOrphanCallDoesNotHangOrFabricate(t *testing.T) {
	// 场景 1：纯孤儿 call 后接 user 消息
	req1 := map[string]any{
		"model": "gemini-4-hydrogen",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "u0"},
			map[string]any{"type": "function_call", "call_id": "orphan_1", "name": "t", "arguments": `{}`},
			map[string]any{"type": "message", "role": "user", "content": "u1"},
		},
	}
	gemReq1, _, err := responsesToGeminiRequestDirect(req1, "gemini-4-hydrogen", geminiShadowScope{})
	if err != nil {
		t.Fatalf("req1 failed: %v", err)
	}
	c1 := asMapSlice(gemReq1["contents"])
	if len(c1) != 3 {
		t.Fatalf("expected 3 contents for req1, got %d: %#v", len(c1), c1)
	}
	if stringValue(asMapValue(c1[1])["role"]) != "model" || stringValue(asMapValue(c1[2])["role"]) != "user" {
		t.Fatalf("unexpected roles in req1: %#v", c1)
	}
	if claudeGeminiHasFunctionResponse(asMapValue(c1[2])) {
		t.Fatalf("must not fabricate functionResponse for orphan call: %#v", c1[2])
	}

	// 场景 2：未闭合批中夹杂一个无 output 的孤儿 call
	req2 := map[string]any{
		"model": "gemini-4-hydrogen",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "u0"},
			map[string]any{"type": "function_call", "call_id": "call_ok", "name": "t", "arguments": `{}`, "thought_signature": "sig-ok"},
			map[string]any{"type": "function_call", "call_id": "call_orphan", "name": "t", "arguments": `{}`},
			map[string]any{"type": "function_call_output", "call_id": "call_ok", "output": "ok-res"},
			map[string]any{"type": "message", "role": "user", "content": "u1"},
		},
	}
	gemReq2, _, err := responsesToGeminiRequestDirect(req2, "gemini-4-hydrogen", geminiShadowScope{})
	if err != nil {
		t.Fatalf("req2 failed: %v", err)
	}
	c2 := asMapSlice(gemReq2["contents"])
	if len(c2) != 5 {
		t.Fatalf("expected 5 contents (u0, model(ok), user(fr_ok), model(orphan), u1), got %d: %#v", len(c2), c2)
	}
	if len(asMapSlice(asMapValue(c2[1])["parts"])) != 1 || len(asMapSlice(asMapValue(c2[2])["parts"])) != 1 {
		t.Fatalf("expected ok call/response pair to stay 1:1, got %#v / %#v", c2[1], c2[2])
	}
}
