package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// TestChatAndResponsesUsagePreservesCacheReadAndWrite 验证 Chat <-> Responses
// 在流式、非流式以及中断收尾路径下均完整透传缓存读取（cached_tokens / prompt_cache_hit_tokens）
// 与缓存写入（cache_creation_input_tokens），且 Responses 解析侧可还原 CacheWriteTokens。
func TestChatAndResponsesUsagePreservesCacheReadAndWrite(t *testing.T) {
	// 1. Chat -> Responses（非流式）
	chatBody := []byte(`{
		"id":"chatcmpl-1","object":"chat.completion","model":"gpt-5",
		"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
		"usage":{
			"prompt_tokens":500,"completion_tokens":12,"total_tokens":512,
			"prompt_tokens_details":{"cached_tokens":400},
			"cache_creation_input_tokens":30
		}
	}`)
	respOut, usage, err := openAIChatToResponsesResponseWithTools(chatBody, "gpt-5", nil)
	if err != nil {
		t.Fatalf("openAIChatToResponsesResponseWithTools: %v", err)
	}
	if usage.InputTokens != 500 || usage.CacheTokens != 400 || usage.CacheWriteTokens != 30 {
		t.Fatalf("parsed chat usage = %+v, want in=500 read=400 write=30", usage)
	}
	parsedBack := ParseResponsesUsage(respOut)
	if parsedBack.InputTokens != 500 || parsedBack.OutputTokens != 12 || parsedBack.CacheTokens != 400 || parsedBack.CacheWriteTokens != 30 {
		t.Fatalf("round-trip responses usage = %+v, want in=500 out=12 read=400 write=30", parsedBack)
	}

	// 2. Chat -> Responses（流式）
	chatSSE := strings.Join([]string{
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`,
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":600,"completion_tokens":8,"total_tokens":608,"prompt_tokens_details":{"cached_tokens":510},"cache_creation_input_tokens":40}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"
	rec := httptest.NewRecorder()
	streamUsage, err := streamOpenAIChatToResponsesEvents(rec, strings.NewReader(chatSSE), "gpt-5")
	if err != nil {
		t.Fatalf("streamOpenAIChatToResponsesEvents: %v", err)
	}
	if streamUsage.CacheTokens != 510 || streamUsage.CacheWriteTokens != 40 {
		t.Fatalf("stream chat usage = %+v, want read=510 write=40", streamUsage)
	}
	terminal := finalResponsesEvent(t, rec.Body.String())
	termUsage, _ := terminal["usage"].(map[string]any)
	details, _ := termUsage["input_tokens_details"].(map[string]any)
	if int64FromAny(details["cached_tokens"]) != 510 || int64FromAny(termUsage["cache_creation_input_tokens"]) != 40 {
		t.Fatalf("stream terminal responses usage = %#v, want cached_tokens=510 cache_creation_input_tokens=40", termUsage)
	}

	// 3. Responses -> Chat（非流式）
	chatFromResp, respUsage, err := responsesToOpenAIChatResponse(respOut, "gpt-5")
	if err != nil {
		t.Fatalf("responsesToOpenAIChatResponse: %v", err)
	}
	if respUsage.CacheTokens != 400 || respUsage.CacheWriteTokens != 30 {
		t.Fatalf("responses->chat usage = %+v, want read=400 write=30", respUsage)
	}
	chatBack := ParseOpenAIUsage(chatFromResp)
	if chatBack.InputTokens != 500 || chatBack.CacheTokens != 400 || chatBack.CacheWriteTokens != 30 {
		t.Fatalf("round-trip chat usage = %+v, want in=500 read=400 write=30", chatBack)
	}

	// 4. Responses -> Chat（流式 + 中断收尾）
	recChat := httptest.NewRecorder()
	streamRespToChatUsage, err := streamResponsesToOpenAIChatEvents(recChat, strings.NewReader(rec.Body.String()), "gpt-5")
	if err != nil {
		t.Fatalf("streamResponsesToOpenAIChatEvents: %v", err)
	}
	if streamRespToChatUsage.CacheTokens != 510 || streamRespToChatUsage.CacheWriteTokens != 40 {
		t.Fatalf("stream responses->chat usage = %+v, want read=510 write=40", streamRespToChatUsage)
	}
	streamChatBack := ParseOpenAIUsage(recChat.Body.Bytes())
	if streamChatBack.CacheTokens != 510 || streamChatBack.CacheWriteTokens != 40 {
		t.Fatalf("stream round-trip chat usage = %+v, want read=510 write=40", streamChatBack)
	}

	sawAny, textSeen, roleSent := true, true, true
	recInt := httptest.NewRecorder()
	_ = closeInterruptedResponsesToChatStream(recInt, "chatcmpl-int", "gpt-5", TokenUsage{
		InputTokens: 300, OutputTokens: 10, CacheTokens: 250, CacheWriteTokens: 20,
	}, &sawAny, &textSeen, &roleSent, false, 128)
	intParsed := ParseOpenAIUsage(recInt.Body.Bytes())
	if intParsed.CacheTokens != 250 || intParsed.CacheWriteTokens != 20 {
		t.Fatalf("interrupted responses->chat usage = %+v, want read=250 write=20", intParsed)
	}
}

// TestClaudeAndResponsesCacheWriteRoundTrip 验证 Claude <-> Responses 及 Chat -> Claude
// 完整透传并正确扣减缓存读取与缓存写入。
func TestClaudeAndResponsesCacheWriteRoundTrip(t *testing.T) {
	// 1. Claude -> Responses（非流式 & 流式）保留 cache_creation_input_tokens
	claudeResp := []byte(`{
		"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5",
		"content":[{"type":"text","text":"done"}],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":20,"cache_read_input_tokens":300,"cache_creation_input_tokens":50,"output_tokens":9}
	}`)
	respBytes, cUsage, err := claudeToResponsesResponseDirect(claudeResp, "claude-sonnet-5", nil)
	if err != nil {
		t.Fatalf("claudeResponseToResponses: %v", err)
	}
	if cUsage.InputTokens != 370 || cUsage.CacheTokens != 300 || cUsage.CacheWriteTokens != 50 {
		t.Fatalf("claude->responses usage = %+v, want in=370 read=300 write=50", cUsage)
	}
	parsedResp := ParseResponsesUsage(respBytes)
	if parsedResp.InputTokens != 370 || parsedResp.CacheTokens != 300 || parsedResp.CacheWriteTokens != 50 {
		t.Fatalf("parsed responses usage = %+v, want in=370 read=300 write=50", parsedResp)
	}

	// 2. Responses -> Claude（非流式）保留 cache_creation_input_tokens 且 input_tokens 不重复计入缓存写
	claudeBackBytes, rUsage, err := responsesToClaudeResponseDirect(respBytes, "claude-sonnet-5")
	if err != nil {
		t.Fatalf("responsesToClaudeResponseDirect: %v", err)
	}
	if rUsage.InputTokens != 370 || rUsage.CacheTokens != 300 || rUsage.CacheWriteTokens != 50 {
		t.Fatalf("responses->claude usage = %+v, want in=370 read=300 write=50", rUsage)
	}
	var claudeBackMap map[string]any
	if err := json.Unmarshal(claudeBackBytes, &claudeBackMap); err != nil {
		t.Fatal(err)
	}
	cbUsage, _ := claudeBackMap["usage"].(map[string]any)
	if int64FromAny(cbUsage["input_tokens"]) != 20 || int64FromAny(cbUsage["cache_read_input_tokens"]) != 300 || int64FromAny(cbUsage["cache_creation_input_tokens"]) != 50 {
		t.Fatalf("claude non-stream usage = %#v, want in=20 read=300 write=50", cbUsage)
	}

	// 3. Claude -> Responses（流式）-> Responses -> Claude（流式）全链路还原
	claudeSSE := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_2","model":"claude-sonnet-5","usage":{"input_tokens":15,"cache_read_input_tokens":200,"cache_creation_input_tokens":25,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	recResp := httptest.NewRecorder()
	if _, err := streamClaudeToResponsesEventsDirect(recResp, strings.NewReader(claudeSSE), "claude-sonnet-5", nil); err != nil {
		t.Fatalf("streamClaudeToResponsesEventsDirect: %v", err)
	}
	recClaude := httptest.NewRecorder()
	rcUsage, err := streamResponsesToClaudeEventsDirect(recClaude, bytes.NewReader(recResp.Body.Bytes()), "claude-sonnet-5")
	if err != nil {
		t.Fatalf("streamResponsesToClaudeEventsDirect: %v", err)
	}
	if rcUsage.InputTokens != 240 || rcUsage.CacheTokens != 200 || rcUsage.CacheWriteTokens != 25 || rcUsage.OutputTokens != 6 {
		t.Fatalf("stream responses->claude returned usage = %+v, want in=240 read=200 write=25 out=6", rcUsage)
	}
	claudeSSEParsed := ParseClaudeUsage(recClaude.Body.Bytes())
	if claudeSSEParsed.InputTokens != 240 || claudeSSEParsed.CacheTokens != 200 || claudeSSEParsed.CacheWriteTokens != 25 || claudeSSEParsed.OutputTokens != 6 {
		t.Fatalf("downstream ParseClaudeUsage = %+v, want in=240 read=200 write=25 out=6", claudeSSEParsed)
	}

	// 4. Chat -> Claude（流式）保留 cache_creation_input_tokens 且 input_tokens 扣除缓存写
	chatSSE := strings.Join([]string{
		`data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}`,
		`data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":370,"completion_tokens":9,"total_tokens":379,"prompt_tokens_details":{"cached_tokens":300},"cache_creation_input_tokens":50}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"
	recChatToClaude := httptest.NewRecorder()
	if _, err := streamOpenAIChatToClaudeEvents(recChatToClaude, strings.NewReader(chatSSE), "m", nil); err != nil {
		t.Fatalf("streamOpenAIChatToClaudeEvents: %v", err)
	}
	if !strings.Contains(recChatToClaude.Body.String(), `"input_tokens":20`) || !strings.Contains(recChatToClaude.Body.String(), `"cache_creation_input_tokens":50`) {
		t.Fatalf("chat->claude stream lost exclusive input or cache_creation_input_tokens:\n%s", recChatToClaude.Body.String())
	}
}

// TestGeminiNonStreamChatUsageRetainsCache 验证非流式 Gemini -> OpenAI Chat 统计口径
// 与流式分支一致，不漏记缓存读取与缓存写入。
func TestGeminiNonStreamChatUsageRetainsCache(t *testing.T) {
	chat := map[string]any{
		"usage": map[string]any{
			"prompt_tokens":               1000,
			"completion_tokens":           50,
			"prompt_tokens_details":       map[string]any{"cached_tokens": 800},
			"cache_creation_input_tokens": 40,
		},
	}
	usage := geminiUsageFromChatUsage(chat)
	if usage.InputTokens != 1000 || usage.OutputTokens != 50 || usage.CacheTokens != 800 || usage.CacheWriteTokens != 40 {
		t.Fatalf("geminiUsageFromChatUsage = %+v, want in=1000 out=50 read=800 write=40", usage)
	}
}

// TestPeerResponsesToGeminiPassthroughPreservesCachedTokensAndFlow 模拟昨晚 p4 链路：
// 下游发送 Responses 到对端入口 /__peer/chat/completions，上游覆盖为 pod + gemini-4-hydrogen
// （强制走原生 Gemini），验证流式与非流式下：
// 1. 下游拿到的 Responses usage 包含 input_tokens_details.cached_tokens；
// 2. 父网关日志同时记下缓存读取与实际转换标签 "OpenAI Responses -> Gemini"。
func TestPeerResponsesToGeminiPassthroughPreservesCachedTokensAndFlow(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "non_stream"
		if streaming {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if strings.Contains(r.URL.Path, "streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]}}]}\n\n")
					_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":462370,\"candidatesTokenCount\":5871,\"cachedContentTokenCount\":450219,\"totalTokenCount\":468241}}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":462370,"candidatesTokenCount":5871,"cachedContentTokenCount":450219,"totalTokenCount":468241}}`)
			}))
			defer upstream.Close()

			server := newPeerTestServer(t, domain.Provider{
				ID:              "pod",
				Name:            "pod",
				Protocol:        domain.ProtocolOpenAIResponses,
				ProtocolSupport: []string{"openai_chat", "openai_responses", "claude", "gemini"},
				AuthType:        domain.AuthTypeAPIKey,
				APIKeySource:    "literal:sk-pod",
				BaseURL:         upstream.URL + "/v1",
				Models: []domain.Model{
					{ID: "gemini-4-hydrogen", ProviderID: "pod", Protocol: domain.ProtocolOpenAIResponses, InMenu: true},
				},
			})
			server.router.SetPeerRegistrationAllowCIDRs("127.0.0.1/32")
			_, reg := peerRegister(t, server, peerRegisterPayload(map[string]any{
				"requestedProviderIds": []string{"pod"},
			}))
			setRes := adminCall(t, server.handleSetPeerOverride, http.MethodPatch, "/__peers/"+reg.UserID+"/override", map[string]any{
				"providerId": "pod",
				"model":      "gemini-4-hydrogen",
			}, map[string]string{"id": reg.UserID})
			if setRes.Code != http.StatusOK {
				t.Fatalf("set override status=%d body=%s", setRes.Code, setRes.Body.String())
			}

			rec := peerForwardWithProtocol(t, server, reg.Token, "pod", domain.ProtocolOpenAIResponses, map[string]any{
				"model":  "gemini-4-hydrogen",
				"stream": streaming,
				"input":  "hi",
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("peer forward status=%d body=%s", rec.Code, rec.Body.String())
			}

			downstreamUsage := ParseResponsesUsage(rec.Body.Bytes())
			if downstreamUsage.InputTokens != 462370 || downstreamUsage.OutputTokens != 5871 || downstreamUsage.CacheTokens != 450219 {
				t.Fatalf("downstream ParseResponsesUsage = %+v, want in=462370 out=5871 cached=450219; body=%s",
					downstreamUsage, rec.Body.String())
			}

			logs := server.logs.List(10)
			if len(logs) != 1 {
				t.Fatalf("logs = %d, want 1", len(logs))
			}
			if logs[0].CacheTokens != 450219 {
				t.Fatalf("log.CacheTokens = %d, want 450219", logs[0].CacheTokens)
			}
			if logs[0].ProtocolFlow != "OpenAI Responses -> Gemini" {
				t.Fatalf("log.ProtocolFlow = %q, want %q", logs[0].ProtocolFlow, "OpenAI Responses -> Gemini")
			}
		})
	}
}
