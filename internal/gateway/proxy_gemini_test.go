package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"reflect"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func newGeminiUpstreamTestServer(t *testing.T, handler http.HandlerFunc) (*Server, string, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	provider := domain.Provider{
		ID:           "gem-up",
		Name:         "gem-up",
		Protocol:     domain.ProtocolGemini,
		BaseURL:      upstream.URL,
		AuthType:     domain.AuthTypeAPIKey,
		APIKeySource: "sk-up",
	}
	route := domain.Route{
		ID:             "gem-route",
		Name:           "gem-route",
		ProviderID:     provider.ID,
		OutputProtocol: domain.ProtocolGemini,
		Enabled:        true,
	}
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{provider},
		Routes:    []domain.Route{route},
	})
	key, err := router.AddAPIKey(domain.APIKey{
		ID: "k1", Name: "k1", Key: "sk-gw", RouteID: route.ID, Enabled: true, StreamEnabled: true,
	})
	if err != nil {
		t.Fatalf("add key: %v", err)
	}
	return NewServer(router, monitor.NewStore()), key.Key, upstream
}

func geminiJSONResponse(text string) string {
	return `{"candidates":[{"content":{"role":"model","parts":[{"text":"` + text + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5},"modelVersion":"gemini-4-hydrogen"}`
}

func TestChatClientThroughGeminiProvider(t *testing.T) {
	var gotPath, gotBody, gotKey string
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-goog-api-key")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiJSONResponse("hello")))
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gemini-4-hydrogen","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	server.handleOpenAIChat(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.HasSuffix(gotPath, "/v1beta/models/gemini-4-hydrogen:generateContent") {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if gotKey != "sk-up" {
		t.Fatalf("x-goog-api-key = %q, want sk-up", gotKey)
	}
	if !strings.Contains(gotBody, `"contents"`) {
		t.Fatalf("upstream body is not Gemini shape: %s", gotBody)
	}
	var chat map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &chat); err != nil {
		t.Fatalf("client response: %v", err)
	}
	message := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "hello" {
		t.Fatalf("message = %#v", message)
	}
}

func TestClaudeClientThroughGeminiProvider(t *testing.T) {
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ":generateContent") {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiJSONResponse("bonjour")))
	})
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(
		`{"model":"gemini-4-hydrogen","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", key)
	recorder := httptest.NewRecorder()
	server.handleClaudeMessages(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var claude map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &claude); err != nil {
		t.Fatalf("client response: %v", err)
	}
	blocks := claude["content"].([]any)
	if len(blocks) == 0 || blocks[0].(map[string]any)["text"] != "bonjour" {
		t.Fatalf("claude response = %#v", claude)
	}
}

