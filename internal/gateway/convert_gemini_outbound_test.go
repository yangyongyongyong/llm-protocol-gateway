package gateway

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

func TestChatRequestToGeminiRequestKeepsToolsAndSystem(t *testing.T) {
	rememberGeminiToolSignature("call_weather", "get_weather", "sig-weather")
	chat := map[string]any{
		"model": "gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "system", "content": "be concise"},
			map[string]any{"role": "user", "content": "weather?"},
			map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": "call_weather", "type": "function",
					"function": map[string]any{
						"name": "get_weather", "arguments": `{"city":"Shanghai"}`,
					},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_weather", "content": `{"temp":20}`},
		},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "get_weather",
				"description": "weather lookup",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"city": map[string]any{"type": "string"}},
					"required":   []any{"city"},
				},
			},
		}},
		"tool_choice":      "required",
		"max_tokens":       128,
		"temperature":      0.2,
		"reasoning_effort": "high",
	}
	request, err := openAIChatToGeminiRequest(chat, "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if system := request["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"]; system != "be concise" {
		t.Fatalf("systemInstruction = %#v", system)
	}
	contents := request["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("contents = %d, want 3: %#v", len(contents), contents)
	}
	callPart := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)
	call := callPart["functionCall"].(map[string]any)
	if call["name"] != "get_weather" || call["id"] != "call_weather" {
		t.Fatalf("functionCall = %#v", call)
	}
	if callPart["thoughtSignature"] != "sig-weather" {
		t.Fatalf("thoughtSignature lost: %#v", callPart)
	}
	resultPart := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)
	response := resultPart["functionResponse"].(map[string]any)
	if response["name"] != "get_weather" || response["id"] != "call_weather" {
		t.Fatalf("functionResponse = %#v", response)
	}
	if response["response"].(map[string]any)["temp"].(float64) != 20 {
		t.Fatalf("functionResponse.response = %#v", response["response"])
	}
	tools := request["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "get_weather" {
		t.Fatalf("tools = %#v", tools)
	}
	gen := request["generationConfig"].(map[string]any)
	if gen["maxOutputTokens"] != 128 || gen["temperature"] != 0.2 {
		t.Fatalf("generationConfig = %#v", gen)
	}
	if thinking := gen["thinkingConfig"].(map[string]any); thinking["thinkingLevel"] != "high" {
		t.Fatalf("thinkingConfig = %#v", thinking)
	}
}

func TestGeminiResponseToChatKeepsTextThinkingToolAndUsage(t *testing.T) {
	body := []byte(`{
		"candidates":[{"content":{"role":"model","parts":[
			{"text":"I will check.","thought":true},
			{"text":"Checking."},
			{"functionCall":{"name":"exec_command","args":{"cmd":"pwd"},"id":"call_1"},"thoughtSignature":"sig-1"}
		]},"finishReason":"STOP"}],
		"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":3,"cachedContentTokenCount":2},
		"modelVersion":"gemini-4-hydrogen"
	}`)
	out, usage, err := geminiToOpenAIChatResponse(body, "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var chat map[string]any
	if err := json.Unmarshal(out, &chat); err != nil {
		t.Fatalf("json: %v", err)
	}
	choice := chat["choices"].([]any)[0].(map[string]any)
	message := choice["message"].(map[string]any)
	if message["content"] != "Checking." || message["reasoning_content"] != "I will check." {
		t.Fatalf("message = %#v", message)
	}
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %#v", choice["finish_reason"])
	}
	calls := message["tool_calls"].([]any)
	call := calls[0].(map[string]any)
	if call["id"] != "call_1" {
		t.Fatalf("真实 Gemini functionCall.id 必须保留，got %#v", call["id"])
	}
	if !strings.Contains(call["id"].(string), "call_") {
		t.Fatalf("tool id = %#v", call["id"])
	}
	fn := call["function"].(map[string]any)
	if fn["name"] != "exec_command" || fn["arguments"] != `{"cmd":"pwd"}` {
		t.Fatalf("function = %#v", fn)
	}
	if got := lookupGeminiToolSignature(call["id"].(string), "exec_command"); got != "sig-1" {
		t.Fatalf("signature store = %q, want sig-1", got)
	}
	if usage.InputTokens != 10 || usage.OutputTokens != 8 || usage.CacheTokens != 2 {
		t.Fatalf("usage = %#v", usage)
	}
	chatUsage := chat["usage"].(map[string]any)
	if chatUsage["completion_tokens"].(float64) != 8 {
		t.Fatalf("chat usage = %#v", chatUsage)
	}
}