func TestResponsesClientThroughGeminiProvider(t *testing.T) {
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiJSONResponse("hola")))
	})
	request := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(
		`{"model":"gemini-4-hydrogen","stream":false,"input":"hi"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	server.handleOpenAIResponses(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var responses map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &responses); err != nil {
		t.Fatalf("client response: %v", err)
	}
	if responses["output_text"] != "hola" {
		t.Fatalf("responses = %#v", responses)
	}
}

func TestGeminiClientThroughGeminiProviderPassesThrough(t *testing.T) {
	upstreamPayload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"native"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1}}`
	var gotBody string
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		if !strings.HasSuffix(r.URL.Path, "/v1beta/models/gemini-4-hydrogen:generateContent") {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstreamPayload))
	})
	request := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-4-hydrogen:generateContent",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-goog-api-key", key)
	recorder := httptest.NewRecorder()
	server.handleGeminiGenerateContent(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var gotJSON, wantJSON map[string]any
	if json.Unmarshal([]byte(gotBody), &gotJSON) != nil || json.Unmarshal([]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`), &wantJSON) != nil {
		t.Fatalf("passthrough body is not JSON: %s", gotBody)
	}
	if !reflect.DeepEqual(gotJSON, wantJSON) {
		t.Fatalf("passthrough body changed: %s", gotBody)
	}
	if strings.TrimSpace(recorder.Body.String()) != upstreamPayload {
		t.Fatalf("passthrough response changed: %s", recorder.Body.String())
	}
}

func TestChatClientThroughGeminiProviderStreams(t *testing.T) {
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") || r.URL.Query().Get("alt") != "sse" {
			t.Errorf("upstream path/query = %q?%s", r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"he\"}]}}]}\n\n" +
				"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"llo\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2}}\n\n"))
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(
		`{"model":"gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	server.handleOpenAIChat(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, want := range []string{`"content":"he"`, `"content":"llo"`, `"finish_reason":"stop"`, `"usage"`, `[DONE]`} {
		if !strings.Contains(body, want) {
			t.Fatalf("chat stream missing %q: %s", want, body)
		}
	}
}

func TestClaudeClientGeminiToolRoundTripKeepsThoughtSignature(t *testing.T) {
	var bodies []string
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		if len(bodies) == 1 {
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"exec_command","args":{"cmd":"pwd"},"id":"call_1"},"thoughtSignature":"sig-1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`))
			return
		}
		_, _ = w.Write([]byte(geminiJSONResponse("done")))
	})

	first := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(
		`{"model":"gemini-4-hydrogen","max_tokens":64,"tools":[{"name":"exec_command","input_schema":{"type":"object","properties":{"cmd":{"type":"string"}}}}],"messages":[{"role":"user","content":"run pwd"}]}`))
	first.Header.Set("Content-Type", "application/json")
	first.Header.Set("x-api-key", key)
	recorder := httptest.NewRecorder()
	server.handleClaudeMessages(recorder, first)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var claude map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &claude); err != nil {
		t.Fatalf("first response: %v", err)
	}
	blocks := claude["content"].([]any)
	var toolID string
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		if block["type"] == "tool_use" {
			toolID = block["id"].(string)
		}
	}
	if toolID == "" {
		t.Fatalf("no tool_use in %#v", claude)
	}

	secondBody := `{"model":"gemini-4-hydrogen","max_tokens":64,"messages":[` +
		`{"role":"user","content":"run pwd"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"` + toolID + `","name":"exec_command","input":{"cmd":"pwd"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + toolID + `","content":"/tmp"}]}]}`
	second := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(secondBody))
	second.Header.Set("Content-Type", "application/json")
	second.Header.Set("x-api-key", key)
	recorder2 := httptest.NewRecorder()
	server.handleClaudeMessages(recorder2, second)
	if recorder2.Code != http.StatusOK {
		t.Fatalf("second status = %d (%s)", recorder2.Code, recorder2.Body.String())
	}
	if len(bodies) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(bodies))
	}
	upstream := bodies[1]
	if !strings.Contains(upstream, `"thoughtSignature":"sig-1"`) {
		t.Fatalf("second Gemini request lost thought signature: %s", upstream)
	}
	if !strings.Contains(upstream, `"functionResponse"`) || !strings.Contains(upstream, toolID) {
		t.Fatalf("second Gemini request missing functionResponse pairing: %s", upstream)
	}
}

func TestResponsesClientGeminiToolRoundTripKeepsThoughtSignature(t *testing.T) {
	var bodies []string
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		if len(bodies) == 1 {
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"exec_command","args":{"cmd":"pwd"},"id":"call_1"},"thoughtSignature":"sig-r1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`))
			return
		}
		_, _ = w.Write([]byte(geminiJSONResponse("done")))
	})
	first := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(
		`{"model":"gemini-4-hydrogen","stream":false,"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}],"input":"run pwd"}`))
	first.Header.Set("Content-Type", "application/json")
	first.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	server.handleOpenAIResponses(recorder, first)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var responses map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &responses); err != nil {
		t.Fatalf("first response: %v", err)
	}
	output := responses["output"].([]any)
	var call map[string]any
	for _, raw := range output {
		item, _ := raw.(map[string]any)
		if item["type"] == "function_call" {
			call = item
		}
	}
	if call == nil {
		t.Fatalf("no function_call in %#v", responses)
	}
	callID := call["call_id"].(string)
	secondBody := `{"model":"gemini-4-hydrogen","stream":false,"input":[` +
		`{"role":"user","content":"run pwd"},` +
		`{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}","call_id":"` + callID + `"},` +
		`{"type":"function_call_output","call_id":"` + callID + `","output":"/tmp"}]}`
	second := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(secondBody))
	second.Header.Set("Content-Type", "application/json")
	second.Header.Set("Authorization", "Bearer "+key)
	recorder2 := httptest.NewRecorder()
	server.handleOpenAIResponses(recorder2, second)
	if recorder2.Code != http.StatusOK {
		t.Fatalf("second status = %d (%s)", recorder2.Code, recorder2.Body.String())
	}
	if len(bodies) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(bodies))
	}
	upstream := bodies[1]
	if !strings.Contains(upstream, `"thoughtSignature":"sig-r1"`) {
		t.Fatalf("second Gemini request lost thought signature: %s", upstream)
	}
	if !strings.Contains(upstream, `"functionResponse"`) || !strings.Contains(upstream, callID) {
		t.Fatalf("second Gemini request missing functionResponse pairing: %s", upstream)
	}
}