func TestGeminiResponseBodyAcceptsBufferedSSE(t *testing.T) {
	body := []byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hel\"}]}}]}\n\n" +
		"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"lo\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":2,\"candidatesTokenCount\":1}}\n\n")
	out, usage, err := geminiToOpenAIChatResponse(body, "gemini-x")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var chat map[string]any
	_ = json.Unmarshal(out, &chat)
	message := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "hello" {
		t.Fatalf("content = %#v", message["content"])
	}
	if usage.InputTokens != 2 || usage.OutputTokens != 1 {
		t.Fatalf("usage = %#v", usage)
	}
}

func TestGeminiStreamToChatHasContentToolFinishAndUsage(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"candidates":[{"content":{"parts":[{"text":"think","thought":true}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"text":"OK"}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"exec_command","args":{"cmd":"pwd"},"id":"call_1"},"thoughtSignature":"sig-stream"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":2,"thoughtsTokenCount":1}}`,
	}, "\n\n") + "\n\n"
	recorder := httptest.NewRecorder()
	usage, err := geminiToOpenAIChatStream(recorder, strings.NewReader(stream), "gemini-4-hydrogen")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if usage.InputTokens != 7 || usage.OutputTokens != 3 {
		t.Fatalf("usage = %#v", usage)
	}
	body := recorder.Body.String()
	for _, want := range []string{`"reasoning_content":"think"`, `"content":"OK"`, `"tool_calls"`, `"finish_reason":"tool_calls"`, `"usage"`, `data: [DONE]`} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q: %s", want, body)
		}
	}
}

func TestResolveProviderGeminiURL(t *testing.T) {
	cases := []struct {
		name   string
		base   string
		model  string
		stream bool
		want   string
	}{
		{"google root", "https://generativelanguage.googleapis.com", "gemini-2.5-pro", false, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent"},
		{"google v1beta", "https://generativelanguage.googleapis.com/v1beta", "models/gemini-2.5-pro", false, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent"},
		{"models root", "https://generativelanguage.googleapis.com/v1beta/models", "gemini-2.5-pro", true, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse"},
		{"loopback v1", "http://127.0.0.1:19173/v1", "gemini-4-hydrogen", false, "http://127.0.0.1:19173/v1/models/gemini-4-hydrogen:generateContent"},
		{"full method", "https://relay.example/custom/models/gemini-x:generateContent?key=k", "gemini-y", true, "https://relay.example/custom/models/gemini-x:streamGenerateContent?alt=sse&key=k"},
		{"vertex", "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models", "gemini-2.5-pro", false, "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-pro:generateContent"},
		{"openai-compatible root", "https://generativelanguage.googleapis.com/v1beta/openai", "gemini-2.5-pro", false, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent"},
		{"model placeholder", "https://relay.example/custom/models/{model}", "gemini-2.5-pro", true, "https://relay.example/custom/models/gemini-2.5-pro:streamGenerateContent?alt=sse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := domainProviderForGeminiTest(tc.base)
			got := resolveProviderGeminiURL(provider, tc.model, tc.stream)
			if got != tc.want {
				t.Fatalf("resolveProviderGeminiURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func domainProviderForGeminiTest(base string) (provider domainProviderAlias) {
	provider.BaseURL = base
	provider.ID = "gemini-test"
	return provider
}

type domainProviderAlias = domain.Provider

func TestGeminiTerminalFrameClosesStream(t *testing.T) {
	closed := []byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}\n\n" +
		"data: {\"candidates\":[{\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":1}}\n\n")
	if !closesUpstreamStream(closed) {
		t.Fatal("Gemini finishReason frame must close the stream")
	}
	cut := bytes.TrimSuffix(closed, []byte("data: {\"candidates\":[{\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":1}}\n\n"))
	if closesUpstreamStream(cut) {
		t.Fatal("Gemini stream without finishReason must not be considered closed")
	}
}