// TestResponsesClientGeminiOrphanToolOutputRestoresShadow 覆盖 Codex 常见的
// previous_response_id + function_call_output 续跑：第二轮不再携带原始
// function_call，网关仍须从 provider/session shadow 恢复真实 id、参数和签名。
func TestResponsesClientGeminiOrphanToolOutputRestoresShadow(t *testing.T) {
	useIsolatedGeminiShadow(t)
	var upstreamBodies []map[string]any
	var upstreamSessions []string
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamSessions = append(upstreamSessions, r.Header.Get("X-Gateway-Session-Id"))
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode upstream request: %v (%s)", err, raw)
			return
		}
		upstreamBodies = append(upstreamBodies, body)
		w.Header().Set("Content-Type", "application/json")
		if len(upstreamBodies) == 1 {
			_, _ = w.Write([]byte(`{"responseId":"resp-real-1","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"exec_command","args":{"cmd":"pwd"},"id":"call_real_1"},"thoughtSignature":"sig-real-1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`))
			return
		}
		_, _ = w.Write([]byte(geminiJSONResponse("done")))
	})

	const sessionID = "codex-session-orphan-1"
	first := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(
		`{"model":"gemini-4-hydrogen","stream":false,"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}],"input":"run pwd"}`))
	first.Header.Set("Content-Type", "application/json")
	first.Header.Set("Authorization", "Bearer "+key)
	first.Header.Set("X-Session-Id", sessionID)
	firstRecorder := httptest.NewRecorder()
	server.handleOpenAIResponses(firstRecorder, first)
	if firstRecorder.Code != http.StatusOK {
		t.Fatalf("first status = %d (%s)", firstRecorder.Code, firstRecorder.Body.String())
	}
	var firstResponse map[string]any
	if err := json.Unmarshal(firstRecorder.Body.Bytes(), &firstResponse); err != nil {
		t.Fatalf("decode first response: %v", err)
	}

	secondPayload, err := json.Marshal(map[string]any{
		"model":                "gemini-4-hydrogen",
		"stream":               false,
		"previous_response_id": stringValue(firstResponse["id"]),
		"input": []any{map[string]any{
			"type": "function_call_output", "call_id": "call_real_1", "output": "/tmp",
		}},
	})
	if err != nil {
		t.Fatalf("encode second request: %v", err)
	}
	second := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", bytes.NewReader(secondPayload))
	second.Header.Set("Content-Type", "application/json")
	second.Header.Set("Authorization", "Bearer "+key)
	second.Header.Set("X-Session-Id", sessionID)
	secondRecorder := httptest.NewRecorder()
	server.handleOpenAIResponses(secondRecorder, second)
	if secondRecorder.Code != http.StatusOK {
		t.Fatalf("second status = %d (%s)", secondRecorder.Code, secondRecorder.Body.String())
	}
	if len(upstreamBodies) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(upstreamBodies))
	}
	if len(upstreamSessions) != 2 || upstreamSessions[0] != sessionID || upstreamSessions[1] != sessionID {
		t.Fatalf("Gemini provider session headers = %#v, want %q twice", upstreamSessions, sessionID)
	}

	contents := asMapSlice(upstreamBodies[1]["contents"])
	callIndex, responseIndex := -1, -1
	callMatched, responseMatched := false, false
	for index, raw := range contents {
		content, _ := raw.(map[string]any)
		for _, rawPart := range asMapSlice(content["parts"]) {
			part, _ := rawPart.(map[string]any)
			if call, ok := part["functionCall"].(map[string]any); ok && stringValue(call["id"]) == "call_real_1" {
				callIndex = index
				callMatched = stringValue(call["name"]) == "exec_command" &&
					stringValue(part["thoughtSignature"]) == "sig-real-1"
			}
			if response, ok := part["functionResponse"].(map[string]any); ok && stringValue(response["id"]) == "call_real_1" {
				responseIndex = index
				responseMatched = stringValue(response["name"]) == "exec_command"
			}
		}
	}
	if callIndex < 0 || !callMatched {
		t.Fatalf("second Gemini request did not restore signed functionCall: %#v", upstreamBodies[1])
	}
	if responseIndex < 0 || !responseMatched {
		t.Fatalf("second Gemini request did not keep matching functionResponse: %#v", upstreamBodies[1])
	}
	if callIndex >= responseIndex {
		t.Fatalf("functionCall index %d must precede functionResponse index %d", callIndex, responseIndex)
	}
}

// TestResponsesGeminiSignatureRebaseRetriesAndPersists 覆盖跨 Gemini 后端后的
// 安全恢复：首次 400 时只在网关内把旧签名工具历史转成“已完成”文本并重试一次；
// 新请求继续沿用这个边界，新产生的工具调用仍保持结构化。
func TestResponsesGeminiSignatureRebaseRetriesAndPersists(t *testing.T) {
	useIsolatedGeminiShadow(t)
	var upstreamBodies []map[string]any
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode upstream body: %v", err)
			return
		}
		upstreamBodies = append(upstreamBodies, body)
		for _, callID := range geminiRequestFunctionCallIDs(body) {
			if callID == "call_stale" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid thought signature for this project; start a new conversation","status":"INVALID_ARGUMENT"}}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if len(upstreamBodies) == 2 {
			_, _ = w.Write([]byte(geminiJSONResponse("RECOVERED")))
			return
		}
		_, _ = w.Write([]byte(geminiJSONResponse("SECOND")))
	})

	const sessionID = "signature-rebase-session"
	oldHistory := []any{
		map[string]any{"type": "message", "role": "user", "content": "run pwd"},
		map[string]any{"type": "function_call", "call_id": "call_stale", "name": "exec_command", "arguments": `{"cmd":"pwd"}`},
		map[string]any{"type": "function_call_output", "call_id": "call_stale", "output": "/tmp"},
	}
	post := func(input []any) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(map[string]any{"model": "gemini-4-hydrogen", "stream": false, "input": input})
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Session-Id", sessionID)
		rec := httptest.NewRecorder()
		server.handleOpenAIResponses(rec, req)
		return rec
	}
	first := post(oldHistory)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d body=%s", first.Code, first.Body.String())
	}
	if len(upstreamBodies) != 2 {
		t.Fatalf("first request upstream calls = %d, want initial+retry", len(upstreamBodies))
	}
	if len(geminiRequestFunctionCallIDs(upstreamBodies[0])) == 0 || len(geminiRequestFunctionCallIDs(upstreamBodies[1])) != 0 {
		t.Fatalf("retry did not rebase stale calls: first=%#v retry=%#v", upstreamBodies[0], upstreamBodies[1])
	}
	if !strings.Contains(stringValue(upstreamBodies[1]["contents"]), "已执行完成") && !strings.Contains(compactJSONString(upstreamBodies[1]), "已执行完成") {
		t.Fatalf("rebased request missing completed-tool marker: %#v", upstreamBodies[1])
	}

	secondHistory := append(append([]any{}, oldHistory...), map[string]any{"type": "message", "role": "user", "content": "continue"})
	second := post(secondHistory)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d body=%s", second.Code, second.Body.String())
	}
	if len(upstreamBodies) != 3 {
		t.Fatalf("second request caused an extra signature retry; calls=%d", len(upstreamBodies))
	}
	if len(geminiRequestFunctionCallIDs(upstreamBodies[2])) != 0 {
		t.Fatalf("second request did not apply persisted rebase: %#v", upstreamBodies[2])
	}
}

// TestResponsesGeminiSignatureRebaseRetriesAtMostOnce 验证恢复只有一次尝试：
// 新后端仍拒绝签名时直接返回错误，不在网关里反复重写请求或调用上游。
func TestResponsesGeminiSignatureRebaseRetriesAtMostOnce(t *testing.T) {
	useIsolatedGeminiShadow(t)
	calls := 0
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"Function call is missing a thought_signature in functionCall parts.","status":"INVALID_ARGUMENT"}}`))
	})
	payload, _ := json.Marshal(map[string]any{"model": "gemini-4-hydrogen", "stream": false, "input": []any{
		map[string]any{"type": "function_call", "call_id": "call_stale", "name": "exec_command", "arguments": `{"cmd":"pwd"}`},
		map[string]any{"type": "function_call_output", "call_id": "call_stale", "output": "/tmp"},
	}})
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-Session-Id", "signature-rebase-once")
	rec := httptest.NewRecorder()
	server.handleOpenAIResponses(rec, req)
	if rec.Code < http.StatusBadRequest {
		t.Fatalf("status = %d, want failure", rec.Code)
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want exactly initial+one retry", calls)
	}
}

func TestGeminiSignatureReplayErrorClassification(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"invalid thought signature for this project; start a new conversation"}}`,
		`{"error":{"message":"Function call is missing a thought_signature in functionCall parts."}}`,
	} {
		if !isGeminiThoughtSignatureReplayError([]byte(body)) {
			t.Fatalf("signature error not classified: %s", body)
		}
	}
	if isGeminiThoughtSignatureReplayError([]byte(`{"error":{"message":"invalid functionDeclarations schema"}}`)) {
		t.Fatal("ordinary schema error was misclassified as signature error")
	}
}

func TestResponsesClientGeminiStreamCompletes(t *testing.T) {
	calls := 0
	server, key, _ := newGeminiUpstreamTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"O\"}]}}]}\n\n" +
				"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"K\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2}}\n\n"))
	})
	request := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(
		`{"model":"gemini-4-hydrogen","stream":true,"input":"hi"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	server.handleOpenAIResponses(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	if calls != 1 {
		t.Fatalf("upstream calls = %d, want 1 (Gemini finishReason must count as a closed stream)", calls)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"response.output_text.delta"`) || !strings.Contains(body, `"delta":"O"`) || !strings.Contains(body, `"delta":"K"`) {
		t.Fatalf("responses stream missing text deltas: %s", body)
	}
	if !strings.Contains(body, `"type":"response.completed"`) {
		t.Fatalf("responses stream did not complete: %s", body)
	}
}

// TestNormalizeProviderDefaultsGeminiAuthHeader 固定原生 Gemini Provider 的
// 默认鉴权头，同时保证运维显式填写的 Bearer 头不会被安静改写。
func TestNormalizeProviderDefaultsGeminiAuthHeader(t *testing.T) {
	geminiProvider := domain.Provider{
		Name:     "gemini-native",
		Protocol: domain.ProtocolGemini,
		BaseURL:  "https://generativelanguage.googleapis.com/v1beta",
	}
	normalizeProvider(&geminiProvider)
	if geminiProvider.AuthHeader != "x-goog-api-key" {
		t.Fatalf("Gemini AuthHeader = %q, want x-goog-api-key", geminiProvider.AuthHeader)
	}

	explicitBearer := domain.Provider{
		Name:       "gemini-relay",
		Protocol:   domain.ProtocolGemini,
		BaseURL:    "https://gemini-relay.example/v1beta",
		AuthHeader: "Authorization",
	}
	normalizeProvider(&explicitBearer)
	if explicitBearer.AuthHeader != "Authorization" {
		t.Fatalf("explicit AuthHeader = %q, want Authorization", explicitBearer.AuthHeader)
	}
}
